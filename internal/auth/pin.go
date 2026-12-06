package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	pinHashPrefix  = "pinv1$"
	pinSaltBytes   = 16
	pinKeyBytes    = 32
	pinPBKDF2Iters = 100_000
	pinMinDigits   = 4
	pinMaxDigits   = 6

	// Per client (remote address): pinClientFailures wrong PINs within
	// pinClientWindow lock that client out for pinBaseLockout, doubling on
	// every further lockout up to pinMaxLockout. A correct PIN clears it.
	pinClientFailures = 5
	pinClientWindow   = time.Minute
	pinBaseLockout    = time.Minute
	pinMaxLockout     = time.Hour
	// Per client as well: at most pinBudgetFailures wrong PINs within
	// pinBudgetWindow, on top of the lockout ladder. One address is bounded to
	// 2,880 guesses a day; other addresses keep their own budget, so a noisy or
	// hostile peer cannot lock the owner out of their own library.
	pinBudgetFailures = 30
	pinBudgetWindow   = 15 * time.Minute
	// pinMaxTrackedClients bounds the per-client table; beyond it new
	// clients are refused until entries age out.
	pinMaxTrackedClients = 1024
)

// ValidatePIN checks that pin consists of 4 to 6 ASCII digits.
func ValidatePIN(pin string) error {
	if len(pin) < pinMinDigits || len(pin) > pinMaxDigits {
		return fmt.Errorf("PIN must be %d to %d digits", pinMinDigits, pinMaxDigits)
	}
	for i := 0; i < len(pin); i++ {
		if pin[i] < '0' || pin[i] > '9' {
			return errors.New("PIN must contain only digits (0-9)")
		}
	}
	return nil
}

// HashPIN validates a 4-6 digit PIN and returns a salted PBKDF2-HMAC-SHA256
// digest suitable for storing in config.json. A short numeric PIN is
// recoverable offline from its digest whatever the KDF, so the digest must
// stay as private as the config file itself (0600).
func HashPIN(pin string) (string, error) {
	if err := ValidatePIN(pin); err != nil {
		return "", err
	}
	salt := make([]byte, pinSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate PIN salt: %w", err)
	}
	dk, err := pbkdf2.Key(sha256.New, pin, salt, pinPBKDF2Iters, pinKeyBytes)
	if err != nil {
		return "", err
	}
	return pinHashPrefix + hex.EncodeToString(salt) + "$" + hex.EncodeToString(dk), nil
}

// parsePINHash splits a HashPIN digest into salt and derived key.
func parsePINHash(encoded string) (salt, dk []byte, err error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(encoded), pinHashPrefix)
	if !ok {
		return nil, nil, errors.New("library PIN hash has an unknown format")
	}
	saltHex, dkHex, ok := strings.Cut(rest, "$")
	if !ok {
		return nil, nil, errors.New("library PIN hash is malformed")
	}
	salt, err = hex.DecodeString(saltHex)
	if err != nil || len(salt) != pinSaltBytes {
		return nil, nil, errors.New("library PIN hash has an invalid salt")
	}
	dk, err = hex.DecodeString(dkHex)
	if err != nil || len(dk) != pinKeyBytes {
		return nil, nil, errors.New("library PIN hash has an invalid digest")
	}
	return salt, dk, nil
}

// VerifyPIN reports whether pin matches a hash produced by HashPIN.
func VerifyPIN(pin, encoded string) bool {
	salt, want, err := parsePINHash(encoded)
	if err != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pin, salt, pinPBKDF2Iters, pinKeyBytes)
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// pinProvider requires the library PIN on top of a verified peer identity.
// The PIN is a second factor, never the only one: the Gate calls Unlock only
// for callers it has already identified as the owner.
type pinProvider struct {
	hash    string
	limiter *pinLimiter
}

func newPINProvider(hash string) (*pinProvider, error) {
	if strings.TrimSpace(hash) == "" {
		return nil, errors.New(`auth provider "pin" needs a library PIN; set one with "cloudedits pin set"`)
	}
	if _, _, err := parsePINHash(hash); err != nil {
		return nil, err
	}
	return &pinProvider{hash: strings.TrimSpace(hash), limiter: newPINLimiter(time.Now)}, nil
}

func (p *pinProvider) Mode() Mode          { return ModePIN }
func (p *pinProvider) AmbientAccess() bool { return false }

func (p *pinProvider) Describe(d *Descriptor) {
	d.PIN = &PINDescriptor{MinDigits: pinMinDigits, MaxDigits: pinMaxDigits}
	d.Methods = []string{string(ModePIN)}
	d.PinRequired = true
}

// Unlock reads {"pin": "<digits>"} from the request body. Each attempt is
// reserved in the limiter before the PIN is checked, so concurrent guesses
// are all counted, and only a correct PIN refunds the reservation.
func (p *pinProvider) Unlock(r *http.Request, who *Principal) (*Principal, error) {
	var body struct {
		PIN string `json:"pin"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	pin := strings.TrimSpace(body.PIN)
	if pin == "" {
		return nil, &Challenge{Status: http.StatusUnauthorized, Code: "pin_required", Message: "Library PIN required"}
	}
	key := clientKey(r.RemoteAddr)
	if ok, retry := p.limiter.reserve(key); !ok {
		c := &Challenge{Status: http.StatusTooManyRequests, Code: "too_many_attempts", RetryAfter: retry}
		c.Message = fmt.Sprintf("Too many incorrect PIN attempts. Try again in %ds.", c.RetryAfterSeconds())
		return nil, c
	}
	if ValidatePIN(pin) != nil || !VerifyPIN(pin, p.hash) {
		return nil, &Challenge{Status: http.StatusUnauthorized, Code: "invalid_pin", Message: "Incorrect library PIN"}
	}
	p.limiter.succeeded(key)
	return who, nil
}

// clientKey reduces a remote address to its host. The address is the TCP peer
// the server accepted: under --tsnet that is the tailnet peer's own IP (the
// tailscale node authenticated it), on --listen it is the socket peer. It is
// never read from X-Forwarded-For or any other header, which any client can
// set; requests carrying forwarding headers are not trusted callers and cannot
// reach the PIN prompt at all. Behind a local reverse proxy every caller
// shares the proxy's address, so they share one budget, which fails closed.
// It also reduces so reconnecting from a new
// source port does not reset the count.
func clientKey(remoteAddr string) string {
	if h, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr)); err == nil && h != "" {
		return h
	}
	if s := strings.TrimSpace(remoteAddr); s != "" {
		return s
	}
	return "unknown"
}

// pinLimiter counts PIN attempts. An attempt is reserved (counted as a
// failure) before verification and refunded only on success, inside one
// critical section, so there is no window in which parallel guesses go
// uncounted.
type pinLimiter struct {
	mu      sync.Mutex
	now     func() time.Time
	clients map[string]*pinClient
}

type pinClient struct {
	failures    []time.Time
	budget      []time.Time
	lockouts    int
	lockedUntil time.Time
}

func newPINLimiter(now func() time.Time) *pinLimiter {
	return &pinLimiter{now: now, clients: map[string]*pinClient{}}
}

// reserve records an attempt for key, or refuses it with the time to wait.
func (l *pinLimiter) reserve(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.pruneLocked(now)

	c := l.clients[key]
	if c != nil && now.Before(c.lockedUntil) {
		return false, c.lockedUntil.Sub(now)
	}
	if c != nil {
		c.budget = keepAfter(c.budget, now.Add(-pinBudgetWindow))
		if len(c.budget) >= pinBudgetFailures {
			return false, c.budget[0].Add(pinBudgetWindow).Sub(now)
		}
	}
	if c == nil {
		if len(l.clients) >= pinMaxTrackedClients {
			return false, pinClientWindow
		}
		c = &pinClient{}
		l.clients[key] = c
	}
	c.failures = append(keepAfter(c.failures, now.Add(-pinClientWindow)), now)
	c.budget = append(c.budget, now)
	if len(c.failures) >= pinClientFailures {
		c.lockedUntil = now.Add(min(pinBaseLockout<<min(c.lockouts, 6), pinMaxLockout))
		c.lockouts++
		c.failures = nil
	}
	return true, 0
}

// succeeded refunds key's reserved attempt and clears its lockout history.
func (l *pinLimiter) succeeded(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.clients, key)
}

// pruneLocked drops clients with no recent failures whose escalation has
// cooled down (pinMaxLockout after the last lockout ended), keeping the
// table bounded.
func (l *pinLimiter) pruneLocked(now time.Time) {
	for key, c := range l.clients {
		c.failures = keepAfter(c.failures, now.Add(-pinClientWindow))
		c.budget = keepAfter(c.budget, now.Add(-pinBudgetWindow))
		if len(c.failures) == 0 && len(c.budget) == 0 && !now.Before(c.lockedUntil.Add(pinMaxLockout)) {
			delete(l.clients, key)
		}
	}
}

func keepAfter(ts []time.Time, cutoff time.Time) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}
