#!/usr/bin/env perl
# host_header.pl - X-Forwarded-Host parity with the Go SDK (sdk/stream.go).
#
# The Go SDK sets the local request's Host to the visitor's X-Forwarded-Host so
# the local app sees its public host (absolute URLs, Origin checks). This pins
# the Perl SDK to the same behaviour through the real local_request() path: a
# loopback HTTP backend (own thread) records the request it received.
#
#   perl tests/host_header.pl      # expect: PASS
use strict;
use warnings;
use threads;
use threads::shared;
use IO::Socket::INET;

require './etunnel.pl'; # defines local_request(); the CLI block is skipped on require

my $PUBLIC = 'pub.example.test';
my %seen : shared;

# Recording backend: one request per connection, keeps Host / X-Forwarded-Host.
my $srv = IO::Socket::INET->new(LocalAddr => '127.0.0.1', LocalPort => 0,
                                Proto => 'tcp', Listen => 5, ReuseAddr => 1)
    or die "backend listen: $!\n";
my $port = $srv->sockport;
threads->create(sub {
    $SIG{PIPE} = 'IGNORE';
    while (1) {
        my $c = $srv->accept or next;
        my $req = '';
        while (sysread($c, my $buf, 4096)) {
            $req .= $buf;
            last if $req =~ /\r\n\r\n/;
        }
        my ($host) = $req =~ /^Host:\s*(.*?)\r?$/mi;
        my ($xfh) = $req =~ /^X-Forwarded-Host:\s*(.*?)\r?$/mi;
        my $host_lines = () = $req =~ /^Host:/mig; # exactly one Host must be sent
        { lock(%seen); $seen{host} = $host // ''; $seen{xfh} = $xfh // ''; $seen{hostlines} = $host_lines; }
        syswrite($c, "HTTP/1.0 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok");
        close $c;
    }
})->detach;

my $fails = 0;

sub run_case {
    my ($name, $headers, $want_host, $want_xfh) = @_;
    { lock(%seen); %seen = (); }
    my ($status, $rh, $body) = local_request('127.0.0.1', $port, 'GET', '/', $headers, '');
    my ($host, $xfh, $lines);
    { lock(%seen); $host = $seen{host}; $xfh = $seen{xfh}; $lines = $seen{hostlines}; }
    my $ok = defined $status && $status == 200 && $body eq 'ok' && $host eq $want_host && $lines == 1
             && (!defined $want_xfh || $xfh eq $want_xfh);
    print((($ok ? 'PASS: ' : 'FAIL: ') . $name
           . ($ok ? '' : " [host=" . (defined $host ? $host : 'undef') . " hostLines=" . ($lines // 0)
                  . " xfh=" . (defined $xfh ? $xfh : 'undef') . " status=" . ($status // 'undef') . "]")) . "\n");
    $fails += $ok ? 0 : 1;
}

run_case('X-Forwarded-Host (array) -> local backend saw Host == pub.example.test (header kept), request relayed',
         { 'X-Forwarded-Host' => [$PUBLIC], 'User-Agent' => ['host-header-test'] }, $PUBLIC, $PUBLIC);
run_case('X-Forwarded-Host (plain string) -> local backend saw Host == pub.example.test',
         { 'X-Forwarded-Host' => $PUBLIC }, $PUBLIC, $PUBLIC);
run_case('no X-Forwarded-Host -> local backend saw the dialled host:port (unchanged behaviour)',
         { 'User-Agent' => ['host-header-test'] }, "127.0.0.1:$port", undef);
run_case('lower-case x-forwarded-host key (header names are case-insensitive)',
         { 'x-forwarded-host' => [$PUBLIC] }, $PUBLIC, $PUBLIC);

print $fails == 0 ? "PASS: host header parity (perl): all cases passed\n" : "FAIL: host header parity (perl): $fails case(s) failed\n";
exit($fails == 0 ? 0 : 1);
