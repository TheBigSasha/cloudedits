package setupui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/config"
)

func TestSetupUIImportAndExportDirConfig(t *testing.T) {
	photos := filepath.Join(t.TempDir(), "photos")
	imports := filepath.Join(t.TempDir(), "imports")
	exports := filepath.Join(t.TempDir(), "exports")
	for _, d := range []string{photos, imports} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default(t.TempDir())
	if _, err := cfg.AddFolder(photos, "Photos"); err != nil {
		t.Fatal(err)
	}
	st := &stubState{cfg: cfg}
	h := Handler(st)

	// GET /api/state exposes defaultExportDir under .hdrtoys/exports.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/state", nil)
	req.RemoteAddr = "127.0.0.1:9999"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/state = %d", rec.Code)
	}
	var stateResp struct {
		ImportDir        string `json:"importDir"`
		ExportDir        string `json:"exportDir"`
		DefaultExportDir string `json:"defaultExportDir"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &stateResp); err != nil {
		t.Fatal(err)
	}
	if stateResp.ImportDir != "" || stateResp.ExportDir != "" || !strings.HasSuffix(filepath.ToSlash(stateResp.DefaultExportDir), "/.hdrtoys/exports") {
		t.Fatalf("unexpected initial state: %+v", stateResp)
	}

	// POST /api/config sets importDir & exportDir and adds importDir to folders.
	patch, _ := json.Marshal(map[string]any{"importDir": imports, "exportDir": exports})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/config", bytes.NewReader(patch))
	req.RemoteAddr = "127.0.0.1:9999"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config = %d; body=%s", rec.Code, rec.Body.String())
	}
	if st.cfg.ImportDir != imports || st.cfg.ExportDir != exports || len(st.cfg.Folders) != 2 {
		t.Fatalf("config not updated: importDir=%q exportDir=%q folders=%d", st.cfg.ImportDir, st.cfg.ExportDir, len(st.cfg.Folders))
	}

	// Empty strings clear importDir & exportDir back to defaults.
	clearPatch, _ := json.Marshal(map[string]any{"importDir": "", "exportDir": ""})
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/config", bytes.NewReader(clearPatch))
	req.RemoteAddr = "127.0.0.1:9999"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear POST /api/config = %d; body=%s", rec.Code, rec.Body.String())
	}
	if st.cfg.ImportDir != "" || st.cfg.ExportDir != "" {
		t.Fatalf("expected cleared dirs, got importDir=%q exportDir=%q", st.cfg.ImportDir, st.cfg.ExportDir)
	}
}
