// Edge liveness probe tests (PROTOCOL.md "3a. Edge liveness probe",
// sdks/testtools/EDGE_PROBE.md cases 1-4) for the Android SDK.
//
// Pure JVM, offline. Driven by tests/edge_probe.sh, which starts the shared
// fake-edge fixture (sdks/testtools/edge-common.sh: the Go wssserver with
// -edge) and exports EDGE_WS / EDGE_CTRL / EDGE_HITS; the fixture's welcome
// url points at its fake edge, so no override is needed. Without EDGE_WS (a
// plain `./gradlew build`) every case is skipped - the fixture is the only
// way to flip the edge's answer while a tunnel is up.
package dev.ggcode.etunnel

import org.junit.Assert.assertEquals
import org.junit.Assert.fail
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.FixMethodOrder
import org.junit.Test
import org.junit.runners.MethodSorters
import java.io.File
import java.time.Duration

@FixMethodOrder(MethodSorters.NAME_ASCENDING)
class EtunnelEdgeProbeTest {
    private val wsUrl = System.getenv("EDGE_WS")
    private val ctrl = System.getenv("EDGE_CTRL")
    private val hits = System.getenv("EDGE_HITS")
    // production cadence is 60s; the test shortens it (first probe: 200ms)
    private val interval = Duration.ofMillis(200)

    private fun requireFixture() {
        assumeTrue("EDGE_WS/EDGE_CTRL/EDGE_HITS not set - run tests/edge_probe.sh (needs go)", wsUrl != null && ctrl != null && hits != null)
    }

    private fun ctrl(s: String) { File(ctrl!!).writeText(if (s.isEmpty()) "" else s + "\n") }
    private fun edgeHits(): Int = File(hits!!).readLines().count { it.isNotBlank() }

    private fun awaitUntil(timeoutMs: Long, cond: () -> Boolean): Boolean {
        val deadline = System.currentTimeMillis() + timeoutMs
        while (System.currentTimeMillis() < deadline) {
            if (cond()) return true
            Thread.sleep(25)
        }
        return cond()
    }

    /** awaitUntil with a lazy message: the diagnostics are read at failure
     *  time, not before the wait. */
    private fun awaitTrue(timeoutMs: Long, msg: () -> String, cond: () -> Boolean) {
        if (!awaitUntil(timeoutMs, cond)) fail("after ${timeoutMs}ms: ${msg()}")
    }

    private fun connect(): Etunnel = Etunnel.connect(wsUrl!!, "3000", edgeProbeInterval = interval)

    private fun withLogs(body: (MutableList<String>) -> Unit) {
        val logs = ArrayList<String>()
        Etunnel.onLog = { synchronized(logs) { logs.add(it) } }
        try {
            body(logs)
        } finally {
            Etunnel.onLog = null
        }
    }

    private fun logsContain(logs: List<String>, needle: String): Boolean = synchronized(logs) { logs.any { it.contains(needle) } }
    private fun dump(logs: List<String>): String = synchronized(logs) { logs.joinToString(" | ") }

    private fun diag(t: Etunnel, logs: List<String>): String =
        "edgeState=${t.edgeState} hits=${edgeHits()} closeReason=${t.closeReason} " +
            "handlerOpen=${Etunnel.lastHandler?.open} queue=${Etunnel.probeQueueDelays()} " +
            "ctrl=${File(ctrl!!).readText().trim().replace('\n', ',')} logs=${dump(logs)}\nprobe thread:\n${probeThreadDump()}"

    /** Diagnostic for a stalled loop: what the shared probe thread is doing. */
    private fun probeThreadDump(): String {
        val beans = java.lang.management.ManagementFactory.getThreadMXBean()
        return beans.getThreadInfo(beans.allThreadIds, 40)
            .filterNotNull().filter { it.threadName == "etunnel-edge-probe" }
            .joinToString { "${it.threadState} ${it.threadName}\n  " + (it.stackTrace ?: emptyArray()).joinToString("\n  ") }
    }

    private fun assertOpen(t: Etunnel) {
        assertNull("tunnel must stay open, closeReason=${t.closeReason}", t.closeReason)
        assertTrue("socket must stay open", Etunnel.lastHandler!!.open)
    }

    @Test
    fun case1_marked200IsOkAndTunnelStaysOpen() {
        requireFixture()
        ctrl("")
        withLogs { logs ->
            val t = connect()
            try {
                assertTrue("edgeState=${t.edgeState} hits=${edgeHits()}", awaitUntil(5000) { t.edgeState == EdgeState.OK })
                assertTrue("edge_hits=${edgeHits()}", edgeHits() >= 1)
                assertOpen(t)
                assertTrue(logs.joinToString("\n"), logsContain(logs, "edge reachable: fake.t.test routes to this tunnel"))
                assertEquals("ok", t.edgeState.toString())
                println("PASS: edge probe case 1: marked 200 -> edgeState=ok, tunnel open, edge_hits=${edgeHits()}")
            } finally {
                t.close()
            }
        }
    }

    @Test
    fun case2_marked404TwiceClosesTunnelWithEdgeLostTunnel() {
        requireFixture()
        ctrl("")
        withLogs { logs ->
            val t = connect()
            assertTrue(awaitUntil(5000) { t.edgeState == EdgeState.OK })
            ctrl("status=404")
            assertTrue("closeReason=${t.closeReason}", awaitUntil(5000) { "edge lost tunnel" == t.closeReason })
            // the socket is torn down (bye + close + cancel), so a reconnect supervisor sees the drop
            assertTrue("socket still open", awaitUntil(5000) { !Etunnel.lastHandler!!.open })
            assertTrue(logs.joinToString("\n"), logsContain(logs,
                "edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it"))
            println("PASS: edge probe case 2: marked 404 x2 -> tunnel closed with reason 'edge lost tunnel'")
        }
    }

    @Test
    fun case3_unmarkedAnswerIsUnreachableThenRecovers() {
        requireFixture()
        ctrl("mark=0")
        withLogs { logs ->
            val t = connect()
            try {
                awaitTrue(7000, { diag(t, logs) }) { t.edgeState == EdgeState.UNREACHABLE && edgeHits() >= 2 }
                Thread.sleep(1000) // the tunnel must be kept while the edge is unreachable
                assertOpen(t)
                assertTrue(logs.joinToString("\n"), logsContain(logs, "edge unreachable: ") &&
                    logsContain(logs, "(the public URL may not work from this host; tunnel kept)"))
                assertEquals("unreachable", t.edgeState.toString())

                ctrl("mark=1")
                assertTrue("edgeState=${t.edgeState}", awaitUntil(5000) { t.edgeState == EdgeState.OK })
                assertTrue(logs.joinToString("\n"), logsContain(logs, "edge reachable: fake.t.test routes to this tunnel"))
                println("PASS: edge probe case 3: unmarked answer -> unreachable (tunnel kept), mark=1 -> ok again")
            } finally {
                t.close()
            }
        }
    }

    @Test
    fun case4_edgeDownIsUnreachableTunnelKept() {
        requireFixture()
        // EDGE_PROBE.md case 4 ("down=1": the fixture closes its edge listener)
        // cannot be observed through OkHttp: the probe reuses the warm
        // keep-alive connection that the Go fixture keeps serving after its
        // listener is closed, so the edge still answers 200 - timing-dependent
        // on whether the pooled connection is still there. The equivalent
        // "edge down" is a target that refuses connections: the edgeProbeUrl
        // override pointed at a port nobody listens on, which also exercises
        // the override path (dial there, Host: <welcome.hostname>).
        val deadPort = java.net.ServerSocket(0, 1, java.net.InetAddress.getLoopbackAddress()).use { it.localPort }
        withLogs { logs ->
            val t = Etunnel.connect(wsUrl!!, "3000",
                edgeProbeUrl = "http://127.0.0.1:$deadPort", edgeProbeInterval = interval)
            try {
                awaitTrue(8000, { diag(t, logs) }) { t.edgeState == EdgeState.UNREACHABLE }
                Thread.sleep(1000) // the tunnel must be kept while the edge is unreachable
                assertOpen(t)
                assertTrue(dump(logs), logsContain(logs, "edge unreachable: ") &&
                    logsContain(logs, "(the public URL may not work from this host; tunnel kept)"))
                println("PASS: edge probe case 4: edge down (edgeProbeUrl -> refused connection) -> unreachable, tunnel kept")
            } finally {
                t.close()
            }
        }
    }
}
