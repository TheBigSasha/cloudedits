// Package auth implements the declarative authentication, permission, and
// scope primitives for cloudedits, plus short-lived session bearer tokens.
package auth

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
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
	// AuthSessionExchange marks the single session-exchange route
	// (POST /auth/session). The route middleware runs Gate.Exchange in front
	// of it; its handler only serializes the issued session.
	AuthSessionExchange
)

func (p AuthPolicy) String() string {
	switch p {
	case AuthPublic:
		return "Public"
	case AuthAuthenticated:
		return "Authenticated"
	case AuthDevOnly:
		return "DevOnly"
	case AuthSessionExchange:
		return "SessionExchange"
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
