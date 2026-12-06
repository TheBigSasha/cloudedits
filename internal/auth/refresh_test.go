package auth

import (
	"net/http/httptest"
	"os"
	"path/filepath"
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

// A signed-in client stays signed in across a server restart: the renewal
// credential is on disk (as a digest), the access token is not, and the
// client renews without the PIN.
func TestRefreshSurvivesServerRestart(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "sessions.json")
	build := func() *Gate {
		g := newTestPINGate(t, &now)
		g.sessions.PersistRefreshTo(path, "pin-a")
		return g
	}
	first := build()
	s1, err := exchange(t, first, `{"pin":"2468"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), s1.RefreshToken) || strings.Contains(string(raw), s1.Token) {
		t.Fatal("a usable credential was written to disk")
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("sessions file mode %v", st.Mode().Perm())
	}

	now = now.Add(2 * time.Hour)
	restarted := build()
	if bearerOK(restarted, s1.Token) {
		t.Fatal("access token survived the restart")
	}
	s2, err := exchange(t, restarted, `{"refreshToken":"`+s1.RefreshToken+`"}`)
	if err != nil || !bearerOK(restarted, s2.Token) {
		t.Fatalf("renewal after restart failed: %v", err)
	}
	// Rotation is persisted too: after another restart the spent token is dead
	// and the new one works.
	again := build()
	if _, err := exchange(t, again, `{"refreshToken":"`+s1.RefreshToken+`"}`); err == nil {
		t.Fatal("a spent refresh token worked after restart")
	}
	if _, err := exchange(t, again, `{"refreshToken":"`+s2.RefreshToken+`"}`); err != nil {
		t.Fatalf("rotated token lost across restart: %v", err)
	}
}

// Credentials issued under other access settings (the PIN changed while the
// server was stopped) and expired ones do not come back.
func TestRefreshNotRestoredAcrossPINChangeOrExpiry(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "sessions.json")
	g := newTestPINGate(t, &now)
	g.sessions.PersistRefreshTo(path, "pin-a")
	s, err := exchange(t, g, `{"pin":"2468"}`)
	if err != nil {
		t.Fatal(err)
	}

	changed := newTestPINGate(t, &now)
	changed.sessions.PersistRefreshTo(path, "pin-b")
	if _, err := exchange(t, changed, `{"refreshToken":"`+s.RefreshToken+`"}`); err == nil {
		t.Fatal("refresh token outlived a PIN change")
	}

	now = now.Add(DefaultRefreshTTL + time.Hour)
	late := newTestPINGate(t, &now)
	late.sessions.PersistRefreshTo(path, "pin-a")
	if _, err := exchange(t, late, `{"refreshToken":"`+s.RefreshToken+`"}`); err == nil {
		t.Fatal("expired refresh token was restored")
	}
}

// Setting the PIN signs everyone out for good, including after a restart.
func TestRevokeAllClearsPersistedRefresh(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "sessions.json")
	g := newTestPINGate(t, &now)
	g.sessions.PersistRefreshTo(path, "pin-a")
	s, _ := exchange(t, g, `{"pin":"2468"}`)
	g.sessions.RevokeAll()
	restarted := newTestPINGate(t, &now)
	restarted.sessions.PersistRefreshTo(path, "pin-a")
	if _, err := exchange(t, restarted, `{"refreshToken":"`+s.RefreshToken+`"}`); err == nil {
		t.Fatal("revoked refresh token came back after restart")
	}
}
