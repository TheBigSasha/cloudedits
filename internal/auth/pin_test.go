package auth

import (
	"testing"
	"time"
)

func TestValidatePIN(t *testing.T) {
	for _, valid := range []string{"0000", "1234", "12345", "987654"} {
		if err := ValidatePIN(valid); err != nil {
			t.Fatalf("ValidatePIN(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "123", "1234567", "12a4", " 1234", "1234 "} {
		if err := ValidatePIN(invalid); err == nil {
			t.Fatalf("ValidatePIN(%q) expected error, got nil", invalid)
		}
	}
}

func TestHashAndVerifyPIN(t *testing.T) {
	h1, err := HashPIN("1234")
	if err != nil {
		t.Fatalf("HashPIN: %v", err)
	}
	h2, err := HashPIN("1234")
	if err != nil {
		t.Fatalf("HashPIN second: %v", err)
	}
	if h1 == h2 {
		t.Fatal("expected unique random salt per hash")
	}
	if !VerifyPIN("1234", h1) {
		t.Fatal("expected VerifyPIN to accept matching PIN")
	}
	if VerifyPIN("1235", h1) {
		t.Fatal("expected VerifyPIN to reject wrong PIN")
	}
	if VerifyPIN("1234", "invalid") {
		t.Fatal("expected VerifyPIN to reject malformed hash")
	}
}

func TestPinRateLimiter(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	rl := NewPinRateLimiter()
	rl.now = func() time.Time { return now }

	for i := 0; i < pinMaxFailures; i++ {
		if ok, _ := rl.Allow("100.64.0.2:12345"); !ok {
			t.Fatalf("attempt %d should be allowed", i)
		}
		rl.RecordFailure("100.64.0.2:12345")
	}
	if ok, retry := rl.Allow("100.64.0.2:54321"); ok || retry <= 0 {
		t.Fatalf("expected rate limit after %d failures, got ok=%v retry=%v", pinMaxFailures, ok, retry)
	}
	// Another peer is unaffected.
	if ok, _ := rl.Allow("100.64.0.9:11111"); !ok {
		t.Fatal("expected different peer to remain allowed")
	}
	// Reset clears lockout.
	rl.Reset("100.64.0.2:99999")
	if ok, _ := rl.Allow("100.64.0.2:99999"); !ok {
		t.Fatal("expected allowed after Reset")
	}
}
