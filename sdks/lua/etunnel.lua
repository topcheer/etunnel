-- etunnel SDK for Lua (uses lua-http's http.websocket if available, otherwise
-- falls back to a hand-rolled RFC 6455 client over LuaSocket + ssl.https —
-- the hand-rolled path needs only LuaSocket + LuaSec, both widely available).
-- Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
--
-- Run: lua etunnel.lua 3000
-- Env: ETUNNEL_SERVER, ETUNNEL_LOCAL, ETUNNEL_TOKEN, ETUNNEL_SUBDOMAIN,
--      ETUNNEL_EDGE_PROBE_URL / ETUNNEL_EDGE_PROBE_INTERVAL (edge liveness probe,
--      PROTOCOL.md 3a)

local VERSION = "1.7.58" -- reported in hello.version (stamped by scripts/bump-release.py)
local MAXP = 32768

-- Edge liveness probe (PROTOCOL.md 3a; Go sdk/edge.go parity): ping/pong only
-- proves the control socket is alive - the public hostname can stop routing
-- while the socket stays up. The run loop therefore GETs the tunnel's own URL
-- every so often and publishes the answer in t.edge_state, closing the tunnel
-- only when the edge itself says it no longer knows the hostname.
local EDGE_HEALTH_PATH = "/.well-known/etunnel-health" -- answered by the edge itself
local EDGE_HEADER = "X-Etunnel-Edge"                     -- marks a genuine edge answer
local EDGE_LOST_REASON = "edge lost tunnel"               -- bye reason when the edge forgot us
local EDGE_DEFAULT_INTERVAL = 60                           -- seconds (0 option = this)
local EDGE_TIMEOUT = 10                                    -- seconds per probe
local EDGE_FAIL_LOG_EVERY = 300                            -- seconds between "still unreachable" lines
local IDLE_TIMEOUT = 15                                    -- seconds without any frame = dropped (as before)

local function frame(kind, sid, payload)
  payload = payload or ""
  return string.pack(">BI4I4", kind, sid, #payload) .. payload
end

-- -------- hand-rolled websocket client (LuaSocket / LuaSec) ------------------

local Ws = {}
Ws.__index = Ws

function Ws.connect(url)
  local scheme, host, port, path = url:match("^(wss?)://([^/:]+):?(%d*)(.*)$")
  assert(scheme, "bad url " .. tostring(url))
  port = tonumber(port) or (scheme == "wss" and 443 or 80)
  path = (path and #path > 0) and path or "/"

  local sock
  if scheme == "wss" then
    local https = require("ssl.https")
    local ssl = require("ssl")
    local socket = require("socket")
    local tcp = socket.tcp()
    tcp:settimeout(15000)
    assert(tcp:connect(host, port))
    local ca = "/etc/ssl/certs/ca-certificates.crt"
    if not io.open(ca) then ca = "/etc/ssl/cert.pem" end
    sock = ssl.wrap(tcp, { mode = "client", protocol = "any", verify = "peer",
      options = "all", cafile = ca, servername = host })
    if not sock:dohandshake() then
      error("tls handshake failed")
    end
  else
    local socket = require("socket")
    sock = socket.tcp()
    sock:settimeout(15000)
    assert(sock:connect(host, port))
  end

  local rand = function(n)
    local t = {}
    for i = 1, n do t[i] = string.char(math.random(0, 255)) end
    return table.concat(t)
  end
  local key = ((require("mime")).b64(rand(16))):gsub("[\r\n]", "")
  local req = ("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
    .. "Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n"
    .. "Sec-WebSocket-Protocol: etunnel-v1\r\n\r\n"):format(path, host, key)
  sock:send(req)
  local resp = ""
  while not resp:find("\r\n\r\n", 1, true) do
    local chunk = sock:receive("*l")
    if not chunk then error("handshake failed") end
    resp = resp .. chunk .. "\r\n"
  end
  assert(resp:find("HTTP/1.1 101", 1, true), "websocket rejected: " .. resp:sub(1, 40))

  return setmetatable({ sock = sock }, Ws)
end

function Ws:send_frame(opcode, payload)
  payload = payload or ""
  local mask = ""
  for _ = 1, 4 do mask = mask .. string.char(math.random(0, 255)) end
  local masked = {}
  for i = 1, #payload do
    masked[i] = string.char(payload:byte(i) ~ mask:byte(((i - 1) % 4) + 1))
  end
  masked = table.concat(masked)
  local n = #payload
  local hdr = string.char(0x80 | opcode)
  if n < 126 then
    hdr = hdr .. string.char(0x80 | n)
  elseif n < 65536 then
    hdr = hdr .. string.char(0x80 | 126) .. string.pack(">I2", n)
  else
    hdr = hdr .. string.char(0x80 | 127) .. string.pack(">I8", n)
  end
  self.sock:send(hdr .. mask .. masked)
end

function Ws:send_text(s) self:send_frame(0x1, s) end
function Ws:send_binary(s) self:send_frame(0x2, s) end

local function read_exact(sock, n)
  local got = ""
  while #got < n do
    local chunk, err = sock:receive(n - #got)
    if not chunk then error(err or "eof") end
    got = got .. chunk
  end
  return got
end

-- Like read_exact, but non-throwing: returns got on success, otherwise nil and
-- the error. A timeout with nothing received is a clean "timeout" (a frame
-- boundary, which the edge-probe tick in recv uses); a timeout after partial
-- data is "timeout mid-frame" and stays fatal for the connection.
local function recv_exact(sock, n)
  local got = ""
  while #got < n do
    local chunk, err, partial = sock:receive(n - #got)
    if not chunk then
      if partial and #partial > 0 then got = got .. partial end
      if #got >= n then return got end
      if err == "timeout" then return nil, (#got > 0 and "timeout mid-frame" or "timeout") end
      return nil, (err or "eof")
    end
    got = got .. chunk
  end
  return got
end

-- returns opcode, payload ; nil on close. With self.recv_timeout set (edge
-- probe ticks), the wait for the NEXT frame header is bounded by it and a clean
-- timeout returns "timeout" instead of raising; once a header has arrived the
-- rest of the frame is read with the original 15s per-read budget.
function Ws:recv()
  while true do
    local h
    if self.recv_timeout then
      self.sock:settimeout(self.recv_timeout)
      local err
      h, err = recv_exact(self.sock, 2)
      if not h then
        if err == "timeout" then return "timeout" end
        error(err)
      end
      self.sock:settimeout(IDLE_TIMEOUT)
    else
      h = read_exact(self.sock, 2)
    end
    local opcode = h:byte(1) & 0x0F
    local masked = (h:byte(2) & 0x80) ~= 0
    local len = h:byte(2) & 0x7F
    if len == 126 then
      len = string.unpack(">I2", read_exact(self.sock, 2))
    elseif len == 127 then
      len = string.unpack(">I8", read_exact(self.sock, 8))
    end
    local mask = masked and read_exact(self.sock, 4) or nil
    local payload = len > 0 and read_exact(self.sock, len) or ""
    if masked then
      local out = {}
      for i = 1, #payload do
        out[i] = string.char(payload:byte(i) ~ mask:byte(((i - 1) % 4) + 1))
      end
      payload = table.concat(out)
    end
    if opcode == 0x8 then return nil, nil end
    if opcode == 0x9 then
      self:send_frame(0xA, payload)
    elseif opcode ~= 0xA then
      return opcode, payload
    end
  end
end

-- -------- minimal JSON -------------------------------------------------------

-- Decode JSON string escapes in a single left-to-right pass: \" \\ \/ \b \f
-- \n \r \t and \uXXXX (encoded as UTF-8; lone surrogates fold to U+FFFD).
-- Chained gsub passes would mis-read sequences like "\\u0041" (an escaped
-- backslash followed by a literal u0041), so walk the string once instead.
local function json_unescape(s)
  local map = { ['"'] = '"', ['\\'] = '\\', ['/'] = '/', b = "\b", f = "\f", n = "\n", r = "\r", t = "\t" }
  local out, j = {}, 1
  while true do
    local k = s:find("\\", j, true)
    if not k then break end
    out[#out + 1] = s:sub(j, k - 1)
    local c = s:sub(k + 1, k + 1)
    if c == "u" then
      local cp = tonumber(s:sub(k + 2, k + 5), 16)
      if cp then
        if cp >= 0xD800 and cp <= 0xDFFF then cp = 0xFFFD end
        if cp < 0x80 then
          out[#out + 1] = string.char(cp)
        elseif cp < 0x800 then
          out[#out + 1] = string.char(192 + math.floor(cp / 64), 128 + cp % 64)
        else
          out[#out + 1] = string.char(224 + math.floor(cp / 4096), 128 + math.floor(cp / 64) % 64, 128 + cp % 64)
        end
        j = k + 6
      else
        out[#out + 1] = c
        j = k + 2
      end
    else
      out[#out + 1] = map[c] or c
      j = k + 2
    end
  end
  out[#out + 1] = s:sub(j)
  return table.concat(out)
end

local function json_escape(s)
  return (s:gsub('[%c"\\]', function(c)
    local map = { ['"'] = '\\"', ['\\'] = '\\\\', ['\n'] = '\\n', ['\t'] = '\\t', ['\r'] = '\\r' }
    return map[c] or string.format("\\u%04x", c:byte())
  end))
end

-- Extract a string field, tolerating escaped quotes inside the value: a plain
-- "([^"]*)" match would stop at the quote of a\"b and truncate it.
local function json_field_str(s, key)
  local open = s:match('"' .. key .. '"%s*:%s*"()')
  if not open then return nil end
  local i = open
  while true do
    local c = s:find('["\\]', i)
    if not c then return nil end -- malformed: unterminated string
    if s:sub(c, c) == '"' then
      return json_unescape(s:sub(open, c - 1))
    end
    i = c + 2 -- skip the escaped character
  end
end

local function json_field_num(s, key)
  return tonumber(s:match('"' .. key .. '"%s*:%s*([%-%d%.eE+]+)'))
end

-- First value of a request header in a req message's "headers":{"K":["v",..],..}
-- object (a flat map of string arrays, Go encoding/json compact). nil when
-- absent. Used for X-Forwarded-Host (Host header parity).
local function json_header_first(s, name)
  local h = s:find('"headers":{', 1, true)
  if not h then return nil end
  local i = h + #'"headers":{'
  local n = #s
  while i <= n do
    while i <= n and (s:sub(i, i) == "," or s:sub(i, i) == " ") do i = i + 1 end
    local c = s:sub(i, i)
    if c == "" or c == "}" then return nil end
    if c ~= '"' then return nil end
    local kq = s:find('"', i + 1, true)
    if not kq then return nil end
    local key = s:sub(i + 1, kq - 1)
    local colon = s:find(":", kq + 1, true)
    local lb = s:find("[", kq + 1, true)
    if not colon or not lb then return nil end
    local rb = s:find("]", lb + 1, true)
    if not rb then return nil end
    if key == name then
      local q1 = s:find('"', lb + 1, true)
      if not q1 or q1 > rb then return nil end
      local q2 = s:find('"', q1 + 1, true)
      if not q2 or q2 > rb then return nil end
      return json_unescape(s:sub(q1 + 1, q2 - 1))
    end
    i = rb + 1
  end
  return nil
end

-- -------- local HTTP over raw LuaSocket --------------------------------------

-- fwd_host (X-Forwarded-Host from the server) becomes the Host header the local
-- app sees - Go sdk/stream.go parity, so absolute URLs and Origin/Host
-- same-origin checks work through the tunnel - and is forwarded as
-- X-Forwarded-Host too.
local function local_request(host, port, method, path, body, fwd_host)
  local socket = require("socket")
  local sock = socket.tcp()
  sock:settimeout(30000)
  assert(sock:connect(host, port))
  local has_fh = fwd_host and fwd_host ~= ""
  local req = ("%s %s HTTP/1.1\r\nHost: %s\r\n%sContent-Length: %d\r\nConnection: close\r\n\r\n")
    :format(method, path, has_fh and fwd_host or (host .. ":" .. port),
            has_fh and ("X-Forwarded-Host: " .. fwd_host .. "\r\n") or "",
            body and #body or 0)
  sock:send(req .. (body or ""))
  local resp = ""
  repeat
    local chunk = sock:receive("*a")
    resp = resp .. (chunk or "")
  until not chunk or #chunk == 0
  sock:close()
  local status = tonumber(resp:match("^HTTP/[%d%.]+ (%d+)")) or 502
  local head, rest = resp:match("^(.-\r\n\r\n)(.*)$")
  local cl = tonumber(head and head:match("[Cc]ontent%-Length:%s*(%d+)"))
  local out = rest or ""
  if cl then out = out:sub(1, cl) end
  return status, head or "", out
end

-- -------- etunnel -------------------------------------------------------------

-- Themed 502 page shown when the local app is down (same HTML as the other SDKs).
local ERR_PAGE_A = [[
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
<div class="k">error</div><div class="v err">]]

local ERR_PAGE_B = [[</div>
</div>
<div class="tip"><span class="pulse"></span><b>Fix:</b> start your local service and reload -
the tunnel stays connected and keeps retrying for you.</div>
<footer>powered by <a href="https://etun.uk">etunnel</a></footer>
</main></body></html>]]

local function local_error_page(msg)
  local esc = tostring(msg):gsub("&", "&amp;")
  esc = esc:gsub("<", "&lt;")
  esc = esc:gsub(">", "&gt;")
  return ERR_PAGE_A .. esc .. ERR_PAGE_B
end

-- -------- edge liveness probe (PROTOCOL.md 3a) -------------------------------

-- One probe over the host's default network path: a minimal HTTP/1.1 GET with
-- LuaSocket's tcp (TLS via LuaSec for https, same trust setup as Ws.connect).
-- No proxy environment is honoured - the SDK has no proxy-aware HTTP client.
-- Returns ok, status, marked, err: ok=false on a transport error (err set);
-- otherwise the HTTP status and whether the X-Etunnel-Edge marker was present.
-- When host_override is set the override URL is dialed but Host: carries the
-- tunnel's own hostname - the edge routes (and vouches) by Host, not by IP.
function etunnel_edge_probe(url, host_override, timeout)
  timeout = timeout or EDGE_TIMEOUT
  local scheme, host, port, path = url:match("^(%w+)://([^/:]+):?(%d*)(.*)$")
  if not scheme then return false, 0, false, "bad url " .. tostring(url) end
  if scheme ~= "http" and scheme ~= "https" then
    return false, 0, false, "unsupported scheme " .. scheme
  end
  local defport = scheme == "https" and 443 or 80
  port = tonumber(port) or defport
  path = (path and #path > 0) and path or "/"
  local socket = require("socket")
  local sock = socket.tcp()
  sock:settimeout(timeout)
  local ok, err = sock:connect(host, port)
  if not ok then sock:close(); return false, 0, false, tostring(err) end
  if scheme == "https" then
    local ssl = require("ssl")
    local ca = "/etc/ssl/certs/ca-certificates.crt"
    if not io.open(ca) then ca = "/etc/ssl/cert.pem" end
    local w, werr = ssl.wrap(sock, { mode = "client", protocol = "any", verify = "peer",
      options = "all", cafile = ca, servername = host })
    if not w then sock:close(); return false, 0, false, "tls: " .. tostring(werr) end
    sock = w
    sock:settimeout(timeout)
    local hs, herr = sock:dohandshake()
    if not hs then sock:close(); return false, 0, false, "tls handshake failed: " .. tostring(herr) end
  end
  local host_hdr = (host_override and host_override ~= "") and host_override
    or (port ~= defport and (host .. ":" .. port) or host)
  local req = ("GET %s HTTP/1.1\r\nHost: %s\r\nAccept: application/json\r\nCache-Control: no-store\r\n"
    .. "User-Agent: etunnel-edge-probe/%s\r\nConnection: close\r\n\r\n"):format(path, host_hdr, VERSION)
  local sent, serr = sock:send(req)
  if not sent then sock:close(); return false, 0, false, tostring(serr) end
  local head = ""
  while not head:find("\r\n\r\n", 1, true) and not head:find("\n\n", 1, true) do
    local line, lerr = sock:receive("*l")
    if not line then sock:close(); return false, 0, false, tostring(lerr) end
    head = head .. line .. "\r\n"
  end
  sock:close()
  local status = tonumber(head:match("^HTTP/%d%.%d (%d+)")) or 0
  local marked = head:lower():match("x%-etunnel%-edge:%s*([^%s]+)") ~= nil
  return true, status, marked, nil
end

-- Edge probe settings for connect(): opts table > ETUNNEL_EDGE_PROBE_URL /
-- ETUNNEL_EDGE_PROBE_INTERVAL (seconds) > defaults. nil = probe disabled.
local function edge_probe_options(opts)
  opts = opts or {}
  local base = opts.edge_probe_url
  if base == nil or base == "" then base = os.getenv("ETUNNEL_EDGE_PROBE_URL") end
  if base and base ~= "" then
    base = base:gsub("/+$", "")
    if base == "" then base = nil end
  else
    base = nil
  end
  local interval = tonumber(opts.edge_probe_interval)
  if interval == nil then
    local env = os.getenv("ETUNNEL_EDGE_PROBE_INTERVAL")
    if env and env ~= "" then
      interval = tonumber(env)
      if not interval then
        io.stderr:write(('etunnel: ETUNNEL_EDGE_PROBE_INTERVAL "%s" is not a number; using the 60s default\n'):format(env))
        interval = 0
      end
    end
  end
  if interval == nil then interval = 0 end
  if interval < 0 then return nil end -- negative disables
  if interval == 0 then interval = EDGE_DEFAULT_INTERVAL end
  return { base = base, interval = interval }
end

-- ---- multi-target local routing (PROTOCOL.md §2) ------------------------
-- Route table: { prefix = "/api", addr = "127.0.0.1:8080", strip = true }.
-- Longest prefix wins; segment boundaries; strip keeps the query; no
-- match = 404 at the SDK edge. Global so embedders/tests can call them.
function etunnel_normalize_routes(routes)
  local out, seen = {}, {}
  for i, r in ipairs(routes) do
    local p = r and r.prefix
    if type(p) ~= "string" or p == "" then
      error(('etunnel: route[%d]: prefix is required (use "/" for the fallback route)'):format(i - 1))
    end
    if not r.addr or r.addr == "" then error(('etunnel: route[%d]: addr is required'):format(i - 1)) end
    if p:sub(1, 1) ~= "/" then
      error(('etunnel: route[%d]: prefix "%s" must start with "/"'):format(i - 1, p))
    end
    while #p > 1 and p:sub(-1) == "/" do p = p:sub(1, -2) end
    if seen[p] then error(('etunnel: route[%d]: duplicate prefix "%s"'):format(i - 1, p)) end
    seen[p] = true
    out[#out + 1] = { prefix = p, addr = r.addr, strip = r.strip and true or false }
  end
  table.sort(out, function(a, b) return #a.prefix > #b.prefix end)
  return out
end

-- returns addr, path on hit; nil when nothing matches
function etunnel_route_for(routes, path_and_query)
  local qi = path_and_query:find("?", 1, true)
  local path = qi and path_and_query:sub(1, qi - 1) or path_and_query
  local query = qi and path_and_query:sub(qi) or ""
  for _, r in ipairs(routes) do
    local l = #r.prefix
    if r.prefix == "/" or path == r.prefix or path:sub(1, l + 1) == r.prefix .. "/" then
      local p = path
      if r.strip and r.prefix ~= "/" then p = (path == r.prefix) and "/" or path:sub(l + 1) end
      return r.addr, p .. query
    end
  end
  return nil
end

local function connect(server, local_port, token, subdomain, resume, routes, opts)
  if routes ~= nil then
    routes = etunnel_normalize_routes(routes)
    if #routes == 0 then error("etunnel: routes must not be empty") end
  end
  opts = opts or {}
  -- on_log(line) receives every "etunnel: ..." line (default: stderr);
  -- on_edge_state(state) is called on every edge_state transition.
  local on_log, on_edge_state = opts.on_log, opts.on_edge_state
  local function log(fmt, ...)
    local line = "etunnel: " .. string.format(fmt, ...)
    if on_log then on_log(line) else io.stderr:write(line .. "\n") end
  end
  local probe = edge_probe_options(opts)
  local ws = Ws.connect(server)
  local hello = '{"type":"hello","proto":1,"version":"' .. VERSION .. '"'
  if subdomain then hello = hello .. ',"subdomain":"' .. json_escape(subdomain) .. '"' end
  if token then hello = hello .. ',"token":"' .. json_escape(token) .. '"' end
  if resume and resume ~= "" then hello = hello .. ',"resume":"' .. json_escape(resume) .. '"' end
  if opts.policy and opts.policy ~= "" then hello = hello .. ',"policy":' .. opts.policy end
  hello = hello .. ',"client":"etunnel-lua/' .. VERSION .. '"}'
  ws:send_text(hello)

  local url, resume_token, hostname
  while true do
    local op, payload = ws:recv()
    if not op then error("closed before welcome") end
    if op == 0x1 then
      if payload:find('"type":"welcome"', 1, true) then
        -- #338: PROTOCOL.md section 3 both-sides version gate - reject
        -- newer protocols loudly; missing proto = v1.
        local pd = payload:match('"proto":(%d+)')
        if pd and tonumber(pd) > 1 then
          error("etunnel: proto_version: server speaks protocol v" .. pd .. "; update the SDK")
        end
        url = json_field_str(payload, "url")
        resume_token = json_field_str(payload, "resumeToken")
        -- welcome.hostname is what the edge routes (and vouches) by
        hostname = json_field_str(payload, "hostname") or ""
        break
      elseif payload:find('"type":"error"', 1, true) then
        error("etunnel: " .. (json_field_str(payload, "code") or "?") .. ": " .. (json_field_str(payload, "message") or ""))
      end
    end
  end

  local streams = {}
  local function serve(st, sid)
    local host, port, path = "127.0.0.1", local_port, st.path or "/"
    if routes then
      local addr, p = etunnel_route_for(routes, path)
      if not addr then
        ws:send_text(("{\"type\":\"res\",\"streamId\":%d,\"status\":404,\"headers\":{\"Content-Type\":[\"text/plain; charset=utf-8\"]}}"):format(sid))
        ws:send_binary(frame(0x01, sid, "404 page not found (no route matches this path)\n"))
        ws:send_binary(frame(0x02, sid, ""))
        return
      end
      local h, pt = addr:match("^(.*):(%d+)$")
      if h then host, port = h, tonumber(pt)
      elseif addr:match("^%d+$") then port = tonumber(addr)
      else host, port = addr, 80 end
      path = p
    end
    local ok, status, head, out = pcall(local_request, host, port,
      st.method or "GET", path, st.body, st.fwd_host)
    if not ok then
      ws:send_text(('{"type":"res","streamId":%d,"status":502,"headers":{"Content-Type":["text/html; charset=utf-8"]}}'):format(sid))
      ws:send_binary(frame(0x01, sid, local_error_page(tostring(status))))
      ws:send_binary(frame(0x02, sid))
      return
    end
    -- response headers (re-serialize the raw header block)
    local hdrs = {}
    for line in (head:gmatch("[^\r\n]+")) do
      local k, v = line:match("^([^:]+):%s*(.*)$")
      if k and v and not k:lower():match("^content%-length$") and not k:lower():match("^connection$") then
        hdrs[#hdrs + 1] = ('"%s":["%s"]'):format(json_escape(k), json_escape(v))
      end
    end
    ws:send_text(('{"type":"res","streamId":%d,"status":%d,"headers":{%s}}')
      :format(sid, status, table.concat(hdrs, ",")))
    for i = 1, #out, MAXP do
      ws:send_binary(frame(0x01, sid, out:sub(i, i + MAXP - 1)))
    end
    ws:send_binary(frame(0x02, sid))
  end

  -- single-threaded loop: Lua coroutines would be needed for concurrency; this
  -- serves requests sequentially (fine for webhooks/dev use).
  --
  -- Edge liveness probe (PROTOCOL.md 3a): Lua has no threads, so the probe runs
  -- inside the loop - the wait for the next frame is bounded by the time until
  -- the next probe (Ws.recv_timeout), and a clean "timeout" tick runs it. The
  -- tunnel's 15s no-traffic drop is preserved by tracking the idle time. The
  -- probe itself classifies like Go's edgeProbeLoop: marked 200 = ok; marked
  -- 404 counts towards the lost threshold (state untouched); anything else is
  -- unreachable - logged on transition, then at most every 5 min - and the
  -- tunnel is kept.
  local socket = require("socket")
  local t = {
    url = url,
    hostname = (hostname and hostname ~= "") and hostname
      or (url or ""):match("^%w+://([^/?#]+)") or "",
    resumeToken = resume_token or "",
    edge_state = "unknown", -- "unknown" | "ok" | "unreachable"
    close_reason = nil,     -- set when the tunnel was closed locally
  }
  local lost, last_fail = 0, nil
  -- one probe step: updates t.edge_state and logs; returns the close reason
  -- when the edge lost the tunnel, nil otherwise
  local function edge_step()
    local target = (probe.base or url:gsub("/+$", "")) .. EDGE_HEALTH_PATH
    local host_override = probe.base and t.hostname or nil
    local ok, status, marked, perr = etunnel_edge_probe(target, host_override, EDGE_TIMEOUT)
    local st, lost_answer, err = "unreachable", false, nil
    if not ok then
      err = "etunnel: edge probe: " .. tostring(perr)
    elseif not marked then
      err = ("etunnel: edge probe: %s answered %d without %s (not an etunnel edge)"):format(t.hostname, status, EDGE_HEADER)
    elseif status == 200 then
      st = "ok"
    elseif status == 404 then
      st, lost_answer = "unknown", true
      err = ("etunnel: edge probe: %s: edge reports no tunnel for this hostname"):format(t.hostname)
    else
      err = ("etunnel: edge probe: %s: unexpected status %d"):format(t.hostname, status)
    end
    lost = lost_answer and (lost + 1) or 0
    if not lost_answer then
      local now = socket.gettime()
      if st ~= t.edge_state then
        t.edge_state = st
        if on_edge_state then on_edge_state(st) end
        if st == "ok" then
          log("edge reachable: %s routes to this tunnel", t.hostname)
        elseif st == "unreachable" then
          log("edge unreachable: %s (the public URL may not work from this host; tunnel kept)", err)
          last_fail = now
        end
      elseif st == "unreachable" and now - (last_fail or 0) >= EDGE_FAIL_LOG_EVERY then
        log("edge still unreachable: %s", err)
        last_fail = now
      end
    end
    if lost >= 2 then
      log("edge does not know this tunnel (%d consecutive probes): closing so a reconnect re-lands it", lost)
      return EDGE_LOST_REASON
    end
    return nil
  end
  t.run = function()
    local interval = probe and probe.interval
    local next_probe = probe and (socket.gettime() + math.min(interval, 3))
    local idle = 0
    while true do
      local op, payload
      if probe then
        local now = socket.gettime()
        local wait = math.max(0.05, math.min(next_probe - now, IDLE_TIMEOUT - idle))
        ws.recv_timeout = wait
        local ok, a, b = pcall(ws.recv, ws)
        if not ok then
          local msg = tostring(a)
          if not msg:find("timeout", 1, true) then error(a) end
          -- frame-boundary tick: keep the original no-traffic drop
          idle = idle + wait
          if idle >= IDLE_TIMEOUT then error(a) end
          op = "timeout"
        else
          op, payload = a, b
          idle = 0
        end
        now = socket.gettime()
        if now >= next_probe then
          next_probe = now + interval
          local reason = edge_step()
          if reason then
            t.close_reason = reason
            ws:send_text(("{\"type\":\"bye\",\"reason\":\"%s\"}"):format(reason))
            ws.sock:close()
            return reason
          end
        end
      else
        op, payload = ws:recv()
      end
      if op == "timeout" then goto continue end
      if not op then return end
      if op == 0x1 then
        if payload:find('"type":"req"', 1, true) then
          local sid = json_field_num(payload, "streamId")
          local method = json_field_str(payload, "method") or "GET"
          local path = json_field_str(payload, "path") or "/"
          -- X-Forwarded-Host (set by the server) = the local app's public host
          streams[sid] = { method = method, path = path, body = "",
            fwd_host = json_header_first(payload, "X-Forwarded-Host") }
        elseif payload:find('"type":"ping"', 1, true) then
          local ts = json_field_num(payload, "ts") or 0
          ws:send_text(("{\"type\":\"pong\",\"ts\":%d}"):format(ts))
        elseif payload:find('"type":"bye"', 1, true) then
          return
        end
      elseif op == 0x2 and #payload >= 9 then
        local kind = payload:byte(1)
        local sid = string.unpack(">I4", payload, 2)
        local n = string.unpack(">I4", payload, 6)
        local st = streams[sid]
        if st then
          if kind == 0x01 then
            st.body = st.body .. payload:sub(10, 9 + n)
          elseif kind == 0x02 then
            streams[sid] = nil
            serve(st, sid)
          elseif kind == 0x03 then
            streams[sid] = nil
          end
        end
      end
      ::continue::
    end
  end
  -- close([reason]): bye with the reason (default "client closed") and drop
  t.close = function(self, reason)
    self.close_reason = (reason and reason ~= "") and reason or "client closed"
    ws:send_text(("{\"type\":\"bye\",\"reason\":\"%s\"}"):format(self.close_reason))
    ws.sock:close()
  end
  return t
end

-- -------- main ----------------------------------------------------------------
-- Runs only when executed as a script (lua etunnel.lua 3000); dofile/require
-- loaders skip it so embedders can call etunnel_connect / etunnel_login.
if arg and arg[0] and arg[0]:match("etunnel%.lua$") then

local server = os.getenv("ETUNNEL_SERVER") or "wss://t.etun.uk/tunnel"
-- #358: ETUNNEL_LOCAL accepts port or host:port (contract). tonumber on a
-- host:port form yielded nil and a cryptic pcall retry; parsed cleanly now
-- (loopback forms dial 127.0.0.1; remote hosts error out).
local local_raw = (arg and arg[1]) or os.getenv("ETUNNEL_LOCAL") or "3000"
local port_str = local_raw:match("^%d+$")
if not port_str then
  local host, p = local_raw:match("^(127%.0%.0%.1|localhost):(%d+)$")
  if not host then
    error('etunnel: ETUNNEL_LOCAL "' .. local_raw .. '" must be a port (1-65535) or 127.0.0.1:port')
  end
  port_str = p
end
local local_port = tonumber(port_str)
local token, subdomain = os.getenv("ETUNNEL_TOKEN"), os.getenv("ETUNNEL_SUBDOMAIN")

-- supervisor: connect, wait for the disconnect, back off, retry. connect()
-- already prints nothing about the URL, so the URL is announced here on every
-- (re)connect. ETUNNEL_RECONNECT=0 restores the old single-attempt behaviour.
--
-- Lua has no built-in signal API: SIGINT/SIGTERM keep their default
-- disposition, which terminates the process immediately -- i.e. exactly the
-- required "stop, never reconnect" semantics, without adding a dependency.
local reconnect = os.getenv("ETUNNEL_RECONNECT") ~= "0"
local socket = require("socket")
local backoff_ms = 500
local resume = "" -- server-signed token: reclaim the same subdomain on reconnect

while true do
  local ok, t = pcall(connect, server, local_port, token, subdomain, resume, nil,
    { policy = os.getenv("ETUNNEL_POLICY") })
  if ok then
    backoff_ms = 500 -- a successful connect resets the backoff
    if t.resumeToken and t.resumeToken ~= "" then resume = t.resumeToken end
    print("TUNNEL_URL: " .. tostring(t.url))
    io.stdout:flush()
    local rok, rerr = pcall(t.run) -- blocks until the tunnel drops; returns a close reason when the SDK closed it
    if not rok then io.stderr:write("etunnel: " .. tostring(rerr) .. "\n") end
    if rok and type(rerr) == "string" and rerr ~= "" then
      -- closed on our side (edge lost tunnel): the bye is already on the wire
      io.stderr:write("etunnel: connection closed (" .. rerr .. ")\n")
    else
      pcall(t.close) -- best effort: the socket may already be gone
    end
    if not rok then
      io.stderr:write("etunnel: disconnected: " .. tostring(rerr) .. "\n")
    elseif not (type(rerr) == "string" and rerr ~= "") then
      io.stderr:write("etunnel: disconnected\n")
    end
  else
    io.stderr:write("etunnel: " .. tostring(t) .. "\n")
  end

  if not reconnect then
    if not ok then os.exit(1) end
    break -- original behaviour: the script ends when the tunnel drops
  end

  local wait_ms = math.floor(backoff_ms * (0.8 + 0.4 * math.random()))
  io.stderr:write(("etunnel: reconnecting in %dms\n"):format(wait_ms))
  local slept = 0
  while slept < wait_ms do -- sliced sleep, mirrors the other SDKs
    local slice = math.min(100, wait_ms - slept)
    socket.sleep(slice / 1000)
    slept = slept + slice
  end
  backoff_ms = math.min(backoff_ms * 2, 30000)
end
end -- end CLI main guard

-- --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
--   local creds = etunnel_login("https://t.etun.uk")   -- opens the browser
--   -- -> { api_token=..., subdomains={...}, plan=..., expires_at=0 }
-- Binds a random 127.0.0.1 port, waits for the one-time code on /callback
-- (10-minute budget), exchanges it. Persist the result and pass api_token
-- as the token option of future etunnel_connect calls. Uses LuaSocket plus
-- the https helper already present in this file.
function etunnel_login(server, open_browser, timeout)
  open_browser = open_browser or function(u)
    local cmd = (jit and jit.os == "OSX") and "open" or "xdg-open"
    os.execute(cmd .. ' "' .. u:gsub('"', '') .. '"')
    return true
  end
  timeout = timeout or 600
  server = (server or ""):gsub("/+$", "")
  assert(#server > 0, "etunnel: login: server required")

  local socket = require("socket")
  local srv = assert(socket.bind("127.0.0.1", 0))
  srv:settimeout(timeout)
  local _ip, port = srv:getsockname()

  local start = et_login_post(server, "/auth/cli/start",
    { redirect_uri = "http://127.0.0.1:" .. port .. "/callback" })
  assert(start.auth_url and start.device_code, "etunnel: login: empty start payload")

  local opened = false
  if open_browser then
    local ok = pcall(function() opened = open_browser(start.auth_url) end)
  end
  if not opened then
    io.stderr:write("etunnel: authorize in your browser: " .. start.auth_url .. "\n")
  end

  local client = assert(srv:accept())
  client:settimeout(10)
  local req = client:receive("*l")
  local path = req and req:match("GET%s+(%S+)") or ""
  local code = path:match("[?&]code=([^&%s]+)") or ""
  code = code:gsub("%%(%x%x)", function(h) return string.char(tonumber(h, 16)) end)
  local body = "<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>"
  client:send("HTTP/1.0 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: "
    .. #body .. "\r\nConnection: close\r\n\r\n" .. body)
  client:close()
  srv:close()
  assert(#code > 0, "etunnel: login: callback without code")

  local creds = et_login_post(server, "/auth/cli/exchange",
    { device_code = start.device_code, code = code })
  assert(creds.api_token, "etunnel: login: no api_token in exchange response")
  return creds
end

-- Minimal JSON POST over plain http or https (scheme-picked), LuaSocket based.
function et_login_post(base, path, tbl)
  local ltn12 = require("ltn12")
  local scheme = base:match("^(%w+)://")
  local request = (scheme == "https") and require("ssl.https").request
                                       or  require("socket.http").request
  local body = et_json_encode(tbl)
  local out = {}
  local url = base .. path
  local ok, code = request {
    url = url, method = "POST",
    headers = { ["Content-Type"] = "application/json", ["Content-Length"] = tostring(#body) },
    source = ltn12.source.string(body),
    sink = ltn12.sink.table(out),
  }
  assert(ok and tonumber(code) == 200, "etunnel: login: " .. path .. " failed: " .. tostring(code))
  local raw = table.concat(out)
  local decoded
  local okjson, cjson = pcall(require, "cjson.safe")
  if okjson then decoded = cjson.decode(raw)
  else
    local okc, cj = pcall(require, "cjson")
    if okc then decoded = cj.decode(raw)
    else decoded = et_json_decode(raw) end -- zero-dep fallback below
  end
  assert(type(decoded) == "table", "etunnel: login: bad response from " .. path)
  return decoded
end

-- Flat-object fallback decoder for /auth/cli/exchange (string fields plus one
-- string array) used when no cjson module is available.
function et_json_decode(s)
  local out = {}
  for k, v in s:gmatch('"([^"]+)"%s*:%s*"([^"]*)"') do out[k] = v end
  local arr = s:match('"subdomains"%s*:%s*%[(.-)%]')
  if arr then
    local subs = {}
    for item in arr:gmatch('"([^"]*)"') do subs[#subs+1] = item end
    out.subdomains = subs
  end
  local num = s:match('"expires_at"%s*:%s*(%d+)')
  if num then out.expires_at = tonumber(num) end
  return out
end

-- Tiny encoder for the two flat request shapes we send (no nesting needed).
function et_json_encode(tbl)
  local parts = {}
  for k, v in pairs(tbl) do
    parts[#parts+1] = '"' .. tostring(k) .. '":"' .. tostring(v):gsub('[%c"\\]', function(c)
      return string.format("\\u%04x", string.byte(c)) end) .. '"'
  end
  return "{" .. table.concat(parts, ",") .. "}"
end
