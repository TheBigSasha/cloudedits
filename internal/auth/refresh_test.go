package auth

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestPINGate(t *testing.T, now *time.Time) *Gate {
	t.Helper()
	hash, err := HashPIN("2468")
	if err != nil {
		t.Fatal(err)
	}
	p, err := newPINProvider(hash)
	if err != nil {
		t.Fatal(err)
	}
	sm := NewSessionManager(30 * time.Minute)
	sm.now = func() time.Time { return *now }
	return NewGate(PeerIdentity{AllowLoopback: true}, sm, p)
}

func exchange(t *testing.T, g *Gate, body string) (Session, error) {
	t.Helper()
	r := httptest.NewRequest("POST", "http://127.0.0.1/auth/session", strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:5555"
	return g.Exchange(r)
}

func bearerOK(g *Gate, tok string) bool {
	r := httptest.NewRequest("GET", "http://127.0.0.1/assets", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	r.Header.Set("Authorization", "Bearer "+tok)
	_, err := g.Authenticate(r)
	return err == nil
}

// A session renews across its own expiry with no PIN, and every renewal
// replaces the credential.
func TestRefreshRenewsAcrossExpiryWithoutPIN(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	g := newTestPINGate(t, &now)
	first, err := exchange(t, g, `{"pin":"2468"}`)
	if err != nil || first.RefreshToken == "" {
		t.Fatalf("unlock: %v %+v", err, first)
	}
	now = now.Add(31 * time.Minute) // past the access token's expiry
	if bearerOK(g, first.Token) {
		t.Fatal("expired access token still valid")
	}
	second, err := exchange(t, g, `{"refreshToken":"`+first.RefreshToken+`"}`)
	if err != nil || !bearerOK(g, second.Token) {
		t.Fatalf("renewal after expiry failed: %v", err)
	}
	if second.RefreshToken == first.RefreshToken {
		t.Fatal("refresh token was not rotated")
	}
	if _, err := exchange(t, g, `{"refreshToken":"`+first.RefreshToken+`"}`); err == nil {
		t.Fatal("a used refresh token was accepted twice")
	}
	now = now.Add(60 * 24 * time.Hour) // far later, still inside the renewal window
	if _, err := exchange(t, g, `{"refreshToken":"`+second.RefreshToken+`"}`); err != nil {
		t.Fatalf("renewal after 60 days: %v", err)
	}
}

// A PIN set, changed or cleared revokes renewal credentials too.
func TestProviderChangeRevokesRefresh(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	g := newTestPINGate(t, &now)
	s, err := exchange(t, g, `{"pin":"2468"}`)
	if err != nil {
		t.Fatal(err)
	}
	g.SetProvider(g.Provider())
	if bearerOK(g, s.Token) {
		t.Fatal("session survived a provider change")
	}
	if _, err := exchange(t, g, `{"refreshToken":"`+s.RefreshToken+`"}`); err == nil {
		t.Fatal("refresh token survived a provider change")
	}
}

func TestRefreshExpires(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	g := newTestPINGate(t, &now)
	s, _ := exchange(t, g, `{"pin":"2468"}`)
	now = now.Add(DefaultRefreshTTL + time.Hour)
	if _, err := exchange(t, g, `{"refreshToken":"`+s.RefreshToken+`"}`); err == nil {
		t.Fatal("expired refresh token accepted")
	}
}
