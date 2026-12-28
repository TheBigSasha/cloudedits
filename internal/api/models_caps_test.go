package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/api"
	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/models"
)

func TestCapabilitiesSurfacesSelectedAndInstalledModelsWithoutPaths(t *testing.T) {
	srv, _, _ := newTestServerWithStorage(t, api.StorageOptions{})
	dataDir := t.TempDir()
	weights := []byte("caps-model-bytes")
	sum := sha256.Sum256(weights)
	digest := hex.EncodeToString(sum[:])

	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(weights)
	}))
	defer ws.Close()

	spec, _ := models.Lookup("depth-anything-v2-base")
	if _, err := models.Install(t.Context(), spec, models.InstallOptions{
		ModelsDir:      models.ResolveModelsDir(dataDir, ""),
		SourceOverride: &models.ModelSource{URL: ws.URL + "/m.onnx", SHA256: digest},
	}); err != nil {
		t.Fatalf("install model: %v", err)
	}

	mcfg := &config.ModelsConfig{
		Tasks: map[string]config.TaskModelConfig{
			"depth":   {Model: "depth-anything-v2-base", Backend: "local"},
			"denoise": {Model: "drunet-gat-base", Backend: "local"},
		},
	}
	srv.SetStorage(api.StorageOptions{
		DataDir: dataDir,
		Models:  mcfg,
	})

	rec := doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /capabilities = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, dataDir) {
		t.Fatalf("GET /capabilities leaked local dataDir: %s", body)
	}

	var doc struct {
		Caps struct {
			Inference struct {
				Tasks map[string]struct {
					SelectedModel   string   `json:"selectedModel"`
					Backend         string   `json:"backend"`
					InstalledModels []string `json:"installedModels"`
				} `json:"tasks"`
			} `json:"inference"`
		} `json:"caps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	depth := doc.Caps.Inference.Tasks["depth"]
	if depth.SelectedModel != "depth-anything-v2-base" || depth.Backend != "local" || len(depth.InstalledModels) != 1 || depth.InstalledModels[0] != "depth-anything-v2-base" {
		t.Fatalf("unexpected depth caps: %+v", depth)
	}
	denoise := doc.Caps.Inference.Tasks["denoise"]
	if denoise.SelectedModel != "drunet-gat-base" || denoise.Backend != "local" || len(denoise.InstalledModels) != 0 {
		t.Fatalf("unexpected denoise caps: %+v", denoise)
	}
}
