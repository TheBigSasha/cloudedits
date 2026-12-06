package main

import (
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/auth"
	"github.com/thebigsasha/cloudedits/internal/config"
)

// A PIN set or cleared in config.json (by the wizard or "cloudedits pin")
// reaches a running server without a restart, signs out open sessions, and
// an unusable provider never replaces a working one.
func TestGateReloaderAppliesPINChanges(t *testing.T) {
	cfg := config.Default(t.TempDir())
	sessions := auth.NewSessionManager(time.Hour)
	gate := auth.NewGate(auth.PeerIdentity{AllowLoopback: true}, sessions, nil)
	apply := gateReloader(gate, cfg)

	tok, _ := sessions.Issue(auth.OwnerPrincipal("loopback:local"))
	same := *cfg
	apply(&same)
	if _, ok := sessions.Validate(tok); !ok || gate.Provider().Mode() != auth.ModeNone {
		t.Fatal("an unchanged config swapped the provider or revoked sessions")
	}

	withPIN := *cfg
	if err := withPIN.SetPIN("4242"); err != nil {
		t.Fatal(err)
	}
	apply(&withPIN)
	if gate.Provider().Mode() != auth.ModePIN {
		t.Fatalf("provider after setting a PIN: %q", gate.Provider().Mode())
	}
	if _, ok := sessions.Validate(tok); ok {
		t.Fatal("setting a PIN left an open session valid")
	}

	broken := withPIN
	broken.AuthProvider = "oidc"
	apply(&broken)
	if gate.Provider().Mode() != auth.ModePIN {
		t.Fatalf("an unusable provider replaced pin: %q", gate.Provider().Mode())
	}

	cleared := withPIN
	_ = cleared.SetPIN("")
	apply(&cleared)
	if gate.Provider().Mode() != auth.ModeNone {
		t.Fatalf("provider after clearing the PIN: %q", gate.Provider().Mode())
	}
}
