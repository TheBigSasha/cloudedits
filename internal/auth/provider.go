package auth

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Mode names a library access provider: the gate between a verified peer
// identity (tailnet owner, local machine) and the library API.
type Mode string

const (
	// ModeNone trusts a verified peer identity on its own (the default).
	ModeNone Mode = "none"
	// ModePIN requires a 4-6 digit library PIN on top of the peer identity.
	ModePIN Mode = "pin"
	// ModeOIDC is reserved for OpenID Connect sign-in (Keycloak, WorkOS,
	// generic SSO, passkey-backed identity providers). The configuration and
	// capability shapes are defined in docs/AUTH.md; no OIDC provider is
	// compiled into this build, so selecting it fails at startup.
	ModeOIDC Mode = "oidc"
)

// ErrProviderUnavailable reports a provider mode that is defined but not
// compiled into this build.
var ErrProviderUnavailable = errors.New("auth provider not available in this build")

// Provider is a pluggable library access gate. A Gate owns exactly one.
//
// Providers never register routes and never see a request that has not
// already been through the Gate: the Gate resolves the caller's peer identity,
// and calls Unlock only from POST /auth/session. Every other route asks the
// Gate, which consults AmbientAccess, so a provider cannot be bypassed by a
// handler that forgets to check it.
type Provider interface {
	// Mode names the provider; it is advertised in GET /capabilities.
	Mode() Mode
	// AmbientAccess reports whether a verified peer identity alone may call
	// authenticated routes. When false, callers must hold a session token
	// issued by POST /auth/session (or the operator's static bearer token).
	AmbientAccess() bool
	// Unlock runs the provider's challenge for POST /auth/session. who is the
	// caller's verified peer identity (never nil). It returns the principal to
	// bind the new session to, or a *Challenge describing what the client
	// must send next. The request body is already bounded by the Gate.
	Unlock(r *http.Request, who *Principal) (*Principal, error)
	// Describe fills the provider-specific part of the capabilities auth
	// descriptor. It must not reveal secrets.
	Describe(d *Descriptor)
}

// Descriptor is the "auth" object of GET /capabilities.
type Descriptor struct {
	// Mode is the active provider ("none", "pin", "oidc").
	Mode Mode `json:"mode"`
	// BearerRequired is true when a request without an Authorization bearer
	// is refused (a non-none provider or --require-token). Clients must then
	// fetch every protected URL, thumbnails included, with the session bearer.
	BearerRequired bool `json:"bearerRequired"`
	// Session is the path of the session exchange endpoint.
	Session string `json:"session"`
	// PIN carries the PIN format when Mode is "pin".
	PIN *PINDescriptor `json:"pin,omitempty"`
	// Methods and PinRequired are the pre-provider shape, kept for clients
	// that predate Mode. Methods lists the interactive challenge ("pin") or is
	// empty; PinRequired is Mode == "pin".
	Methods     []string `json:"methods"`
	PinRequired bool     `json:"pinRequired"`
}

// PINDescriptor advertises the accepted PIN format.
type PINDescriptor struct {
	MinDigits int `json:"minDigits"`
	MaxDigits int `json:"maxDigits"`
}

// SessionExchangePath is the only route that issues session tokens.
const SessionExchangePath = "/auth/session"

// Challenge is a provider's answer to a POST /auth/session that cannot be
// granted yet. It is serialized as {"error": Code, "message": Message,
// "authMethod": <mode>, "retryAfterSec": n}.
type Challenge struct {
	Status     int
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (c *Challenge) Error() string { return c.Code + ": " + c.Message }

// RetryAfterSeconds rounds RetryAfter up to whole seconds (0 when unset).
func (c *Challenge) RetryAfterSeconds() int {
	if c.RetryAfter <= 0 {
		return 0
	}
	return int((c.RetryAfter + time.Second - 1) / time.Second)
}

// OIDCConfig is the reserved configuration shape for an OpenID Connect
// provider. It is validated so a misconfiguration is reported precisely, but
// no OIDC provider is compiled into this build.
type OIDCConfig struct {
	// Issuer is the OpenID Provider issuer URL (https), e.g. a Keycloak realm
	// or a WorkOS AuthKit domain.
	Issuer string `json:"issuer"`
	// ClientID is the public client registered for the hdr.toys editor
	// (authorization code + PKCE; no client secret is stored here).
	ClientID string `json:"clientId"`
	// Scopes requested in addition to "openid".
	Scopes []string `json:"scopes,omitempty"`
	// AllowedSubjects restricts sign-in to these subject identifiers or
	// verified email addresses. Empty refuses everyone.
	AllowedSubjects []string `json:"allowedSubjects,omitempty"`
}

// Validate checks the reserved OIDC configuration shape.
func (c *OIDCConfig) Validate() error {
	if c == nil {
		return errors.New("oidc: missing \"oidc\" configuration object")
	}
	u, err := url.Parse(strings.TrimSpace(c.Issuer))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("oidc: issuer %q must be an absolute https URL without query or fragment", c.Issuer)
	}
	if strings.TrimSpace(c.ClientID) == "" {
		return errors.New("oidc: clientId is required")
	}
	if len(c.AllowedSubjects) == 0 {
		return errors.New("oidc: allowedSubjects is required (an empty list would refuse everyone)")
	}
	return nil
}

// ProviderSpec is the persisted provider configuration.
type ProviderSpec struct {
	// Mode selects the provider. Empty derives it: "pin" when PinHash is
	// set, otherwise "none".
	Mode Mode
	// PinHash is the stored HashPIN digest for ModePIN.
	PinHash string
	// OIDC is the reserved configuration for ModeOIDC.
	OIDC *OIDCConfig
}

// EffectiveMode resolves an empty Mode from the rest of the spec.
func (s ProviderSpec) EffectiveMode() Mode {
	m := Mode(strings.ToLower(strings.TrimSpace(string(s.Mode))))
	if m != "" {
		return m
	}
	if strings.TrimSpace(s.PinHash) != "" {
		return ModePIN
	}
	return ModeNone
}

// AvailableModes lists the provider modes compiled into this build.
func AvailableModes() []Mode { return []Mode{ModeNone, ModePIN} }

// NewProvider builds the provider a spec selects. It fails closed: an unknown
// mode, a reserved mode with no compiled-in implementation, or a mode whose
// required settings are missing is an error, never a silent fallback to none.
func NewProvider(spec ProviderSpec) (Provider, error) {
	switch mode := spec.EffectiveMode(); mode {
	case ModeNone:
		if strings.TrimSpace(spec.PinHash) != "" {
			return nil, errors.New(`auth provider "none" conflicts with a configured library PIN; clear the PIN or select "pin"`)
		}
		return noneProvider{}, nil
	case ModePIN:
		return newPINProvider(spec.PinHash)
	case ModeOIDC:
		if err := spec.OIDC.Validate(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %q (available: %s)", ErrProviderUnavailable, mode, modeList(AvailableModes()))
	default:
		return nil, fmt.Errorf("unknown auth provider %q (available: %s)", mode, modeList(AvailableModes()))
	}
}

func modeList(modes []Mode) string {
	parts := make([]string, len(modes))
	for i, m := range modes {
		parts[i] = string(m)
	}
	return strings.Join(parts, ", ")
}

// noneProvider trusts the verified peer identity: the zero-config default.
type noneProvider struct{}

func (noneProvider) Mode() Mode          { return ModeNone }
func (noneProvider) AmbientAccess() bool { return true }
func (noneProvider) Unlock(_ *http.Request, who *Principal) (*Principal, error) {
	return who, nil
}
func (noneProvider) Describe(*Descriptor) {}
