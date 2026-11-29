-- Tail of the edge-probe test harness (tests/edge_probe.sh concatenates it
-- after etunnel.lua, the embedding style the README documents, so `connect`
-- is in scope). Runs one tunnel against $EDGE_WS with a fast probe, relays
-- every SDK log line and edge-state transition to stdout, and prints
-- "CLOSE <reason>" when the SDK itself closed the tunnel.
--
-- stdout protocol (flushed):
--   TUNNEL_URL <url>
--   LOG etunnel: ...
--   EDGE_STATE unknown|ok|unreachable
--   CLOSE <reason> | DISCONNECTED
local t = connect(os.getenv("EDGE_WS") .. "/tunnel", 9, nil, nil, nil, nil, {
  edge_probe_interval = tonumber(os.getenv("EDGE_PROBE_INTERVAL") or "0.3"),
  on_log = function(line)
    print("LOG " .. line)
    io.stdout:flush()
  end,
  on_edge_state = function(s)
    print("EDGE_STATE " .. s)
    io.stdout:flush()
  end,
})
print("TUNNEL_URL " .. tostring(t.url))
io.stdout:flush()
local reason = t.run() -- blocks until the tunnel drops
print("EDGE_STATE " .. tostring(t.edge_state))
if reason and reason ~= "" then
  print("CLOSE " .. reason)
else
  print("DISCONNECTED")
end
io.stdout:flush()
