#!/usr/bin/env python3
"""Local stand-in for t.etun.uk's /api/me surface, used by the UI tests.

State lives in memory: the API key is `test-key`. Every request is logged to
/tmp/etunnel-mock/access.log so a test run can be checked afterwards.
Usage: mock-api.py [port]   (default 8787)
"""
import base64
import copy
import datetime
import json
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

API_KEY = "test-key"
TOKEN = "11111111-2222-3333-4444-555555555555"
LOG = "/tmp/etunnel-mock/access.log"
lock = threading.RLock()  # log_message() runs inside handle_request()'s critical section
state = {"tier": "free", "expiresAt": None, "domains": [], "paidShort": None, "sub": None, "closed": 0, "failVerify": False}
INITIAL = copy.deepcopy(state)  # reset target (state holds a list, so a shallow copy would share it)
last = {}  # fields of the most recent verified transaction (test debugging)


def rfc(days=0):
    return (datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(days=days)).strftime("%Y-%m-%dT%H:%M:%S.123456789Z")


def me():
    sub = state["sub"] or {"source": "none", "autoRenew": False}
    if state["sub"]:
        sub = dict(state["sub"], expiresAt=state["expiresAt"])
    tier = state["tier"]
    limits = {"free": (1, 2, 1, 10800), "starter": (1, 5, 10, 259200), "pro": (5, 20, 10, 2592000)}[tier]
    return {
        "email": "tester@example.com", "name": "Tester", "provider": "email", "tier": tier,
        "created": rfc(-30), "expiresAt": state["expiresAt"] or "0001-01-01T00:00:00Z", "lapsedAt": "0001-01-01T00:00:00Z",
        "domains": [{"name": d, "url": "https://" + d + ".t.etun.uk"} for d in state["domains"]],
        "paidShort": state["paidShort"],
        "subscription": sub,
        "serverVersion": "mock",
        "tierName": tier.capitalize(),
        "limits": {"customDomains": limits[0], "maxTunnels": limits[1], "bandwidthMbps": limits[2], "ttlSeconds": limits[3], "paid": tier != "free"},
        "tunnels": {"active": 0, "max": limits[1]},
    }


def jws_payload(jws):
    p = jws.split(".")[1]
    return json.loads(base64.urlsafe_b64decode(p + "=" * (-len(p) % 4)))


class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        with lock:
            with open(LOG, "a") as f:
                f.write(json.dumps({"method": self.command, "path": self.path, "status": getattr(self, "status", 0)}) + "\n")

    def send(self, status, body):
        self.status = status
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def body(self):
        n = int(self.headers.get("Content-Length") or 0)
        return json.loads(self.rfile.read(n) or b"{}")

    def handle_request(self):
        if self.command == "POST" and self.path.split("?")[0] == "/__mock/config":
            # Test control (no auth): {"failVerify": true} simulates a server outage;
            # {"reset": true} returns the account to its initial free state.
            body = self.body()
            with lock:
                if body.get("reset"):
                    state.clear()
                    state.update(INITIAL)
                state.update({k: v for k, v in body.items() if k in state})
            return self.send(200, {"ok": True})
        with lock:
            if self.headers.get("Authorization") != "Bearer " + API_KEY:
                return self.send(401, {"error": "missing API key (Authorization: Bearer <key>)"})
            path = self.path.split("?")[0]
            if self.command == "GET" and path == "/__mock/debug":
                return self.send(200, last)
            if self.command == "GET" and path == "/api/me":
                return self.send(200, me())
            if self.command == "GET" and path == "/api/me/appstore-token":
                return self.send(200, {"token": TOKEN})
            if self.command == "GET" and path == "/api/me/tunnels":
                return self.send(200, [])
            if self.command == "POST" and path == "/api/billing/apple/verify":
                jws = self.body().get("signedTransaction", "")
                if state["failVerify"]:
                    return self.send(503, {"error": "not configured"})
                tx = jws_payload(jws) if jws.count(".") == 2 else {}
                pid = tx.get("productId", "")
                last.update({k: tx.get(k) for k in ("productId", "transactionId", "appAccountToken", "type", "environment", "expiresDate")})
                last["dots"] = jws.count(".")
                if tx.get("appAccountToken") != TOKEN:
                    return self.send(400, {"error": "appAccountToken missing from the transaction"})
                if pid.startswith("etunnel.shortdomain."):
                    n = int(pid.rsplit(".", 1)[1])
                    state["paidShort"] = {"len": n, "expiresAt": rfc(30)}
                    return self.send(200, {"ok": True, "productId": pid, "productType": "Consumable", "environment": "Xcode", "status": "active", "entitlement": "short-domain-%d" % n})
                tier = "pro" if pid == "etunnel.pro.monthly" else "starter"
                state.update(tier=tier, expiresAt=rfc(30), sub={"source": "apple", "productId": pid, "autoRenew": True, "environment": "Xcode"})
                return self.send(200, {"ok": True, "productId": pid, "productType": "Auto-Renewable Subscription", "environment": "Xcode", "status": "active", "tier": tier, "expiresAt": state["expiresAt"]})
            if self.command == "POST" and path == "/api/me/domain":
                name = (self.body().get("domain") or "").strip().lower()
                if not name.isalnum():
                    return self.send(400, {"error": "invalid subdomain: use letters and digits", "got": name})
                if len(name) <= 3 and not (state["paidShort"] and state["paidShort"]["len"] == len(name)):
                    return self.send(402, {"error": "premium subdomain: purchase required", "product": "short-domain-%d" % len(name), "price_cents": 100 * (4 - len(name))})
                if name not in state["domains"]:
                    state["domains"].append(name)
                return self.send(200, {"message": "domain " + name + " added"})
            if self.command == "DELETE" and path.startswith("/api/me/domain/"):
                name = path.rsplit("/", 1)[1]
                state["domains"] = [d for d in state["domains"] if d != name]
                return self.send(200, {"message": "removed " + name})
            if self.command == "POST" and path == "/api/me/close":
                state["closed"] += 1
                return self.send(200, {"ok": True, "closed": 0})
            return self.send(404, {"error": "unknown resource"})

    do_GET = do_POST = do_DELETE = handle_request


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 8787
    open(LOG, "w").close()
    ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()
