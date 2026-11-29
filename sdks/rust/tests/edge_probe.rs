// Edge liveness probe (PROTOCOL.md 3a) against the shared Go fixture
// (sdks/testtools/wssserver -edge), driven by tests/edge_probe.sh:
//
//   EDGE_WS    ws:// URL of the fixture's tunnel endpoint
//   EDGE_URL   fake edge base URL (the welcome `url` already points at it)
//   EDGE_CTRL  control file: status=200|404, mark=1|0, down=1
//   EDGE_HITS  one line per probe hit
//
// Cases 1-3 of sdks/testtools/EDGE_PROBE.md; skipped when EDGE_WS is unset.
use etunnel::{connect_with, EdgeState, Options, EDGE_LOST_CLOSE_REASON};
use std::io::Write;
use std::sync::mpsc::TryRecvError;
use std::time::{Duration, Instant};

fn env(k: &str) -> String {
    std::env::var(k).unwrap_or_default()
}

fn ctrl(line: &str) {
    let mut f = std::fs::File::create(env("EDGE_CTRL")).expect("open EDGE_CTRL");
    f.write_all(format!("{}\n", line).as_bytes()).expect("write EDGE_CTRL");
}

fn hits() -> usize {
    std::fs::read_to_string(env("EDGE_HITS")).unwrap_or_default().lines().count()
}

fn wait_state(t: &etunnel::Tunnel, want: EdgeState, budget: Duration) -> bool {
    let deadline = Instant::now() + budget;
    while Instant::now() < deadline {
        if t.edge_state() == want {
            return true;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    false
}

fn wait_hits(at_least: usize, budget: Duration) -> bool {
    let deadline = Instant::now() + budget;
    while Instant::now() < deadline {
        if hits() >= at_least {
            return true;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    false
}

fn connect_fast_probe() -> etunnel::Tunnel {
    assert!(!env("EDGE_WS").is_empty(), "EDGE_WS not set (run via tests/edge_probe.sh)");
    let opts = Options {
        edge_probe_interval: Some(0.3),
        ..Default::default()
    };
    connect_with(&format!("{}/tunnel", env("EDGE_WS")), "127.0.0.1:9", &opts).expect("connect")
}

fn wait_done(t: &etunnel::Tunnel, budget: Duration) -> bool {
    let rx = t.done();
    let deadline = Instant::now() + budget;
    while Instant::now() < deadline {
        match rx.try_recv() {
            Ok(()) => return true,
            Err(TryRecvError::Disconnected) => return true,
            Err(TryRecvError::Empty) => std::thread::sleep(Duration::from_millis(20)),
        }
    }
    false
}

// 1. default answer (200 + marker): state becomes ok, tunnel still open, edge_hits >= 1
#[test]
fn case_1_default_answer_is_ok_and_tunnel_stays_open() {
    if env("EDGE_WS").is_empty() {
        eprintln!("SKIP: EDGE_WS not set");
        return;
    }
    let before = hits();
    ctrl("status=200");
    ctrl("mark=1");
    let t = connect_fast_probe();
    assert!(wait_state(&t, EdgeState::Ok, Duration::from_secs(5)), "state never became ok (hits={})", hits());
    assert!(hits() >= before + 1, "edge never probed (hits={} before={})", hits(), before);
    std::thread::sleep(Duration::from_millis(800));
    assert!(!t.closed.load(std::sync::atomic::Ordering::SeqCst), "tunnel closed on a healthy edge");
    assert_eq!(t.hostname, "fake.t.test");
    println!("PASS: case_1_default_answer_is_ok_and_tunnel_stays_open (hits={})", hits() - before);
}

// 2. status=404 twice in a row: tunnel closes within 5 s with reason "edge lost tunnel"
#[test]
fn case_2_marked_404_twice_closes_with_edge_lost_tunnel() {
    if env("EDGE_WS").is_empty() {
        eprintln!("SKIP: EDGE_WS not set");
        return;
    }
    ctrl("status=200");
    ctrl("mark=1");
    let t = connect_fast_probe();
    assert!(wait_state(&t, EdgeState::Ok, Duration::from_secs(5)), "state never became ok");
    let before = hits();
    ctrl("status=404");
    assert!(wait_done(&t, Duration::from_secs(5)), "tunnel still open 5s after the edge lost it (hits={})", hits());
    assert!(hits() >= before + 2, "lost threshold not honoured (hits={} before={})", hits(), before);
    assert_eq!(t.close_reason().as_deref(), Some(EDGE_LOST_CLOSE_REASON));
    assert_eq!(t.edge_state(), EdgeState::Ok, "a marked 404 must not flip the state");
    println!("PASS: case_2_marked_404_twice_closes_with_edge_lost_tunnel (close reason: {:?}, hits={})", t.close_reason(), hits() - before);
}

// 3. mark=0: state unreachable after >= 2 hits, tunnel kept; mark=1: state ok again
#[test]
fn case_3_unreachable_then_recovery() {
    if env("EDGE_WS").is_empty() {
        eprintln!("SKIP: EDGE_WS not set");
        return;
    }
    ctrl("status=200");
    ctrl("mark=0");
    let before = hits();
    let t = connect_fast_probe();
    assert!(wait_hits(before + 2, Duration::from_secs(5)), "fewer than 2 probes (hits={} before={})", hits(), before);
    assert!(wait_state(&t, EdgeState::Unreachable, Duration::from_secs(3)), "state never became unreachable");
    std::thread::sleep(Duration::from_secs(1));
    assert!(!t.closed.load(std::sync::atomic::Ordering::SeqCst), "tunnel closed while the edge was merely unreachable");
    ctrl("mark=1");
    assert!(wait_state(&t, EdgeState::Ok, Duration::from_secs(5)), "state never recovered to ok");
    assert!(!t.closed.load(std::sync::atomic::Ordering::SeqCst), "tunnel closed after recovery");
    println!("PASS: case_3_unreachable_then_recovery (hits={})", hits() - before);
}
