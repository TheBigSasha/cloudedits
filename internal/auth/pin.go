package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	pinHashPrefix     = "pinv1$"
	pinSaltBytes      = 16
	pinKeyBytes       = 32
	pinPBKDF2Iters    = 100_000
	pinMinDigits      = 4
	pinMaxDigits      = 6
	pinMaxFailures    = 5
	pinLockoutWindow  = 60 * time.Second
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
// digest suitable for storing in config.json.
func HashPIN(pin string) (string, error) {
	if err := ValidatePIN(pin); err != nil {
		return "", err
	}
	salt := make([]byte, pinSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate PIN salt: %w", err)
	}
	dk := pbkdf2SHA256([]byte(pin), salt, pinPBKDF2Iters, pinKeyBytes)
	return pinHashPrefix + hex.EncodeToString(salt) + "$" + hex.EncodeToString(dk), nil
}

// VerifyPIN reports whether pin matches a hash produced by HashPIN.
func VerifyPIN(pin, encoded string) bool {
	if !strings.HasPrefix(encoded, pinHashPrefix) {
		return false
	}
	rest := strings.TrimPrefix(encoded, pinHashPrefix)
	saltHex, dkHex, ok := strings.Cut(rest, "$")
	if !ok || saltHex == "" || dkHex == "" {
		return false
	}
	salt, err := hex.DecodeString(saltHex)
	if err != nil || len(salt) != pinSaltBytes {
		return false
	}
	want, err := hex.DecodeString(dkHex)
	if err != nil || len(want) != pinKeyBytes {
		return false
	}
	got := pbkdf2SHA256([]byte(pin), salt, pinPBKDF2Iters, pinKeyBytes)
	return subtle.ConstantTimeCompare(got, want) == 1
}

// pbkdf2SHA256 implements RFC 2898 PBKDF2 with HMAC-SHA256 using only stdlib.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	hashLen := sha256.Size
	numBlocks := (keyLen + hashLen - 1) / hashLen
	out := make([]byte, 0, numBlocks*hashLen)
	var blockBuf [4]byte
	for block := 1; block <= numBlocks; block++ {
		blockBuf[0] = byte(block >> 24)
		blockBuf[1] = byte(block >> 16)
		blockBuf[2] = byte(block >> 8)
		blockBuf[3] = byte(block)

		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		mac.Write(blockBuf[:])
		u := mac.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)

		for i := 1; i < iter; i++ {
			mac.Reset()
			mac.Write(u)
			u = mac.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

// PinRateLimiter throttles failed PIN attempts per remote host so a 4-6 digit
// PIN cannot be brute-forced over the network.
type PinRateLimiter struct {
	mu       sync.Mutex
	attempts map[string][]time.Time
	now      func() time.Time
}

// NewPinRateLimiter returns a rate limiter for PIN verification.
func NewPinRateLimiter() *PinRateLimiter {
	return &PinRateLimiter{
		attempts: map[string][]time.Time{},
		now:      time.Now,
	}
}

func normalizeRateLimitKey(remoteAddr string) string {
	if h, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr)); err == nil && h != "" {
		return h
	}
	if s := strings.TrimSpace(remoteAddr); s != "" {
		return s
	}
	return "unknown"
}

// Allow reports whether remoteAddr may attempt PIN verification, or returns
// the remaining cooldown duration when rate-limited.
func (l *PinRateLimiter) Allow(remoteAddr string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	key := normalizeRateLimitKey(remoteAddr)
	now := l.now()
	cutoff := now.Add(-pinLockoutWindow)

	l.mu.Lock()
	defer l.mu.Unlock()
	kept := pruneTimes(l.attempts[key], cutoff)
	if len(kept) == 0 {
		delete(l.attempts, key)
		return true, 0
	}
	l.attempts[key] = kept
	if len(kept) >= pinMaxFailures {
		retryAfter := kept[0].Add(pinLockoutWindow).Sub(now)
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		return false, retryAfter
	}
	return true, 0
}

// RecordFailure records a failed PIN attempt for remoteAddr.
func (l *PinRateLimiter) RecordFailure(remoteAddr string) {
	if l == nil {
		return
	}
	key := normalizeRateLimitKey(remoteAddr)
	now := l.now()
	cutoff := now.Add(-pinLockoutWindow)

	l.mu.Lock()
	defer l.mu.Unlock()
	kept := pruneTimes(l.attempts[key], cutoff)
	l.attempts[key] = append(kept, now)
}

// Reset clears failure history for remoteAddr after a successful unlock.
func (l *PinRateLimiter) Reset(remoteAddr string) {
	if l == nil {
		return
	}
	key := normalizeRateLimitKey(remoteAddr)
	l.mu.Lock()
	delete(l.attempts, key)
	l.mu.Unlock()
}

func pruneTimes(ts []time.Time, cutoff time.Time) []time.Time {
	if len(ts) == 0 {
		return nil
	}
	out := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}
