defmodule EtunnelEdgeProbeTest do
  # Edge liveness probe (PROTOCOL.md "3a. Edge liveness probe"), cases 1-4 of
  # sdks/testtools/EDGE_PROBE.md, against the shared Go fake-edge fixture.
  # Driven by tests/edge_probe.sh (sources sdks/testtools/edge-common.sh and
  # exports EDGE_WS / EDGE_URL / EDGE_CTRL / EDGE_HITS); excluded from a plain
  # `mix test` by the :edge_probe tag (test_helper.exs). Offline only.
  # The fixture's welcome url points at its fake edge, so no override is
  # needed; the cadence is shortened to 200 ms (production: 60 s, first 3 s).
  use ExUnit.Case, async: false

  @interval_ms 200

  setup_all do
    for k <- ["EDGE_WS", "EDGE_URL", "EDGE_CTRL", "EDGE_HITS"] do
      System.fetch_env!(k)
    end

    :ok
  end

  setup do
    Process.flag(:trap_exit, true)
    :ok
  end

  @tag :edge_probe
  test "case 1: marked 200 -> :ok, tunnel open" do
    ctrl!("")
    {:ok, t} = connect!()
    assert wait_for!(5_000, fn -> Etunnel.edge_state(t) == :ok end), "edgeState=#{inspect(Etunnel.edge_state(t))}"
    assert hits!() >= 1
    assert Process.alive?(t)
    refute_received {:etunnel_closed, _}
    pass(1, "marked 200 -> edge_state=:ok, tunnel open, edge_hits=#{hits!()}")
    Etunnel.close(t)
  end

  @tag :edge_probe
  test "case 2: marked 404 twice -> tunnel closed with reason 'edge lost tunnel'" do
    ctrl!("")
    {:ok, t} = connect!()
    assert wait_for!(5_000, fn -> Etunnel.edge_state(t) == :ok end)
    ctrl!("status=404")

    assert wait_for!(5_000, fn -> not Process.alive?(t) end), "tunnel still alive after marked 404s"
    assert_received {:etunnel_closed, "edge lost tunnel"}
    # the exit reason reaches linked supervisors as well
    assert_received {:EXIT, ^t, "edge lost tunnel"}
    pass(2, "marked 404 x2 -> tunnel closed with reason 'edge lost tunnel' (bye + exit reason)")
  end

  @tag :edge_probe
  test "case 3: unmarked answer -> :unreachable (tunnel kept), then mark=1 -> :ok" do
    ctrl!("mark=0")
    {:ok, t} = connect!()

    try do
      assert wait_for!(7_000, fn -> Etunnel.edge_state(t) == :unreachable and hits!() >= 2 end),
             "edgeState=#{inspect(Etunnel.edge_state(t))} hits=#{hits!()}"

      # the tunnel must be kept while the edge is unreachable
      Process.sleep(1_000)
      assert Process.alive?(t)
      refute_received {:etunnel_closed, _}
      assert Etunnel.edge_state(t) == :unreachable

      ctrl!("mark=1")
      assert wait_for!(5_000, fn -> Etunnel.edge_state(t) == :ok end), "edgeState=#{inspect(Etunnel.edge_state(t))}"
      pass(3, "unmarked answer -> :unreachable (tunnel kept), mark=1 -> :ok again")
    after
      if Process.alive?(t), do: Etunnel.close(t)
    end
  end

  @tag :edge_probe
  test "case 4: edge down (refused connection) -> :unreachable, tunnel kept" do
    # EDGE_PROBE.md case 4 flips the fixture to close its edge listener
    # ("down=1"), but :httpc keeps the warm keep-alive connection the Go
    # fixture keeps serving after Listen() is closed, so the edge would still
    # answer 200 - timing-dependent on the pooled connection. The equivalent
    # "edge down" is a target that refuses connections: edge_probe_url pointed
    # at a port nobody listens on, which also exercises the override path
    # (dial there, Host: <welcome.hostname>).
    dead = dead_port!()
    ctrl!("")
    {:ok, t} = connect!(edge_probe_url: "http://127.0.0.1:#{dead}")

    try do
      assert wait_for!(8_000, fn -> Etunnel.edge_state(t) == :unreachable end), "edgeState=#{inspect(Etunnel.edge_state(t))}"
      Process.sleep(1_000)
      assert Process.alive?(t)
      refute_received {:etunnel_closed, _}
      pass(4, "edge down (edge_probe_url -> refused connection) -> :unreachable, tunnel kept")
    after
      if Process.alive?(t), do: Etunnel.close(t)
    end
  end

  # ---- helpers ---------------------------------------------------------------

  defp connect!(extra \\ []) do
    Etunnel.start_link([server: System.fetch_env!("EDGE_WS"), local: "3000", edge_probe_interval: @interval_ms] ++ extra)
  end

  defp ctrl!(s), do: File.write!(System.fetch_env!("EDGE_CTRL"), if(s == "", do: "", else: s <> "\n"))

  defp hits! do
    System.fetch_env!("EDGE_HITS") |> File.read!() |> String.split("\n") |> Enum.count(&(String.trim(&1) != ""))
  end

  defp dead_port! do
    {:ok, l} = :gen_tcp.listen(0, reuseaddr: true)
    {:ok, port} = :inet.port(l)
    :gen_tcp.close(l)
    port
  end

  defp wait_for!(ms, fun), do: do_wait(System.monotonic_time(:millisecond) + ms, fun)

  defp do_wait(deadline, fun) do
    cond do
      fun.() -> true
      System.monotonic_time(:millisecond) >= deadline -> false
      true ->
        Process.sleep(25)
        do_wait(deadline, fun)
    end
  end

  # stderr: ExUnit captures stdout of a test, so PASS lines go to stderr like
  # the SDK's own log lines (tests/edge_probe.sh greps them from mix output).
  defp pass(n, msg), do: IO.puts(:stderr, "PASS: edge probe case #{n}: #{msg}")
end
