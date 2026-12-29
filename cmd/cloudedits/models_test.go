package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/config"
)

func TestCLIModelsCommandsAndDoctor(t *testing.T) {
	dataDir := t.TempDir()
	weights := []byte("cli-model-weights")
	sum := sha256.Sum256(weights)
	digest := hex.EncodeToString(sum[:])

	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(weights)
	}))
	defer ws.Close()

	manifestFile := filepath.Join(t.TempDir(), "manifest.json")
	manifestJSON, _ := json.Marshal(map[string]any{
		"models": map[string]any{
			"depth-anything-v2-small": map[string]any{
				"url":    ws.URL + "/depth.onnx",
				"sha256": digest,
			},
		},
	})
	if err := os.WriteFile(manifestFile, manifestJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	// Unpinned install returns exitActionRequired (3).
	if code := cmdModels([]string{"install", "--data-dir", dataDir, "depth-anything-v2-small"}); code != exitActionRequired {
		t.Fatalf("unpinned install exit = %d, want %d", code, exitActionRequired)
	}

	// Manifest-pinned install succeeds and persists selection in config.json.
	if code := cmdModels([]string{"install", "--data-dir", dataDir, "--manifest", manifestFile, "depth-anything-v2-small"}); code != exitOK {
		t.Fatalf("pinned install exit = %d, want 0", code)
	}
	cfg, err := config.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ModelSelection("depth").Model; got != "depth-anything-v2-small" {
		t.Fatalf("config depth model = %q, want depth-anything-v2-small", got)
	}

	// Doctor reports optional models check as ok.
	chk := doctorModelsCheck(context.Background(), cfg)
	if chk.Name != "models" || chk.Status != "ok" || !strings.Contains(chk.Detail, "depth-anything-v2-small (installed)") {
		t.Fatalf("unexpected doctor models check: %+v", chk)
	}

	// list & recommend succeed.
	if code := cmdModels([]string{"list", "--data-dir", dataDir, "--json"}); code != exitOK {
		t.Fatalf("models list exit = %d", code)
	}
	if code := cmdModels([]string{"recommend", "--data-dir", dataDir, "--json"}); code != exitOK {
		t.Fatalf("models recommend exit = %d", code)
	}

	// remove deletes installed model.
	if code := cmdModels([]string{"remove", "--data-dir", dataDir, "depth-anything-v2-small"}); code != exitOK {
		t.Fatalf("models remove exit = %d", code)
	}
	chkAfter := doctorModelsCheck(context.Background(), cfg)
	if !strings.Contains(chkAfter.Detail, "depth-anything-v2-small (not installed)") {
		t.Fatalf("expected model uninstalled after remove, got: %+v", chkAfter)
	}
}
