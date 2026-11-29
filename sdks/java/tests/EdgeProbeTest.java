package dev.ggcode;

import java.time.Duration;

/** Edge liveness probe driver (PROTOCOL.md 3a; checklist sdks/testtools/EDGE_PROBE.md).
 *  Driven by tests/edge_probe.sh against the wssserver -edge fixture:
 *  prints `TUNNEL_URL:`, one `STATE <edgeState>` line per transition and
 *  `CLOSED <closeReason>` when the tunnel closes, then exits.
 *  run: java -cp /tmp/edge-java dev.ggcode.EdgeProbeTest ws://127.0.0.1:PORT 3000 200 */
public class EdgeProbeTest {
    public static void main(String[] args) throws Exception {
        String server = args[0];
        int localPort = Integer.parseInt(args[1]);
        long intervalMs = Long.parseLong(args[2]);
        Etunnel.Options o = new Etunnel.Options();
        o.edgeProbeInterval = Duration.ofMillis(intervalMs);
        Etunnel.Tunnel t = Etunnel.connect(server, localPort, o);
        System.out.println("TUNNEL_URL: " + t.url);
        System.out.flush();
        Etunnel.EdgeState prev = null;
        long deadline = System.currentTimeMillis() + 30_000;
        while (System.currentTimeMillis() < deadline) {
            Etunnel.EdgeState s = t.edgeState();
            if (s != prev) { System.out.println("STATE " + s); System.out.flush(); prev = s; }
            if (t.isClosed()) { System.out.println("CLOSED " + t.closeReason()); System.out.flush(); System.exit(0); }
            Thread.sleep(50);
        }
        System.out.println("TIMEOUT waiting for tunnel close");
        System.exit(2);
    }
}
