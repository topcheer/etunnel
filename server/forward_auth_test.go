package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestForwardHeaderSignature(t *testing.T) {
	secret := []byte("cluster-secret")
	now := time.Unix(1_700_000_000, 0)
	h := signForwardHeader("10.0.0.1:8181", secret, now)
	if !verifyForwardHeader(h, secret, now) {
		t.Fatal("freshly signed header rejected")
	}
	if verifyForwardHeader(h, []byte("other-secret"), now) {
		t.Fatal("header accepted with the wrong secret")
	}
	if verifyForwardHeader(h, secret, now.Add(forwardHeaderTTL+time.Minute)) {
		t.Fatal("expired header accepted")
	}
	parts := strings.Split(h, "|")
	parts[0] = "10.0.0.9:8181" // tamper with the sender
	if verifyForwardHeader(strings.Join(parts, "|"), secret, now) {
		t.Fatal("tampered header accepted")
	}
}

func TestForwardHeaderAcceptable(t *testing.T) {
	secret := []byte("cluster-secret")
	now := time.Now()

	signed := signForwardHeader("10.0.0.1:8181", secret, now)
	r := httptest.NewRequest("GET", "http://v.t.test/", nil)
	r.RemoteAddr = "203.0.113.9:5555" // public peer: signing still works
	r.Header.Set(ForwardHeader, signed)
	if !forwardHeaderAcceptable(r, secret) {
		t.Fatal("valid signed header from a public peer rejected")
	}

	r.Header.Set(ForwardHeader, "peer-x")
	if forwardHeaderAcceptable(r, secret) {
		t.Fatal("unsigned header accepted when a secret is configured")
	}

	// No secret (single node / tests): keep the private-peer fallback.
	r.Header.Set(ForwardHeader, "peer-x")
	if forwardHeaderAcceptable(r, nil) {
		t.Fatal("unsigned header from a public visitor accepted without a secret")
	}
	r.RemoteAddr = "10.0.0.7:5555"
	if !forwardHeaderAcceptable(r, nil) {
		t.Fatal("private peer marker rejected without a secret")
	}
}
