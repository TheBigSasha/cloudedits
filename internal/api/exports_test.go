package api_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/api"
	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

func writeMockExportRunner(t *testing.T, sleepSec string) []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell mock runner test runs on unix")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-export.py")
	py := `#!/usr/bin/env python3
import json, os, sys, time

if "--probe" in sys.argv:
    print(json.dumps({"available": True, "adapter": "MockDawnGPU", "backend": "metal", "formats": ["jpeg", "png"]}))
    sys.exit(0)

if "--job" in sys.argv:
    manifest_path = sys.argv[sys.argv.index("--job") + 1]
    with open(manifest_path, "r", encoding="utf-8") as f:
        m = json.load(f)
    export_dir = m["exportDir"]
    for a in m["assets"]:
        if ` + sleepSec + ` > 0:
            time.sleep(` + sleepSec + `)
        out_path = os.path.join(export_dir, a["outputName"])
        payload = f"EXPORTED:{a['id']}:{os.path.basename(a['inputPath'])}:{bool(a.get('recipePath'))}".encode("utf-8")
        tmp = out_path + ".tmp"
        with open(tmp, "wb") as out:
            out.write(payload)
        os.replace(tmp, out_path)
        print(json.dumps({"event": "item_done", "index": a["index"]}), flush=True)
    print(json.dumps({"event": "finished"}), flush=True)
    sys.exit(0)

sys.exit(2)
`
	if err := os.WriteFile(script, []byte(py), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{"python3", script}
}

func TestServerExportDisabledWhenUnconfigured(t *testing.T) {
	srv, _, _ := newTestServerWithStorage(t, api.StorageOptions{})
	rec := doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d", rec.Code)
	}
	var capsDoc struct {
		Caps struct {
			ServerExport struct {
				Enabled   bool   `json:"enabled"`
				Reason    string `json:"reason"`
				ExportDir string `json:"exportDir"`
			} `json:"serverExport"`
		} `json:"caps"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &capsDoc)
	if capsDoc.Caps.ServerExport.Enabled || capsDoc.Caps.ServerExport.Reason != "export-cli-unconfigured" {
		t.Fatalf("unexpected serverExport caps: %+v", capsDoc.Caps.ServerExport)
	}
	if !strings.HasSuffix(filepath.ToSlash(capsDoc.Caps.ServerExport.ExportDir), "/.hdrtoys/exports") {
		t.Fatalf("expected default exportDir under .hdrtoys/exports, got %q", capsDoc.Caps.ServerExport.ExportDir)
	}

	body, _ := json.Marshal(map[string]any{"assets": []map[string]any{{"id": "x"}}})
	rec = doReq(t, srv, http.MethodPost, "/exports/batch", body, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST /exports/batch unconfigured status = %d, want 409", rec.Code)
	}
}

func TestServerExportBatchEndToEndAndArchive(t *testing.T) {
	cmd := writeMockExportRunner(t, "0")
	customExportDir := filepath.Join(t.TempDir(), "my-exports")
	srv, idx, photosDir := newTestServerWithStorage(t, api.StorageOptions{
		ExportDir:     customExportDir,
		ExportCommand: cmd,
	})

	// Seed 2 assets and a recipe on asset 1.
	if err := os.WriteFile(filepath.Join(photosDir, "shot1.jpg"), minimalJPEGBytes(1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photosDir, "shot2.jpg"), minimalJPEGBytes(2), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assets, _, err := idx.Range(context.Background(), index.Filter{}, 0, 10)
	if err != nil || len(assets) != 2 {
		t.Fatalf("seeded assets = %d (err=%v)", len(assets), err)
	}
	_, err = idx.ApplyOpsBatch(context.Background(), []sidecar.TruthOp{{
		HLC:      "0000019b8a000000-0001-test",
		Device:   "test",
		AssetKey: assets[0].ID,
		Field:    "recipe",
		Value:    map[string]any{"exposure": 1.25},
	}})
	if err != nil {
		t.Fatal(err)
	}

	// Verify /capabilities probe result.
	rec := doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	var capsDoc struct {
		Caps struct {
			ServerExport struct {
				Enabled   bool     `json:"enabled"`
				Formats   []string `json:"formats"`
				ExportDir string   `json:"exportDir"`
				GPU       struct {
					Available bool   `json:"available"`
					Adapter   string `json:"adapter"`
					Backend   string `json:"backend"`
				} `json:"gpu"`
			} `json:"serverExport"`
		} `json:"caps"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &capsDoc)
	se := capsDoc.Caps.ServerExport
	if !se.Enabled || !se.GPU.Available || se.GPU.Adapter != "MockDawnGPU" || se.ExportDir != customExportDir {
		t.Fatalf("unexpected serverExport caps: %+v", se)
	}

	// Enqueue batch export.
	reqBody, _ := json.Marshal(map[string]any{
		"assets":  []map[string]any{{"id": assets[0].ID}, {"id": assets[1].ID}},
		"options": map[string]any{"format": "jpeg", "quality": 90, "hdr": "gainmap"},
	})
	rec = doReq(t, srv, http.MethodPost, "/exports/batch", reqBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /exports/batch status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var queued struct {
		JobID  string `json:"jobId"`
		Status string `json:"status"`
		Total  int    `json:"total"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &queued)
	if queued.JobID == "" || queued.Total != 2 {
		t.Fatalf("unexpected queued response: %+v", queued)
	}

	// Poll until terminal.
	var final struct {
		Status       string `json:"status"`
		Completed    int    `json:"completed"`
		Failed       int    `json:"failed"`
		BytesWritten int64  `json:"bytesWritten"`
		Throughput   struct {
			BytesPerSec float64 `json:"bytesPerSec"`
			ItemsPerSec float64 `json:"itemsPerSec"`
		} `json:"throughput"`
		Items []struct {
			Index      int    `json:"index"`
			Status     string `json:"status"`
			OutputName string `json:"outputName"`
			Bytes      int64  `json:"bytes"`
		} `json:"items"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rec = doReq(t, srv, http.MethodGet, "/exports/"+queued.JobID, nil, nil)
		_ = json.Unmarshal(rec.Body.Bytes(), &final)
		if final.Status == "completed" || final.Status == "failed" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if final.Status != "completed" || final.Completed != 2 || final.Failed != 0 || final.BytesWritten <= 0 {
		t.Fatalf("unexpected final job status: %+v", final)
	}
	if final.Throughput.BytesPerSec <= 0 || final.Throughput.ItemsPerSec <= 0 {
		t.Fatalf("expected positive throughput: %+v", final.Throughput)
	}

	// SSE on finished job emits event: done immediately.
	rec = doReq(t, srv, http.MethodGet, "/exports/"+queued.JobID+"/events", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(rec.Body.String(), "event: done") {
		t.Fatalf("unexpected SSE response: status=%d ct=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}

	// Download single item file (index 0 had a recipe).
	rec = doReq(t, srv, http.MethodGet, "/exports/"+queued.JobID+"/items/0/file", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), ":True") {
		t.Fatalf("item 0 file download failed: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Length") == "" || !strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("missing download headers: %v", rec.Header())
	}

	// Download ZIP archive.
	rec = doReq(t, srv, http.MethodGet, "/exports/"+queued.JobID+"/archive", nil, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("archive download failed: status=%d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("invalid archive zip: files=%d err=%v", len(zr.File), err)
	}

	// Changes feed contains export terminal event.
	rec = doReq(t, srv, http.MethodGet, "/changes", nil, nil)
	if !strings.Contains(rec.Body.String(), queued.JobID) {
		t.Fatalf("expected export jobId %q in /changes feed, got %s", queued.JobID, rec.Body.String())
	}
}

func TestServerExportCancel(t *testing.T) {
	cmd := writeMockExportRunner(t, "5")
	srv, idx, photosDir := newTestServerWithStorage(t, api.StorageOptions{ExportCommand: cmd})
	if err := os.WriteFile(filepath.Join(photosDir, "slow.jpg"), minimalJPEGBytes(9), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assets, _, _ := idx.Range(context.Background(), index.Filter{}, 0, 5)
	reqBody, _ := json.Marshal(map[string]any{
		"assets":  []map[string]any{{"id": assets[0].ID}},
		"options": map[string]any{"format": "jpeg"},
	})
	rec := doReq(t, srv, http.MethodPost, "/exports/batch", reqBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /exports/batch status = %d", rec.Code)
	}
	var queued struct {
		JobID string `json:"jobId"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &queued)

	// Cancel immediately.
	rec = doReq(t, srv, http.MethodDelete, "/exports/"+queued.JobID, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /exports status = %d", rec.Code)
	}
	deadline := time.Now().Add(10 * time.Second)
	var status string
	for time.Now().Before(deadline) {
		rec = doReq(t, srv, http.MethodGet, "/exports/"+queued.JobID, nil, nil)
		var st struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &st)
		status = st.Status
		if status == "cancelled" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if status != "cancelled" {
		t.Fatalf("expected job status cancelled, got %q", status)
	}
}

func TestServerExportHistoryPersistsAcrossRestartAssetFilterAndCORS(t *testing.T) {
	cmd := writeMockExportRunner(t, "0")
	root := t.TempDir()
	photosDir := filepath.Join(root, "photos")
	exportDir := filepath.Join(root, "exports")
	dbPath := filepath.Join(root, "index.db")
	if err := os.MkdirAll(photosDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photosDir, "first.jpg"), minimalJPEGBytes(11), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photosDir, "second.jpg"), minimalJPEGBytes(12), 0o644); err != nil {
		t.Fatal(err)
	}

	folders := []config.FolderConfig{{ID: "main", Path: photosDir, Label: "Photos"}}
	idx, err := index.Open(dbPath, "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		_ = idx.Close()
		t.Fatal(err)
	}
	srv, err := api.New(api.Options{
		LibraryID:   "test-lib",
		LibraryName: "Test Library",
		Index:       idx,
		Storage: api.StorageOptions{
			ExportDir:     exportDir,
			ExportCommand: cmd,
		},
	})
	if err != nil {
		_ = idx.Close()
		t.Fatal(err)
	}

	assets, _, err := idx.Range(context.Background(), index.Filter{Sort: "name", Dir: "asc"}, 0, 10)
	if err != nil || len(assets) != 2 {
		_ = idx.Close()
		t.Fatalf("seeded assets = %d err=%v", len(assets), err)
	}
	firstID, secondID := assets[0].ID, assets[1].ID

	waitDone := func(s *api.Server, jobID string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			rec := doReq(t, s, http.MethodGet, "/exports/"+jobID, nil, nil)
			var st struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &st)
			if st.Status == "completed" {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("job %s did not complete", jobID)
	}

	// Job 1 exports first.jpg; Job 2 exports second.jpg.
	b1, _ := json.Marshal(map[string]any{
		"assets":  []map[string]any{{"id": firstID}},
		"options": map[string]any{"format": "jpeg", "quality": 90},
	})
	rec1 := doReq(t, srv, http.MethodPost, "/exports/batch", b1, map[string]string{"Content-Type": "application/json"})
	if rec1.Code != http.StatusAccepted {
		_ = idx.Close()
		t.Fatalf("POST job1 = %d %s", rec1.Code, rec1.Body.String())
	}
	var q1 struct {
		JobID string `json:"jobId"`
	}
	_ = json.Unmarshal(rec1.Body.Bytes(), &q1)
	waitDone(srv, q1.JobID)

	b2, _ := json.Marshal(map[string]any{
		"assets":  []map[string]any{{"id": secondID}},
		"options": map[string]any{"format": "png"},
	})
	rec2 := doReq(t, srv, http.MethodPost, "/exports/batch", b2, map[string]string{"Content-Type": "application/json"})
	if rec2.Code != http.StatusAccepted {
		_ = idx.Close()
		t.Fatalf("POST job2 = %d %s", rec2.Code, rec2.Body.String())
	}
	var q2 struct {
		JobID string `json:"jobId"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &q2)
	waitDone(srv, q2.JobID)

	// Shut down first server/index completely (simulating server restart).
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-open index.db and construct a fresh api.Server.
	idx2, err := index.Open(dbPath, "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx2.Close() }()
	srv2, err := api.New(api.Options{
		LibraryID:   "test-lib",
		LibraryName: "Test Library",
		Index:       idx2,
		Storage: api.StorageOptions{
			ExportDir:     exportDir,
			ExportCommand: cmd,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// GET /exports returns both persisted jobs newest-first.
	allRec := doReq(t, srv2, http.MethodGet, "/exports", nil, nil)
	if allRec.Code != http.StatusOK {
		t.Fatalf("GET /exports after restart = %d", allRec.Code)
	}
	var listResp struct {
		Jobs []struct {
			JobID      string `json:"jobId"`
			Status     string `json:"status"`
			Throughput struct {
				ImagesPerSec     float64 `json:"imagesPerSec"`
				MegapixelsPerSec float64 `json:"megapixelsPerSec"`
			} `json:"throughput"`
			Options *struct {
				Format  string `json:"format"`
				Quality int    `json:"quality"`
			} `json:"options"`
			Items []struct {
				ID         string `json:"id"`
				AssetID    string `json:"assetId"`
				OutputName string `json:"outputName"`
			} `json:"items"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(allRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Jobs) != 2 || listResp.Jobs[0].JobID != q2.JobID || listResp.Jobs[1].JobID != q1.JobID {
		t.Fatalf("restored GET /exports = %+v", listResp.Jobs)
	}
	if listResp.Jobs[1].Options == nil || listResp.Jobs[1].Options.Format != "jpeg" || listResp.Jobs[1].Options.Quality != 90 {
		t.Fatalf("restored job1 options = %+v", listResp.Jobs[1].Options)
	}
	if listResp.Jobs[1].Throughput.ImagesPerSec <= 0 {
		t.Fatalf("expected positive imagesPerSec after restart, got %+v", listResp.Jobs[1].Throughput)
	}
	if len(listResp.Jobs[1].Items) != 1 || listResp.Jobs[1].Items[0].AssetID != firstID {
		t.Fatalf("restored job1 items = %+v", listResp.Jobs[1].Items)
	}

	// GET /exports?assetId=<firstID> filters strictly to job1.
	filtRec := doReq(t, srv2, http.MethodGet, "/exports?assetId="+firstID, nil, nil)
	if filtRec.Code != http.StatusOK {
		t.Fatalf("GET /exports?assetId = %d", filtRec.Code)
	}
	listResp.Jobs = nil
	if err := json.Unmarshal(filtRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Jobs) != 1 || listResp.Jobs[0].JobID != q1.JobID {
		t.Fatalf("filtered GET /exports?assetId=%s = %+v", firstID, listResp.Jobs)
	}

	// Cross-origin file & archive downloads work after restart and expose Content-Disposition.
	for _, path := range []string{
		"/exports/" + q1.JobID + "/items/0/file",
		"/exports/" + q1.JobID + "/archive",
	} {
		dlRec := doReq(t, srv2, http.MethodGet, path, nil, map[string]string{"Origin": "https://hdr.toys"})
		if dlRec.Code != http.StatusOK {
			t.Fatalf("GET %s after restart = %d %s", path, dlRec.Code, dlRec.Body.String())
		}
		if cd := dlRec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
			t.Errorf("GET %s missing attachment Content-Disposition: %q", path, cd)
		}
		if expose := dlRec.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(expose, "Content-Disposition") {
			t.Errorf("GET %s Access-Control-Expose-Headers missing Content-Disposition: %q", path, expose)
		}
	}
}
