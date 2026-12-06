package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// SessionManager issues short-lived tab-scoped session bearer tokens held in
// memory only (never in URLs).
type SessionManager struct {
	mu       sync.RWMutex
	sessions map[string]sessionRecord
	refresh  map[string]refreshRecord
	ttl      time.Duration
	refTTL   time.Duration
	now      func() time.Time
	// storePath, when set, is where renewal credentials survive a restart.
	// Only their SHA-256 digests are written, so the file cannot be replayed.
	storePath string
	// binding ties the file to the access settings that issued it.
	binding string
}

// refreshRecord is a long-lived, single-use renewal credential. Redeeming one
// rotates it, so a copied token works at most once before the holder's next
// renewal invalidates it.
type refreshRecord struct {
	principal *Principal
	expiresAt time.Time
}

// DefaultRefreshTTL is how long a signed-in client may stay away before it
// must enter the PIN again; every renewal restarts it.
const DefaultRefreshTTL = 90 * 24 * time.Hour

type sessionRecord struct {
	principal *Principal
	expiresAt time.Time
}

// NewSessionManager creates a new SessionManager.
func NewSessionManager(ttl time.Duration) *SessionManager {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &SessionManager{
		sessions: map[string]sessionRecord{},
		refresh:  map[string]refreshRecord{},
		ttl:      ttl,
		refTTL:   DefaultRefreshTTL,
		now:      time.Now,
	}
}

// maxSessions caps live session tokens. Expired tokens are otherwise removed
// only when presented again, so a caller looping on POST /auth/session would
// grow the table without bound.
const maxSessions = 4096

// Issue creates a short-lived session bearer token for p.
func (sm *SessionManager) Issue(p *Principal) (token string, expiresAt time.Time) {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	token = "ses_" + hex.EncodeToString(b)
	now := sm.now().UTC()
	expiresAt = now.Add(sm.ttl)

	sm.mu.Lock()
	if len(sm.sessions) >= maxSessions {
		sm.evictLocked(now)
	}
	sm.sessions[token] = sessionRecord{principal: p, expiresAt: expiresAt}
	sm.mu.Unlock()
	return token, expiresAt
}

// evictLocked drops every expired session and, if the table is still full,
// the session closest to expiry.
func (sm *SessionManager) evictLocked(now time.Time) {
	var oldest string
	var oldestExp time.Time
	for tok, rec := range sm.sessions {
		if now.After(rec.expiresAt) {
			delete(sm.sessions, tok)
			continue
		}
		if oldest == "" || rec.expiresAt.Before(oldestExp) {
			oldest, oldestExp = tok, rec.expiresAt
		}
	}
	if len(sm.sessions) >= maxSessions && oldest != "" {
		delete(sm.sessions, oldest)
	}
}

// Validate checks a session bearer token and returns its Principal.
func (sm *SessionManager) Validate(token string) (*Principal, bool) {
	sm.mu.RLock()
	rec, ok := sm.sessions[token]
	sm.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if sm.now().UTC().After(rec.expiresAt) {
		sm.mu.Lock()
		delete(sm.sessions, token)
		sm.mu.Unlock()
		return nil, false
	}
	return rec.principal, true
}

// RevokeAll invalidates every issued session token (e.g. when the library PIN
// is set, changed, or cleared).
func (sm *SessionManager) RevokeAll() {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	clear(sm.sessions)
	clear(sm.refresh)
	sm.saveLocked()
	sm.mu.Unlock()
}

// maxRefreshTokens caps live renewal credentials, like maxSessions.
const maxRefreshTokens = 1024

// IssueRefresh creates a renewal credential for p.
func (sm *SessionManager) IssueRefresh(p *Principal) (token string, expiresAt time.Time) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	token = "rtk_" + hex.EncodeToString(b)
	now := sm.now().UTC()
	expiresAt = now.Add(sm.refTTL)
	sm.mu.Lock()
	if len(sm.refresh) >= maxRefreshTokens {
		var oldest string
		var oldestExp time.Time
		for tok, rec := range sm.refresh {
			if now.After(rec.expiresAt) {
				delete(sm.refresh, tok)
			} else if oldest == "" || rec.expiresAt.Before(oldestExp) {
				oldest, oldestExp = tok, rec.expiresAt
			}
		}
		if len(sm.refresh) >= maxRefreshTokens && oldest != "" {
			delete(sm.refresh, oldest)
		}
	}
	sm.refresh[refreshKey(token)] = refreshRecord{principal: p, expiresAt: expiresAt}
	sm.saveLocked()
	sm.mu.Unlock()
	return token, expiresAt
}

// RedeemRefresh consumes a renewal credential and returns its principal.
// The credential is removed whether or not it was still live.
func (sm *SessionManager) RedeemRefresh(token string) (*Principal, bool) {
	if token == "" {
		return nil, false
	}
	sm.mu.Lock()
	key := refreshKey(token)
	rec, ok := sm.refresh[key]
	delete(sm.refresh, key)
	if ok {
		sm.saveLocked()
	}
	sm.mu.Unlock()
	if !ok || sm.now().UTC().After(rec.expiresAt) {
		return nil, false
	}
	return rec.principal, true
}

// Renewal credentials are keyed by digest everywhere, in memory and on disk,
// so the live map and the file have the same shape.
func refreshKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

type storedFile struct {
	Binding string                   `json:"binding"`
	Tokens  map[string]storedRefresh `json:"tokens"`
}

type storedRefresh struct {
	Subject   string          `json:"subject"`
	Scopes    []Permission    `json:"scopes,omitempty"`
	Libraries map[string]Role `json:"libraries,omitempty"`
	ExpiresAt time.Time       `json:"expiresAt"`
}

// PersistRefreshTo makes renewal credentials survive a restart: it loads any
// live ones from path and writes every later change back (mode 0600, atomic
// rename). A missing or unreadable file starts empty rather than failing.
//
// binding names the access settings the credentials were issued under (a
// digest of the provider and PIN hash). If the stored file was written under
// different settings, as when the PIN changed while the server was stopped,
// it is discarded.
func (sm *SessionManager) PersistRefreshTo(path, binding string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.storePath = path
	sm.binding = binding
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var file storedFile
	if json.Unmarshal(raw, &file) != nil || file.Binding != binding {
		return
	}
	stored := file.Tokens
	now := sm.now().UTC()
	for key, rec := range stored {
		if now.After(rec.ExpiresAt) {
			continue
		}
		p := &Principal{Subject: rec.Subject, Libraries: rec.Libraries, Scopes: map[Permission]bool{}}
		for _, sc := range rec.Scopes {
			p.Scopes[sc] = true
		}
		sm.refresh[key] = refreshRecord{principal: p, expiresAt: rec.ExpiresAt}
	}
}

func (sm *SessionManager) saveLocked() {
	if sm.storePath == "" {
		return
	}
	out := make(map[string]storedRefresh, len(sm.refresh))
	for key, rec := range sm.refresh {
		sr := storedRefresh{Subject: rec.principal.Subject, Libraries: rec.principal.Libraries, ExpiresAt: rec.expiresAt}
		for sc, on := range rec.principal.Scopes {
			if on {
				sr.Scopes = append(sr.Scopes, sc)
			}
		}
		out[key] = sr
	}
	raw, err := json.Marshal(storedFile{Binding: sm.binding, Tokens: out})
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(sm.storePath), ".sessions-*")
	if err != nil {
		return
	}
	name := tmp.Name()
	_, werr := tmp.Write(raw)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Chmod(name, 0o600) != nil || os.Rename(name, sm.storePath) != nil {
		_ = os.Remove(name)
	}
}
