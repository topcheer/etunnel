package server

// Cross-peer forward authentication. The internal listener itself is the trust
// boundary, but the same header also travels over a plain public port in some
// deployments (a private L4 LB, a public-IP mesh). Signing it with the cluster
// secret keeps the loop guard meaningful when the peer is not on a private
// network and stops a visitor from forging the header to influence routing.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const forwardHeaderTTL = 10 * time.Minute

// clusterForwardSecret returns the key used for forward-header signatures:
// ETUNNEL_MESH_SECRET when set (mesh), else SESSION_SECRET (sticky requires it),
// else nil (single-node / tests: keep the private-IP fallback).
func clusterForwardSecret() []byte {
	if v := os.Getenv("ETUNNEL_MESH_SECRET"); v != "" {
		return []byte("etunnel-forward|" + v)
	}
	if v := os.Getenv("SESSION_SECRET"); v != "" {
		return []byte("etunnel-forward|" + v)
	}
	return nil
}

// signForwardHeader returns "self|exp|nonce|hmac". exp is unix seconds.
func signForwardHeader(self string, secret []byte, now time.Time) string {
	exp := now.Add(forwardHeaderTTL).Unix()
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	payload := self + "|" + strconv.FormatInt(exp, 10) + "|" + hex.EncodeToString(nonce)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	return payload + "|" + hex.EncodeToString(mac.Sum(nil))
}

// verifyForwardHeader validates the signature and expiry.
func verifyForwardHeader(val string, secret []byte, now time.Time) bool {
	parts := strings.Split(val, "|")
	if len(parts) != 4 || parts[0] == "" || parts[3] == "" {
		return false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || now.Unix() > exp || exp-now.Unix() > int64((2*forwardHeaderTTL).Seconds()) {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(parts[0] + "|" + parts[1] + "|" + parts[2]))
	want := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(parts[3]))
}

// forwardHeaderAcceptable reports whether a forwarded request's marker may be
// treated as the loop guard. A signed marker is accepted from any address;
// with no secret configured (single-node / old deployments) the private-peer
// heuristic remains.
func forwardHeaderAcceptable(r *http.Request, secret []byte) bool {
	val := r.Header.Get(ForwardHeader)
	if val == "" {
		return false
	}
	if secret != nil {
		return verifyForwardHeader(val, secret, time.Now())
	}
	return isTrustedForward(r) || isInternalPeer(r.RemoteAddr)
}

// forwardHeaderValue builds the marker a router sends.
func forwardHeaderValue(self string, secret []byte) string {
	if secret != nil {
		return signForwardHeader(self, secret, time.Now())
	}
	return self
}
