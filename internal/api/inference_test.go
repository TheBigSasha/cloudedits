package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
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

func writeMockInferenceRunner(t *testing.T, probeJSON string, sleepSec string, corruptOutput bool) []string {
	return writeMockInferenceRunnerWithDims(t, probeJSON, sleepSec, corruptOutput, 0, 0)
}

func writeMockInferenceRunnerWithDims(t *testing.T, probeJSON string, sleepSec string, corruptOutput bool, forceW, forceH int) []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell mock runner test runs on unix")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-inference.py")
	corruptFlag := "False"
	if corruptOutput {
		corruptFlag = "True"
	}
	scriptBody := "#!/usr/bin/env python3\n" +
		"import json, os, struct, sys, time\n\n" +
		"PROBE_JSON = " + strconvQuote(probeJSON) + "\n" +
		"SLEEP_SEC = " + sleepSec + "\n" +
		"CORRUPT = " + corruptFlag + "\n" +
		"FORCE_W = " + strconvQuoteInt(forceW) + "\n" +
		"FORCE_H = " + strconvQuoteInt(forceH) + "\n\n" +
		"def build_exr(w, h, tag):\n" +
		"    hdr = bytearray(b'\\x76\\x2f\\x31\\x01\\x02\\x00\\x00\\x00')\n" +
		"    hdr += b'dataWindow\\x00box2i\\x00'\n" +
		"    hdr += struct.pack('<Iiiii', 16, 0, 0, max(0, w - 1), max(0, h - 1))\n" +
		"    hdr += b'\\x00' + tag\n" +
		"    return bytes(hdr)\n\n" +
		"def build_dng(w, h, tag):\n" +
		"    hdr = bytearray(b'II')\n" +
		"    hdr += struct.pack('<HIH', 42, 8, 2)\n" +
		"    hdr += struct.pack('<HHII', 256, 4, 1, w)\n" +
		"    hdr += struct.pack('<HHII', 257, 4, 1, h)\n" +
		"    hdr += struct.pack('<I', 0) + tag\n" +
		"    return bytes(hdr)\n\n" +
		"if '--probe' in sys.argv:\n" +
		"    if PROBE_JSON == '__FAIL__':\n" +
		"        sys.stderr.write('model runtime unavailable\\n')\n" +
		"        sys.exit(1)\n" +
		"    print(PROBE_JSON)\n" +
		"    sys.exit(0)\n\n" +
		"if '--job' in sys.argv:\n" +
		"    manifest_path = sys.argv[sys.argv.index('--job') + 1]\n" +
		"    with open(manifest_path, 'r', encoding='utf-8') as f:\n" +
		"        m = json.load(f)\n" +
		"    for a in m['assets']:\n" +
		"        if SLEEP_SEC > 0:\n" +
		"            time.sleep(SLEEP_SEC)\n" +
		"        out_path = a['outputPath']\n" +
		"        key = a['artifactKey']\n" +
		"        w = FORCE_W if FORCE_W > 0 else (a.get('sourceWidth') or 80)\n" +
		"        h = FORCE_H if FORCE_H > 0 else (a.get('sourceHeight') or 60)\n" +
		"        tag = a['id'].encode('utf-8')\n" +
		"        if CORRUPT:\n" +
		"            payload = b'CORRUPT-NOT-AN-IMAGE'\n" +
		"        elif key.endswith('.png'):\n" +
		"            payload = b'\\x89PNG\\r\\n\\x1a\\n\\x00\\x00\\x00\\rIHDR' + tag\n" +
		"        elif key.endswith('.jpg'):\n" +
		"            payload = b'\\xff\\xd8\\xff\\xe0\\x00\\x06JFIF' + tag + b'\\xff\\xd9'\n" +
		"        elif key.endswith('.exr'):\n" +
		"            payload = build_exr(w, h, tag)\n" +
		"        elif key.endswith('.dng'):\n" +
		"            payload = build_dng(w, h, tag)\n" +
		"        else:\n" +
		"            payload = b'unknown'\n" +
		"        tmp = out_path + '.tmp'\n" +
		"        with open(tmp, 'wb') as out:\n" +
		"            out.write(payload)\n" +
		"        os.replace(tmp, out_path)\n" +
		"        print(json.dumps({'event': 'item_done', 'index': a['index']}), flush=True)\n" +
		"    print(json.dumps({'event': 'finished'}), flush=True)\n" +
		"    sys.exit(0)\n\n" +
		"sys.exit(2)\n"

	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{"python3", script}
}

func strconvQuoteInt(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func testJPEGWithDims(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestInferenceCapabilitiesProbeMatrix(t *testing.T) {
	// 1. Unconfigured: accurately advertises unavailable, rejects POST with 409.
	srv, _, _ := newTestServerWithStorage(t, api.StorageOptions{})
	rec := doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("capabilities status=%d", rec.Code)
	}
	var caps struct {
		Caps struct {
			Inference struct {
				Enabled bool   `json:"enabled"`
				Reason  string `json:"reason"`
				GPU     struct {
					Available bool `json:"available"`
				} `json:"gpu"`
				Tasks map[string]struct {
					Available bool   `json:"available"`
					Reason    string `json:"reason"`
				} `json:"tasks"`
			} `json:"inference"`
		} `json:"caps"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &caps)
	if caps.Caps.Inference.Enabled || caps.Caps.Inference.Reason != "inference-cli-unconfigured" || caps.Caps.Inference.GPU.Available {
		t.Fatalf("unexpected unconfigured inference caps: %+v", caps.Caps.Inference)
	}
	if caps.Caps.Inference.Tasks["depth"].Available || caps.Caps.Inference.Tasks["denoise"].Available {
		t.Fatalf("expected depth and denoise unavailable when unconfigured: %+v", caps.Caps.Inference.Tasks)
	}
	postDepth := doReq(t, srv, http.MethodPost, "/inference/depth", []byte(`{"assetId":"x"}`), map[string]string{"Content-Type": "application/json"})
	if postDepth.Code != http.StatusConflict {
		t.Fatalf("POST /inference/depth unconfigured: %d, want 409", postDepth.Code)
	}

	// 2. Failing probe: advertises probe-failed cleanly without crashing.
	failCmd := writeMockInferenceRunner(t, "__FAIL__", "0", false)
	srv.SetStorage(api.StorageOptions{InferenceCommand: failCmd})
	rec = doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &caps)
	if caps.Caps.Inference.Enabled || caps.Caps.Inference.Reason != "probe-failed" {
		t.Fatalf("expected probe-failed caps, got: %+v", caps.Caps.Inference)
	}

	// 3. Partial host (no GPU, depth CPU weights installed, denoise weights missing).
	partialProbe := `{"available":true,"gpu":{"available":false},"tasks":{"depth":{"available":true,"models":["depth-small"],"defaultModel":"depth-small","outputFormats":["png","jpg"],"defaultFormat":"png"},"denoise":{"available":false,"reason":"weights-missing","message":"denoise weights not installed","models":[],"outputFormats":[]}}}`
	partialCmd := writeMockInferenceRunner(t, partialProbe, "0", false)
	srv.SetStorage(api.StorageOptions{InferenceCommand: partialCmd})
	rec = doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &caps)
	if !caps.Caps.Inference.Enabled || caps.Caps.Inference.GPU.Available {
		t.Fatalf("expected enabled=true gpu.available=false for partial host, got: %+v", caps.Caps.Inference)
	}
	if !caps.Caps.Inference.Tasks["depth"].Available || caps.Caps.Inference.Tasks["denoise"].Available || caps.Caps.Inference.Tasks["denoise"].Reason != "weights-missing" {
		t.Fatalf("unexpected partial tasks: %+v", caps.Caps.Inference.Tasks)
	}
	// Submitting denoise returns 409 with weights-missing instead of fabricating fake outputs.
	postDenoise := doReq(t, srv, http.MethodPost, "/inference/denoise", []byte(`{"assetId":"x"}`), map[string]string{"Content-Type": "application/json"})
	if postDenoise.Code != http.StatusConflict || !strings.Contains(postDenoise.Body.String(), "weights-missing") {
		t.Fatalf("POST /inference/denoise missing weights: code=%d body=%s", postDenoise.Code, postDenoise.Body.String())
	}

	// 4. Unified ExportCommand advertising inference in --probe works seamlessly.
	unifiedProbe := `{"available":true,"adapter":"UnifiedGPU","backend":"metal","formats":["jpeg"],"inference":{"available":true,"gpu":{"available":true,"adapter":"UnifiedGPU","backend":"metal"},"tasks":{"depth":{"available":true,"models":["depth-v2"],"outputFormats":["png"]},"denoise":{"available":false,"reason":"gpu-vram-low","models":[],"outputFormats":[]}}}}`
	unifiedCmd := writeMockInferenceRunner(t, unifiedProbe, "0", false)
	srv.SetStorage(api.StorageOptions{ExportCommand: unifiedCmd})
	rec = doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &caps)
	if !caps.Caps.Inference.Enabled || !caps.Caps.Inference.Tasks["depth"].Available || caps.Caps.Inference.Tasks["denoise"].Reason != "gpu-vram-low" {
		t.Fatalf("expected unified runner inference caps, got: %+v", caps.Caps.Inference)
	}
}

func TestInferenceDepthAndDenoiseEndToEndLifecycle(t *testing.T) {
	fullProbe := `{"available":true,"gpu":{"available":true,"adapter":"TestGPU","backend":"metal"},"tasks":{"depth":{"available":true,"models":["depth-v2-small","depth-v2-large"],"defaultModel":"depth-v2-small","outputFormats":["png","jpg"],"defaultFormat":"png"},"denoise":{"available":true,"models":["scunet-color","drunet-gat-base"],"defaultModel":"scunet-color","outputFormats":["exr","dng"],"defaultFormat":"exr"}}}`
	cmd := writeMockInferenceRunner(t, fullProbe, "0", false)
	srv, idx, photosDir := newTestServerWithStorage(t, api.StorageOptions{InferenceCommand: cmd, Models: &config.ModelsConfig{Tasks: map[string]config.TaskModelConfig{
		"denoise": {Model: "drunet-gat-base", Backend: "local"},
	}}})

	orig1 := testJPEGWithDims(t, 80, 60, color.RGBA{11, 22, 33, 255})
	orig2 := testJPEGWithDims(t, 120, 90, color.RGBA{44, 55, 66, 255})
	if err := os.WriteFile(filepath.Join(photosDir, "frame1.jpg"), orig1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photosDir, "frame2.jpg"), orig2, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assets, _, err := idx.Range(context.Background(), index.Filter{Sort: "name", Dir: "asc"}, 0, 10)
	if err != nil || len(assets) != 2 {
		t.Fatalf("seeded assets=%d err=%v", len(assets), err)
	}

	// 1. Submit single-asset Depth inference job.
	depthBody, _ := json.Marshal(map[string]any{
		"assetId": assets[0].ID,
		"options": map[string]any{"model": "depth-v2-large", "format": "png", "maxEdge": 1024},
	})
	rec := doReq(t, srv, http.MethodPost, "/inference/depth", depthBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /inference/depth: %d %s", rec.Code, rec.Body.String())
	}
	var queuedDepth struct {
		JobID  string `json:"jobId"`
		Task   string `json:"task"`
		Status string `json:"status"`
		Total  int    `json:"total"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &queuedDepth)
	if queuedDepth.JobID == "" || queuedDepth.Task != "depth" || queuedDepth.Total != 1 {
		t.Fatalf("unexpected depth enqueue response: %+v", queuedDepth)
	}

	// Poll until completed.
	var depthFinal struct {
		Status    string `json:"status"`
		Task      string `json:"task"`
		Completed int    `json:"completed"`
		Failed    int    `json:"failed"`
		Items     []struct {
			Index       int    `json:"index"`
			Status      string `json:"status"`
			ArtifactKey string `json:"artifactKey"`
			ArtifactURL string `json:"artifactUrl"`
			ResultURL   string `json:"resultUrl"`
			ContentType string `json:"contentType"`
			Bytes       int64  `json:"bytes"`
			ETag        string `json:"etag"`
		} `json:"items"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		poll := doReq(t, srv, http.MethodGet, "/inference/jobs/"+queuedDepth.JobID, nil, nil)
		_ = json.Unmarshal(poll.Body.Bytes(), &depthFinal)
		if depthFinal.Status == "completed" || depthFinal.Status == "failed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if depthFinal.Status != "completed" || depthFinal.Completed != 1 || len(depthFinal.Items) != 1 || depthFinal.Items[0].ArtifactKey != "depth.png" {
		t.Fatalf("unexpected depth job final state: %+v", depthFinal)
	}
	if !strings.Contains(depthFinal.Items[0].ArtifactURL, "/assets/"+assets[0].ID+"/artifacts/depth.png") {
		t.Fatalf("unexpected artifactUrl: %q", depthFinal.Items[0].ArtifactURL)
	}

	// SSE on completed job immediately emits event: done.
	sseRec := doReq(t, srv, http.MethodGet, "/inference/jobs/"+queuedDepth.JobID+"/events", nil, nil)
	if sseRec.Code != http.StatusOK || !strings.Contains(sseRec.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(sseRec.Body.String(), "event: done") {
		t.Fatalf("SSE depth job: code=%d body=%q", sseRec.Code, sseRec.Body.String())
	}

	// Fetch result via /inference/jobs/{jobId}/items/0/result, /artifacts/depth.png, AND legacy /aux/depth!
	resRec := doReq(t, srv, http.MethodGet, "/inference/jobs/"+queuedDepth.JobID+"/items/0/result", nil, nil)
	if resRec.Code != http.StatusOK || resRec.Header().Get("Content-Type") != "image/png" || !strings.Contains(resRec.Body.String(), assets[0].ID) {
		t.Fatalf("GET depth result: code=%d ct=%q", resRec.Code, resRec.Header().Get("Content-Type"))
	}
	artRec := doReq(t, srv, http.MethodGet, "/assets/"+assets[0].ID+"/artifacts/depth.png", nil, nil)
	auxRec := doReq(t, srv, http.MethodGet, "/assets/"+assets[0].ID+"/aux/depth", nil, nil)
	if !bytes.Equal(resRec.Body.Bytes(), artRec.Body.Bytes()) || !bytes.Equal(resRec.Body.Bytes(), auxRec.Body.Bytes()) {
		t.Fatalf("result, /artifacts/depth.png, and /aux/depth bytes diverged!")
	}

	// 2. Submit batch Denoise inference job (2 assets, EXR output).
	denoiseBody, _ := json.Marshal(map[string]any{
		"assets":  []map[string]any{{"id": assets[0].ID}, {"id": assets[1].ID}},
		"options": map[string]any{"format": "exr", "strength": 65.0},
	})
	rec = doReq(t, srv, http.MethodPost, "/inference/denoise", denoiseBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /inference/denoise: %d %s", rec.Code, rec.Body.String())
	}
	var queuedDenoise struct {
		JobID string `json:"jobId"`
		Task  string `json:"task"`
		Total int    `json:"total"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &queuedDenoise)
	if queuedDenoise.Task != "denoise" || queuedDenoise.Total != 2 {
		t.Fatalf("unexpected denoise enqueue: %+v", queuedDenoise)
	}
	var denoiseFinal struct {
		Options struct {
			Model string `json:"model"`
		} `json:"options"`
		Status    string `json:"status"`
		Completed int    `json:"completed"`
		Failed    int    `json:"failed"`
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		poll := doReq(t, srv, http.MethodGet, "/inference/jobs/"+queuedDenoise.JobID, nil, nil)
		_ = json.Unmarshal(poll.Body.Bytes(), &denoiseFinal)
		if denoiseFinal.Status == "completed" || denoiseFinal.Status == "failed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if denoiseFinal.Status != "completed" || denoiseFinal.Completed != 2 || denoiseFinal.Failed != 0 {
		t.Fatalf("unexpected denoise final state: %+v", denoiseFinal)
	}

	if denoiseFinal.Options.Model != "drunet-gat-base" {
		t.Fatalf("job ignored setup model: %q", denoiseFinal.Options.Model)
	}

	// Verify denoised.exr committed for both assets & fetchable via result endpoint.
	exrRes := doReq(t, srv, http.MethodGet, "/inference/jobs/"+queuedDenoise.JobID+"/items/1/result", nil, nil)
	if exrRes.Code != http.StatusOK || exrRes.Header().Get("Content-Type") != "image/x-exr" || !strings.Contains(exrRes.Body.String(), assets[1].ID) {
		t.Fatalf("GET denoise item 1 result: code=%d ct=%q", exrRes.Code, exrRes.Header().Get("Content-Type"))
	}
	exrArt := doReq(t, srv, http.MethodGet, "/assets/"+assets[1].ID+"/artifacts/denoised.exr", nil, nil)
	if exrArt.Code != http.StatusOK || !bytes.Equal(exrArt.Body.Bytes(), exrRes.Body.Bytes()) {
		t.Fatalf("GET /assets/%s/artifacts/denoised.exr mismatch: code=%d", assets[1].ID, exrArt.Code)
	}

	// Filter jobs by task & assetId.
	listDenoise := doReq(t, srv, http.MethodGet, "/inference/jobs?task=denoise&assetId="+assets[1].ID, nil, nil)
	if listDenoise.Code != http.StatusOK || !strings.Contains(listDenoise.Body.String(), queuedDenoise.JobID) || strings.Contains(listDenoise.Body.String(), queuedDepth.JobID) {
		t.Fatalf("GET /inference/jobs filtered: code=%d body=%s", listDenoise.Code, listDenoise.Body.String())
	}

	// Changes feed records inference terminal events.
	changesRec := doReq(t, srv, http.MethodGet, "/changes", nil, nil)
	if !strings.Contains(changesRec.Body.String(), queuedDepth.JobID) || !strings.Contains(changesRec.Body.String(), queuedDenoise.JobID) {
		t.Fatalf("expected inference job IDs in /changes feed: %s", changesRec.Body.String())
	}

	// Originals strictly untouched.
	got1, _ := os.ReadFile(filepath.Join(photosDir, "frame1.jpg"))
	got2, _ := os.ReadFile(filepath.Join(photosDir, "frame2.jpg"))
	if !bytes.Equal(got1, orig1) || !bytes.Equal(got2, orig2) {
		t.Fatal("original photos were modified during inference!")
	}
	if !srv.IsIdleForUpdate() {
		t.Fatal("expected IsIdleForUpdate=true after all inference jobs completed")
	}
}

func TestInferenceCancelAndCorruptOutputRejection(t *testing.T) {
	fullProbe := `{"available":true,"gpu":{"available":true},"tasks":{"depth":{"available":true,"models":["d"],"outputFormats":["png"]},"denoise":{"available":true,"models":["n"],"outputFormats":["exr"]}}}`

	// 1. Cancel a running inference job cleanly.
	slowCmd := writeMockInferenceRunner(t, fullProbe, "5", false)
	srv, idx, photosDir := newTestServerWithStorage(t, api.StorageOptions{InferenceCommand: slowCmd})
	if err := os.WriteFile(filepath.Join(photosDir, "slow.jpg"), testJPEGWithDims(t, 80, 60, color.RGBA{7, 8, 9, 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assets, _, _ := idx.Range(context.Background(), index.Filter{}, 0, 5)
	body, _ := json.Marshal(map[string]any{"assetId": assets[0].ID})
	rec := doReq(t, srv, http.MethodPost, "/inference/depth", body, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /inference/depth slow: %d", rec.Code)
	}
	var queued struct {
		JobID string `json:"jobId"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &queued)

	delRec := doReq(t, srv, http.MethodDelete, "/inference/jobs/"+queued.JobID, nil, nil)
	if delRec.Code != http.StatusOK || !strings.Contains(delRec.Body.String(), `"cancelled"`) {
		t.Fatalf("DELETE /inference/jobs/%s: code=%d body=%s", queued.JobID, delRec.Code, delRec.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if srv.ActiveInferenceCount() == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if srv.ActiveInferenceCount() != 0 {
		t.Fatalf("cancelled inference job still active after grace window")
	}

	// 2. Corrupt runner output must NEVER be committed or fabricated.
	corruptCmd := writeMockInferenceRunner(t, fullProbe, "0", true)
	srv.SetStorage(api.StorageOptions{InferenceCommand: corruptCmd})
	rec = doReq(t, srv, http.MethodPost, "/inference/denoise", body, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /inference/denoise corrupt: %d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &queued)
	var final struct {
		Status string `json:"status"`
		Failed int    `json:"failed"`
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		poll := doReq(t, srv, http.MethodGet, "/inference/jobs/"+queued.JobID, nil, nil)
		_ = json.Unmarshal(poll.Body.Bytes(), &final)
		if final.Status == "completed" || final.Status == "failed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if final.Status != "failed" || final.Failed != 1 {
		t.Fatalf("corrupt runner output should fail job, got: %+v", final)
	}
	// Verify no corrupt artifact was committed.
	if head := doReq(t, srv, http.MethodHead, "/assets/"+assets[0].ID+"/artifacts/denoised.exr", nil, nil); head.Code != http.StatusNotFound {
		t.Fatalf("corrupt output should not have been committed, HEAD=%d", head.Code)
	}
}

func TestInferenceRestartHydrationAndPersistence(t *testing.T) {
	root := t.TempDir()
	photosDir := filepath.Join(root, "photos")
	if err := os.MkdirAll(photosDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photosDir, "shot.jpg"), minimalJPEGBytes(3), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "index.db")
	folders := []config.FolderConfig{{ID: "main", Path: photosDir, Label: "Photos"}}

	idx1, err := index.Open(dbPath, "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := idx1.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assets, _, _ := idx1.Range(context.Background(), index.Filter{}, 0, 5)
	// Seed one running job (simulating crash mid-inference) and one completed job.
	_ = idx1.SaveInferenceJob(context.Background(), index.InferenceJobRecord{
		JobID: "inf_crashed", Task: "depth", Status: "running", Total: 1, CreatedAt: "2026-01-01T00:00:01Z",
		Items: []index.InferenceItemRecord{{JobID: "inf_crashed", Index: 0, AssetID: assets[0].ID, Status: "running", ArtifactKey: "depth.png"}},
	})
	_ = idx1.SaveInferenceJob(context.Background(), index.InferenceJobRecord{
		JobID: "inf_done", Task: "denoise", Status: "completed", Total: 1, Completed: 1, CreatedAt: "2026-01-01T00:00:02Z", FinishedAt: "2026-01-01T00:00:03Z",
		Items: []index.InferenceItemRecord{{JobID: "inf_done", Index: 0, AssetID: assets[0].ID, Status: "done", ArtifactKey: "denoised.exr"}},
	})
	_ = idx1.Close()

	// Seed orphaned staging directories from killed/crashed inference jobs
	// (both a DB-tracked running job and an untracked crash orphan).
	stagingBase := filepath.Join(photosDir, ".hdrtoys", ".tmp", "inference")
	crashedStage := filepath.Join(stagingBase, "inf_crashed")
	orphanStage := filepath.Join(stagingBase, "inf_orphan_nodb")
	for _, dir := range []string{crashedStage, orphanStage} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".manifest.json"), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "item-0.depth.png"), []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Reopen index + Server -> running job reconciled to failed, completed preserved,
	// and ALL orphaned staging directories swept cleanly on startup.
	idx2, err := index.Open(dbPath, "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx2.Close() }()
	srv2, err := api.New(api.Options{LibraryID: "lib", Index: idx2})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{crashedStage, orphanStage} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected orphaned inference staging dir %s swept on startup, stat err=%v", dir, err)
		}
	}
	crashed := doReq(t, srv2, http.MethodGet, "/inference/jobs/inf_crashed", nil, nil)
	if crashed.Code != http.StatusOK || !strings.Contains(crashed.Body.String(), `"status":"failed"`) {
		t.Fatalf("expected crashed inference job reconciled to failed: %d %s", crashed.Code, crashed.Body.String())
	}
	done := doReq(t, srv2, http.MethodGet, "/inference/jobs/inf_done", nil, nil)
	if done.Code != http.StatusOK || !strings.Contains(done.Body.String(), `"status":"completed"`) {
		t.Fatalf("expected completed inference job persisted across restart: %d %s", done.Code, done.Body.String())
	}
}

func TestInferenceDenoiseRejectsMaxEdgeAndReducedResolutionOutput(t *testing.T) {
	fullProbe := `{"available":true,"gpu":{"available":true},"tasks":{"depth":{"available":true,"models":["d"],"outputFormats":["png"]},"denoise":{"available":true,"models":["n"],"outputFormats":["exr","dng"]}}}`

	// 1. POST /inference/denoise with options.maxEdge > 0 is rejected with 422.
	reducedRunner := writeMockInferenceRunnerWithDims(t, fullProbe, "0", false, 40, 30)
	srv, idx, photosDir := newTestServerWithStorage(t, api.StorageOptions{InferenceCommand: reducedRunner})
	if err := os.WriteFile(filepath.Join(photosDir, "hi.jpg"), testJPEGWithDims(t, 80, 60, color.RGBA{10, 20, 30, 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assets, _, _ := idx.Range(context.Background(), index.Filter{}, 0, 5)

	maxEdgeBody, _ := json.Marshal(map[string]any{
		"assetId": assets[0].ID,
		"options": map[string]any{"format": "exr", "maxEdge": 40},
	})
	rec := doReq(t, srv, http.MethodPost, "/inference/denoise", maxEdgeBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "denoise-requires-full-size") {
		t.Fatalf("POST /inference/denoise with maxEdge: code=%d body=%s, want 422 denoise-requires-full-size", rec.Code, rec.Body.String())
	}

	// 2. A runner that writes a downscaled 40x30 EXR for an 80x60 photo fails the item and commits nothing.
	denoiseBody, _ := json.Marshal(map[string]any{
		"assetId": assets[0].ID,
		"options": map[string]any{"format": "exr"},
	})
	rec = doReq(t, srv, http.MethodPost, "/inference/denoise", denoiseBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /inference/denoise: %d %s", rec.Code, rec.Body.String())
	}
	var queued struct {
		JobID string `json:"jobId"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &queued)

	var final struct {
		Status string `json:"status"`
		Failed int    `json:"failed"`
		Items  []struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		} `json:"items"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		poll := doReq(t, srv, http.MethodGet, "/inference/jobs/"+queued.JobID, nil, nil)
		_ = json.Unmarshal(poll.Body.Bytes(), &final)
		if final.Status == "completed" || final.Status == "failed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if final.Status != "failed" || final.Failed != 1 || len(final.Items) != 1 || !strings.Contains(final.Items[0].Error, "dimensions") {
		t.Fatalf("expected reduced-resolution denoise runner output to fail item with dimension error, got: %+v", final)
	}
	if head := doReq(t, srv, http.MethodHead, "/assets/"+assets[0].ID+"/artifacts/denoised.exr", nil, nil); head.Code != http.StatusNotFound {
		t.Fatalf("downscaled denoised.exr must not be committed, HEAD=%d", head.Code)
	}

	// 3. Replacing the source photo mid-inference aborts commit so stale output is never attached to the new photo.
	slowRunner := writeMockInferenceRunnerWithDims(t, fullProbe, "0.4", false, 80, 60)
	srv.SetStorage(api.StorageOptions{InferenceCommand: slowRunner})
	depthBody, _ := json.Marshal(map[string]any{
		"assetId": assets[0].ID,
		"options": map[string]any{"format": "png"},
	})
	rec = doReq(t, srv, http.MethodPost, "/inference/depth", depthBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /inference/depth slow: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &queued)
	time.Sleep(80 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(photosDir, "hi.jpg"), testJPEGWithDims(t, 100, 100, color.RGBA{99, 88, 77, 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		poll := doReq(t, srv, http.MethodGet, "/inference/jobs/"+queued.JobID, nil, nil)
		_ = json.Unmarshal(poll.Body.Bytes(), &final)
		if final.Status == "completed" || final.Status == "failed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if final.Status != "failed" || final.Failed != 1 || !strings.Contains(final.Items[0].Error, "changed during inference") {
		t.Fatalf("expected source replacement mid-inference to fail item, got: %+v", final)
	}
	if head := doReq(t, srv, http.MethodHead, "/assets/"+assets[0].ID+"/artifacts/depth.png", nil, nil); head.Code != http.StatusNotFound {
		t.Fatalf("stale depth.png from replaced source must not be committed, HEAD=%d", head.Code)
	}
}

// Round 2 Finding 4 & Finding 1(a):
//   - Cancelled and SIGKILL'd inference jobs must leave zero staging files behind.
//   - POST /inference/denoise for an asset with unknown source dimensions (e.g.
//     CR3) must return 422 denoised-dimension-mismatch and leak zero staging dirs.
func TestInferenceKilledAndCancelledJobsCleanUpStagingFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SIGKILL mock runner test runs on unix")
	}
	fullProbe := `{"available":true,"gpu":{"available":true},"tasks":{"depth":{"available":true,"models":["d"],"outputFormats":["png"]},"denoise":{"available":true,"models":["n"],"outputFormats":["exr"]}}}`

	// 1. Runner that writes a partial staged file and dies via SIGKILL.
	killScript := filepath.Join(t.TempDir(), "kill-runner.py")
	killBody := "#!/usr/bin/env python3\n" +
		"import json, os, signal, sys\n" +
		"if '--probe' in sys.argv:\n" +
		"    print(" + strconvQuote(fullProbe) + ")\n" +
		"    sys.exit(0)\n" +
		"mpath = sys.argv[sys.argv.index('--job') + 1]\n" +
		"with open(mpath, 'r', encoding='utf-8') as f:\n" +
		"    m = json.load(f)\n" +
		"with open(m['assets'][0]['outputPath'] + '.partial', 'wb') as out:\n" +
		"    out.write(b'partial-leaked-bytes')\n" +
		"os.kill(os.getpid(), signal.SIGKILL)\n"
	if err := os.WriteFile(killScript, []byte(killBody), 0o755); err != nil {
		t.Fatal(err)
	}

	srv, idx, photosDir := newTestServerWithStorage(t, api.StorageOptions{InferenceCommand: []string{"python3", killScript}})
	if err := os.WriteFile(filepath.Join(photosDir, "shot.jpg"), testJPEGWithDims(t, 80, 60, color.RGBA{1, 2, 3, 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photosDir, "preview-only.dng"), api.SampleMultiIFDDNG(16, 9, 6000, 4000)[:62], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photosDir, "unknown.cr3"), []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'c', 'r', 'x', ' ', 0, 0, 0, 1}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	jpgID := index.MakeAssetID("main", "shot.jpg")

	stagingBase := filepath.Join(photosDir, ".hdrtoys", ".tmp", "inference")

	// Submit job whose runner gets SIGKILL'd mid-write -> must fail & clean up staging dir.
	body, _ := json.Marshal(map[string]any{"assetId": jpgID})
	rec := doReq(t, srv, http.MethodPost, "/inference/depth", body, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /inference/depth (kill runner): %d %s", rec.Code, rec.Body.String())
	}
	var queued struct {
		JobID string `json:"jobId"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &queued)

	var final struct {
		Status string `json:"status"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		poll := doReq(t, srv, http.MethodGet, "/inference/jobs/"+queued.JobID, nil, nil)
		_ = json.Unmarshal(poll.Body.Bytes(), &final)
		if final.Status == "failed" || final.Status == "completed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if final.Status != "failed" {
		t.Fatalf("SIGKILL runner job status=%q, want failed", final.Status)
	}
	if _, err := os.Stat(filepath.Join(stagingBase, queued.JobID)); !os.IsNotExist(err) {
		t.Fatalf("SIGKILL runner left staging directory behind: err=%v", err)
	}

	// 2. Cancelled slow job also leaves zero staging files behind.
	slowCmd := writeMockInferenceRunner(t, fullProbe, "5", false)
	srv.SetStorage(api.StorageOptions{InferenceCommand: slowCmd})
	rec = doReq(t, srv, http.MethodPost, "/inference/depth", body, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /inference/depth (slow): %d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &queued)
	if del := doReq(t, srv, http.MethodDelete, "/inference/jobs/"+queued.JobID, nil, nil); del.Code != http.StatusOK {
		t.Fatalf("DELETE /inference/jobs/%s: %d", queued.JobID, del.Code)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if srv.ActiveInferenceCount() == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(stagingBase, queued.JobID)); !os.IsNotExist(err) {
		t.Fatalf("cancelled job left staging directory behind: err=%v", err)
	}

	// Unknown source dimensions must fail before a runner or staging directory is created.
	for _, name := range []string{"unknown.cr3", "preview-only.dng"} {
		request, _ := json.Marshal(map[string]any{"assetId": index.MakeAssetID("main", name), "options": map[string]any{"format": "exr"}})
		response := doReq(t, srv, http.MethodPost, "/inference/denoise", request, map[string]string{"Content-Type": "application/json"})
		if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "denoised-dimension-mismatch") {
			t.Fatalf("denoise %s: code=%d body=%s, want 422 denoised-dimension-mismatch", name, response.Code, response.Body.String())
		}
		if entries, err := os.ReadDir(stagingBase); err == nil && len(entries) > 0 {
			t.Fatalf("expected 0 leftover staging dirs in %s, got %d", stagingBase, len(entries))
		}
	}
}
