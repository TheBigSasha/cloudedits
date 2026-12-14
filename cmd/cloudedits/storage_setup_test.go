package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/config"
)

func TestSetupPersistsImportExportAndCommandFlags(t *testing.T) {
	dataDir := t.TempDir()
	photos := filepath.Join(t.TempDir(), "photos")
	imports := filepath.Join(t.TempDir(), "captures")
	exports := filepath.Join(t.TempDir(), "exports")
	for _, d := range []string{photos, imports} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	code := cmdSetup([]string{
		"--data-dir", dataDir,
		"--folder", photos,
		"--import-dir", imports,
		"--export-dir", exports,
		"--export-command", "node",
		"--export-command", "/opt/runner.mjs",
		"--json",
	})
	if code != exitOK {
		t.Fatalf("cmdSetup exit code = %d, want %d", code, exitOK)
	}

	cfg, err := config.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ImportDir != imports {
		t.Fatalf("ImportDir = %q, want %q", cfg.ImportDir, imports)
	}
	if cfg.ExportDir != exports {
		t.Fatalf("ExportDir = %q, want %q", cfg.ExportDir, exports)
	}
	if len(cfg.ExportCommand) != 2 || cfg.ExportCommand[0] != "node" || cfg.ExportCommand[1] != "/opt/runner.mjs" {
		t.Fatalf("ExportCommand = %v, want [node /opt/runner.mjs]", cfg.ExportCommand)
	}
	// Separate importDir was automatically added to library folders so imports are indexed.
	if len(cfg.Folders) != 2 {
		t.Fatalf("Folders count = %d, want 2 (%+v)", len(cfg.Folders), cfg.Folders)
	}
}
