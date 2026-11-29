#!/usr/bin/env perl
# edge_probe.pl - one perl tunnel against the fake edge of
# sdks/testtools/edge-common.sh, printing what happens so tests/edge_probe.sh can
# drive the PROTOCOL.md 3a cases. Env: EDGE_WS (fixture ws url),
# EDGE_PROBE_INTERVAL (seconds, default 0.2).
#
#   perl tests/edge_probe.pl     # expect: TUNNEL_URL:, LOG: edge reachable: ..., then idle
use strict;
use warnings;
$| = 1;

require './etunnel.pl'; # defines etunnel_connect(); the CLI block is skipped on require

my $t = etunnel_connect($ENV{EDGE_WS}, 9, {   # port 9: nothing dials it, the tunnel just idles
    edge_probe_interval => ($ENV{EDGE_PROBE_INTERVAL} // 0.2),
    on_log => sub { print "LOG: $_[0]\n" },
});
print "TUNNEL_URL: $t->{url}\n";
select(undef, undef, undef, 0.1) while !$t->{state}{closed}; # exit with the tunnel
print 'CLOSED:' . $t->{close_reason}->() . "\n";
print 'STATE:' . $t->{edge_state}->() . "\n";
exit 0;
