package auth

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// WhoIsFunc resolves a remote address to a verified Tailnet peer login name
// and whether the peer belongs to the owner account.
type WhoIsFunc func(ctx context.Context, remoteAddr string) (login string, isOwner bool, err error)

// PeerIdentity configures how the Gate recognizes a caller before any
// provider is consulted: an operator bearer token, a verified Tailscale peer,
// or a direct local-machine connection.
type PeerIdentity struct {
	// StaticToken is the operator's bearer token. It is a full credential:
	// it satisfies every provider.
	StaticToken string
	// RequireToken disables ambient identity (tailnet WhoIs, loopback): only
	// bearer tokens are accepted, and only the static token can open a session.
	RequireToken bool
	// AllowLoopback trusts direct local-machine connections as the owner.
	AllowLoopback bool
	// WhoIs verifies Tailscale peers; nil when not serving over tsnet.
	WhoIs WhoIsFunc
}

// maxExchangeBodyBytes bounds the POST /auth/session body a provider reads.
const maxExchangeBodyBytes = 4096

// Gate is the single authentication point of the API. Every authenticated
// route calls Authenticate, the session exchange route calls Exchange, and
// GET /capabilities calls Describe; nothing else makes an auth decision.
type Gate struct {
	identity PeerIdentity
	sessions *SessionManager

	mu       sync.RWMutex
	provider Provider
}

// NewGate builds a Gate. A nil provider means ModeNone.
func NewGate(identity PeerIdentity, sessions *SessionManager, provider Provider) *Gate {
	if sessions == nil {
		sessions = NewSessionManager(30 * time.Minute)
	}
	if provider == nil {
		provider = noneProvider{}
	}
	return &Gate{identity: identity, sessions: sessions, provider: provider}
}

// Sessions returns the Gate's session table.
func (g *Gate) Sessions() *SessionManager { return g.sessions }

// Provider returns the active provider.
func (g *Gate) Provider() Provider {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.provider
}

// SetProvider replaces the active provider and revokes every session, so a
// PIN that was set, changed or cleared applies to open tabs immediately.
func (g *Gate) SetProvider(p Provider) {
	if p == nil {
		p = noneProvider{}
	}
	g.mu.Lock()
	g.provider = p
	g.mu.Unlock()
	g.sessions.RevokeAll()
}

// acceptsAmbientIdentity reports whether a request carrying no credential
// can call authenticated routes by network position alone.
func (g *Gate) acceptsAmbientIdentity() bool {
	return !g.identity.RequireToken && g.Provider().AmbientAccess()
}

// UsesAmbientIdentity reports whether network position (tailnet identity or
// a local connection) counts for anything: it authenticates API calls under
// the none provider and opens the session exchange under every provider. A
// browser attaches it to requests from any page, so origin enforcement must
// stay on while this holds.
func (g *Gate) UsesAmbientIdentity() bool {
	return !g.identity.RequireToken && (g.identity.WhoIs != nil || g.identity.AllowLoopback)
}

// Authenticate resolves the caller of an authenticated route: a live session
// token, the static token, or (only when the provider allows ambient access)
// the verified peer identity.
func (g *Gate) Authenticate(r *http.Request) (*Principal, error) {
	if p, ok := g.bearer(r); ok {
		return p, nil
	}
	if !g.acceptsAmbientIdentity() {
		return nil, ErrUnauthorized
	}
	if p := g.ambient(r); p != nil {
		return p, nil
	}
	return nil, ErrUnauthorized
}

// Session is a newly issued session token.
type Session struct {
	Token     string
	ExpiresAt time.Time
	Principal *Principal
	// RefreshToken renews the session without the PIN (POST /auth/session
	// with {"refreshToken": ...}); it is single use and replaced on every
	// renewal. Empty for sessions opened with the operator's static token.
	RefreshToken     string
	RefreshExpiresAt time.Time
}

// Exchange handles POST /auth/session. The static token opens a session
// directly. Otherwise the caller must have a verified identity (a live session
// or ambient peer identity) and pass the provider's Unlock. Errors are
// ErrUnauthorized or a *Challenge.
func (g *Gate) Exchange(r *http.Request) (Session, error) {
	if g.isStaticToken(ExtractBearer(r)) {
		return g.issue(OwnerPrincipal("token:default")), nil
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(nil, r.Body, maxExchangeBodyBytes)
	}
	if rt := refreshTokenFrom(r); rt != "" {
		// A renewal needs no peer identity and no PIN: the credential was
		// issued to someone who passed both, and any PIN change revokes it.
		p, ok := g.sessions.RedeemRefresh(rt)
		if !ok {
			return Session{}, ErrUnauthorized
		}
		return g.issueWithRefresh(p), nil
	}
	who, ok := g.session(r)
	if !ok && !g.identity.RequireToken {
		who = g.ambient(r)
	}
	if who == nil {
		return Session{}, ErrUnauthorized
	}
	p, err := g.Provider().Unlock(r, who)
	if err != nil {
		var ch *Challenge
		if errors.As(err, &ch) {
			return Session{}, ch
		}
		return Session{}, ErrUnauthorized
	}
	return g.issueWithRefresh(p), nil
}

func (g *Gate) issueWithRefresh(p *Principal) Session {
	s := g.issue(p)
	s.RefreshToken, s.RefreshExpiresAt = g.sessions.IssueRefresh(p)
	return s
}

// refreshTokenFrom reads {"refreshToken": "rtk_..."} from the body without
// consuming it for the provider: the body is buffered and restored.
func refreshTokenFrom(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	raw, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if err != nil || len(raw) == 0 {
		return ""
	}
	var body struct {
		RefreshToken string `json:"refreshToken"`
	}
	if json.Unmarshal(raw, &body) != nil || !strings.HasPrefix(body.RefreshToken, "rtk_") {
		return ""
	}
	return body.RefreshToken
}

// Describe returns the capabilities auth descriptor.
func (g *Gate) Describe() Descriptor {
	p := g.Provider()
	d := Descriptor{
		Mode:           p.Mode(),
		BearerRequired: g.identity.RequireToken || !p.AmbientAccess(),
		Session:        SessionExchangePath,
		Methods:        []string{},
	}
	p.Describe(&d)
	return d
}

func (g *Gate) issue(p *Principal) Session {
	tok, exp := g.sessions.Issue(p)
	return Session{Token: tok, ExpiresAt: exp, Principal: p}
}

func (g *Gate) isStaticToken(tok string) bool {
	return tok != "" && g.identity.StaticToken != "" &&
		subtle.ConstantTimeCompare([]byte(tok), []byte(g.identity.StaticToken)) == 1
}

// session resolves a live session bearer token.
func (g *Gate) session(r *http.Request) (*Principal, bool) {
	tok := ExtractBearer(r)
	if tok == "" {
		return nil, false
	}
	return g.sessions.Validate(tok)
}

// bearer resolves a live session token or the static token.
func (g *Gate) bearer(r *http.Request) (*Principal, bool) {
	if p, ok := g.session(r); ok {
		return p, true
	}
	if g.isStaticToken(ExtractBearer(r)) {
		return OwnerPrincipal("token:default"), true
	}
	return nil, false
}

// ambient resolves the caller's network identity: a verified tailnet owner,
// or a direct local connection that is neither DNS-rebound nor proxied.
func (g *Gate) ambient(r *http.Request) *Principal {
	if g.identity.WhoIs != nil {
		login, isOwner, err := g.identity.WhoIs(r.Context(), r.RemoteAddr)
		if err == nil && login != "" && isOwner {
			return OwnerPrincipal("tailnet:" + login)
		}
	}
	if g.identity.AllowLoopback && IsTrustedLoopbackRequest(r) {
		return OwnerPrincipal("loopback:local")
	}
	return nil
}
