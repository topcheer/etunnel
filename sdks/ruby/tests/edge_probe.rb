# frozen_string_literal: true

# edge_probe.rb - edge liveness probe (PROTOCOL.md 3a) against the fake edge.
#
# Driven by tests/edge_probe.sh, which starts the wssserver -edge fixture via
# sdks/testtools/edge-common.sh and exports EDGE_WS / EDGE_CTRL / EDGE_HITS.
# Every case prints PASS/FAIL; the exit code is non-zero on any FAIL.
require 'json'
require_relative '../lib/etunnel'

WS = ENV.fetch('EDGE_WS')
CTRL = ENV.fetch('EDGE_CTRL')
HITS = ENV.fetch('EDGE_HITS')
HOSTNAME = 'fake.t.test' # the fixture's welcome hostname
INTERVAL = Float(ENV.fetch('EDGE_PROBE_INTERVAL', '0.2')) # seconds
LOST_LOG = 'edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it'

$fails = 0

def case_check(name, ok, detail = '')
  puts((ok ? 'PASS: ' : 'FAIL: ') + name + (ok || detail.empty? ? '' : " [#{detail}]"))
  $fails += 1 unless ok
end

def ctrl(**kv)
  File.write(CTRL, kv.map { |k, v| "#{k}=#{v}\n" }.join)
end

def hits
  File.exist?(HITS) ? File.foreach(HITS).count : 0
end

def wait_for(timeout)
  deadline = Process.clock_gettime(Process::CLOCK_MONOTONIC) + timeout
  while Process.clock_gettime(Process::CLOCK_MONOTONIC) < deadline
    return true if yield
    sleep 0.05
  end
  yield
end

def connect(**extra)
  # Fresh tunnel against the fixture; returns [tunnel, closes, logs].
  closes = []
  logs = []
  opts = { edge_probe_interval: INTERVAL, on_close: ->(r) { closes << r }, on_log: ->(m) { logs << m } }
  t = Etunnel.connect(WS, 9, **opts.merge(extra)) # port 9: nothing dials it, the tunnel just idles
  [t, closes, logs]
end

# 1. default answer (200 + marker): state becomes ok, tunnel still open, hits >= 1
ctrl
h0 = hits
t, closes, logs = connect
ok = wait_for(5) { t.edge_state == 'ok' }
ok &&= wait_for(2) { hits >= h0 + 1 }
case_check('1. default answer -> edge_state ok, tunnel open, edge_hits >= 1',
           ok && closes.empty? && t.edge_state == 'ok',
           "state=#{t.edge_state} closes=#{closes} hits=#{hits - h0}")
case_check('1b. recovery line "edge reachable: <hostname> routes to this tunnel" logged',
           logs.include?("edge reachable: #{HOSTNAME} routes to this tunnel"), logs.inspect)

# 2. status=404: tunnel closes within 5s with reason exactly 'edge lost tunnel'
ctrl(status: 404)
closed = wait_for(5) { !closes.empty? }
reason = closes.first.to_s
case_check("2. marked 404 twice -> tunnel closes with reason 'edge lost tunnel'",
           closed && reason == 'edge lost tunnel', "closes=#{closes}")
case_check('2b. "edge does not know this tunnel (2 consecutive probes)..." logged before closing',
           logs.include?(LOST_LOG), logs.inspect)
t.close unless closes.empty?

# 3. fresh tunnel, mark=0: unreachable after >= 2 hits, tunnel stays open 1s;
#    then mark=1: state returns to ok
ctrl(mark: 0)
h0 = hits
t, closes, logs = connect
ok = wait_for(5) { t.edge_state == 'unreachable' && hits >= h0 + 2 }
case_check('3. mark=0 -> edge_state unreachable after >= 2 hits', ok,
           "state=#{t.edge_state} hits=#{hits - h0}")
case_check('3b. transition log "edge unreachable: ... (the public URL may not work from this host; tunnel kept)"',
           logs.any? { |l| l.start_with?('edge unreachable: ') && l.end_with?('(the public URL may not work from this host; tunnel kept)') },
           logs.inspect)
sleep 1.0
case_check('3c. tunnel stays open while the edge is unreachable', closes.empty?, "closes=#{closes}")
ctrl(mark: 1)
ok = wait_for(5) { t.edge_state == 'ok' }
case_check('3d. mark=1 -> edge_state back to ok + "edge reachable" logged',
           ok && logs.include?("edge reachable: #{HOSTNAME} routes to this tunnel"),
           "state=#{t.edge_state} logs=#{logs}")
t.close
case_check("3e. close fires on_close once with the caller's reason", closes == ['client closed'], closes.inspect)

# 5. edge_probe_interval < 0 disables the probe: state stays unknown, no hits
h0 = hits
t, closes, logs = connect(edge_probe_interval: -1)
sleep 1.0
case_check('5. edge_probe_interval < 0 disables the probe (state unknown, no hits)',
           t.edge_state == 'unknown' && hits == h0 && logs.empty?,
           "state=#{t.edge_state} hits=#{hits - h0} logs=#{logs}")
t.close

# 4. down=1 (listener closes) -> unreachable, tunnel open. Last: the fixture cannot
#    re-open its edge listener, so every later case would be "unreachable" too.
ctrl(down: 1)
sleep 0.4 # the fixture polls the control file every 100ms
t, closes, logs = connect
ok = wait_for(8) { t.edge_state == 'unreachable' }
case_check('4. down=1 -> edge_state unreachable', ok, "state=#{t.edge_state} logs=#{logs}")
sleep 0.5
case_check('4b. tunnel stays open when the edge is down', closes.empty?, "closes=#{closes}")
t.close

if $fails.zero?
  puts 'PASS: edge probe (ruby): all cases passed'
else
  puts "FAIL: edge probe (ruby): #{$fails} case(s) failed"
end
exit($fails.zero? ? 0 : 1)
