# frozen_string_literal: true

# host_header.rb - X-Forwarded-Host parity with the Go SDK (sdk/stream.go).
#
# The Go SDK sets the local request's Host to the visitor's X-Forwarded-Host so
# the local app sees its public host (absolute URLs, Origin checks). This pins
# the Ruby SDK to the same behaviour through the real Etunnel.serve path: a
# loopback TCP backend records the request line it received.
#
#   ruby -Ilib tests/host_header.rb      # expect: PASS
require 'json'
require 'socket'
require_relative '../lib/etunnel'

PUBLIC = 'pub.example.test'
SEEN = {}

# Local backend: one request per connection, records Host / X-Forwarded-Host.
srv = TCPServer.new('127.0.0.1', 0)
PORT = srv.addr[1]
Thread.new do
  loop do
    conn = srv.accept
    Thread.new(conn) do |c|
      req = +''
      req << c.readpartial(1024) while req !~ /\r\n\r\n/ && req.bytesize < 65_536
      SEEN[:host] = req[/^Host:\s*(.*?)\r?$/i, 1].to_s.strip
      SEEN[:xfh] = req[/^X-Forwarded-Host:\s*(.*?)\r?$/i, 1].to_s.strip
      body = 'ok'
      c.write "HTTP/1.0 200 OK\r\nContent-Length: #{body.bytesize}\r\nConnection: close\r\n\r\n#{body}"
      c.close
    rescue StandardError
      nil
    end
  end
end

# Stand-in for the faye websocket: records what serve() relays.
class FakeWs
  attr_reader :frames

  def initialize
    @frames = []
  end

  def send(frame)
    @frames << frame
  end
end

$fails = 0

def run_case(name, headers, want_host)
  SEEN.clear
  ws = FakeWs.new
  Etunnel.serve(ws, { 'method' => 'GET', 'path' => '/', 'headers' => headers }, ''.b, 1, "127.0.0.1:#{PORT}", nil)
  res = ws.frames.first.is_a?(String) && ws.frames.first.start_with?('{') ? JSON.parse(ws.frames.first) : {}
  fin = ws.frames.last.is_a?(String) && ws.frames.last.bytesize == 9 && ws.frames.last.getbyte(0) == 0x02
  ok = SEEN[:host] == want_host && res['status'] == 200 && fin
  puts((ok ? 'PASS: ' : 'FAIL: ') + name + (ok ? '' : " [host=#{SEEN[:host].inspect} xfh=#{SEEN[:xfh].inspect} frames=#{ws.frames.length}]"))
  $fails += 1 unless ok
end

run_case("X-Forwarded-Host present -> local backend saw Host == #{PUBLIC} (header kept), request relayed",
         { 'X-Forwarded-Host' => [PUBLIC], 'User-Agent' => ['host-header-test'] }, PUBLIC)
run_case('no X-Forwarded-Host -> local backend saw the dialled Host (unchanged behaviour)',
         { 'User-Agent' => ['host-header-test'] }, "127.0.0.1:#{PORT}")
run_case('X-Forwarded-Host as a plain string (some servers send it un-arrayed)',
         { 'X-Forwarded-Host' => PUBLIC }, PUBLIC)

puts($fails.zero? ? 'PASS: host header parity (ruby): all cases passed' : "FAIL: host header parity (ruby): #{$fails} case(s) failed")
exit($fails.zero? ? 0 : 1)
