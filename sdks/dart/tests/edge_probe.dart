// Edge liveness probe harness (PROTOCOL.md 3a) against the shared -edge fixture
// (sdks/testtools/edge-common.sh): EDGE_WS (ws url), EDGE_CTRL (control file),
// EDGE_HITS (one line per probe hit). Prints PASS/FAIL per case and exits 1 on
// any FAIL. Run via tests/edge_probe.sh.
//
//   dart run tests/edge_probe.dart
import 'dart:io';

import '../lib/etunnel.dart';

String env(String k) =>
    Platform.environment[k] ?? (throw StateError('$k required (run via tests/edge_probe.sh)'));

void setCtrl(String body) => File(env('EDGE_CTRL')).writeAsStringSync(body);

int hits() {
  final f = File(env('EDGE_HITS'));
  if (!f.existsSync()) return 0;
  return f.readAsLinesSync().where((l) => l.isNotEmpty).length;
}

Future<bool> waitFor(bool Function() f, Duration d) async {
  final end = DateTime.now().add(d);
  while (DateTime.now().isBefore(end)) {
    if (f()) return true;
    await Future<void>.delayed(const Duration(milliseconds: 50));
  }
  return f();
}

var fails = 0;
void check(String name, bool ok, [String detail = '']) {
  print('${ok ? 'PASS' : 'FAIL'}: $name${detail.isEmpty ? '' : ' ($detail)'}');
  if (!ok) fails++;
}

Future<Etunnel> connect(String ctrl) async {
  setCtrl(ctrl);
  return Etunnel.connect('${env('EDGE_WS')}/tunnel', '127.0.0.1:1',
      edgeProbeInterval: const Duration(milliseconds: 300));
}

Future<void> main() async {
  // 1. default answer (200 + marker): state becomes ok, tunnel still open,
  //    edge_hits >= 1.
  var t = await connect('');
  var ok = await waitFor(() => t.edgeState == EdgeState.ok, const Duration(seconds: 5));
  check('case 1: default answer -> edgeState ok, tunnel open, edge_hits >= 1',
      ok && !t.closed && hits() >= 1, 'state=${t.edgeState} hits=${hits()}');
  t.close();

  // 2. marked 404 twice in a row: the tunnel closes within 5s with the bye
  //    reason exactly "edge lost tunnel".
  t = await connect('status=404\n');
  final closed = await waitFor(() => t.closed, const Duration(seconds: 5));
  check("case 2: marked 404 twice -> closed with reason 'edge lost tunnel'",
      closed && t.closeReason == 'edge lost tunnel', "closed=$closed reason='${t.closeReason}'");
  try {
    t.close();
  } catch (_) {}

  // 3. unmarked answer (mark=0): unreachable after >= 2 hits with the tunnel
  //    kept for a second; then mark=1 brings the state back to ok.
  final before = hits();
  t = await connect('mark=0\n');
  ok = await waitFor(
      () => t.edgeState == EdgeState.unreachable && hits() - before >= 2,
      const Duration(seconds: 5));
  await Future<void>.delayed(const Duration(seconds: 1));
  check('case 3a: unmarked -> edgeState unreachable after >= 2 hits, tunnel kept',
      ok && !t.closed, 'state=${t.edgeState} hits=${hits() - before} closed=${t.closed}');
  setCtrl('mark=1\n');
  ok = await waitFor(() => t.edgeState == EdgeState.ok, const Duration(seconds: 5));
  check('case 3b: marked answer again -> edgeState ok', ok, 'state=${t.edgeState}');
  t.close();

  stdout.writeln(fails == 0 ? 'PASS: dart edge_probe' : 'FAIL: dart edge_probe ($fails failed)');
  exit(fails == 0 ? 0 : 1);
}
