package setupui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/models"
)

type modelsStubState struct {
	stubState
	hw        models.HardwareInfo
	overrides map[string]models.ModelSource
}

func (m *modelsStubState) DetectHardware(context.Context) models.HardwareInfo { return m.hw }
func (m *modelsStubState) SourceOverrides() map[string]models.ModelSource     { return m.overrides }

func TestSetupUIModelsEndpoints(t *testing.T) {
	dataDir := t.TempDir()
	weights := []byte("fake-onnx-weights-for-setupui-test")
	sum := sha256.Sum256(weights)
	digest := hex.EncodeToString(sum[:])

	weightSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(weights)
	}))
	defer weightSrv.Close()

	st := &modelsStubState{
		stubState: stubState{cfg: config.Default(dataDir)},
		hw:        models.HardwareInfo{OS: "linux", Arch: "amd64", GPUName: "RTX 4070", Backend: "cuda", VRAMMB: 12288, EffectiveVRAMMB: 12288},
	}
	ts := httptest.NewServer(Handler(st))
	defer ts.Close()

	// 1. GET /api/models returns recommendation and leaks no local paths.
	resp, err := http.Get(ts.URL + "/api/models")
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/models status = %d", resp.StatusCode)
	}
	raw, _ := json.Marshal(payload)
	if strings.Contains(string(raw), dataDir) {
		t.Fatalf("GET /api/models leaked local dataDir path: %s", string(raw))
	}
	rec := payload["recommended"].(map[string]any)
	if rec["tier"] != "large" {
		t.Fatalf("recommended.tier = %v, want large", rec["tier"])
	}

	// 2. POST /api/models/selection updates config and calls ConfigChanged.
	selResp, err := http.Post(ts.URL+"/api/models/selection", "application/json", strings.NewReader(`{"task":"depth","model":"depth-anything-v2-base","backend":"local"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = selResp.Body.Close()
	if selResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/models/selection status = %d", selResp.StatusCode)
	}
	if st.cfg.ModelSelection("depth").Model != "depth-anything-v2-base" {
		t.Fatalf("expected depth selection updated, got %+v", st.cfg.ModelSelection("depth"))
	}
	if st.changed != 1 {
		t.Fatalf("ConfigChanged count = %d, want 1", st.changed)
	}

	// 3. POST /api/models/install fails honestly with 409 download-not-configured when unpinned.
	unpinnedResp, err := http.Post(ts.URL+"/api/models/install", "application/json", strings.NewReader(`{"ids":["depth-anything-v2-small"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var errBody map[string]any
	_ = json.NewDecoder(unpinnedResp.Body).Decode(&errBody)
	_ = unpinnedResp.Body.Close()
	if unpinnedResp.StatusCode != http.StatusConflict || errBody["code"] != "download-not-configured" {
		t.Fatalf("unpinned install: status=%d body=%+v", unpinnedResp.StatusCode, errBody)
	}

	// 4. With pinned source override, install succeeds asynchronously and remove cleans up.
	st.overrides = map[string]models.ModelSource{
		"depth-anything-v2-small": {URL: weightSrv.URL + "/model.onnx", SHA256: digest},
	}
	instResp, err := http.Post(ts.URL+"/api/models/install", "application/json", strings.NewReader(`{"ids":["depth-anything-v2-small"]}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = instResp.Body.Close()
	if instResp.StatusCode != http.StatusAccepted {
		t.Fatalf("pinned install status = %d, want 202", instResp.StatusCode)
	}
	deadline := time.Now().Add(3 * time.Second)
	installedOK := false
	for time.Now().Before(deadline) {
		r, err := http.Get(ts.URL + "/api/models")
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Installed []models.InstalledModel `json:"installed"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = r.Body.Close()
		if len(body.Installed) == 1 && body.Installed[0].ID == "depth-anything-v2-small" {
			installedOK = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !installedOK {
		t.Fatalf("expected depth-anything-v2-small to appear in installed list")
	}

	remResp, err := http.Post(ts.URL+"/api/models/remove", "application/json", strings.NewReader(`{"id":"depth-anything-v2-small"}`))
	if err != nil {
		t.Fatal(err)
	}
	var remBody struct {
		Removed   bool                    `json:"removed"`
		Installed []models.InstalledModel `json:"installed"`
	}
	_ = json.NewDecoder(remResp.Body).Decode(&remBody)
	_ = remResp.Body.Close()
	if remResp.StatusCode != http.StatusOK || !remBody.Removed || len(remBody.Installed) != 0 {
		t.Fatalf("remove model: status=%d body=%+v", remResp.StatusCode, remBody)
	}

	// 5. Embedded HTML contains the optional AI Models card hooks.
	page, err := http.Get(ts.URL + "/setup")
	if err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	buf.Grow(4096)
	rawHTML := make([]byte, 0)
	_ = rawHTML
	b := make([]byte, 32*1024)
	for {
		n, rErr := page.Body.Read(b)
		if n > 0 {
			buf.Write(b[:n])
		}
		if rErr != nil {
			break
		}
	}
	_ = page.Body.Close()
	if !strings.Contains(buf.String(), "AI Models (Depth & Denoise)") {
		t.Fatalf("expected setup HTML to include optional AI Models card")
	}
}
