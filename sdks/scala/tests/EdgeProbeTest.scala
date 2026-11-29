// Edge liveness probe driver (PROTOCOL.md 3a; checklist sdks/testtools/EDGE_PROBE.md).
// Driven by tests/edge_probe.sh against the wssserver -edge fixture: prints
// `TUNNEL_URL:`, one `STATE <edgeState>` line per transition and
// `CLOSED <closeReason>` when the tunnel closes, then exits.
// run: java -cp /tmp/edge-sc:<scala libs> dev.ggcode.etunnel.EdgeProbeTest ws://127.0.0.1:PORT 3000 200
package dev.ggcode.etunnel

object EdgeProbeTest {
  def main(args: Array[String]): Unit = {
    val t = Etunnel.connect(args(0), args(1).toInt, edgeProbeInterval = args(2).toLong)
    println(s"TUNNEL_URL: ${t.url}")
    System.out.flush()
    var prev: Etunnel.EdgeState = null
    val deadline = System.currentTimeMillis() + 30000
    while (System.currentTimeMillis() < deadline) {
      val s = t.edgeState()
      if (s != prev) { println(s"STATE $s"); System.out.flush(); prev = s }
      if (t.isClosed) { println(s"CLOSED ${t.closeReason()}"); System.out.flush(); sys.exit(0) }
      Thread.sleep(50)
    }
    println("TIMEOUT waiting for tunnel close")
    sys.exit(2)
  }
}
