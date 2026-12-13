package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetImportAndExportDir(t *testing.T) {
	dataDir := t.TempDir()
	photos := filepath.Join(t.TempDir(), "photos")
	nested := filepath.Join(photos, "tethered")
	separate := filepath.Join(t.TempDir(), "imports")
	exports := filepath.Join(t.TempDir(), "exports")
	for _, d := range []string{photos, nested, separate} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := Default(dataDir)
	if _, err := cfg.AddFolder(photos, "Photos"); err != nil {
		t.Fatal(err)
	}
	// Nested import dir reuses existing parent folder without adding a duplicate folder.
	if err := cfg.SetImportDir(nested); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Folders) != 1 || cfg.ImportDir != nested {
		t.Fatalf("nested importDir: folders=%d importDir=%q", len(cfg.Folders), cfg.ImportDir)
	}
	// Separate import dir automatically adds itself to Folders so imports are indexed.
	if err := cfg.SetImportDir(separate); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Folders) != 2 || cfg.ImportDir != separate {
		t.Fatalf("separate importDir: folders=%d importDir=%q", len(cfg.Folders), cfg.ImportDir)
	}
	// Export dir may not exist yet (created lazily on export) and persists cleanly.
	if err := cfg.SetExportDir(exports); err != nil {
		t.Fatal(err)
	}
	cfg.ExportCommand = []string{"node", "/opt/runner.mjs"}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ImportDir != separate || loaded.ExportDir != exports || len(loaded.ExportCommand) != 2 {
		t.Fatalf("roundtrip mismatch: importDir=%q exportDir=%q exportCmd=%v", loaded.ImportDir, loaded.ExportDir, loaded.ExportCommand)
	}
	// Empty clears both.
	if err := loaded.SetImportDir(""); err != nil || loaded.ImportDir != "" {
		t.Fatalf("clear importDir failed: %v %q", err, loaded.ImportDir)
	}
	if err := loaded.SetExportDir(""); err != nil || loaded.ExportDir != "" {
		t.Fatalf("clear exportDir failed: %v %q", err, loaded.ExportDir)
	}
}
