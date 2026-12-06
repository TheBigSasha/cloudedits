package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/auth"
)

func mustHashPIN(t *testing.T, pin string) string {
	t.Helper()
	h, err := auth.HashPIN(pin)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// withProvider returns srv rebuilt with the same options, a loopback Gate and
// the provider spec selects.
func withProvider(t *testing.T, srv *Server, spec auth.ProviderSpec) *Server {
	t.Helper()
	p, err := auth.NewProvider(spec)
	if err != nil {
		t.Fatal(err)
	}
	opts := srv.opts
	opts.Gate = auth.NewGate(auth.PeerIdentity{StaticToken: "tok-123", AllowLoopback: true}, nil, p)
	out, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type capsAuth struct {
	Mode           string   `json:"mode"`
	BearerRequired bool     `json:"bearerRequired"`
	Session        string   `json:"session"`
	Methods        []string `json:"methods"`
	PinRequired    bool     `json:"pinRequired"`
	PIN            *struct {
		MinDigits int `json:"minDigits"`
		MaxDigits int `json:"maxDigits"`
	} `json:"pin"`
}

func readCapsAuth(t *testing.T, srv *Server) capsAuth {
	t.Helper()
	rec := (probe{path: "/capabilities"}).do(srv)
	var doc struct {
		Auth capsAuth `json:"auth"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &doc) != nil {
		t.Fatalf("GET /capabilities: %d %s", rec.Code, rec.Body.String())
	}
	return doc.Auth
}

type exchangeReply struct {
	code          int
	Token         string `json:"token"`
	Error         string `json:"error"`
	AuthMethod    string `json:"authMethod"`
	RetryAfterSec int    `json:"retryAfterSec"`
}

func exchange(t *testing.T, srv http.Handler, remote, body string) exchangeReply {
	t.Helper()
	p := probe{method: http.MethodPost, path: "/auth/session", remote: remote, body: body, ctype: "application/json"}
	if strings.HasPrefix(remote, "127.") {
		p.host = "127.0.0.1:8787"
	}
	rec := p.do(srv)
	var out exchangeReply
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	out.code = rec.Code
	return out
}

// The default provider keeps today's zero-config behavior: the verified peer
// identity alone opens the library, and a session can be exchanged for it.
func TestNoneProviderTrustsPeerIdentity(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	a := readCapsAuth(t, srv)
	if a.Mode != "none" || a.BearerRequired || a.PinRequired || len(a.Methods) != 0 || a.PIN != nil || a.Session != "/auth/session" {
		t.Fatalf("none descriptor: %+v", a)
	}
	if rec := (probe{path: "/assets"}).do(srv); rec.Code != http.StatusOK {
		t.Fatalf("loopback owner without a bearer: %d", rec.Code)
	}
	if r := exchange(t, srv, "127.0.0.1:50000", ""); r.code != http.StatusOK || !strings.HasPrefix(r.Token, "ses_") {
		t.Fatalf("session exchange: %+v", r)
	}
	if r := exchange(t, srv, "203.0.113.7:50000", ""); r.code != http.StatusUnauthorized || r.Token != "" {
		t.Fatalf("network stranger: %+v", r)
	}
}

func TestPINProviderFlow(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	srv = withProvider(t, srv, auth.ProviderSpec{PinHash: mustHashPIN(t, "4242")})

	a := readCapsAuth(t, srv)
	if a.Mode != "pin" || !a.BearerRequired || !a.PinRequired || len(a.Methods) != 1 || a.Methods[0] != "pin" ||
		a.PIN == nil || a.PIN.MinDigits != 4 || a.PIN.MaxDigits != 6 {
		t.Fatalf("pin descriptor: %+v", a)
	}
	if rec := (probe{path: "/assets"}).do(srv); rec.Code != http.StatusUnauthorized {
		t.Fatalf("loopback owner without unlocking: %d, want 401", rec.Code)
	}
	if r := exchange(t, srv, "127.0.0.1:50000", ""); r.code != http.StatusUnauthorized || r.Error != "pin_required" || r.AuthMethod != "pin" {
		t.Fatalf("no PIN: %+v", r)
	}
	if r := exchange(t, srv, "127.0.0.1:50000", `{"pin":"9999"}`); r.code != http.StatusUnauthorized || r.Error != "invalid_pin" {
		t.Fatalf("wrong PIN: %+v", r)
	}
	// The PIN is a second factor: a stranger with the right PIN gets nothing.
	if r := exchange(t, srv, "203.0.113.7:50000", `{"pin":"4242"}`); r.code != http.StatusUnauthorized || r.Token != "" {
		t.Fatalf("network stranger with the PIN: %+v", r)
	}
	r := exchange(t, srv, "127.0.0.1:50000", `{"pin":"4242"}`)
	if r.code != http.StatusOK || !strings.HasPrefix(r.Token, "ses_") {
		t.Fatalf("right PIN: %+v", r)
	}
	if rec := (probe{path: "/assets", headers: map[string]string{"Authorization": "Bearer " + r.Token}}).do(srv); rec.Code != http.StatusOK {
		t.Fatalf("unlocked session: %d", rec.Code)
	}
	// The operator's static token is a full credential and needs no PIN.
	if rec := (probe{path: "/assets", remote: "203.0.113.7:5000", headers: map[string]string{"Authorization": "Bearer tok-123"}}).do(srv); rec.Code != http.StatusOK {
		t.Fatalf("static token: %d", rec.Code)
	}
	// The PIN travels only in the JSON body; the old header is not read.
	hdr := probe{method: http.MethodPost, path: "/auth/session", host: "127.0.0.1:8787", headers: map[string]string{"X-HDRT-Pin": "4242"}}
	if rec := hdr.do(srv); rec.Code != http.StatusUnauthorized {
		t.Fatalf("PIN in a header: %d", rec.Code)
	}
}

// Every guess is counted before it is checked, so a burst of concurrent
// wrong PINs cannot outrun the limiter.
func TestPINBurstIsCounted(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	srv = withProvider(t, srv, auth.ProviderSpec{PinHash: mustHashPIN(t, "4242")})

	const burst = 40
	var wrong, limited atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch r := exchange(t, srv, "127.0.0.1:50000", `{"pin":"0000"}`); r.code {
			case http.StatusUnauthorized:
				wrong.Add(1)
			case http.StatusTooManyRequests:
				limited.Add(1)
				if r.RetryAfterSec < 1 {
					t.Errorf("429 without retryAfterSec: %+v", r)
				}
			default:
				t.Errorf("unexpected reply %+v", r)
			}
		}()
	}
	wg.Wait()
	if wrong.Load() != 5 || limited.Load() != burst-5 {
		t.Fatalf("burst of %d: %d PINs checked, %d limited; want 5 checked", burst, wrong.Load(), limited.Load())
	}
	// Locked out even with the right PIN until the lockout ends.
	if r := exchange(t, srv, "127.0.0.1:50000", `{"pin":"4242"}`); r.code != http.StatusTooManyRequests {
		t.Fatalf("right PIN during lockout: %+v", r)
	}
}

// Changing the provider at runtime (a PIN set, changed or cleared while the
// server runs) revokes every session at once.
func TestProviderSwapRevokesSessions(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	r := exchange(t, srv, "127.0.0.1:50000", "")
	bearer := probe{path: "/assets", remote: "203.0.113.7:5000", headers: map[string]string{"Authorization": "Bearer " + r.Token}}
	if rec := bearer.do(srv); rec.Code != http.StatusOK {
		t.Fatalf("session before swap: %d", rec.Code)
	}
	p, err := auth.NewProvider(auth.ProviderSpec{PinHash: mustHashPIN(t, "4242")})
	if err != nil {
		t.Fatal(err)
	}
	srv.gate.SetProvider(p)
	if rec := bearer.do(srv); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session after swap: %d, want 401", rec.Code)
	}
	if rec := (probe{path: "/assets"}).do(srv); rec.Code != http.StatusUnauthorized {
		t.Fatalf("ambient loopback after swap to pin: %d, want 401", rec.Code)
	}
	if a := readCapsAuth(t, srv); a.Mode != "pin" {
		t.Fatalf("capabilities after swap: %+v", a)
	}
}

// --require-token advertises bearerRequired under the none provider, so a
// client knows bare thumbnail URLs will 401.
func TestRequireTokenAdvertisesBearerRequired(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	opts := srv.opts
	opts.Gate = auth.NewGate(auth.PeerIdentity{StaticToken: "tok-123", RequireToken: true, AllowLoopback: true}, nil, nil)
	tok, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if a := readCapsAuth(t, tok); a.Mode != "none" || !a.BearerRequired {
		t.Fatalf("require-token descriptor: %+v", a)
	}
}
