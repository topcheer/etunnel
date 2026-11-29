// Edge liveness probe driver (PROTOCOL.md 3a; checklist sdks/testtools/EDGE_PROBE.md).
// Driven by tests/edge_probe.sh against the wssserver -edge fixture: prints
// `TUNNEL_URL:`, one `STATE <edgeState>` line per transition and
// `CLOSED <closeReason>` when the tunnel closes, then exits.
// run: java -cp /tmp/edge-kt.jar dev.ggcode.etunnel.EdgeProbeTestKt ws://127.0.0.1:PORT 3000 200
package dev.ggcode.etunnel

import java.time.Duration

fun main(args: Array<String>) {
    val t = Etunnel.connect(args[0], args[1].toInt(), edgeProbeInterval = Duration.ofMillis(args[2].toLong()))
    println("TUNNEL_URL: ${t.url}")
    System.out.flush()
    var prev: EdgeState? = null
    val deadline = System.currentTimeMillis() + 30_000
    while (System.currentTimeMillis() < deadline) {
        val s = t.edgeState
        if (s != prev) { println("STATE $s"); System.out.flush(); prev = s }
        if (t.isClosed) { println("CLOSED ${t.closeReason}"); System.out.flush(); kotlin.system.exitProcess(0) }
        Thread.sleep(50)
    }
    println("TIMEOUT waiting for tunnel close")
    kotlin.system.exitProcess(2)
}
