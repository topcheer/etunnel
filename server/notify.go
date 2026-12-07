package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// User notifications for the mobile companion app: an in-app history on
// the account plus an APNs relay to the account's registered devices
// (apns.go). Web-only accounts (no devices) get no write at all, so the
// tunnel open/close hooks (session.go) cost them nothing.

const (
	maxAccountNotifications = 50
	maxAccountDevices       = 10
	// userPushCooldown rate-limits tunnel_* pushes per account and
	// subdomain so a flapping tunnel cannot spam the device.
	userPushCooldown = time.Minute
)

// notifyUserAsync delivers an in-app + APNs notification to the account's
// devices without blocking the caller (tunnel open/close paths, billing
// webhooks). It returns immediately; delivery failures are logged.
func (s *Server) notifyUserAsync(email, kind, title, body string, data map[string]string) {
	if s == nil || email == "" {
		return
	}
	go s.notifyUser(email, kind, title, body, data)
}

// accountByEmail returns a snapshot copy of the account (never the live
// pointer, #4).
func (s *Server) accountByEmail(email string) (Account, bool) {
	a, ok := s.accounts.LookupEmail(email)
	if !ok {
		return Account{}, false
	}
	return s.accounts.Snapshot(a.APIKey)
}

// notifyUser records the notification in the account's in-app history and
// pushes it to every registered device, forgetting tokens APNs reports
// unregistered.
func (s *Server) notifyUser(email, kind, title, body string, data map[string]string) {
	cp, ok := s.accountByEmail(email)
	if !ok || len(cp.Devices) == 0 {
		return
	}
	if kind == "tunnel_open" || kind == "tunnel_closed" {
		if !s.pushAllowed(email, kind, data["subdomain"]) {
			return
		}
	}
	n := UserNotification{ID: newNotificationID(), Kind: kind, Title: title, Body: body, Data: data, Created: time.Now().UTC()}
	s.accounts.Mutate(email, func(a *Account) {
		a.Notifications = append([]UserNotification{n}, a.Notifications...)
		if len(a.Notifications) > maxAccountNotifications {
			a.Notifications = a.Notifications[:maxAccountNotifications]
		}
	})
	if s.apns == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var stale []string
	for _, d := range cp.Devices {
		if err := s.apns.push(ctx, d.Token, d.Environment, title, body, data); err != nil {
			if errors.Is(err, errAPNSUnregistered) {
				stale = append(stale, d.Token)
				continue
			}
			s.logf("apns: %s: %v", email, err)
		}
	}
	if len(stale) > 0 {
		s.accounts.Mutate(email, func(a *Account) {
			kept := a.Devices[:0]
			for _, d := range a.Devices {
				if !sliceContains(stale, d.Token) {
					kept = append(kept, d)
				}
			}
			a.Devices = kept
		})
	}
}

func sliceContains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// pushAllowed applies the per-(account, kind, subdomain) cooldown and
// prunes the map when it grows past a bounded size.
func (s *Server) pushAllowed(email, kind, sub string) bool {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	if s.pushLast == nil {
		s.pushLast = map[string]time.Time{}
	}
	key := email + "|" + kind + "|" + sub
	now := time.Now()
	if last, ok := s.pushLast[key]; ok && now.Sub(last) < userPushCooldown {
		return false
	}
	if len(s.pushLast) > 10000 {
		for k, ts := range s.pushLast {
			if now.Sub(ts) > time.Hour {
				delete(s.pushLast, k)
			}
		}
	}
	s.pushLast[key] = now
	return true
}

func newNotificationID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("n%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// newAppAccountToken returns a random UUID (Apple requires the StoreKit 2
// appAccountToken to be a UUID; the companion app sends it with every
// purchase so the server can credit the right account).
func newAppAccountToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// appleAccountIndex maps StoreKit appAccountToken / originalTransactionId
// to account emails so a notification that carries neither an email nor a
// key can be credited. Rebuilt from the store on a miss (new accounts).
type appleAccountIndex struct {
	mu       sync.Mutex
	byToken  map[string]string
	byOrigTx map[string]string
}

func newAppleAccountIndex() *appleAccountIndex {
	return &appleAccountIndex{byToken: map[string]string{}, byOrigTx: map[string]string{}}
}

func (x *appleAccountIndex) rebuild(list []Account) {
	byToken, byOrig := map[string]string{}, map[string]string{}
	for i := range list {
		l := list[i].AppStore
		if l == nil {
			continue
		}
		if l.AppAccountToken != "" {
			byToken[l.AppAccountToken] = list[i].Email
		}
		if l.OriginalTransactionID != "" {
			byOrig[l.OriginalTransactionID] = list[i].Email
		}
		// A notification for the parked plan (with no appAccountToken on it)
		// must still find the account after a restart.
		if l.PendingOriginalTransactionID != "" {
			byOrig[l.PendingOriginalTransactionID] = list[i].Email
		}
	}
	x.mu.Lock()
	x.byToken, x.byOrigTx = byToken, byOrig
	x.mu.Unlock()
}

func (x *appleAccountIndex) link(email, token, origTx string) {
	if x == nil || email == "" {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if token != "" {
		x.byToken[token] = email
	}
	if origTx != "" {
		x.byOrigTx[origTx] = email
	}
}

// lookup resolves a transaction to an account: by appAccountToken, else
// by originalTransactionId (restores, renewals without the token).
func (x *appleAccountIndex) lookup(token, origTx string) (string, bool) {
	if x == nil {
		return "", false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if token != "" {
		if email, ok := x.byToken[token]; ok {
			return email, true
		}
	}
	if origTx != "" {
		if email, ok := x.byOrigTx[origTx]; ok {
			return email, true
		}
	}
	return "", false
}

// appleLink returns the account's App Store link, creating it on demand.
func appleLink(a *Account) *AppStoreLink {
	if a.AppStore == nil {
		a.AppStore = &AppStoreLink{}
	}
	return a.AppStore
}

// appleTime converts an Apple epoch-millisecond timestamp.
func appleTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}
