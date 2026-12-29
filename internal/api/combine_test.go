package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/api"
	"github.com/thebigsasha/cloudedits/internal/index"
)

func writeMockCombineRunner(t *testing.T, mode string) []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("python mock combine runner runs on unix")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-combine.py")
	py := `#!/usr/bin/env python3
import json, os, sys, time

mode = ` + jsonString(mode) + `

if "--probe" in sys.argv:
    if mode == "unified":
        print(json.dumps({
            "available": True,
            "formats": ["jpeg", "exr"],
            "combine": {
                "available": True,
                "ops": ["mean", "median", "hdr-merge", "focus-stack", "panorama"],
                "maxFrames": 16,
            },
        }))
    else:
        print(json.dumps({
            "available": True,
            "ops": ["mean", "median", "hdr-merge", "focus-stack", "panorama"],
            "maxFrames": 16,
        }))
    sys.exit(0)

if "--combine" in sys.argv:
    manifest_path = sys.argv[sys.argv.index("--combine") + 1]
    with open(manifest_path, "r", encoding="utf-8") as f:
        m = json.load(f)
    n = len(m["inputs"])
    print(json.dumps({"stage": "align", "done": 1, "total": n, "message": "Aligning frames"}), flush=True)
    if mode == "slow":
        time.sleep(5)
    payload = b"\x76\x2f\x31\x01\x02\x00\x00\x00" + f"COMBINE:{m['op']}:{n}".encode("utf-8")
    if mode == "corrupt":
        payload = b"NOT_AN_EXR_FILE"
    with open(m["outputPath"], "wb") as out:
        out.write(payload)
    if m.get("depthOutputPath"):
        with open(m["depthOutputPath"], "wb") as out:
            out.write(b"\x76\x2f\x31\x01\x02\x00\x00\x00DEPTH")
    print(json.dumps({
        "stage": "encode",
        "done": n,
        "total": n,
        "aligned": True,
        "referenceIndex": 0,
        "shifts": [{"dx": 0, "dy": 0, "score": 1.0, "confidence": 1.0} for _ in range(n)],
        "stats": {
            "width": 320,
            "height": 240,
            "frameCount": n,
            "minRgb": [0.0, 0.0, 0.0],
            "maxRgb": [4.5, 4.0, 3.8],
            "peakLinear": 4.5,
            "hasNegativeAp1": False,
            "hasHdrAboveOne": True,
        },
    }), flush=True)
    sys.exit(0)

sys.exit(2)
`
	if err := os.WriteFile(script, []byte(py), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{"python3", script}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestServerCombineDisabledWhenUnconfigured(t *testing.T) {
	srv, _, _ := newTestServerWithStorage(t, api.StorageOptions{})
	rec := doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("capabilities: %d", rec.Code)
	}
	var body struct {
		Caps struct {
			Combine struct {
				Enabled           bool     `json:"enabled"`
				Ops               []string `json:"ops"`
				PersistsToLibrary bool     `json:"persistsToLibrary"`
				Reason            string   `json:"reason"`
			} `json:"combine"`
		} `json:"caps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Caps.Combine.Enabled {
		t.Fatalf("expected combine disabled when unconfigured, got %+v", body.Caps.Combine)
	}
	if body.Caps.Combine.Reason != "combine-command-unconfigured" {
		t.Fatalf("expected combine-command-unconfigured reason, got %q", body.Caps.Combine.Reason)
	}

	postRec := doReq(t, srv, http.MethodPost, "/combine", []byte(`{"op":"mean","assetIds":["a","b"]}`), map[string]string{"Content-Type": "application/json"})
	if postRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when combine unconfigured, got %d (%s)", postRec.Code, postRec.Body.String())
	}
}

func TestServerCombineEndToEndWithPersistenceAndNoOverwrite(t *testing.T) {
	cmd := writeMockCombineRunner(t, "ok")
	srv, idx, photosDir := newTestServerWithStorage(t, api.StorageOptions{CombineCommand: cmd})
	importDir := filepath.Join(photosDir, "imports")
	if err := os.MkdirAll(importDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srv.SetStorage(api.StorageOptions{
		ImportDir:      importDir,
		CombineCommand: cmd,
	})

	// Capabilities advertise all 5 ops (incl. panorama) + persistsToLibrary=true.
	capRec := doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities: %d", capRec.Code)
	}
	var capBody struct {
		Caps struct {
			Combine struct {
				Enabled           bool     `json:"enabled"`
				Ops               []string `json:"ops"`
				PersistsToLibrary bool     `json:"persistsToLibrary"`
				MaxFrames         int      `json:"maxFrames"`
			} `json:"combine"`
		} `json:"caps"`
	}
	if err := json.Unmarshal(capRec.Body.Bytes(), &capBody); err != nil {
		t.Fatal(err)
	}
	if !capBody.Caps.Combine.Enabled || !capBody.Caps.Combine.PersistsToLibrary || capBody.Caps.Combine.MaxFrames != 16 {
		t.Fatalf("unexpected combine caps: %+v", capBody.Caps.Combine)
	}
	if !strings.Contains(strings.Join(capBody.Caps.Combine.Ops, ","), "panorama") {
		t.Fatalf("expected panorama in combine ops: %v", capBody.Caps.Combine.Ops)
	}

	// Seed two assets in photosDir and rescan.
	p1 := filepath.Join(photosDir, "frame_01.jpg")
	p2 := filepath.Join(photosDir, "frame_02.jpg")
	if err := os.WriteFile(p1, []byte{0xff, 0xd8, 0xff, 0xd9}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, []byte{0xff, 0xd8, 0xff, 0xd9}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assets, _, err := idx.Range(context.Background(), index.Filter{Sort: "name", Dir: "asc"}, 0, 10)
	if err != nil || len(assets) < 2 {
		t.Fatalf("expected >=2 assets, got len=%d err=%v", len(assets), err)
	}
	ids := []string{assets[0].ID, assets[1].ID}

	// Pre-create a file with the same target output name to verify collision-free persistence (no overwrite!).
	existingPath := filepath.Join(importDir, "stitched_focus.exr")
	if err := os.WriteFile(existingPath, []byte("DO_NOT_OVERWRITE"), 0o644); err != nil {
		t.Fatal(err)
	}

	reqBody, _ := json.Marshal(map[string]any{
		"op":       "focus-stack",
		"assetIds": ids,
		"options": map[string]any{
			"align":            true,
			"includeDepthMap":  true,
			"outputName":       "stitched_focus.exr",
			"persistToLibrary": true,
		},
	})
	postRec := doReq(t, srv, http.MethodPost, "/combine", reqBody, map[string]string{"Content-Type": "application/json"})
	if postRec.Code != http.StatusAccepted {
		t.Fatalf("POST /combine: %d %s", postRec.Code, postRec.Body.String())
	}
	var started struct {
		JobID  string `json:"jobId"`
		Status string `json:"status"`
		Total  int    `json:"total"`
	}
	if err := json.Unmarshal(postRec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.JobID == "" || started.Total != 2 {
		t.Fatalf("unexpected start response: %+v", started)
	}

	// Poll until completed.
	var finalJob struct {
		JobID        string `json:"jobId"`
		Op           string `json:"op"`
		Status       string `json:"status"`
		Persisted    bool   `json:"persisted"`
		AssetID      string `json:"assetId"`
		RelPath      string `json:"relPath"`
		DepthAssetID string `json:"depthAssetId"`
		Stats        struct {
			Width          int     `json:"width"`
			PeakLinear     float64 `json:"peakLinear"`
			HasHdrAboveOne bool    `json:"hasHdrAboveOne"`
		} `json:"stats"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		poll := doReq(t, srv, http.MethodGet, "/combine/"+started.JobID, nil, nil)
		if poll.Code != http.StatusOK {
			t.Fatalf("GET /combine/%s: %d", started.JobID, poll.Code)
		}
		if err := json.Unmarshal(poll.Body.Bytes(), &finalJob); err != nil {
			t.Fatal(err)
		}
		if finalJob.Status == "completed" || finalJob.Status == "failed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if finalJob.Status != "completed" {
		t.Fatalf("expected completed, got %+v", finalJob)
	}
	if !finalJob.Persisted || finalJob.AssetID == "" || !strings.HasSuffix(finalJob.RelPath, "stitched_focus_2.exr") {
		t.Fatalf("expected collision-free persisted asset stitched_focus_2.exr, got %+v", finalJob)
	}
	if finalJob.DepthAssetID == "" {
		t.Fatalf("expected depthAssetId to be persisted as well, got %+v", finalJob)
	}
	if finalJob.Stats.Width != 320 || !finalJob.Stats.HasHdrAboveOne {
		t.Fatalf("unexpected stats: %+v", finalJob.Stats)
	}

	// Verify existing file was NOT overwritten.
	untouched, err := os.ReadFile(existingPath)
	if err != nil || string(untouched) != "DO_NOT_OVERWRITE" {
		t.Fatalf("existing file was overwritten! got %q err=%v", string(untouched), err)
	}

	// Verify persisted asset is immediately queryable via GET /assets/{id}.
	assetRec := doReq(t, srv, http.MethodGet, "/assets/"+finalJob.AssetID, nil, nil)
	if assetRec.Code != http.StatusOK {
		t.Fatalf("persisted asset not indexed: %d %s", assetRec.Code, assetRec.Body.String())
	}

	// Verify SSE events endpoint returns terminal snapshot cleanly.
	sseRec := doReq(t, srv, http.MethodGet, "/combine/"+started.JobID+"/events", nil, nil)
	if sseRec.Code != http.StatusOK || !strings.Contains(sseRec.Body.String(), "event: done") {
		t.Fatalf("unexpected SSE response: %d %q", sseRec.Code, sseRec.Body.String())
	}

	// Verify /result and /depth download endpoints stream EXR bytes.
	resRec := doReq(t, srv, http.MethodGet, "/combine/"+started.JobID+"/result", nil, nil)
	if resRec.Code != http.StatusOK || !bytes.HasPrefix(resRec.Body.Bytes(), []byte{0x76, 0x2f, 0x31, 0x01}) {
		t.Fatalf("unexpected /result: %d len=%d", resRec.Code, resRec.Body.Len())
	}
	depthRec := doReq(t, srv, http.MethodGet, "/combine/"+started.JobID+"/depth", nil, nil)
	if depthRec.Code != http.StatusOK || !bytes.HasPrefix(depthRec.Body.Bytes(), []byte{0x76, 0x2f, 0x31, 0x01}) {
		t.Fatalf("unexpected /depth: %d len=%d", depthRec.Code, depthRec.Body.Len())
	}
}

func TestServerCombineUnifiedRunnerCancelValidationAndCorruptFailClosed(t *testing.T) {
	// 1. Unified ExportCommand advertising combine works seamlessly.
	unifiedCmd := writeMockCombineRunner(t, "unified")
	srv, idx, photosDir := newTestServerWithStorage(t, api.StorageOptions{ExportCommand: unifiedCmd})
	for _, name := range []string{"a.jpg", "b.jpg"} {
		if err := os.WriteFile(filepath.Join(photosDir, name), []byte{0xff, 0xd8, 0xff, 0xd9}, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assets, _, _ := idx.Range(context.Background(), index.Filter{Sort: "name", Dir: "asc"}, 0, 10)
	ids := []string{assets[0].ID, assets[1].ID}

	capRec := doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	if !strings.Contains(capRec.Body.String(), `"panorama"`) {
		t.Fatalf("expected unified ExportCommand to advertise combine ops, got %s", capRec.Body.String())
	}

	// 2. Rejects <2 frames, invalid op, and unknown asset IDs.
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"op":"mean","assetIds":["` + ids[0] + `"]}`, http.StatusBadRequest},
		{`{"op":"bogus","assetIds":["` + ids[0] + `","` + ids[1] + `"]}`, http.StatusBadRequest},
		{`{"op":"panorama","assetIds":["` + ids[0] + `","missing-id"]}`, http.StatusNotFound},
	} {
		rec := doReq(t, srv, http.MethodPost, "/combine", []byte(tc.body), map[string]string{"Content-Type": "application/json"})
		if rec.Code != tc.want {
			t.Fatalf("body %s: want %d got %d (%s)", tc.body, tc.want, rec.Code, rec.Body.String())
		}
	}

	// 3. Corrupt EXR output fails closed.
	srv.SetStorage(api.StorageOptions{CombineCommand: writeMockCombineRunner(t, "corrupt")})
	badReq, _ := json.Marshal(map[string]any{"op": "panorama", "assetIds": ids})
	badPost := doReq(t, srv, http.MethodPost, "/combine", badReq, map[string]string{"Content-Type": "application/json"})
	var badJob struct{ JobID, Status, Error string }
	_ = json.Unmarshal(badPost.Body.Bytes(), &badJob)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p := doReq(t, srv, http.MethodGet, "/combine/"+badJob.JobID, nil, nil)
		_ = json.Unmarshal(p.Body.Bytes(), &badJob)
		if badJob.Status == "failed" || badJob.Status == "completed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if badJob.Status != "failed" || !strings.Contains(badJob.Error, "OpenEXR") {
		t.Fatalf("expected corrupt EXR to fail closed, got %+v", badJob)
	}

	// 4. DELETE cancels a slow running combine job cleanly.
	srv.SetStorage(api.StorageOptions{CombineCommand: writeMockCombineRunner(t, "slow")})
	slowPost := doReq(t, srv, http.MethodPost, "/combine", badReq, map[string]string{"Content-Type": "application/json"})
	var slowJob struct{ JobID, Status string }
	_ = json.Unmarshal(slowPost.Body.Bytes(), &slowJob)
	delReq := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:8787/combine/"+slowJob.JobID, nil)
	delReq.RemoteAddr = "127.0.0.1:51000"
	delRec := httptest.NewRecorder()
	srv.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /combine: %d %s", delRec.Code, delRec.Body.String())
	}
	_ = json.Unmarshal(delRec.Body.Bytes(), &slowJob)
	if slowJob.Status != "cancelled" {
		t.Fatalf("expected cancelled, got %q", slowJob.Status)
	}
}

func writeFastShellCombineRunner(t *testing.T) []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock combine runner runs on unix")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fast-combine.sh")
	sh := `#!/bin/sh
set -eu
if [ "${1:-}" = "--probe" ]; then
  printf '{"available":true,"ops":["mean"],"maxFrames":8}\n'
  exit 0
fi
if [ "${1:-}" = "--combine" ]; then
  manifest="$2"
  out="$(sed -n 's/.*"outputPath"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$manifest")"
  printf '\166\057\061\001\002\000\000\000FAST' > "$out"
  printf '{"stage":"done","done":2,"total":2}\n'
  exit 0
fi
exit 2
`
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{"/bin/sh", script}
}

func TestServerCombineEvictionCleansUpJobDirs(t *testing.T) {
	cmd := writeFastShellCombineRunner(t)
	exportDir := t.TempDir()
	srv, idx, photosDir := newTestServerWithStorage(t, api.StorageOptions{
		ExportDir:      exportDir,
		CombineCommand: cmd,
	})
	for _, name := range []string{"e1.jpg", "e2.jpg"} {
		if err := os.WriteFile(filepath.Join(photosDir, name), []byte{0xff, 0xd8, 0xff, 0xd9}, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assets, _, err := idx.Range(context.Background(), index.Filter{Sort: "name", Dir: "asc"}, 0, 10)
	if err != nil || len(assets) < 2 {
		t.Fatalf("expected >=2 assets, got len=%d err=%v", len(assets), err)
	}
	reqBody, _ := json.Marshal(map[string]any{
		"op":       "mean",
		"assetIds": []string{assets[0].ID, assets[1].ID},
	})

	const totalJobs = 52
	jobIDs := make([]string, 0, totalJobs)
	var wg sync.WaitGroup
	stopReaders := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopReaders:
				return
			default:
				_ = srv.ActiveCombineCount()
				time.Sleep(time.Millisecond)
			}
		}
	}()
	defer func() {
		close(stopReaders)
		wg.Wait()
	}()

	for i := 0; i < totalJobs; i++ {
		postRec := doReq(t, srv, http.MethodPost, "/combine", reqBody, map[string]string{"Content-Type": "application/json"})
		if postRec.Code != http.StatusAccepted {
			t.Fatalf("job %d POST /combine: %d %s", i, postRec.Code, postRec.Body.String())
		}
		var started struct {
			JobID string `json:"jobId"`
		}
		if err := json.Unmarshal(postRec.Body.Bytes(), &started); err != nil {
			t.Fatal(err)
		}
		jobIDs = append(jobIDs, started.JobID)

		deadline := time.Now().Add(5 * time.Second)
		done := false
		for time.Now().Before(deadline) {
			poll := doReq(t, srv, http.MethodGet, "/combine/"+started.JobID, nil, nil)
			if poll.Code != http.StatusOK {
				t.Fatalf("job %d GET /combine/%s: %d", i, started.JobID, poll.Code)
			}
			var st struct {
				Status string `json:"status"`
				Error  string `json:"error"`
			}
			_ = json.Unmarshal(poll.Body.Bytes(), &st)
			if st.Status == "completed" {
				done = true
				break
			}
			if st.Status == "failed" {
				t.Fatalf("job %d failed: %s", i, st.Error)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !done {
			t.Fatalf("job %d (%s) did not complete", i, started.JobID)
		}
	}

	// The first 2 terminal jobs must have been evicted and their staging dirs removed on disk.
	for _, evictedID := range jobIDs[:2] {
		if rec := doReq(t, srv, http.MethodGet, "/combine/"+evictedID, nil, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("expected evicted job %s to return 404, got %d", evictedID, rec.Code)
		}
		evictedDir := filepath.Join(exportDir, ".combine", evictedID)
		if _, err := os.Stat(evictedDir); !os.IsNotExist(err) {
			t.Fatalf("expected evicted job dir %s to be removed on disk, stat err=%v", evictedDir, err)
		}
	}

	// The newest job must still be tracked and downloadable from disk.
	newestID := jobIDs[len(jobIDs)-1]
	newestDir := filepath.Join(exportDir, ".combine", newestID)
	if _, err := os.Stat(newestDir); err != nil {
		t.Fatalf("expected retained job dir %s to exist: %v", newestDir, err)
	}
	resRec := doReq(t, srv, http.MethodGet, "/combine/"+newestID+"/result", nil, nil)
	if resRec.Code != http.StatusOK || !bytes.HasPrefix(resRec.Body.Bytes(), []byte{0x76, 0x2f, 0x31, 0x01}) {
		t.Fatalf("expected retained job %s /result 200 EXR, got %d", newestID, resRec.Code)
	}
}
