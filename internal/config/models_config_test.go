package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelsConfigBackwardsCompat(t *testing.T) {
	dir := t.TempDir()
	legacy := []byte(`{"libraryId":"lib-1","libraryName":"Legacy","hostname":"library","authMode":"tailnet","folders":[]}` + "\n")
	if err := os.WriteFile(ConfigPath(dir), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load legacy config: %v", err)
	}
	if cfg.Models != nil {
		t.Fatalf("expected nil Models for legacy config, got %+v", cfg.Models)
	}
	if want := filepath.Join(dir, "models"); cfg.EffectiveModelsDir() != want {
		t.Fatalf("EffectiveModelsDir = %q, want %q", cfg.EffectiveModelsDir(), want)
	}
	if err := Save(cfg); err != nil {
		t.Fatalf("Save legacy config: %v", err)
	}
	raw, err := os.ReadFile(ConfigPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"models"`) {
		t.Fatalf("expected models block omitted when unset, got: %s", string(raw))
	}

	cfg.SetModelSelection("depth", "depth-anything-v2-base", "local")
	cfg.SetModelSelection("denoise", "drunet-gat-base", "local")
	if err := Save(cfg); err != nil {
		t.Fatalf("Save config with models: %v", err)
	}
	reloaded, err := Load(dir)
	if err != nil {
		t.Fatalf("Reload config with models: %v", err)
	}
	if got := reloaded.ModelSelection("depth"); got.Model != "depth-anything-v2-base" || got.Backend != "local" {
		t.Fatalf("depth selection = %+v", got)
	}
	if got := reloaded.ModelSelection("denoise"); got.Model != "drunet-gat-base" || got.Backend != "local" {
		t.Fatalf("denoise selection = %+v", got)
	}
	var doc map[string]any
	raw2, err := os.ReadFile(ConfigPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw2, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["models"]; !ok {
		t.Fatalf("expected models field persisted in config.json: %+v", doc)
	}
}
