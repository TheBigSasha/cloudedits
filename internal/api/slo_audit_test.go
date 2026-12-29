package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/color"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/auth"
	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
	"github.com/thebigsasha/cloudedits/internal/thumb"
)

type sloDocEntry struct {
	endpoint        string
	firstPrinciples int
	measuredP95Ms   float64
	effectiveSLOMs  int
}

// reSLORow parses rows from docs/SLOS.md tables:
// | `GET /capabilities` | ... | 2 ms | 0.12 ms | **2 ms** |
var reSLORow = regexp.MustCompile(`^\|\s*` + "`" + `((?:GET|HEAD|POST|PUT|DELETE)\s+/[^` + "`" + `]*)` + "`" + `\s*\|[^|]+\|\s*([0-9]+)\s*ms\s*\|\s*([0-9]+(?:\.[0-9]+)?)\s*ms\s*\|\s*\*\*([0-9]+)\s*ms\*\*\s*\|`)

func loadSLODoc(t *testing.T) map[string]sloDocEntry {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "SLOS.md"))
	if err != nil {
		t.Fatalf("read docs/SLOS.md: %v", err)
	}
	out := map[string]sloDocEntry{}
	for _, line := range strings.Split(string(raw), "\n") {
		m := reSLORow.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		ep := m[1]
		fp, _ := strconv.Atoi(m[2])
		meas, _ := strconv.ParseFloat(m[3], 64)
		eff, _ := strconv.Atoi(m[4])
		if _, dup := out[ep]; dup {
			t.Fatalf("docs/SLOS.md lists %q more than once", ep)
		}
		out[ep] = sloDocEntry{
			endpoint:        ep,
			firstPrinciples: fp,
			measuredP95Ms:   meas,
			effectiveSLOMs:  eff,
		}
	}
	return out
}

func normalizeRouteKey(r RouteSpec) string {
	return r.Method + " " + strings.Replace(r.Pattern, "/{$}", "/", 1)
}

func writeSLOMockExportRunner(t *testing.T) []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return nil
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-export.sh")
	sh := `#!/bin/sh
if [ "$1" = "--probe" ]; then
  echo '{"available":true,"adapter":"MockGPU","backend":"metal","formats":["jpeg"]}'
  exit 0
fi
if [ "$1" = "--job" ]; then
  python3 - "$2" <<'PY'
import json, os, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    m = json.load(f)
for a in m["assets"]:
    p = os.path.join(m["exportDir"], a["outputName"])
    with open(p, "wb") as out:
        out.write(b"\xff\xd8\xff\xe0\x00\x06JFIF\xff\xd9")
    print(json.dumps({"event": "item_done", "index": a["index"]}), flush=True)
print(json.dumps({"event": "finished"}), flush=True)
PY
  exit 0
fi
exit 2
`
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

func writeSLOMockInferenceRunner(t *testing.T) []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return nil
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-inference.sh")
	sh := `#!/bin/sh
if [ "$1" = "--probe" ]; then
  echo '{"available":true,"gpu":{"available":true,"adapter":"MockGPU","backend":"metal"},"tasks":{"depth":{"available":true,"models":["depth-v2"],"defaultModel":"depth-v2","outputFormats":["png","jpg"],"defaultFormat":"png"},"denoise":{"available":true,"models":["scunet"],"defaultModel":"scunet","outputFormats":["exr","dng"],"defaultFormat":"exr"}}}'
  exit 0
fi
if [ "$1" = "--job" ]; then
  python3 - "$2" <<'PY'
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    m = json.load(f)
for a in m["assets"]:
    p = a["outputPath"]
    key = a["artifactKey"]
    if key.endswith(".png"):
        data = b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
    elif key.endswith(".jpg"):
        data = b"\xff\xd8\xff\xe0\x00\x06JFIF\xff\xd9"
    elif key.endswith(".exr"):
        data = b"\x76\x2f\x31\x01\x02\x00\x00\x00"
    else:
        data = b"II*\x00\x08\x00\x00\x00"
    with open(p, "wb") as out:
        out.write(data)
    print(json.dumps({"event": "item_done", "index": a["index"]}), flush=True)
print(json.dumps({"event": "finished"}), flush=True)
PY
  exit 0
fi
exit 2
`
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

func writeSLOMockCombineRunner(t *testing.T) []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return nil
	}
	script := filepath.Join(t.TempDir(), "mock-combine-slo.sh")
	sh := `#!/bin/sh
if [ "$1" = "--probe" ]; then
  echo '{"available":true,"ops":["mean","median","hdr-merge","focus-stack","panorama"],"maxFrames":32}'
  exit 0
fi
if [ "$1" = "--combine" ]; then
  python3 - "$2" <<'PY'
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    m = json.load(f)
exr = b"\x76\x2f\x31\x01\x02\x00\x00\x00"
with open(m["outputPath"], "wb") as out:
    out.write(exr)
if m.get("depthOutputPath"):
    with open(m["depthOutputPath"], "wb") as out:
        out.write(exr)
print(json.dumps({"stage": "done", "done": len(m["inputs"]), "total": len(m["inputs"]), "stats": {"width": 16, "height": 16, "frameCount": len(m["inputs"]), "peakLinear": 2.5, "hasHdrAboveOne": True}}), flush=True)
PY
  exit 0
fi
exit 2
`
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

type sloHarness struct {
	srv              *Server
	pinSrv           *Server
	idx              *index.Index
	assetID          string
	assetIDs         []string
	variantID        string
	handoffID        string
	importID         string
	presetID         string
	exportJobID      string
	exportEnabled    bool
	inferenceJobID   string
	inferenceEnabled bool
	combineJobID     string
	combineEnabled   bool
	cubeSHA256       string
	cubePayload      []byte
	thumbPayload     []byte
	auxPayload       []byte
	renderPayload    []byte
	opCounter        int
	importCounter    int
	variantCounter   int
}

func newSLOHarness(t *testing.T, assetCount int) *sloHarness {
	t.Helper()
	root := t.TempDir()
	photosDir := filepath.Join(root, "photos")
	importDir := filepath.Join(root, "imports")
	exportDir := filepath.Join(root, "exports")
	sidecarDir := filepath.Join(root, "sidecars")
	cacheDir := filepath.Join(root, "cache")
	for _, d := range []string{photosDir, importDir, exportDir, sidecarDir, cacheDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Build 6 distinct EXIF JPEG templates once so seeding assetCount files is fast.
	templates := [][]byte{
		makeTestEXIFJPEG(t, "Sony", "ILCE-7RM5", "FE 35mm F1.4 GM", 35, 14, 100, 1, 1000, "2025:01:10 08:00:00"),
		makeTestEXIFJPEG(t, "Canon", "Canon EOS R5", "RF85mm F1.2 L USM", 85, 28, 400, 1, 500, "2025:02:14 12:00:00"),
		makeTestEXIFJPEG(t, "Nikon", "Z 8", "NIKKOR Z 24-70mm f/2.8 S", 50, 28, 800, 1, 250, "2025:03:20 15:30:00"),
		makeTestEXIFJPEG(t, "FUJIFILM", "X-T5", "XF23mmF1.4 R LM WR", 23, 14, 1600, 1, 125, "2025:04:05 18:15:00"),
		makeTestEXIFJPEG(t, "Leica", "Q3", "SUMMILUX 1:1.7/28 ASPH.", 28, 17, 200, 1, 2000, "2025:05:11 09:45:00"),
		makeTestEXIFJPEG(t, "Sony", "ILCE-1", "FE 70-200mm F2.8 GM OSS II", 135, 40, 3200, 1, 60, "2025:06:22 20:00:00"),
	}
	for i := 0; i < assetCount; i++ {
		name := fmt.Sprintf("IMG_%04d.jpg", i)
		if err := os.WriteFile(filepath.Join(photosDir, name), templates[i%len(templates)], 0o644); err != nil {
			t.Fatal(err)
		}
	}

	folders := []config.FolderConfig{
		{ID: "main", Path: photosDir, Label: "Photos"},
		{ID: "imports", Path: importDir, Label: "Imports"},
	}
	idx, err := index.Open(filepath.Join(root, "index.db"), sidecarDir, folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}

	exportCmd := writeSLOMockExportRunner(t)
	inferenceCmd := writeSLOMockInferenceRunner(t)
	combineCmd := writeSLOMockCombineRunner(t)
	srv, err := New(Options{
		LibraryID:   "slo-lib",
		LibraryName: "SLO Library",
		Index:       idx,
		Thumbs:      thumb.NewService(cacheDir, 2),
		Storage: StorageOptions{
			ImportDir:        importDir,
			ExportDir:        exportDir,
			ExportCommand:    exportCmd,
			InferenceCommand: inferenceCmd,
			CombineCommand:   combineCmd,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Secondary server instance configured with PIN auth for realistic POST /auth/session timing.
	pinSrv := withProvider(t, srv, auth.ProviderSpec{PinHash: mustHashPIN(t, "4242")})

	assets, _, err := idx.Range(context.Background(), index.Filter{Sort: "name", Dir: "asc"}, 0, 20)
	if err != nil || len(assets) == 0 {
		t.Fatalf("seeded assets: err=%v len=%d", err, len(assets))
	}
	ids := make([]string, len(assets))
	for i, a := range assets {
		ids[i] = a.ID
	}

	cubePayload := []byte("TITLE \"SLO LUT\"\nLUT_3D_SIZE 2\n0.0 0.0 0.0\n1.0 0.0 0.0\n0.0 1.0 0.0\n1.0 1.0 0.0\n0.0 0.0 1.0\n1.0 0.0 1.0\n0.0 1.0 1.0\n1.0 1.0 1.0\n")
	cubeSum := sha256.Sum256(cubePayload)
	h := &sloHarness{
		srv:              srv,
		pinSrv:           pinSrv,
		idx:              idx,
		assetID:          ids[0],
		assetIDs:         ids,
		exportEnabled:    len(exportCmd) > 0,
		inferenceEnabled: len(inferenceCmd) > 0,
		combineEnabled:   len(combineCmd) > 0,
		cubeSHA256:       hex.EncodeToString(cubeSum[:]),
		cubePayload:      cubePayload,
		thumbPayload:     sampleJPEG(t, 16, 16, color.RGBA{R: 120, G: 90, B: 60, A: 255}),
		auxPayload:       samplePNG(t, 16, 16, color.RGBA{R: 20, G: 40, B: 60, A: 255}),
		renderPayload:    sampleJPEG(t, 32, 32, color.RGBA{R: 180, G: 120, B: 40, A: 255}),
	}

	// Seed recipe, variant, edit-thumbnail, aux channel, render, handoff, preset, import session, and export job.
	// POST timings end when the server accepts a job. Keep the index and
	// temporary folders alive until the mock runners finish writing.
	t.Cleanup(func() {
		deadline := time.Now().Add(10 * time.Second)
		for srv.ActiveInferenceCount() != 0 || srv.ActiveExportCount() != 0 || srv.ActiveCombineCount() != 0 {
			if time.Now().After(deadline) {
				t.Error("mock runners still active after SLO audit")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	h.seedFixtures(t)
	return h
}

func (h *sloHarness) do(srv *Server, method, target string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://127.0.0.1:8787"+target, bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:51000"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func (h *sloHarness) seedFixtures(t *testing.T) {
	t.Helper()
	// Warm thumbnail cache for assetID.
	if rec := h.do(h.srv, http.MethodGet, "/assets/"+h.assetID+"/blob?tier=t1", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("warm blob t1: %d", rec.Code)
	}
	// Seed rating, keywords, recipe, and variant via POST /ops.
	opsBody, _ := json.Marshal(map[string]any{
		"ops": []map[string]any{
			{"hlc": "0000019b8a000001-0001-slo", "device": "slo", "assetKey": h.assetID, "field": "rating", "value": 4},
			{"hlc": "0000019b8a000001-0002-slo", "device": "slo", "assetKey": h.assetID, "field": "recipe", "value": map[string]any{"exposure": 0.5, "contrast": 10}},
			{"hlc": "0000019b8a000001-0003-slo", "device": "slo", "assetKey": h.assetID, "field": "variant", "value": map[string]any{"id": "v_seed", "name": "B&W", "recipe": map[string]any{"saturation": -1}}},
		},
	})
	if rec := h.do(h.srv, http.MethodPost, "/ops", opsBody, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("seed ops: %d %s", rec.Code, rec.Body.String())
	}
	h.variantID = "v_seed"

	// Seed edit-thumbnail, aux channel, render, handoff, preset.
	if rec := h.do(h.srv, http.MethodPut, "/assets/"+h.assetID+"/edit-thumbnail", h.thumbPayload, map[string]string{"Content-Type": "image/jpeg"}); rec.Code != http.StatusOK {
		t.Fatalf("seed edit-thumb: %d %s", rec.Code, rec.Body.String())
	}
	if rec := h.do(h.srv, http.MethodPut, "/assets/"+h.assetID+"/aux/depth", h.auxPayload, map[string]string{"Content-Type": "image/png"}); rec.Code != http.StatusOK {
		t.Fatalf("seed aux: %d %s", rec.Code, rec.Body.String())
	}
	if rec := h.do(h.srv, http.MethodPut, "/blobs/cube/"+h.cubeSHA256, h.cubePayload, map[string]string{"Content-Type": "text/plain"}); rec.Code != http.StatusOK {
		t.Fatalf("seed cube blob: %d %s", rec.Code, rec.Body.String())
	}
	if rec := h.do(h.srv, http.MethodPost, "/assets/"+h.assetID+"/renders", h.renderPayload, map[string]string{"Content-Type": "image/jpeg", "X-HDRToys-Filename": "seed.jpg"}); rec.Code != http.StatusOK {
		t.Fatalf("seed render: %d %s", rec.Code, rec.Body.String())
	}
	hoRec := h.do(h.srv, http.MethodPost, "/handoff", []byte(`{"v":1,"assetId":"`+h.assetID+`"}`), map[string]string{"Content-Type": "application/json"})
	if hoRec.Code != http.StatusOK {
		t.Fatalf("seed handoff: %d %s", hoRec.Code, hoRec.Body.String())
	}
	var ho struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(hoRec.Body.Bytes(), &ho)
	h.handoffID = ho.ID

	h.presetID = "preset_seed"
	if rec := h.do(h.srv, http.MethodPut, "/presets/"+h.presetID, []byte(`{"name":"Seed Look","group":"Film","recipe":{"exposure":0.2}}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("seed preset: %d %s", rec.Code, rec.Body.String())
	}

	// Seed an import session.
	sum := sha256.Sum256(h.thumbPayload)
	impReq, _ := json.Marshal(map[string]any{
		"source": "remote",
		"items": []map[string]any{{
			"clientId": "c_seed",
			"name":     "seed_import.jpg",
			"size":     len(h.thumbPayload),
			"sha256":   hex.EncodeToString(sum[:]),
		}},
	})
	impRec := h.do(h.srv, http.MethodPost, "/imports", impReq, map[string]string{"Content-Type": "application/json"})
	if impRec.Code != http.StatusCreated {
		t.Fatalf("seed import: %d %s", impRec.Code, impRec.Body.String())
	}
	var imp struct {
		ImportID string `json:"importId"`
	}
	_ = json.Unmarshal(impRec.Body.Bytes(), &imp)
	h.importID = imp.ImportID

	// Seed a completed export batch job if mock runner is available.
	if h.exportEnabled {
		expReq, _ := json.Marshal(map[string]any{
			"assets":  []map[string]any{{"id": h.assetID}},
			"options": map[string]any{"format": "jpeg", "quality": 85},
		})
		expRec := h.do(h.srv, http.MethodPost, "/exports/batch", expReq, map[string]string{"Content-Type": "application/json"})
		if expRec.Code != http.StatusAccepted {
			t.Fatalf("seed export: %d %s", expRec.Code, expRec.Body.String())
		}
		var job struct {
			JobID  string `json:"jobId"`
			Status string `json:"status"`
		}
		_ = json.Unmarshal(expRec.Body.Bytes(), &job)
		h.exportJobID = job.JobID
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			poll := h.do(h.srv, http.MethodGet, "/exports/"+h.exportJobID, nil, nil)
			_ = json.Unmarshal(poll.Body.Bytes(), &job)
			if job.Status == "completed" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if job.Status != "completed" {
			t.Fatalf("seed export job did not complete (status=%q)", job.Status)
		}
	}

	// Seed a completed inference job if mock runner is available.
	if h.inferenceEnabled {
		infReq, _ := json.Marshal(map[string]any{
			"assetId": h.assetID,
			"options": map[string]any{"format": "png"},
		})
		infRec := h.do(h.srv, http.MethodPost, "/inference/depth", infReq, map[string]string{"Content-Type": "application/json"})
		if infRec.Code != http.StatusAccepted {
			t.Fatalf("seed inference: %d %s", infRec.Code, infRec.Body.String())
		}
		var job struct {
			JobID  string `json:"jobId"`
			Status string `json:"status"`
		}
		_ = json.Unmarshal(infRec.Body.Bytes(), &job)
		h.inferenceJobID = job.JobID
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			poll := h.do(h.srv, http.MethodGet, "/inference/jobs/"+h.inferenceJobID, nil, nil)
			_ = json.Unmarshal(poll.Body.Bytes(), &job)
			if job.Status == "completed" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if job.Status != "completed" {
			t.Fatalf("seed inference job did not complete (status=%q)", job.Status)
		}
	}

	// Seed a completed combine job (focus-stack with depth map) if mock runner is available.
	if h.combineEnabled && len(h.assetIDs) >= 2 {
		cmbReq, _ := json.Marshal(map[string]any{
			"op":       "focus-stack",
			"assetIds": h.assetIDs[:2],
			"options":  map[string]any{"includeDepthMap": true, "persistToLibrary": false},
		})
		cmbRec := h.do(h.srv, http.MethodPost, "/combine", cmbReq, map[string]string{"Content-Type": "application/json"})
		if cmbRec.Code != http.StatusAccepted {
			t.Fatalf("seed combine: %d %s", cmbRec.Code, cmbRec.Body.String())
		}
		var job struct {
			JobID  string `json:"jobId"`
			Status string `json:"status"`
		}
		_ = json.Unmarshal(cmbRec.Body.Bytes(), &job)
		h.combineJobID = job.JobID
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			poll := h.do(h.srv, http.MethodGet, "/combine/"+h.combineJobID, nil, nil)
			_ = json.Unmarshal(poll.Body.Bytes(), &job)
			if job.Status == "completed" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if job.Status != "completed" {
			t.Fatalf("seed combine job did not complete (status=%q)", job.Status)
		}
	}
}

func (h *sloHarness) probeRoute(t *testing.T, key string, iter int) (time.Duration, int) {
	t.Helper()
	var (
		srv     = h.srv
		method  string
		target  string
		body    []byte
		headers map[string]string
	)
	switch key {
	case "GET /":
		method, target = http.MethodGet, "/"
		headers = map[string]string{"Accept": "application/json"}
	case "GET /open":
		method, target = http.MethodGet, "/open?a="+h.assetID
	case "GET /h/{id}":
		method, target = http.MethodGet, "/h/"+h.handoffID
	case "GET /capabilities":
		method, target = http.MethodGet, "/capabilities"
	case "POST /auth/session":
		srv = h.pinSrv
		method, target = http.MethodPost, "/auth/session"
		body = []byte(`{"pin":"4242"}`)
		headers = map[string]string{"Content-Type": "application/json"}
	case "GET /assets/count":
		method, target = http.MethodGet, "/assets/count?camera=Sony+ILCE-7RM5&isoMin=100"
	case "GET /assets/facets":
		method, target = http.MethodGet, "/assets/facets"
	case "GET /assets/range":
		method, target = http.MethodGet, "/assets/range?offset=0&limit=200&fields=grid&sort=focalLength_desc&dir=desc"
	case "GET /assets":
		method, target = http.MethodGet, "/assets?limit=100&fields=grid&sort=camera_asc"
	case "GET /assets/{id}":
		method, target = http.MethodGet, "/assets/"+h.assetID
	case "GET /assets/{id}/blob":
		method, target = http.MethodGet, "/assets/"+h.assetID+"/blob?tier=t1"
	case "GET /assets/{id}/file":
		method, target = http.MethodGet, "/assets/"+h.assetID+"/file?tier=original"
	case "GET /assets/{id}/recipe":
		method, target = http.MethodGet, "/assets/"+h.assetID+"/recipe"
	case "POST /assets/{id}/rating":
		method, target = http.MethodPost, "/assets/"+h.assetID+"/rating"
		body = []byte(fmt.Sprintf(`{"rating":%d}`, (iter%5)+1))
		headers = map[string]string{"Content-Type": "application/json"}
	case "GET /assets/{id}/variants":
		method, target = http.MethodGet, "/assets/"+h.assetID+"/variants"
	case "GET /assets/{id}/variants/{variantId}/recipe":
		method, target = http.MethodGet, "/assets/"+h.assetID+"/variants/"+h.variantID+"/recipe"
	case "DELETE /assets/{id}/variants/{variantId}":
		// Create a disposable variant outside the timer so DELETE measures realistic delete work.
		h.variantCounter++
		vid := fmt.Sprintf("v_del_%d", h.variantCounter)
		h.opCounter++
		setupBody, _ := json.Marshal(map[string]any{
			"ops": []map[string]any{{
				"hlc":      fmt.Sprintf("0000019b8a10%04x-%04x-slo", h.opCounter, iter),
				"device":   "slo",
				"assetKey": h.assetID,
				"field":    "variant",
				"value":    map[string]any{"id": vid, "name": "Temp", "recipe": map[string]any{"exposure": 0.1}},
			}},
		})
		_ = h.do(h.srv, http.MethodPost, "/ops", setupBody, map[string]string{"Content-Type": "application/json"})
		method, target = http.MethodDelete, "/assets/"+h.assetID+"/variants/"+vid
	case "PUT /assets/{id}/edit-thumbnail":
		method, target = http.MethodPut, "/assets/"+h.assetID+"/edit-thumbnail"
		body = h.thumbPayload
		headers = map[string]string{"Content-Type": "image/jpeg"}
	case "GET /assets/{id}/aux/{channel}":
		method, target = http.MethodGet, "/assets/"+h.assetID+"/aux/depth"
	case "PUT /assets/{id}/aux/{channel}":
		method, target = http.MethodPut, "/assets/"+h.assetID+"/aux/depth"
		body = h.auxPayload
		headers = map[string]string{"Content-Type": "image/png"}
	case "DELETE /assets/{id}/aux/{channel}":
		_ = h.do(h.srv, http.MethodPut, "/assets/"+h.assetID+"/aux/depth", h.auxPayload, map[string]string{"Content-Type": "image/png"})
		method, target = http.MethodDelete, "/assets/"+h.assetID+"/aux/depth"
	case "GET /assets/{id}/artifacts":
		method, target = http.MethodGet, "/assets/"+h.assetID+"/artifacts"
	case "HEAD /assets/{id}/artifacts/{artifact}":
		_ = h.do(h.srv, http.MethodPut, "/assets/"+h.assetID+"/artifacts/depth.png", h.auxPayload, map[string]string{"Content-Type": "image/png"})
		method, target = http.MethodHead, "/assets/"+h.assetID+"/artifacts/depth.png"
	case "GET /assets/{id}/artifacts/{artifact}":
		_ = h.do(h.srv, http.MethodPut, "/assets/"+h.assetID+"/artifacts/depth.png", h.auxPayload, map[string]string{"Content-Type": "image/png"})
		method, target = http.MethodGet, "/assets/"+h.assetID+"/artifacts/depth.png"
	case "PUT /assets/{id}/artifacts/{artifact}":
		method, target = http.MethodPut, "/assets/"+h.assetID+"/artifacts/mask.slo.png"
		body = h.auxPayload
		headers = map[string]string{"Content-Type": "image/png"}
	case "DELETE /assets/{id}/artifacts/{artifact}":
		_ = h.do(h.srv, http.MethodPut, "/assets/"+h.assetID+"/artifacts/mask.del.png", h.auxPayload, map[string]string{"Content-Type": "image/png"})
		method, target = http.MethodDelete, "/assets/"+h.assetID+"/artifacts/mask.del.png"
	case "POST /assets/{id}/renders":
		method, target = http.MethodPost, "/assets/"+h.assetID+"/renders"
		body = h.renderPayload
		headers = map[string]string{"Content-Type": "image/jpeg", "X-HDRToys-Filename": fmt.Sprintf("r_%d.jpg", iter)}
	case "GET /assets/{id}/renders":
		method, target = http.MethodGet, "/assets/"+h.assetID+"/renders"
	case "POST /ops":
		h.opCounter++
		method, target = http.MethodPost, "/ops"
		body, _ = json.Marshal(map[string]any{
			"ops": []map[string]any{{
				"hlc":      fmt.Sprintf("0000019b8a20%04x-%04x-slo", h.opCounter, iter),
				"device":   "slo",
				"assetKey": h.assetIDs[iter%len(h.assetIDs)],
				"field":    "rating",
				"value":    (iter % 5) + 1,
			}},
		})
		headers = map[string]string{"Content-Type": "application/json"}
	case "GET /changes":
		method, target = http.MethodGet, "/changes?limit=100"
	case "POST /handoff":
		method, target = http.MethodPost, "/handoff"
		body = []byte(`{"v":1,"assetId":"` + h.assetID + `"}`)
		headers = map[string]string{"Content-Type": "application/json"}
	case "GET /handoff/{id}":
		method, target = http.MethodGet, "/handoff/"+h.handoffID
	case "POST /imports":
		h.importCounter++
		payload := append([]byte(nil), h.thumbPayload...)
		payload = append(payload, byte(h.importCounter), byte(h.importCounter>>8))
		sum := sha256.Sum256(payload)
		method, target = http.MethodPost, "/imports"
		body, _ = json.Marshal(map[string]any{
			"source": "remote",
			"items": []map[string]any{{
				"clientId": "c1",
				"name":     fmt.Sprintf("imp_%d.jpg", h.importCounter),
				"size":     len(payload),
				"sha256":   hex.EncodeToString(sum[:]),
			}},
		})
		headers = map[string]string{"Content-Type": "application/json"}
	case "GET /imports/{importId}":
		method, target = http.MethodGet, "/imports/"+h.importID
	case "PUT /imports/{importId}/items/{clientId}":
		h.importCounter++
		payload := append([]byte(nil), h.thumbPayload...)
		payload = append(payload, byte(h.importCounter), byte(h.importCounter>>8))
		sum := sha256.Sum256(payload)
		impReq, _ := json.Marshal(map[string]any{
			"source": "remote",
			"items": []map[string]any{{
				"clientId": "u1",
				"name":     fmt.Sprintf("up_%d.jpg", h.importCounter),
				"size":     len(payload),
				"sha256":   hex.EncodeToString(sum[:]),
			}},
		})
		impRec := h.do(h.srv, http.MethodPost, "/imports", impReq, map[string]string{"Content-Type": "application/json"})
		var imp struct {
			ImportID string `json:"importId"`
		}
		_ = json.Unmarshal(impRec.Body.Bytes(), &imp)
		method, target = http.MethodPut, "/imports/"+imp.ImportID+"/items/u1"
		body = payload
		headers = map[string]string{"Content-Type": "image/jpeg", "X-Content-SHA256": hex.EncodeToString(sum[:])}
	case "PUT /imports/{importId}/items/{clientId}/recipe":
		method, target = http.MethodPut, "/imports/"+h.importID+"/items/c_seed/recipe"
		body = []byte(`{"recipe":{"exposure":0.3},"device":"slo"}`)
		headers = map[string]string{"Content-Type": "application/json"}
	case "POST /exports/batch":
		method, target = http.MethodPost, "/exports/batch"
		body, _ = json.Marshal(map[string]any{
			"assets":  []map[string]any{{"id": h.assetID}},
			"options": map[string]any{"format": "jpeg", "quality": 80},
		})
		headers = map[string]string{"Content-Type": "application/json"}
	case "GET /exports":
		method, target = http.MethodGet, "/exports?assetId="+h.assetID
	case "GET /exports/{jobId}":
		method, target = http.MethodGet, "/exports/"+h.exportJobID
	case "DELETE /exports/{jobId}":
		jobID := h.exportJobID
		if h.exportEnabled {
			expReq, _ := json.Marshal(map[string]any{"assets": []map[string]any{{"id": h.assetID}}})
			expRec := h.do(h.srv, http.MethodPost, "/exports/batch", expReq, map[string]string{"Content-Type": "application/json"})
			var job struct {
				JobID string `json:"jobId"`
			}
			_ = json.Unmarshal(expRec.Body.Bytes(), &job)
			jobID = job.JobID
		}
		method, target = http.MethodDelete, "/exports/"+jobID
	case "GET /exports/{jobId}/events":
		method, target = http.MethodGet, "/exports/"+h.exportJobID+"/events"
	case "GET /exports/{jobId}/items/{index}/file":
		method, target = http.MethodGet, "/exports/"+h.exportJobID+"/items/0/file"
	case "GET /exports/{jobId}/archive":
		method, target = http.MethodGet, "/exports/"+h.exportJobID+"/archive"
	case "GET /presets":
		method, target = http.MethodGet, "/presets"
	case "GET /presets/{presetId}":
		method, target = http.MethodGet, "/presets/"+h.presetID
	case "PUT /presets/{presetId}":
		method, target = http.MethodPut, fmt.Sprintf("/presets/p_slo_%d", iter%5)
		body = []byte(`{"name":"SLO Preset","group":"Test","recipe":{"contrast":5}}`)
		headers = map[string]string{"Content-Type": "application/json"}
	case "DELETE /presets/{presetId}":
		pid := fmt.Sprintf("p_del_%d", iter)
		_ = h.do(h.srv, http.MethodPut, "/presets/"+pid, []byte(`{"name":"Del","recipe":{}}`), map[string]string{"Content-Type": "application/json"})
		method, target = http.MethodDelete, "/presets/"+pid
	case "GET /blobs/cube":
		method, target = http.MethodGet, "/blobs/cube"
	case "POST /blobs/cube":
		method, target = http.MethodPost, "/blobs/cube"
		body = h.cubePayload
		headers = map[string]string{"Content-Type": "text/plain"}
	case "HEAD /blobs/cube/{sha256}":
		method, target = http.MethodHead, "/blobs/cube/"+h.cubeSHA256
	case "GET /blobs/cube/{sha256}":
		method, target = http.MethodGet, "/blobs/cube/"+h.cubeSHA256
	case "PUT /blobs/cube/{sha256}":
		method, target = http.MethodPut, "/blobs/cube/"+h.cubeSHA256
		body = h.cubePayload
		headers = map[string]string{"Content-Type": "text/plain"}
	case "DELETE /blobs/cube/{sha256}":
		delPayload := []byte(fmt.Sprintf("TITLE \"Del %d\"\nLUT_3D_SIZE 2\n0.0 0.0 0.0\n1.0 1.0 1.0\n", iter))
		delSum := sha256.Sum256(delPayload)
		delHex := hex.EncodeToString(delSum[:])
		_ = h.do(h.srv, http.MethodPut, "/blobs/cube/"+delHex, delPayload, map[string]string{"Content-Type": "text/plain"})
		method, target = http.MethodDelete, "/blobs/cube/"+delHex
	case "POST /inference/depth":
		method, target = http.MethodPost, "/inference/depth"
		body, _ = json.Marshal(map[string]any{"assetId": h.assetID, "options": map[string]any{"format": "png"}})
		headers = map[string]string{"Content-Type": "application/json"}
	case "POST /inference/denoise":
		method, target = http.MethodPost, "/inference/denoise"
		body, _ = json.Marshal(map[string]any{"assetId": h.assetID, "options": map[string]any{"format": "exr"}})
		headers = map[string]string{"Content-Type": "application/json"}
	case "GET /inference/jobs":
		method, target = http.MethodGet, "/inference/jobs?assetId="+h.assetID
	case "GET /inference/jobs/{jobId}":
		method, target = http.MethodGet, "/inference/jobs/"+h.inferenceJobID
	case "DELETE /inference/jobs/{jobId}":
		jobID := h.inferenceJobID
		if h.inferenceEnabled {
			reqBody, _ := json.Marshal(map[string]any{"assetId": h.assetID})
			rec := h.do(h.srv, http.MethodPost, "/inference/depth", reqBody, map[string]string{"Content-Type": "application/json"})
			var job struct {
				JobID string `json:"jobId"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &job)
			jobID = job.JobID
		}
		method, target = http.MethodDelete, "/inference/jobs/"+jobID
	case "GET /inference/jobs/{jobId}/events":
		method, target = http.MethodGet, "/inference/jobs/"+h.inferenceJobID+"/events"
	case "GET /inference/jobs/{jobId}/items/{index}/result":
		method, target = http.MethodGet, "/inference/jobs/"+h.inferenceJobID+"/items/0/result"
	case "POST /combine":
		method, target = http.MethodPost, "/combine"
		body, _ = json.Marshal(map[string]any{"op": "mean", "assetIds": h.assetIDs[:2], "options": map[string]any{"persistToLibrary": false}})
		headers = map[string]string{"Content-Type": "application/json"}
	case "GET /combine/{jobId}":
		method, target = http.MethodGet, "/combine/"+h.combineJobID
	case "DELETE /combine/{jobId}":
		jobID := h.combineJobID
		if h.combineEnabled {
			reqBody, _ := json.Marshal(map[string]any{"op": "mean", "assetIds": h.assetIDs[:2]})
			rec := h.do(h.srv, http.MethodPost, "/combine", reqBody, map[string]string{"Content-Type": "application/json"})
			var job struct {
				JobID string `json:"jobId"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &job)
			jobID = job.JobID
		}
		method, target = http.MethodDelete, "/combine/"+jobID
	case "GET /combine/{jobId}/events":
		method, target = http.MethodGet, "/combine/"+h.combineJobID+"/events"
	case "GET /combine/{jobId}/result":
		method, target = http.MethodGet, "/combine/"+h.combineJobID+"/result"
	case "GET /combine/{jobId}/depth":
		method, target = http.MethodGet, "/combine/"+h.combineJobID+"/depth"
	case "POST /__dev/fault":
		method, target = http.MethodPost, "/__dev/fault"
		body = []byte(`{}`)
		headers = map[string]string{"Content-Type": "application/json"}
	case "GET /__dev/stats":
		method, target = http.MethodGet, "/__dev/stats"
	case "POST /__dev/reset":
		method, target = http.MethodPost, "/__dev/reset"
	default:
		t.Fatalf("SLO audit harness has no probe for route %q — add one when adding a route", key)
	}

	start := time.Now()
	rec := h.do(srv, method, target, body, headers)
	elapsed := time.Since(start)
	return elapsed, rec.Code
}

func percentileMs(samples []time.Duration, p float64) float64 {
	cp := append([]time.Duration(nil), samples...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := int(math.Ceil(p*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return float64(cp[idx].Microseconds()) / 1000.0
}

// TestEveryEndpointSLODocumentedAndWithinBudget enforces two invariants across
// EVERY registered route in srv.Routes():
//  1. Every route appears in docs/SLOS.md with matching SLOBudgetMs and
//     SLOBudgetMs <= FirstPrinciplesBoundMs.
//  2. Live p95 measured on a realistic seeded library stays within SLOBudgetMs
//     (scaled by sloRaceMultiplier only under -race).
func TestEveryEndpointSLODocumentedAndWithinBudget(t *testing.T) {
	h := newSLOHarness(t, 250)
	doc := loadSLODoc(t)

	// Run POST /__dev/reset last because it wipes sidecars and rescans.
	routes := h.srv.Routes()
	sort.SliceStable(routes, func(i, j int) bool {
		ki, kj := normalizeRouteKey(routes[i]), normalizeRouteKey(routes[j])
		if ki == "POST /__dev/reset" {
			return false
		}
		if kj == "POST /__dev/reset" {
			return true
		}
		return false
	})

	routeSet := map[string]RouteSpec{}
	for _, r := range routes {
		key := normalizeRouteKey(r)
		routeSet[key] = r
	}

	// Verify docs/SLOS.md covers every active route with exact SLOBudgetMs parity.
	for _, r := range routes {
		key := normalizeRouteKey(r)
		entry, ok := doc[key]
		if !ok {
			t.Errorf("route %q (SLOBudgetMs=%d) is missing from docs/SLOS.md", key, r.SLOBudgetMs)
			continue
		}
		if entry.effectiveSLOMs != r.SLOBudgetMs {
			t.Errorf("route %q: docs/SLOS.md effective SLO = %dms, RouteSpec.SLOBudgetMs = %dms", key, entry.effectiveSLOMs, r.SLOBudgetMs)
		}
		if r.SLOBudgetMs > entry.firstPrinciples {
			t.Errorf("route %q: SLOBudgetMs=%dms exceeds first-principles bound %dms", key, r.SLOBudgetMs, entry.firstPrinciples)
		}
	}
	for ep := range doc {
		if _, exists := routeSet[ep]; !exists {
			if strings.Contains(ep, "/__dev/") && !HasTestRoutes() {
				continue
			}
			t.Errorf("docs/SLOS.md documents %q, which is not in srv.Routes()", ep)
		}
	}

	// Measure live p95 across every registered route.
	for _, r := range routes {
		key := normalizeRouteKey(r)
		if !h.exportEnabled && strings.Contains(key, "/exports") {
			continue
		}
		if !h.inferenceEnabled && strings.Contains(key, "/inference") {
			continue
		}
		iters := 20
		switch key {
		case "POST /__dev/reset":
			iters = 3
		case "POST /auth/session", "POST /exports/batch", "POST /inference/depth", "POST /inference/denoise":
			iters = 8
		}
		// Warmup once.
		_, code := h.probeRoute(t, key, 0)
		if code >= 400 {
			t.Errorf("%s warmup returned HTTP %d (expected 2xx/3xx happy path)", key, code)
		}
		samples := make([]time.Duration, 0, iters)
		for i := 1; i <= iters; i++ {
			dur, status := h.probeRoute(t, key, i)
			if status >= 400 {
				t.Errorf("%s iter %d returned HTTP %d (expected 2xx/3xx happy path)", key, i, status)
			}
			samples = append(samples, dur)
		}
		p50 := percentileMs(samples, 0.50)
		p95 := percentileMs(samples, 0.95)
		budget := float64(r.SLOBudgetMs)
		t.Logf("SLO %-44s p50=%6.2fms  p95=%6.2fms  budget=%4dms", key, p50, p95, r.SLOBudgetMs)
		if sloEnforceLatency && p95 > budget {
			t.Errorf("%s p95=%.2fms exceeded ratcheted SLOBudgetMs=%dms", key, p95, r.SLOBudgetMs)
		}
	}
}
