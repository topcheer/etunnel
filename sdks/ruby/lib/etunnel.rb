# frozen_string_literal: true

# etunnel SDK for Ruby (requires gem install faye-websocket).
# Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
#
#   gem install faye-websocket
#   ruby etunnel.rb 3000
#
# Embed:
#   require_relative 'etunnel'
#   t = Etunnel.connect('wss://t.etun.uk/tunnel', 3000)
#   puts t.url
require 'json'
require 'socket'
require 'net/http'
require 'uri'
begin
  require 'eventmachine'
  require 'faye/websocket'
rescue LoadError => e
  # Library code must not kill the host process; surface the failure instead.
  raise LoadError, "etunnel: gem install faye-websocket (#{e.message})"
end

# faye-websocket needs a running EventMachine reactor.
unless EventMachine.reactor_running?
  Thread.new { EventMachine.run }
  sleep 0.05 until EventMachine.reactor_running?
end

MAXP = 32_768
HOP = %w[connection transfer-encoding keep-alive upgrade proxy-connection te trailer content-length host].freeze

module Etunnel
  # SDK version reported in hello.version (stamped by scripts/bump-release.py).
  VERSION = '1.7.56'.freeze

  # Edge liveness probe (PROTOCOL.md §3a, Go sdk/edge.go parity): ping/pong only
  # proves the control socket is alive; the public hostname can stop routing while
  # the socket stays up. The SDK probes its own URL periodically and makes the
  # result observable (Tunnel#edge_state, on_log), closing the tunnel only when
  # the edge itself says it no longer knows the hostname (a reconnect re-lands it).
  EDGE_HEALTH_PATH = '/.well-known/etunnel-health'.freeze
  # EDGE_HEADER marks a genuine edge answer (200 or 404). Anything without it - a
  # captive portal, a transparent proxy's error page - is "unreachable", not "lost".
  EDGE_HEADER = 'X-Etunnel-Edge'.freeze
  EDGE_PROBE_INTERVAL = 60.0           # edge_probe_interval: seconds, 0 = this
  EDGE_PROBE_TIMEOUT = 10              # bounds one probe request
  EDGE_PROBE_FIRST_DELAY = 3.0         # caps the wait before the very first probe
  EDGE_PROBE_FAIL_LOG_EVERY = 300.0    # "edge still unreachable" cadence after the transition line
  EDGE_LOST_THRESHOLD = 2              # consecutive marked 404s that close the tunnel

  def self.frame(kind, sid, payload)
    [kind].pack('C') + [sid].pack('N') + [payload.bytesize].pack('N') + payload
  end

  # --- multi-target local routing (PROTOCOL.md §2) ---------------------------
  Route = Struct.new(:prefix, :addr, :strip)

  # Validate + compile a route table: trims trailing slashes ("/" stays),
  # rejects duplicates and malformed prefixes, sorts longest-first.
  def self.normalize_routes(routes)
    out = []
    seen = {}
    routes.each_with_index do |r, i|
      pfx = r.prefix.to_s
      raise ArgumentError, "etunnel: route[#{i}]: prefix is required (use \"/\" for the fallback route)" if pfx.empty?
      raise ArgumentError, "etunnel: route[#{i}]: addr is required" if r.addr.to_s.empty?
      raise ArgumentError, "etunnel: route[#{i}]: prefix \"#{pfx}\" must start with '/'" unless pfx.start_with?('/')
      pfx = pfx[0..-2] while pfx.length > 1 && pfx.end_with?('/')
      raise ArgumentError, "etunnel: route[#{i}]: duplicate prefix \"#{pfx}\"" if seen.key?(pfx)
      seen[pfx] = true
      out << Route.new(pfx, r.addr, r.strip ? true : false)
    end
    out.sort_by { |r| -r.prefix.length }
  end

  # Resolve "path?query": [addr, path] on hit, nil when nothing matches.
  def self.route_for(routes, path_and_query)
    qi = path_and_query.index('?')
    path = qi ? path_and_query[0...qi] : path_and_query
    query = qi ? path_and_query[qi..] : ''
    routes.each do |r|
      next unless r.prefix == '/' || path == r.prefix || path.start_with?("#{r.prefix}/")

      p = path
      p = (path == r.prefix ? '/' : path[r.prefix.length..] || '') if r.strip && r.prefix != '/'
      return [r.addr, p + query]
    end
    nil
  end

  # Handle returned by Etunnel.connect (#417-E27): url / hostname /
  # resume_token readers, edge_state, closed? / close_reason, and close
  # (sends bye, then closes the socket).
  class Tunnel
    attr_reader :url, :hostname, :resume_token, :close_reason

    def initialize(url, hostname, resume_token, socket, on_close: nil, on_log: nil)
      @url = url
      @hostname = hostname
      @resume_token = resume_token
      @socket = socket
      @on_close = on_close
      @on_log = on_log
      @mutex = Mutex.new
      @closed = false
      @close_reason = nil
      @edge_state = 'unknown' # 'unknown' | 'ok' | 'unreachable' - last edge probe result
    end

    # Result of the most recent edge probe (PROTOCOL.md 3a).
    def edge_state
      @edge_state
    end

    # Probe target: the override base (edge_probe_url) or the public URL, + path.
    def probe_url(base)
      (base.nil? || base.empty? ? @url : base) + Etunnel::EDGE_HEALTH_PATH
    end

    def closed?
      @closed
    end

    def log(msg)
      if @on_log
        begin
          @on_log.call(msg)
        rescue StandardError
          nil # a broken sink must not kill the loop
        end
      else
        warn "etunnel: #{msg}"
      end
    end

    # Internal: the probe loop publishes a new state here.
    def set_edge_state(state) # :nodoc:
      @edge_state = state
    end

    # Internal: record the end of the tunnel exactly once (ours or the server's)
    # and fire on_close with the reason. Returns false when already closed.
    def mark_closed(reason = 'read closed') # :nodoc:
      @mutex.synchronize do
        return false if @closed
        @closed = true
        @close_reason = reason
      end
      @on_close&.call(reason)
      true
    end

    def close(reason = 'client closed')
      mark_closed(reason)
      begin
        @socket.send(JSON.generate({ type: 'bye', reason: reason }))
      rescue StandardError
        nil # socket already gone - still close below
      end
      begin
        @socket.close
      rescue StandardError
        nil
      end
      nil
    end
  end

  # One edge probe, classified per PROTOCOL.md 3a. Returns [state, lost, err];
  # lost is true only for a marked 404 from the edge. Net::HTTP with p_addr :ENV
  # honours http_proxy / no_proxy; never the local-service transport.
  def self.probe_edge(url, hostname, override)
    uri = URI.parse(url)
    http = Net::HTTP.new(uri.host, uri.port, :ENV)
    http.use_ssl = uri.scheme == 'https'
    http.open_timeout = EDGE_PROBE_TIMEOUT
    http.read_timeout = EDGE_PROBE_TIMEOUT
    req = Net::HTTP::Get.new(uri.request_uri.empty? ? '/' : uri.request_uri)
    req['Accept'] = 'application/json'
    req['Cache-Control'] = 'no-store'
    req['User-Agent'] = "etunnel-edge-probe/#{VERSION}"
    if override
      # Dial the override, but ask for the tunnel's own hostname: the edge
      # routes (and vouches) by Host, not by IP.
      req['Host'] = hostname
    end
    resp = http.request(req)
    if resp[EDGE_HEADER].to_s.empty?
      return ['unreachable', false,
              "etunnel: edge probe: #{hostname} answered #{resp.code} without #{EDGE_HEADER} (not an etunnel edge)"]
    end
    case resp.code.to_i
    when 200 then ['ok', false, nil]
    when 404 then ['unknown', true, "etunnel: edge probe: #{hostname}: edge reports no tunnel for this hostname"]
    else ['unreachable', false, "etunnel: edge probe: #{hostname}: unexpected status #{resp.code}"]
    end
  rescue StandardError => e
    ["unreachable", false, "etunnel: edge probe: #{e.message}"]
  end

  # Sleep until the monotonic deadline or until the tunnel closes (slices, so
  # the probe thread never outlives the socket).
  def self.sleep_until(tunnel, deadline)
    while !tunnel.closed? && (left = deadline - Process.clock_gettime(Process::CLOCK_MONOTONIC)) > 0
      sleep([left, 0.05].min)
    end
  end

  # Edge probe loop: first probe after min(interval, 3s), then every interval.
  # Runs on its own thread until the tunnel closes.
  def self.edge_probe_loop(tunnel, interval, edge_base)
    now = -> { Process.clock_gettime(Process::CLOCK_MONOTONIC) }
    delay = [interval, EDGE_PROBE_FIRST_DELAY].min
    lost = 0
    last_fail_log = 0.0
    until tunnel.closed?
      sleep_until(tunnel, now.call + delay)
      return if tunnel.closed?

      delay = interval
      state, lost_now, err = probe_edge(tunnel.probe_url(edge_base), tunnel.hostname, !edge_base.empty?)
      return if tunnel.closed? # torn down while the probe was in flight

      lost = lost_now ? lost + 1 : 0
      if state != tunnel.edge_state
        tunnel.set_edge_state(state)
        case state
        when 'ok' then tunnel.log("edge reachable: #{tunnel.hostname} routes to this tunnel")
        when 'unreachable'
          tunnel.log("edge unreachable: #{err} (the public URL may not work from this host; tunnel kept)")
          last_fail_log = now.call
        end
      elsif state == 'unreachable' && now.call - last_fail_log >= EDGE_PROBE_FAIL_LOG_EVERY
        tunnel.log("edge still unreachable: #{err}")
        last_fail_log = now.call
      end
      next unless lost >= EDGE_LOST_THRESHOLD

      tunnel.log("edge does not know this tunnel (#{lost} consecutive probes): closing so a reconnect re-lands it")
      tunnel.close('edge lost tunnel')
      return
    end
  end

  # edge_probe_interval: nil/0 = EDGE_PROBE_INTERVAL, negative = disabled, otherwise seconds.
  def self.edge_interval(value)
    return EDGE_PROBE_INTERVAL if value.nil?
    v = Float(value)
    return EDGE_PROBE_INTERVAL if v.zero? || v.nan?
    v
  rescue ArgumentError, TypeError
    EDGE_PROBE_INTERVAL
  end

  def self.connect(server, local, token: nil, subdomain: nil, resume: nil, routes: nil,
                   policy: nil, edge_probe_url: nil, edge_probe_interval: nil, on_close: nil, on_log: nil)
    routes = normalize_routes(routes) if routes
    raise ArgumentError, 'etunnel: routes must not be empty' if routes && routes.empty?
    local = "127.0.0.1:#{local}" unless local.nil? || local.to_s.include?(':')
    ws = Faye::WebSocket::Client.new(server, ['etunnel-v1'])
    edge_base = edge_probe_url.to_s.sub(%r{/+\z}, '')
    interval = edge_interval(edge_probe_interval)

    queue = Queue.new
    ws.on :message do |event|
      data = event.data
      if data.is_a?(String) && data.encoding == Encoding::UTF_8 && data.start_with?('{')
        queue << [:text, data]
      else
        # binary frames arrive as ASCII-8BIT Strings (or Arrays)
        bin = data.is_a?(Array) ? data.pack('C*') : data
        queue << [:bin, bin]
      end
    end
    ws.on :close do
      queue << [:close, nil]
    end

    policy = nil if policy && policy.empty?
    if policy.is_a?(String)
      begin
        policy = JSON.parse(policy)
      rescue JSON::ParserError
        raise ArgumentError, 'etunnel: policy must be a JSON object'
      end
    end
    raise ArgumentError, 'etunnel: policy must be a JSON object' unless policy.nil? || policy.is_a?(Hash)

    hello = { type: 'hello', proto: 1, client: "etunnel-ruby/#{VERSION}", version: VERSION }
    hello[:token] = token if token
    hello[:subdomain] = subdomain if subdomain
    hello[:resume] = resume if resume && !resume.empty?
    hello[:policy] = policy if policy
    ws.send(JSON.generate(hello))

    url = nil
    hostname = nil
    resume_token = '' # #417-E27: was only set inside the resumeToken branch - uninitialized otherwise
    loop do
      kind, payload = queue.pop
      raise 'etunnel: connection closed' if kind == :close

      next unless kind == :text

      m = JSON.parse(payload)
      if m['type'] == 'welcome'
        url = m['url']
        hostname = m['hostname']
        resume_token = m['resumeToken'].to_s
        break
      elsif m['type'] == 'error'
        raise "etunnel: #{m['code']}: #{m['message']}"
      end
    end

    streams = {}
    # #417-E27 (P0, Ruby 4.0): the tunnel used to be an Object.new with three
    # define_singleton_method blocks closing over locals. On Ruby 4.0 a
    # block handed to define_singleton_method runs with the receiver as
    # self and bare locals inside it (url, ws) resolve as method calls on
    # that receiver - so `url` re-entered the getter we were defining:
    # `stack level too deep` at the first tunnel.url read, same hazard for
    # close's `ws`. Replaced with a plain class whose constructor captures
    # the values: deterministic closure semantics on every Ruby version.
    tunnel = Tunnel.new(url, hostname, resume_token, ws, on_close: on_close, on_log: on_log)

    Thread.new do
      loop do
        kind, payload = queue.pop
        if kind == :close # socket gone (our close, the server's, or a drop)
          tunnel.mark_closed(tunnel.close_reason || 'read closed')
          break
        end

        if kind == :text
          m = JSON.parse(payload)
          case m['type']
          when 'req'
            streams[m['streamId']] = { req: m, body: +''.b }
          when 'ping'
            ws.send(JSON.generate({ type: 'pong', ts: m['ts'] || 0 }))
          when 'bye'
            tunnel.mark_closed(m['reason'].to_s)
            ws.close
            break
          end
        else
          next if payload.bytesize < 9

          kind_b, sid, n = payload.unpack('C N N')
          data = payload.byteslice(9, n)
          st = streams[sid]
          next unless st

          case kind_b
          when 0x01 then st[:body] << data
          when 0x02
            streams.delete(sid)
            # One worker thread per request (same shape as the perl SDK): a slow
            # local app must not block this reader loop, or server pings go
            # unanswered while a request is in flight and the tunnel gets kicked.
            Thread.new do
              serve(ws, st[:req], st[:body], sid, local, routes)
            rescue StandardError => e
              warn "etunnel: request worker failed: #{e}"
            end
          when 0x03 then streams.delete(sid)
          end
        end
      end
    end

    # Edge liveness probe on its own thread (PROTOCOL.md 3a); a slow probe - up
    # to EDGE_PROBE_TIMEOUT - must never delay a request or a pong.
    Thread.new { edge_probe_loop(tunnel, interval, edge_base) } if interval >= 0

    tunnel
  end


  # Themed 502 page shown when the local app is down (same HTML as the other SDKs).
  def self.local_error_page(error)
    esc = error.to_s.gsub('&', '&amp;').gsub('<', '&lt;').gsub('>', '&gt;')
    <<~HTML
      <!doctype html><html><head><meta charset="utf-8">
      <meta name="viewport" content="width=device-width, initial-scale=1">
      <title>502 - local app down</title>
      <style>
      :root{--bg:#0b0e14;--panel:#0d1117;--line:#21262d;--fg:#e6edf3;--dim:#8b949e;--green:#3fb950}
      *{box-sizing:border-box;margin:0;padding:0}
      body{font-family:ui-monospace,'SF Mono',Menlo,Consolas,monospace;background:var(--bg);color:var(--fg);
      display:flex;min-height:100vh;align-items:center;justify-content:center;line-height:1.6}
      main{max-width:600px;padding:2.5rem 1.5rem;width:100%}
      .badge{display:inline-block;border:1px solid rgba(248,81,73,.4);color:#f85149;border-radius:99px;
      padding:.2rem .8rem;font-size:.72rem;letter-spacing:.08em;text-transform:uppercase;margin-bottom:1.1rem}
      h1{font-size:1.6rem;letter-spacing:-.01em;margin-bottom:.4rem}
      h1 .g{color:var(--green)}
      p{color:var(--dim);font-size:.9rem;margin-bottom:1.4rem}
      .panel{background:var(--panel);border:1px solid var(--line);border-radius:12px;padding:1.1rem 1.3rem;margin-bottom:1.1rem}
      .panel .k{color:var(--dim);font-size:.72rem;text-transform:uppercase;letter-spacing:.08em;margin-bottom:.3rem}
      .panel .v{font-size:.9rem;word-break:break-all}
      .err{color:#f85149}
      .tip{border-left:3px solid var(--green);padding:.8rem 1rem;margin-top:1.2rem;font-size:.82rem;color:var(--dim)}
      .tip b{color:var(--fg)}
      footer{margin-top:2rem;font-size:.75rem;color:var(--dim)}
      footer a{color:#58a6ff;text-decoration:none}
      .pulse{display:inline-block;width:.55em;height:.55em;border-radius:50%;background:var(--green);
      margin-right:.5em;animation:p 1.2s ease-in-out infinite}
      @keyframes p{0%,100%{opacity:1}50%{opacity:.25}}
      @media(prefers-reduced-motion:reduce){.pulse{animation:none}}
      </style></head><body><main>
      <span class="badge">502 local app down</span>
      <h1>tunnel up, <span class="g">local app</span> is not</h1>
      <p>The tunnel connection is alive, but nothing answered when we knocked.</p>
      <div class="panel">
      <div class="k">error</div><div class="v err">#{esc}</div>
      </div>
      <div class="tip"><span class="pulse"></span><b>Fix:</b> start your local service and reload -
      the tunnel stays connected and keeps retrying for you.</div>
      <footer>powered by <a href="https://etun.uk">etunnel</a></footer>
      </main></body></html>
    HTML
  end

  def self.serve(ws, req, body, sid, local, routes = nil)
    if routes
      hit = route_for(routes, req['path'] || '/')
      unless hit
        ws.send(JSON.generate({ type: 'res', streamId: sid, status: 404,
                                headers: { 'Content-Type' => ['text/plain; charset=utf-8'] } }))
        ws.send(frame(0x01, sid, "404 page not found (no route matches this path)\n"))
        ws.send(frame(0x02, sid, ''))
        return
      end
      addr, = hit
      local = if addr =~ /\A\d+\z/
                "127.0.0.1:#{addr}"
              elsif (m = addr.match(/\A(\[[^\]]+\]|[^:]+):(\d+)\z/))
                "#{m[1]}:#{m[2]}"
              else
                "#{addr}:80"
              end
    end
    host, port = local.split(':')
    method = req['method'] || 'GET'
    path = req['path'] || '/'
    headers = (req['headers'] || {}).reject { |k, _| HOP.include?(k.downcase) }
    # Go parity (sdk/stream.go): the local app should see its public host.
    # Net::HTTP lets the caller set Host, so the request's Host is the
    # X-Forwarded-Host the server attached (X-Forwarded-Host is kept too).
    xfh = headers.find { |k, _| k.downcase == 'x-forwarded-host' }

    # Runs on its own worker thread (see the reader loop); no inner
    # Thread.new{}.value needed - that would just re-block the caller.
    status, headers, payload = begin
      http = Net::HTTP.new(host, port.to_i)
      http.open_timeout = 10
      klass = Net::HTTP.const_get(method.capitalize)
      r = klass.new(path, headers.to_h { |k, v| [k, Array(v).first] })
      r['Host'] = Array(xfh[1]).first.to_s if xfh && !Array(xfh[1]).first.to_s.empty?
      r.body = body unless method == 'GET' || method == 'HEAD'
      resp = http.request(r)
      [resp.code.to_i, resp.each_header.reject { |k, _| HOP.include?(k) }.to_h, resp.body || '']
    rescue StandardError => e
      [502, { 'Content-Type' => 'text/html; charset=utf-8' }, local_error_page(e)]
    end

    ws.send(JSON.generate({ type: 'res', streamId: sid, status: status,
                            headers: headers.to_h { |k, v| [k, [v]] } }))
    payload = payload.b
    i = 0
    while i < payload.bytesize
      ws.send(frame(0x01, sid, payload.byteslice(i, MAXP)))
      i += MAXP
    end
    ws.send(frame(0x02, sid, ''))
  end
end

def Etunnel.main(argv = ARGV)
  server = ENV['ETUNNEL_SERVER'] || 'wss://t.etun.uk/tunnel'
  local = argv[0] || ENV['ETUNNEL_LOCAL'] || '3000'
  token = ENV['ETUNNEL_TOKEN']
  subdomain = ENV['ETUNNEL_SUBDOMAIN']
  reconnect = ENV['ETUNNEL_RECONNECT'] != '0'
  # Edge liveness probe (PROTOCOL.md 3a): interval in seconds (0 = 60, negative = off).
  edge_probe_url = ENV['ETUNNEL_EDGE_PROBE_URL']
  edge_probe_interval = begin
    v = ENV['ETUNNEL_EDGE_PROBE_INTERVAL'].to_s.strip
    v.empty? ? nil : Float(v)
  rescue ArgumentError
    nil
  end

  $stdout.sync = true
  stopped = false
  trap(:INT) { stopped = true }
  trap(:TERM) { stopped = true }

  # 500ms doubling, capped at 30s, +-20% jitter.
  backoff = ->(attempt) { [0.5 * (2**attempt), 30.0].min * (0.8 + (rand * 0.4)) }
  nap = lambda do |seconds|
    deadline = Process.clock_gettime(Process::CLOCK_MONOTONIC) + seconds
    sleep 0.25 while !stopped && Process.clock_gettime(Process::CLOCK_MONOTONIC) < deadline
  end
  shutdown = lambda do |tunnel|
    tunnel.close
  rescue StandardError
    nil
  end

  attempt = 0
  resume = ''
  until stopped
    # The SDK exposes no close callback, but the reader thread it starts dies
    # with the websocket: watch it for the disconnect signal.
    before = Thread.list
    begin
      tunnel = Etunnel.connect(server, local, token: token, subdomain: subdomain, resume: resume,
                                policy: ENV['ETUNNEL_POLICY'],
                                edge_probe_url: edge_probe_url, edge_probe_interval: edge_probe_interval)
      resume = tunnel.resume_token if tunnel.respond_to?(:resume_token) && !tunnel.resume_token.empty?
    rescue StandardError => e
      warn(e.message.start_with?('etunnel:') ? e.message : "etunnel: #{e}")
      exit 1 unless reconnect

      delay = backoff.call(attempt)
      attempt += 1
      warn format('etunnel: reconnecting in %.1fs', delay)
      nap.call(delay)
      next
    end

    workers = Thread.list - before
    puts "TUNNEL_URL: #{tunnel.url}"
    attempt = 0

    unless reconnect
      sleep 0.25 until stopped
      shutdown.call(tunnel)
      break
    end

    sleep 0.25 while !stopped && workers.any?(&:alive?)
    if stopped
      shutdown.call(tunnel)
      break
    end

    delay = backoff.call(attempt)
    attempt += 1
    warn 'etunnel: connection lost'
    warn format('etunnel: reconnecting in %.1fs', delay)
    nap.call(delay)
  end
end

# --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
  #   creds = Etunnel.login('https://t.etun.uk')  # opens the browser
  #   # -> { 'api_token' => ..., 'subdomains' => [...], 'plan' => ..., 'expires_at' => 0 }
  # Binds a random 127.0.0.1 port, waits for the one-time code on /callback
  # (10-minute budget), exchanges it. Persist the result and pass api_token
  # as token: on future Etunnel.connect calls.
def Etunnel.login(server, open_browser: nil, timeout: 600)
    require 'socket'
    require 'net/http'
    require 'json'
    require 'uri'
    base = server.to_s.sub(%r{/+\z}, '')
    raise ArgumentError, 'etunnel: login: server required' if base.empty?

    server_sock = TCPServer.new('127.0.0.1', 0)
    port = server_sock.addr[1]

    th = Thread.new do
      # Accept exactly one request: the browser's redirect to /callback?code=...
      client = server_sock.accept
      req = client.recv(4096)
      path = req.split(' ')[1].to_s
      code = path[/[?&]code=([^&\s]+)/, 1].to_s
      body = '<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>'
      client.write("HTTP/1.0 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: #{body.bytesize}\r\nConnection: close\r\n\r\n#{body}")
      client.close
      code
    end

    uri = URI(base + '/auth/cli/start')
    start = JSON.parse(Net::HTTP.post(uri, { redirect_uri: "http://127.0.0.1:#{port}/callback" }.to_json, 'Content-Type' => 'application/json').body)
    raise 'etunnel: login: empty start payload' if start['auth_url'].to_s.empty? || start['device_code'].to_s.empty?

    opened = false
    begin
      opener = open_browser || ->(u) { system(RUBY_PLATFORM =~ /darwin/ ? 'open' : 'xdg-open', u) }
      opened = opener.call(start['auth_url'])
    rescue StandardError
      opened = false
    end
    $stderr.puts "etunnel: authorize in your browser: #{start['auth_url']}" unless opened

    th.join(timeout)
    raise 'etunnel: login timed out' if th.alive?
    code = th.value
    server_sock.close
    raise 'etunnel: login: callback without code' if code.empty?

    ex = URI(base + '/auth/cli/exchange')
    creds = JSON.parse(Net::HTTP.post(ex, { device_code: start['device_code'], code: code }.to_json, 'Content-Type' => 'application/json').body)
    raise 'etunnel: login: no api_token in exchange response' if creds['api_token'].to_s.empty?
    creds
  end

Etunnel.main if $PROGRAM_NAME == __FILE__

