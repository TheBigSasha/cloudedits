package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/auth"
	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

func newPINTestServer(t *testing.T, pin string) *Server {
	t.Helper()
	tmp := t.TempDir()
	idx, err := index.Open(filepath.Join(tmp, "index.db"), "", []config.FolderConfig{}, sidecar.NewStore())
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	hash, err := auth.HashPIN(pin)
	if err != nil {
		t.Fatalf("HashPIN: %v", err)
	}
	sessions := auth.NewSessionManager(30 * time.Minute)
	authenticator := &auth.CompositeAuthenticator{
		Sessions:      sessions,
		AllowLoopback: true,
		PinHash:       hash,
	}
	srv, err := New(Options{
		Index:    idx,
		Auth:     authenticator,
		Sessions: sessions,
	})
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	return srv
}

func TestPINAuthFlow(t *testing.T) {
	srv := newPINTestServer(t, "4242")

	// 1. /capabilities advertises auth.pinRequired = true and methods = ["pin"].
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/capabilities", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /capabilities status=%d body=%s", rec.Code, rec.Body.String())
	}
	var caps struct {
		Auth struct {
			Methods     []string `json:"methods"`
			PinRequired bool     `json:"pinRequired"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if !caps.Auth.PinRequired || len(caps.Auth.Methods) != 1 || caps.Auth.Methods[0] != "pin" {
		t.Fatalf("unexpected auth capabilities: %+v", caps.Auth)
	}

	// 2. Protected route without session bearer is rejected even on loopback.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/assets", nil)
	req.RemoteAddr = "127.0.0.1:50001"
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /assets without PIN unlock status=%d want 401", rec.Code)
	}

	// 3. POST /auth/session without PIN returns 401 pin_required.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/auth/session", nil)
	req.RemoteAddr = "127.0.0.1:50002"
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /auth/session empty status=%d want 401", rec.Code)
	}
	var errBody map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody["error"] != "pin_required" {
		t.Fatalf("expected error=pin_required, got %v", errBody)
	}

	// 4. POST /auth/session with wrong PIN returns 401 invalid_pin.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/auth/session", bytes.NewBufferString(`{"pin":"9999"}`))
	req.RemoteAddr = "127.0.0.1:50003"
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /auth/session wrong PIN status=%d want 401", rec.Code)
	}
	errBody = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody["error"] != "invalid_pin" {
		t.Fatalf("expected error=invalid_pin, got %v", errBody)
	}

	// 5. POST /auth/session with correct PIN returns 200 + session bearer token.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/auth/session", bytes.NewBufferString(`{"pin":"4242"}`))
	req.RemoteAddr = "127.0.0.1:50004"
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /auth/session valid PIN status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sess struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil || sess.Token == "" {
		t.Fatalf("expected session token, got %q err=%v", rec.Body.String(), err)
	}

	// 6. Protected route with issued session bearer succeeds.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/assets", nil)
	req.RemoteAddr = "127.0.0.1:50005"
	req.Header.Set("Authorization", "Bearer "+sess.Token)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /assets with session token status=%d body=%s", rec.Code, rec.Body.String())
	}
}
