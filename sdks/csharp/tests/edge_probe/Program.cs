// Edge liveness probe harness (PROTOCOL.md 3a) against the shared -edge fixture
// (sdks/testtools/edge-common.sh): EDGE_WS (ws url), EDGE_CTRL (control file),
// EDGE_HITS (one line per probe hit). Prints PASS/FAIL per case and exits 1 on
// any FAIL. `-- host` runs the Host-header parity case instead (ETUNNEL_SERVER,
// ETUNNEL_LOCAL from tests/host_header.sh).
using System;
using System.IO;
using System.Linq;
using System.Net.WebSockets;
using System.Threading.Tasks;

public static class EdgeProbeMain
{
    static string Env(string k) =>
        Environment.GetEnvironmentVariable(k) ?? throw new InvalidOperationException(k + " required (run via tests/edge_probe.sh)");
    static void SetCtrl(string body) => File.WriteAllText(Env("EDGE_CTRL"), body);
    static int Hits()
    {
        var f = Env("EDGE_HITS");
        return File.Exists(f) ? File.ReadAllLines(f).Count(l => l.Length > 0) : 0;
    }
    static async Task<bool> WaitFor(Func<bool> f, TimeSpan d)
    {
        var end = DateTime.UtcNow + d;
        while (DateTime.UtcNow < end)
        {
            if (f()) return true;
            await Task.Delay(50);
        }
        return f();
    }

    static int fails = 0;
    static void Check(string name, bool ok, string detail = "")
    {
        Console.WriteLine($"{(ok ? "PASS" : "FAIL")}: {name}{(detail.Length > 0 ? " (" + detail + ")" : "")}");
        if (!ok) fails++;
    }

    public static async Task<int> Main(string[] args)
    {
        if (args.Length > 0 && args[0] == "host") return await HostCase();

        var ws = Env("EDGE_WS") + "/tunnel";
        var interval = TimeSpan.FromMilliseconds(300);

        // 1. default answer (200 + marker): EdgeState ok, tunnel still open, edge_hits >= 1
        SetCtrl("");
        var t = await Etunnel.Connect(ws, "127.0.0.1:1", edgeProbeInterval: interval);
        var ok = await WaitFor(() => t.EdgeState == EdgeState.Ok, TimeSpan.FromSeconds(5));
        Check("case 1: default answer -> EdgeState ok, tunnel open, edge_hits >= 1",
            ok && t.State == WebSocketState.Open && Hits() >= 1, $"state={t.EdgeState} hits={Hits()}");
        await t.Close();

        // 2. marked 404 twice in a row: the tunnel closes within 5s with the bye
        //    reason exactly "edge lost tunnel"
        SetCtrl("status=404\n");
        t = await Etunnel.Connect(ws, "127.0.0.1:1", edgeProbeInterval: interval);
        var closed = await WaitFor(() => t.State != WebSocketState.Open, TimeSpan.FromSeconds(5));
        Check("case 2: marked 404 twice -> closed with reason 'edge lost tunnel'",
            closed && t.CloseReason == "edge lost tunnel", $"closed={closed} state={t.State} reason='{t.CloseReason}'");
        try { await t.Close(); } catch { /* already closed by the probe */ }

        // 3. unmarked answer (mark=0): unreachable after >= 2 hits with the tunnel
        //    kept for a second; then mark=1 brings the state back to ok.
        var before = Hits();
        SetCtrl("mark=0\n");
        t = await Etunnel.Connect(ws, "127.0.0.1:1", edgeProbeInterval: interval);
        ok = await WaitFor(() => t.EdgeState == EdgeState.Unreachable && Hits() - before >= 2, TimeSpan.FromSeconds(5));
        await Task.Delay(TimeSpan.FromSeconds(1));
        Check("case 3a: unmarked -> EdgeState unreachable after >= 2 hits, tunnel kept",
            ok && t.State == WebSocketState.Open, $"state={t.EdgeState} hits={Hits() - before} ws={t.State}");
        SetCtrl("mark=1\n");
        ok = await WaitFor(() => t.EdgeState == EdgeState.Ok, TimeSpan.FromSeconds(5));
        Check("case 3b: marked answer again -> EdgeState ok", ok, $"state={t.EdgeState}");
        await t.Close();

        Console.WriteLine(fails == 0 ? "PASS: csharp edge_probe" : $"FAIL: csharp edge_probe ({fails} failed)");
        return fails == 0 ? 0 : 1;
    }

    // Host-header parity (tests/host_header.sh): connect, let the fixture's one
    // req through to the recorder backend, close. The script asserts the Host seen.
    static async Task<int> HostCase()
    {
        var t = await Etunnel.Connect(Env("ETUNNEL_SERVER"), Env("ETUNNEL_LOCAL"));
        Console.WriteLine("TUNNEL_URL: " + t.Url);
        await Task.Delay(TimeSpan.FromSeconds(5));
        await t.Close();
        return 0;
    }
}
