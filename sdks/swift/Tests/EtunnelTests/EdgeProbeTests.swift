import XCTest
@testable import etunnel

// PROTOCOL.md 3a: edge liveness probe, mirroring sdk/edge_test.go. The cases are
// env-gated (EDGE_WS / EDGE_CTRL / EDGE_HITS from sdks/testtools/edge-common.sh)
// and driven by tests/edge_probe.sh, which starts the shared -edge fixture and
// runs each method on its own so every case prints its own PASS/FAIL line.
final class EdgeProbeTests: XCTestCase {

    /// Thread-safe log collector for onLog.
    private final class LogBag: @unchecked Sendable {
        private let lock = NSLock()
        private var lines: [String] = []
        func append(_ s: String) {
            lock.lock(); lines.append(s); lock.unlock()
        }
        var all: [String] {
            lock.lock(); defer { lock.unlock() }
            return lines
        }
        func contains(_ needle: String) -> Bool { all.contains { $0.contains(needle) } }
    }

    private func env(_ key: String) throws -> String {
        let v = ProcessInfo.processInfo.environment[key] ?? ""
        guard !v.isEmpty else { throw XCTSkip("\(key) not set; run via tests/edge_probe.sh") }
        return v
    }

    private func setCtrl(_ body: String) throws {
        try body.write(toFile: env("EDGE_CTRL"), atomically: true, encoding: .utf8)
    }

    private func hits() throws -> Int {
        let text = (try? String(contentsOfFile: env("EDGE_HITS"), encoding: .utf8)) ?? ""
        return text.split(separator: "\n").filter { !$0.isEmpty }.count
    }

    /// Non-throwing variant for use inside wait conditions.
    private func hitsNow() -> Int {
        let p = ProcessInfo.processInfo.environment["EDGE_HITS"] ?? ""
        let text = (try? String(contentsOfFile: p, encoding: .utf8)) ?? ""
        return text.split(separator: "\n").filter { !$0.isEmpty }.count
    }

    private func waitFor(_ condition: @escaping @Sendable () -> Bool, timeout: TimeInterval) async -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if condition() { return true }
            try? await Task.sleep(nanoseconds: 50_000_000)
        }
        return condition()
    }

    /// Writes the fixture's control file, connects with a 300ms probe interval
    /// and a log bag attached.
    private func connect(ctrl: String) async throws -> (Etunnel, LogBag) {
        try setCtrl(ctrl)
        let t = try XCTUnwrap(Etunnel(server: env("EDGE_WS") + "/tunnel", local: "127.0.0.1:1",
                                      edgeProbeInterval: 0.3))
        let bag = LogBag()
        t.onLog = { bag.append($0) }
        _ = try await t.connect()
        return (t, bag)
    }

    // 1. default answer (200 + marker): state becomes ok, tunnel still open,
    //    edge_hits >= 1, transition logged with the hostname.
    func testDefaultAnswerBecomesOk() async throws {
        _ = try env("EDGE_HITS")
        let (t, bag) = try await connect(ctrl: "")
        let ok = await waitFor({ t.edgeState == .ok }, timeout: 5)
        XCTAssertTrue(ok, "edgeState=\(t.edgeState) logs=\(bag.all)")
        XCTAssertFalse(t.isClosed, "tunnel must stay open on a healthy edge")
        let h = try hits()
        XCTAssertGreaterThanOrEqual(h, 1, "edge_hits")
        XCTAssertTrue(bag.contains("edge reachable: fake.t.test routes to this tunnel"), "logs=\(bag.all)")
        t.close()
    }

    // 2. marked 404 twice in a row: the tunnel closes within 5s with the bye
    //    reason exactly "edge lost tunnel", announced by the log line first.
    func testMarked404TwiceClosesWithEdgeLostTunnel() async throws {
        let (t, bag) = try await connect(ctrl: "status=404\n")
        let closed = await waitFor({ t.isClosed }, timeout: 5)
        XCTAssertTrue(closed, "tunnel did not close within 5s; logs=\(bag.all)")
        XCTAssertEqual(t.closeReason, "edge lost tunnel")
        XCTAssertTrue(bag.contains("edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it"),
                      "logs=\(bag.all)")
        t.close()
    }

    // 3. unmarked answer (mark=0): unreachable after >= 2 hits with the tunnel
    //    kept for a second; then mark=1 brings the state back to ok.
    func testUnreachableKeepsTunnelAndRecovers() async throws {
        let before = try hits()
        let (t, bag) = try await connect(ctrl: "mark=0\n")
        // EDGE_PROBE.md case 3: unreachable after >= 2 hits (the state flips on the
        // first unmarked answer; the fixture must have seen a second probe too).
        let unreachable = await waitFor({ t.edgeState == .unreachable && self.hitsNow() - before >= 2 }, timeout: 5)
        XCTAssertTrue(unreachable, "edgeState=\(t.edgeState) logs=\(bag.all)")
        let seen = try hits() - before
        XCTAssertGreaterThanOrEqual(seen, 2, "probes since the case started")
        try await Task.sleep(nanoseconds: 1_000_000_000)
        XCTAssertFalse(t.isClosed, "an unreachable edge must keep the tunnel")
        XCTAssertTrue(bag.contains("edge unreachable: ")
                      && bag.contains("(the public URL may not work from this host; tunnel kept)"),
                      "logs=\(bag.all)")
        try setCtrl("mark=1\n")
        let ok = await waitFor({ t.edgeState == .ok }, timeout: 5)
        XCTAssertTrue(ok, "edgeState=\(t.edgeState) after mark=1; logs=\(bag.all)")
        XCTAssertTrue(bag.contains("edge reachable: fake.t.test routes to this tunnel"), "logs=\(bag.all)")
        t.close()
    }
}
