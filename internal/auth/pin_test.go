package auth

import (
	"strings"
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

// A hash written by the original hand-rolled PBKDF2 must keep verifying
// after the switch to crypto/pbkdf2, or every stored PIN would stop working.
func TestLegacyPINHashStillVerifies(t *testing.T) {
	const legacy = "pinv1$30313233343536373839616263646566$192a941d12104acf3ed2287cfe88b5bb9a27cd6726b0477ca5e0be6e53c4e90b"
	if !VerifyPIN("2468", legacy) || VerifyPIN("2469", legacy) {
		t.Fatal("legacy pinv1 hash no longer verifies")
	}
}

func TestPINLimiterEscalatesAndBoundsGlobally(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	l := newPINLimiter(func() time.Time { return now })

	for i := 0; i < pinClientFailures; i++ {
		if ok, _ := l.reserve("192.0.2.2"); !ok {
			t.Fatalf("attempt %d refused", i)
		}
	}
	if ok, retry := l.reserve("192.0.2.2"); ok || retry != pinBaseLockout {
		t.Fatalf("first lockout: ok=%v retry=%v want %v", ok, retry, pinBaseLockout)
	}
	if ok, _ := l.reserve("203.0.113.9"); !ok {
		t.Fatal("another client was locked out")
	}

	// The second lockout doubles.
	now = now.Add(pinBaseLockout)
	for i := 0; i < pinClientFailures; i++ {
		if ok, _ := l.reserve("192.0.2.2"); !ok {
			t.Fatalf("after first lockout, attempt %d refused", i)
		}
	}
	if ok, retry := l.reserve("192.0.2.2"); ok || retry != 2*pinBaseLockout {
		t.Fatalf("second lockout: ok=%v retry=%v want %v", ok, retry, 2*pinBaseLockout)
	}

	// A correct PIN clears the client's history.
	l.succeeded("192.0.2.2")
	if ok, _ := l.reserve("192.0.2.2"); !ok {
		t.Fatal("client still locked after a correct PIN")
	}

}

// The wrong-attempt budget belongs to each address: one client spending its
// budget must not stop another from entering the PIN.
func TestPINBudgetIsPerAddress(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	l := newPINLimiter(func() time.Time { return now })
	for i := 0; i < pinBudgetFailures; i++ {
		l.reserve("192.0.2.2")
		// Spread over time so the lockout ladder never trips; only the budget can.
		now = now.Add(pinClientWindow/pinClientFailures + time.Second)
		l.clients["192.0.2.2"].lockedUntil = time.Time{}
	}
	if ok, retry := l.reserve("192.0.2.2"); ok || retry <= 0 || retry > pinBudgetWindow {
		t.Fatalf("budget not enforced for the spending client: ok=%v retry=%v", ok, retry)
	}
	if ok, _ := l.reserve("203.0.113.9"); !ok {
		t.Fatal("another address was refused because of 192.0.2.2's budget")
	}
}

func TestNewProviderRegistry(t *testing.T) {
	hash, err := HashPIN("4242")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		spec    ProviderSpec
		mode    Mode
		wantErr string
	}{
		"empty is none":         {spec: ProviderSpec{}, mode: ModeNone},
		"pin hash derives pin":  {spec: ProviderSpec{PinHash: hash}, mode: ModePIN},
		"explicit pin":          {spec: ProviderSpec{Mode: "PIN", PinHash: hash}, mode: ModePIN},
		"pin without hash":      {spec: ProviderSpec{Mode: ModePIN}, wantErr: "needs a library PIN"},
		"pin with garbage hash": {spec: ProviderSpec{PinHash: "plaintext-1234"}, wantErr: "unknown format"},
		"none with a pin":       {spec: ProviderSpec{Mode: ModeNone, PinHash: hash}, wantErr: "conflicts"},
		"oidc without config":   {spec: ProviderSpec{Mode: ModeOIDC}, wantErr: "missing"},
		"oidc with http issuer": {spec: ProviderSpec{Mode: ModeOIDC, OIDC: &OIDCConfig{Issuer: "http://idp.example", ClientID: "c", AllowedSubjects: []string{"a"}}}, wantErr: "https"},
		"oidc valid, not built": {spec: ProviderSpec{Mode: ModeOIDC, OIDC: &OIDCConfig{Issuer: "https://idp.example/realms/home", ClientID: "hdrtoys", AllowedSubjects: []string{"me@example.com"}}}, wantErr: "not available in this build"},
		"unknown mode":          {spec: ProviderSpec{Mode: "saml"}, wantErr: "unknown auth provider \"saml\" (available: none, pin)"},
	} {
		p, err := NewProvider(tc.spec)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err=%v, want it to mention %q", name, err, tc.wantErr)
			}
			continue
		}
		if err != nil || p.Mode() != tc.mode {
			t.Errorf("%s: got %v, %v; want mode %q", name, p, err, tc.mode)
		}
	}
}
