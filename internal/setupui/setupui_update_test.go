package setupui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/config"
)

type stubUpdaterState struct {
	stubState
	ver         string
	updateState UpdateState
	checkCalls  int
	applyCalls  int
}

func (s *stubUpdaterState) Version() string { return s.ver }
func (s *stubUpdaterState) UpdateStatus(_ context.Context) UpdateState {
	out := s.updateState
	out.AutoUpdate = s.cfg.AutoUpdateEnabled()
	return out
}
func (s *stubUpdaterState) CheckUpdate(_ context.Context) (UpdateState, error) {
	s.checkCalls++
	s.updateState.AvailableVersion = "v0.1.13"
	s.updateState.UpdateAvailable = true
	s.updateState.State = "available"
	return s.UpdateStatus(context.Background()), nil
}
func (s *stubUpdaterState) ApplyUpdate(_ context.Context) (UpdateState, error) {
	s.applyCalls++
	s.updateState.UpdateAvailable = false
	s.updateState.State = "applied"
	s.updateState.AppliedVersion = "v0.1.13"
	return s.UpdateStatus(context.Background()), nil
}

func TestSetupUIAutoUpdateAndUpdateEndpoints(t *testing.T) {
	cfg := config.Default(t.TempDir())
	st := &stubUpdaterState{
		stubState: stubState{cfg: cfg},
		ver:       "v0.1.12",
		updateState: UpdateState{
			CurrentVersion: "v0.1.12",
			State:          "idle",
		},
	}
	h := Handler(st)

	// 1. Default AutoUpdate is true and /api/state exposes version & update.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/state", nil)
	req.RemoteAddr = "127.0.0.1:9999"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/state = %d", rec.Code)
	}
	var stateResp struct {
		Version    string      `json:"version"`
		AutoUpdate bool        `json:"autoUpdate"`
		Update     UpdateState `json:"update"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &stateResp); err != nil {
		t.Fatal(err)
	}
	if stateResp.Version != "v0.1.12" || !stateResp.AutoUpdate || stateResp.Update.CurrentVersion != "v0.1.12" {
		t.Fatalf("unexpected initial state: %+v", stateResp)
	}

	// 2. Toggle autoUpdate via POST /api/config.
	patch, _ := json.Marshal(map[string]any{"autoUpdate": false})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/config", bytes.NewReader(patch))
	req.RemoteAddr = "127.0.0.1:9999"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || cfg.AutoUpdateEnabled() {
		t.Fatalf("toggle autoUpdate failed: code=%d enabled=%v", rec.Code, cfg.AutoUpdateEnabled())
	}

	// 3. POST /api/update/check + /api/update/apply.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/update/check", bytes.NewReader([]byte("{}")))
	req.RemoteAddr = "127.0.0.1:9999"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || st.checkCalls != 1 || !strings.Contains(rec.Body.String(), "v0.1.13") {
		t.Fatalf("POST /api/update/check failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/update/apply", bytes.NewReader([]byte("{}")))
	req.RemoteAddr = "127.0.0.1:9999"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || st.applyCalls != 1 || !strings.Contains(rec.Body.String(), `"applied"`) {
		t.Fatalf("POST /api/update/apply failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Embedded Setup UI HTML contains update controls.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1/setup", nil)
	req.RemoteAddr = "127.0.0.1:9999"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	html := rec.Body.String()
	for _, needle := range []string{"/api/update/check", "/api/update/apply", "check-update-btn", "toggle-auto-update-btn"} {
		if !strings.Contains(html, needle) {
			t.Errorf("embedded setup UI missing %q", needle)
		}
	}
}
