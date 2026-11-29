# fixture-driven tests (edge probe, PROTOCOL.md 3a) run via tests/edge_probe.sh:
#   mix test --only edge_probe test/edge_probe_test.exs
ExUnit.configure(exclude: :edge_probe)
ExUnit.start()
