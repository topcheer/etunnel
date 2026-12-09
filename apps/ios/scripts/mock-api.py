#!/usr/bin/env python3
"""Local stand-in for t.etun.uk's /api/me surface, used by the UI tests.

State lives in memory: the API key is `test-key`. Every request is logged to
/tmp/etunnel-mock/access.log so a test run can be checked afterwards.

POST /api/auth/apple mirrors the real Sign in with Apple endpoint without the
JWKS check (it only decodes the token), but enforces the same nonce rule, so
the client-side exchange is exercised end to end.
Usage: mock-api.py [port]   (default 8787)
"""
import base64
import copy
import datetime
import hashlib
import json
import re
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

API_KEY = "test-key"
TOKEN = "11111111-2222-3333-4444-555555555555"
LOG = "/tmp/etunnel-mock/access.log"
# Mirror of server/short_domain_stock.go: [a-z0-9-] names, no edge hyphen.
SUPPLY = {1: 36, 2: 1296, 3: 47952}
lock = threading.RLock()  # log_message() runs inside handle_request()'s critical section
state = {"tier": "free", "expiresAt": None, "domains": [], "shortDomains": [], "sub": None, "closed": 0, "failVerify": False,
         "identity": None, "devices": [], "rejectKey": False,
         "soldOut": [], "soldOutOnVerify": []}  # soldOut: lengths the Store shows as taken; soldOutOnVerify: the 409 the server answers when the last unit went during the purchase
# shortDomains: the server's purchase records [{len, name?, expiresAt, released?, renewUntil?}] - one purchase is one name until it expires.
# identity: {sub, email, name} of the signed-in Apple user; rejectKey: answer 401 so the app signs out
INITIAL = copy.deepcopy(state)  # reset target (state holds a list, so a shallow copy would share it)
last = {}  # fields of the most recent verified transaction (test debugging)


def rfc_at(when):
    return when.strftime("%Y-%m-%dT%H:%M:%S.123456789Z")


def rfc(days=0):
    return rfc_at(datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(days=days))


def parse(value):
    """RFC3339 from rfc() / the server (nanosecond fractions, Go's zero time)."""
    try:
        # datetime takes at most microseconds: drop the fraction, keep the zone.
        return datetime.datetime.fromisoformat(re.sub(r"\.\d+", "", value.replace("Z", "+00:00")))
    except (AttributeError, TypeError, ValueError):
        return None


RENEW_WINDOW = datetime.timedelta(days=5)  # the last five days open the renewal
RENEW_INTENT = datetime.timedelta(minutes=30)  # how long a started renewal waits for its purchase


def live_records(now=None):
    """The server's /api/me record list: not expired yet (a renewal being paid keeps one alive)."""
    now = now or datetime.datetime.now(datetime.timezone.utc)
    out = []
    for r in state["shortDomains"]:
        until, renew = parse(r.get("expiresAt")), parse(r.get("renewUntil"))
        if until and (until > now or (renew and renew > now)):
            out.append(r)
    return out


def covering_record(name):
    """The server's accountMayUseShortDomain: a live record of this length that is unspent, or already this name (a restore)."""
    for r in live_records():
        if r["len"] == len(name) and (not r.get("name") or r.get("name") == name):
            return r
    return None


def paid_covers(name):
    return covering_record(name) is not None


def stock():
    """Inventory per length as /api/me reports it: registered names plus unpicked purchases (a removed name stays reserved)."""
    taken = {n: sum(1 for d in state["domains"] if len(d) == n) for n in SUPPLY}
    for r in live_records():
        if not r.get("name") or r.get("released"):
            taken[r["len"]] += 1
    return {str(n): {"total": SUPPLY[n], "remaining": 0 if n in state["soldOut"] else max(0, SUPPLY[n] - taken[n])} for n in SUPPLY}


def short_views():
    """The record list with the renewal state the UI needs."""
    now = datetime.datetime.now(datetime.timezone.utc)
    out = []
    for r in live_records(now):
        until, renew = parse(r["expiresAt"]), parse(r.get("renewUntil"))
        view = {"len": r["len"], "expiresAt": r["expiresAt"]}
        if r.get("name"):
            view["name"] = r["name"]
        if r.get("released"):
            view["released"] = True
        view["renewable"] = bool(r.get("name") and until <= now + RENEW_WINDOW)
        if r.get("name") and not view["renewable"] and until > now:
            view["renewalOpensAt"] = (until - RENEW_WINDOW).strftime("%Y-%m-%dT%H:%M:%SZ")
        if renew and renew > now:
            view["renewing"] = True
        out.append(view)
    return out


def legacy_paid_short():
    """The single-record mirror the server keeps for older clients."""
    views = short_views()
    if not views:
        return None
    view = dict(views[0])
    for key in ("renewable", "renewalOpensAt", "renewing"):
        view.pop(key, None)
    return view


def me():
    sub = state["sub"] or {"source": "none", "autoRenew": False}
    if state["sub"]:
        sub = dict(state["sub"], expiresAt=state["expiresAt"])
    tier = state["tier"]
    limits = {"free": (1, 2, 1, 10800), "starter": (1, 5, 10, 259200), "pro": (5, 20, 10, 2592000)}[tier]
    return {
        "email": state["identity"]["email"] if state["identity"] else "tester@example.com",
        "name": state["identity"]["name"] if state["identity"] else "Tester",
        "provider": "apple" if state["identity"] else "email", "tier": tier,
        "created": rfc(-30), "expiresAt": state["expiresAt"] or "0001-01-01T00:00:00Z", "lapsedAt": "0001-01-01T00:00:00Z",
        "domains": [{"name": d, "url": "https://" + d + ".t.etun.uk"} for d in state["domains"]],
        "shortDomains": short_views(),
        "paidShort": legacy_paid_short(),
        "shortDomainStock": stock(),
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

    def apple_sign_in(self):
        # Same contract as server/auth_apple_native.go: {identityToken, nonce, name}
        # -> {apiKey, email, tier}; the token must carry SHA-256(nonce).
        body = self.body()
        token = body.get("identityToken", "")
        claims = jws_payload(token) if token.count(".") == 2 else {}
        sub = claims.get("sub", "")
        want = hashlib.sha256((body.get("nonce") or "").encode()).hexdigest()
        if not sub or not want or claims.get("nonce") != want:
            return self.send(401, {"error": "invalid Apple identity token"})
        email = (claims.get("email") or sub + "@users.noreply.apple.com").lower()
        identity = {"sub": sub, "email": email, "name": body.get("name") or ""}
        with lock:
            # A returning user (name not re-delivered) keeps the first name.
            if not (state["identity"] and state["identity"]["sub"] == sub and identity["name"] == ""):
                state["identity"] = identity
            tier = state["tier"]
        return self.send(200, {"apiKey": API_KEY, "email": email, "tier": tier})

    def register_device(self):
        req = self.body()
        token = (req.get("token") or "").lower()
        if not all(c in "0123456789abcdef" for c in token) or not 64 <= len(token) <= 256:
            return self.send(400, {"error": "device token must be 32-128 bytes of hex"})
        with lock:
            state["devices"] = [d for d in state["devices"] if d != token] + [token]
        return self.send(200, {"ok": True})

    def handle_request(self):
        if self.command == "POST" and self.path.split("?")[0] == "/__mock/config":
            # Test control (no auth): {"failVerify": true} simulates a server outage;
            # {"reset": true} returns the account to its initial free state.
            body = self.body()
            with lock:
                if body.get("reset"):
                    state.clear()
                    state.update(copy.deepcopy(INITIAL))  # lists/dicts must not be shared with INITIAL
                # shortDomains/domains/sub/soldOut* are lists or dicts a test may want to overwrite mid-run;
                # {"paidShort": {...}} is a convenience for one record.
                if "paidShort" in body:
                    ps = body["paidShort"]
                    state["shortDomains"] = [dict(ps)] if ps else []
                state.update({k: v for k, v in body.items() if k in state and (not isinstance(state[k], (list, dict)) or k in ("shortDomains", "domains", "sub", "soldOut", "soldOutOnVerify"))})
            return self.send(200, {"ok": True})
        if self.command == "POST" and self.path.split("?")[0] == "/api/auth/apple":
            return self.apple_sign_in()
        with lock:
            if state["rejectKey"]:
                return self.send(401, {"error": "unknown API key"})
            if self.headers.get("Authorization") != "Bearer " + API_KEY:
                return self.send(401, {"error": "missing API key (Authorization: Bearer <key>)"})
            path = self.path.split("?")[0]
            if self.command == "GET" and path == "/__mock/debug":
                return self.send(200, {"lastVerify": last, "devices": list(state["devices"]), "identity": state["identity"]})
            if self.command == "POST" and path == "/api/me/devices":
                return self.register_device()
            if self.command == "DELETE" and path.startswith("/api/me/devices/"):
                name = path.rsplit("/", 1)[1]
                state["devices"] = [d for d in state["devices"] if d != name]
                return self.send(200, {"ok": True})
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
                    if n in state["soldOutOnVerify"]:
                        # The server's 409: sold out, the purchase is NOT consumed.
                        return self.send(409, {"error": "sold out: every subdomain of this length is taken. Your purchase is kept and applied as soon as a name is released.", "code": "short_domain_sold_out"})
                    now = datetime.datetime.now(datetime.timezone.utc)
                    target = next((r for r in state["shortDomains"] if r["len"] == n and (parse(r.get("renewUntil")) or now) > now), None)
                    if target is not None:
                        # A renewal the owner started extends its record (from the old expiry,
                        # or from now once it lapsed) and takes no new unit.
                        base = max(parse(target["expiresAt"]), now)
                        target["expiresAt"] = rfc_at(base + datetime.timedelta(days=30))
                        target.pop("renewUntil", None)
                    else:
                        target = {"len": n, "expiresAt": rfc(30)}
                        state["shortDomains"].append(target)
                    return self.send(200, {"ok": True, "productId": pid, "productType": "Consumable", "environment": "Xcode", "status": "active", "entitlement": "short-domain-%d" % n, "expiresAt": target["expiresAt"]})
                tier = "pro" if pid == "etunnel.pro.monthly" else "starter"
                state.update(tier=tier, expiresAt=rfc(30), sub={"source": "apple", "productId": pid, "autoRenew": True, "environment": "Xcode"})
                return self.send(200, {"ok": True, "productId": pid, "productType": "Auto-Renewable Subscription", "environment": "Xcode", "status": "active", "tier": tier, "expiresAt": state["expiresAt"]})
            if path == "/api/me/domain/renew":
                # The renewal of a held short name: only inside the last five days.
                name = (self.body().get("domain") or "").strip().lower()
                now = datetime.datetime.now(datetime.timezone.utc)
                rec = next((r for r in live_records(now) if r.get("name") == name), None)
                if rec is None:
                    return self.send(404, {"error": "short subdomain not found"})
                if self.command == "DELETE":
                    rec.pop("renewUntil", None)
                    return self.send(200, {"ok": True, "domain": name})
                opens = parse(rec["expiresAt"]) - RENEW_WINDOW
                if now < opens:
                    return self.send(409, {"error": "the renewal window is not open yet", "code": "short_domain_renew_early",
                                           "renewalOpensAt": opens.strftime("%Y-%m-%dT%H:%M:%SZ")})
                rec["renewUntil"] = rfc_at(now + RENEW_INTENT)
                return self.send(200, {"ok": True, "domain": name, "product": "short-domain-%d" % len(name), "message": "renewal started for " + name})
            if self.command == "POST" and path == "/api/me/domain":
                name = (self.body().get("domain") or "").strip().lower()
                if not name.isalnum():
                    return self.send(400, {"error": "invalid subdomain: use letters and digits", "got": name})
                record = covering_record(name)
                if len(name) <= 3 and name not in state["domains"] and record is None:
                    return self.send(402, {"error": "premium subdomain: purchase required", "product": "short-domain-%d" % len(name), "price_cents": 100 * (4 - len(name))})
                # Same gate as the server's TryClaimDomain: a name covered by a live
                # short-domain record bypasses the plan quota, everything else
                # needs a free slot (tier limits as in me()).
                covered = len(name) <= 3 and record is not None
                if name not in state["domains"] and not covered and len(state["domains"]) >= {"free": 1, "starter": 1, "pro": 5}[state["tier"]]:
                    return self.send(403, {"error": "tier domain limit reached (upgrade for more)"})
                if name not in state["domains"]:
                    state["domains"].append(name)
                # One purchase is one name: the claim binds the record (a restore takes a released one back).
                if covered and (not record.get("name") or record.get("released")):
                    record["name"], record["released"] = name, False
                return self.send(200, {"message": "domain " + name + " added"})
            if self.command == "DELETE" and path.startswith("/api/me/domain/"):
                name = path.rsplit("/", 1)[1]
                state["domains"] = [d for d in state["domains"] if d != name]
                # A short name's record outlives the removal: the name stays reserved for its
                # owner until the expiry (restore, or renew). Other names are simply free again.
                for r in state["shortDomains"]:
                    if r.get("name") == name and not r.get("released"):
                        r["released"] = True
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
