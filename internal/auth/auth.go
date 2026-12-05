// Package auth implements the declarative authentication, permission, and
// scope primitives for cloudedits, plus short-lived session bearer tokens.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// AuthPolicy declares whether a route is public, authenticated, or dev-only.
type AuthPolicy int

const (
	// AuthUnset causes fail-closed router validation failure.
	AuthUnset AuthPolicy = iota
	// AuthPublic allows unauthenticated requests (e.g. /capabilities, redirects).
	AuthPublic
	// AuthAuthenticated requires a verified Principal and an explicit Permission.
	AuthAuthenticated
	// AuthDevOnly is strictly permitted only in //go:build dev_apis builds.
	AuthDevOnly
)

func (p AuthPolicy) String() string {
	switch p {
	case AuthPublic:
		return "Public"
	case AuthAuthenticated:
		return "Authenticated"
	case AuthDevOnly:
		return "DevOnly"
	default:
		return "Unset"
	}
}

// Permission enumerates fine-grained capabilities matching GET /capabilities.
type Permission string

const (
	PermNone           Permission = ""
	PermLibraryRead    Permission = "library:read"
	PermAssetRead      Permission = "asset:read"
	PermEditsWrite     Permission = "edits:write"
	PermMediaWrite     Permission = "media:write"
	PermThumbnailWrite Permission = "thumbnail:write"
	PermVariantsWrite  Permission = "variants:write"
	PermHandoffCreate  Permission = "handoff:create"
	PermAdminManage    Permission = "admin:manage"
)

// OwnerPermissions lists all permissions granted to the library owner.
func OwnerPermissions() []Permission {
	return []Permission{
		PermLibraryRead,
		PermAssetRead,
		PermEditsWrite,
		PermMediaWrite,
		PermThumbnailWrite,
		PermVariantsWrite,
		PermHandoffCreate,
		PermAdminManage,
	}
}

// ResourceScope declares the authorization boundary of an endpoint.
type ResourceScope int

const (
	ScopeNone ResourceScope = iota
	ScopeLibrary
	ScopeFolder
	ScopeAsset
)

// Role represents a per-library RBAC grant (extension point for multi-user OIDC).
type Role string

const (
	RoleViewer Role = "viewer"
	RoleEditor Role = "editor"
	RoleAdmin  Role = "admin"
)

// ResourceRef identifies the resource targeted by an HTTP request.
type ResourceRef struct {
	LibraryID string
	FolderID  string
	AssetID   string
}

// Principal is the authenticated caller attached to a request.
type Principal struct {
	Subject   string // "tailnet:<user>" | "token:default" | "loopback:local" | "oidc:<sub>"
	Scopes    map[Permission]bool
	Libraries map[string]Role // nil means owner/all libraries
}

// HasPermission reports whether p holds perm.
func (p *Principal) HasPermission(perm Permission) bool {
	if p == nil {
		return false
	}
	if perm == PermNone {
		return true
	}
	if p.Scopes[perm] {
		return true
	}
	// Align media:write and thumbnail:write cleanly across client versions.
	if perm == PermThumbnailWrite && p.Scopes[PermMediaWrite] {
		return true
	}
	if perm == PermMediaWrite && p.Scopes[PermThumbnailWrite] {
		return true
	}
	return false
}

// OwnerPrincipal creates a full-permission owner principal.
func OwnerPrincipal(subject string) *Principal {
	scopes := make(map[Permission]bool, len(OwnerPermissions()))
	for _, perm := range OwnerPermissions() {
		scopes[perm] = true
	}
	return &Principal{
		Subject:   subject,
		Scopes:    scopes,
		Libraries: nil,
	}
}

// Authenticator extracts and validates a caller's Principal.
type Authenticator interface {
	Authenticate(r *http.Request) (*Principal, error)
}

// Authorizer enforces Permission and ResourceScope checks on a Principal.
type Authorizer interface {
	Authorize(p *Principal, perm Permission, scope ResourceScope, res ResourceRef) error
}

// ErrUnauthorized indicates missing or invalid credentials.
var ErrUnauthorized = errors.New("unauthorized")

// ErrForbidden indicates valid credentials lacking required permission/scope.
var ErrForbidden = errors.New("forbidden")

// DefaultAuthorizer checks Permission membership and optional per-library Role.
type DefaultAuthorizer struct{}

// Authorize verifies p has perm for res.
func (DefaultAuthorizer) Authorize(p *Principal, perm Permission, _ ResourceScope, res ResourceRef) error {
	if p == nil {
		return ErrUnauthorized
	}
	if !p.HasPermission(perm) {
		return fmt.Errorf("%w: missing %s", ErrForbidden, perm)
	}
	if p.Libraries != nil && res.LibraryID != "" {
		if _, ok := p.Libraries[res.LibraryID]; !ok {
			return fmt.Errorf("%w: no grant for library %s", ErrForbidden, res.LibraryID)
		}
	}
	return nil
}

// WhoIsFunc resolves a remote address to a verified Tailnet peer login name
// and whether the peer belongs to the owner account.
type WhoIsFunc func(ctx context.Context, remoteAddr string) (login string, isOwner bool, err error)

// SessionManager issues short-lived tab-scoped session bearer tokens held in
// memory only (never in URLs).
type SessionManager struct {
	mu       sync.RWMutex
	sessions map[string]sessionRecord
	ttl      time.Duration
}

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
		ttl:      ttl,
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
	now := time.Now().UTC()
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
	if time.Now().UTC().After(rec.expiresAt) {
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
	sm.mu.Unlock()
}

// PinAuthenticator is an optional interface implemented by authenticators that
// support an interactive PIN gate for POST /auth/session.
type PinAuthenticator interface {
	HasPIN() bool
	PinHashValue() string
	AuthenticateBase(r *http.Request) (*Principal, error)
}

// CompositeAuthenticator combines session tokens, static bearer tokens,
// optional library PIN gating, Tailnet WhoIs identity, and optional loopback access.
type CompositeAuthenticator struct {
	Sessions      *SessionManager
	StaticToken   string
	RequireToken  bool
	AllowLoopback bool
	WhoIs         WhoIsFunc

	pinMu   sync.RWMutex
	PinHash string
}

// HasPIN reports whether a library PIN is currently configured.
func (a *CompositeAuthenticator) HasPIN() bool {
	return a.PinHashValue() != ""
}

// PinHashValue returns the active salted PIN hash (or empty if disabled).
func (a *CompositeAuthenticator) PinHashValue() string {
	if a == nil {
		return ""
	}
	a.pinMu.RLock()
	h := strings.TrimSpace(a.PinHash)
	a.pinMu.RUnlock()
	return h
}

// SetPinHash updates the active PIN hash and revokes existing session tokens.
func (a *CompositeAuthenticator) SetPinHash(hash string) {
	if a == nil {
		return
	}
	a.pinMu.Lock()
	a.PinHash = strings.TrimSpace(hash)
	a.pinMu.Unlock()
	a.Sessions.RevokeAll()
}

// AuthenticateBase resolves the caller's underlying identity (Bearer token,
// Tailnet WhoIs, or trusted loopback) without enforcing the PIN gate. It is
// used by POST /auth/session to verify network/peer authority before checking
// the library PIN.
func (a *CompositeAuthenticator) AuthenticateBase(r *http.Request) (*Principal, error) {
	// 1. Bearer header: check issued session tokens, then static token.
	if tok := ExtractBearer(r); tok != "" {
		if a.Sessions != nil {
			if p, ok := a.Sessions.Validate(tok); ok {
				return p, nil
			}
		}
		if a.StaticToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(a.StaticToken)) == 1 {
			return OwnerPrincipal("token:default"), nil
		}
	}

	if a.RequireToken {
		return nil, ErrUnauthorized
	}

	// 2. Verified Tailscale WhoIs identity.
	if a.WhoIs != nil {
		login, isOwner, err := a.WhoIs(r.Context(), r.RemoteAddr)
		if err == nil && login != "" && isOwner {
			return OwnerPrincipal("tailnet:" + login), nil
		}
	}

	// 3. Explicit loopback mode (local dev / CLI / single-host setup). Ambient
	// trust is granted only to direct loopback connections addressed to a
	// loopback Host, never to DNS-rebound or reverse-proxied requests.
	if a.AllowLoopback && IsTrustedLoopbackRequest(r) {
		return OwnerPrincipal("loopback:local"), nil
	}

	return nil, ErrUnauthorized
}

// Authenticate resolves the caller Principal or returns ErrUnauthorized.
func (a *CompositeAuthenticator) Authenticate(r *http.Request) (*Principal, error) {
	// 1. Bearer header: check issued session tokens, then static token.
	if tok := ExtractBearer(r); tok != "" {
		if a.Sessions != nil {
			if p, ok := a.Sessions.Validate(tok); ok {
				return p, nil
			}
		}
		if a.StaticToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(a.StaticToken)) == 1 {
			return OwnerPrincipal("token:default"), nil
		}
	}

	// When token mode or a library PIN is enabled, ambient network trust
	// (Tailnet WhoIs / loopback) is not sufficient on its own: callers must
	// first unlock via POST /auth/session (providing the PIN) to obtain a
	// short-lived session bearer token.
	if a.RequireToken || a.HasPIN() {
		return nil, ErrUnauthorized
	}

	// 3. Verified Tailscale WhoIs identity.
	if a.WhoIs != nil {
		login, isOwner, err := a.WhoIs(r.Context(), r.RemoteAddr)
		if err == nil && login != "" && isOwner {
			return OwnerPrincipal("tailnet:" + login), nil
		}
	}

	// 4. Explicit loopback mode (local dev / CLI / single-host setup). Ambient
	// trust is granted only to direct loopback connections addressed to a
	// loopback Host, never to DNS-rebound or reverse-proxied requests.
	if a.AllowLoopback && IsTrustedLoopbackRequest(r) {
		return OwnerPrincipal("loopback:local"), nil
	}

	return nil, ErrUnauthorized
}

// ExtractBearer extracts the token from an Authorization: Bearer <tok> header.
func ExtractBearer(r *http.Request) string {
	hdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(hdr) < 7 || !strings.EqualFold(hdr[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(hdr[7:])
}

// IsLoopbackRemoteAddr reports whether remoteAddr is a loopback IP.
func IsLoopbackRemoteAddr(remoteAddr string) bool {
	if remoteAddr == "" {
		return false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// IsLoopbackHost reports whether hostport (a Host header or URL host, with or
// without a port) names the local machine: a loopback IP literal, "localhost",
// or a "*.localhost" name.
func IsLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// forwardingHeaders are set by reverse proxies. Their presence means the TCP
// peer is a local proxy relaying someone else's request, so the loopback
// source address says nothing about who the caller is.
var forwardingHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-Ip"}

// IsTrustedLoopbackRequest reports whether r may be granted ambient
// local-machine trust. All three must hold:
//   - the TCP peer is a loopback address;
//   - the Host header names the local machine, which defeats DNS rebinding
//     (a hostile site resolving its own name to 127.0.0.1 still sends its own
//     name as Host);
//   - no reverse-proxy forwarding header is present, so a local proxy or
//     tunnel exposing the port does not turn every remote caller into the
//     local owner.
func IsTrustedLoopbackRequest(r *http.Request) bool {
	if r == nil || !IsLoopbackRemoteAddr(r.RemoteAddr) || !IsLoopbackHost(r.Host) {
		return false
	}
	for _, h := range forwardingHeaders {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	return true
}
