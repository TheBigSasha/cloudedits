package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/api"
	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

func newTestServerWithStorage(t *testing.T, storage api.StorageOptions) (*api.Server, *index.Index, string) {
	t.Helper()
	root := t.TempDir()
	photos := filepath.Join(root, "photos")
	if err := os.MkdirAll(photos, 0o755); err != nil {
		t.Fatal(err)
	}
	folders := []config.FolderConfig{{ID: "main", Path: photos, Label: "Photos"}}
	if storage.ImportDir != "" {
		if _, _, ok := config.FolderContaining(folders, storage.ImportDir); !ok {
			folders = append(folders, config.FolderConfig{ID: "imports", Path: storage.ImportDir, Label: "Imports"})
		}
	}
	idx, err := index.Open(filepath.Join(root, "index.db"), "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	srv, err := api.New(api.Options{
		LibraryID:   "test-lib",
		LibraryName: "Test Library",
		Index:       idx,
		Storage:     storage,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, idx, photos
}

func doReq(t *testing.T, h http.Handler, method, target string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1"+target, bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func minimalJPEGBytes(tag byte) []byte {
	// Minimal SOI + APP0 + EOI valid JPEG header with varying byte so hashes differ.
	return []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x06, 'J', 'F', 'I', tag, 0xFF, 0xD9}
}

func TestIngestUnconfiguredReturnsCustomError(t *testing.T) {
	srv, _, _ := newTestServerWithStorage(t, api.StorageOptions{})

	// /capabilities reports ingest disabled with exact custom message.
	rec := doReq(t, srv, http.MethodGet, "/capabilities", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d", rec.Code)
	}
	var capsDoc struct {
		Caps struct {
			Ingest struct {
				Enabled bool   `json:"enabled"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"ingest"`
		} `json:"caps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &capsDoc); err != nil {
		t.Fatal(err)
	}
	if capsDoc.Caps.Ingest.Enabled {
		t.Fatal("expected caps.ingest.enabled=false when import_dir is unset")
	}
	if capsDoc.Caps.Ingest.Reason != "import-dir-unconfigured" {
		t.Fatalf("reason = %q, want import-dir-unconfigured", capsDoc.Caps.Ingest.Reason)
	}
	wantTether := "Cannot upload tethered images, no import destination folder is setup on the remote server"
	if capsDoc.Caps.Ingest.Message != wantTether {
		t.Fatalf("message = %q, want %q", capsDoc.Caps.Ingest.Message, wantTether)
	}

	// POST /imports with source=tether returns 409 with custom message.
	body, _ := json.Marshal(map[string]any{
		"source": "tether",
		"items": []map[string]any{{
			"clientId": "c1",
			"name":     "DSC0001.ARW",
			"size":     12,
			"sha256":   sha256Hex(minimalJPEGBytes(1)),
		}},
	})
	rec = doReq(t, srv, http.MethodPost, "/imports", body, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST /imports status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	var errEnv struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil {
		t.Fatal(err)
	}
	if errEnv.Error.Code != "import-dir-unconfigured" || errEnv.Error.Message != wantTether || errEnv.Error.Hint == "" {
		t.Fatalf("unexpected error envelope: %+v", errEnv.Error)
	}

	// source=remote switches noun to "imported".
	bodyRemote, _ := json.Marshal(map[string]any{
		"source": "remote",
		"items": []map[string]any{{
			"clientId": "c1",
			"name":     "IMG_0001.JPG",
			"size":     12,
			"sha256":   sha256Hex(minimalJPEGBytes(1)),
		}},
	})
	rec = doReq(t, srv, http.MethodPost, "/imports", bodyRemote, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST /imports remote status = %d, want 409", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil {
		t.Fatal(err)
	}
	wantRemote := "Cannot upload imported images, no import destination folder is setup on the remote server"
	if errEnv.Error.Message != wantRemote {
		t.Fatalf("remote message = %q, want %q", errEnv.Error.Message, wantRemote)
	}
}

func TestIngestPairProvisionalRecipeAckAndDedupVirtualCopy(t *testing.T) {
	importDir := filepath.Join(t.TempDir(), "captures")
	if err := os.MkdirAll(importDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srv, idx, _ := newTestServerWithStorage(t, api.StorageOptions{ImportDir: importDir})

	rawBytes := append([]byte("FAKE-ARW-BYTES-"), minimalJPEGBytes(7)...)
	jpgBytes := minimalJPEGBytes(8)
	rawSHA := sha256Hex(rawBytes)
	jpgSHA := sha256Hex(jpgBytes)

	// 1. Create import with RAW+JPEG pair.
	createBody, _ := json.Marshal(map[string]any{
		"source": "tether",
		"items": []map[string]any{
			{
				"clientId":    "raw_1",
				"name":        "DSC0100.ARW",
				"size":        len(rawBytes),
				"sha256":      rawSHA,
				"captureTime": "2026-12-13T01:00:00Z",
			},
			{
				"clientId":    "jpg_1",
				"name":        "DSC0100.JPG",
				"size":        len(jpgBytes),
				"sha256":      jpgSHA,
				"captureTime": "2026-12-13T01:00:00Z",
			},
		},
	})
	rec := doReq(t, srv, http.MethodPost, "/imports", createBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /imports status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		ImportID string `json:"importId"`
		Items    []struct {
			ClientID string `json:"clientId"`
			Status   string `json:"status"`
			AssetID  string `json:"assetId"`
			RelPath  string `json:"relPath"`
			PairID   string `json:"pairId"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ImportID == "" || len(created.Items) != 2 {
		t.Fatalf("unexpected created response: %+v", created)
	}
	if created.Items[0].PairID == "" || created.Items[0].PairID != created.Items[1].PairID {
		t.Fatalf("expected RAW+JPEG pair to share pairId: %+v", created.Items)
	}
	rawAssetID := created.Items[0].AssetID

	// 2. Persist a provisional recipe BEFORE bytes are uploaded.
	recipePayload, _ := json.Marshal(map[string]any{
		"recipe": map[string]any{"exposure": 0.75, "contrast": 12},
	})
	rec = doReq(t, srv, http.MethodPut, "/imports/"+created.ImportID+"/items/raw_1/recipe", recipePayload, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("provisional recipe status = %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
	var recResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &recResp)
	if recResp["state"] != "provisional" || recResp["assetId"] != rawAssetID {
		t.Fatalf("unexpected provisional response: %+v", recResp)
	}

	// 3. Upload corrupted bytes -> 422 checksum-mismatch and nothing written.
	badBytes := append([]byte(nil), rawBytes...)
	badBytes[0] ^= 0xFF
	rec = doReq(t, srv, http.MethodPut, "/imports/"+created.ImportID+"/items/raw_1", badBytes, map[string]string{
		"Content-Type":     "application/octet-stream",
		"X-Content-SHA256": rawSHA,
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("corrupt upload status = %d, want 422; body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(importDir, "2026-12-13", "DSC0100.ARW")); !os.IsNotExist(err) {
		t.Fatalf("corrupt upload must not leave file on disk")
	}

	// 4. Upload valid RAW bytes -> 200 ack, indexed, provisional recipe applied durably.
	rec = doReq(t, srv, http.MethodPut, "/imports/"+created.ImportID+"/items/raw_1", rawBytes, map[string]string{
		"Content-Type":     "application/octet-stream",
		"X-Content-SHA256": rawSHA,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid RAW upload status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var ackResp struct {
		Status  string `json:"status"`
		AssetID string `json:"assetId"`
		Ack     struct {
			SHA256  string `json:"sha256"`
			Bytes   int64  `json:"bytes"`
			Durable bool   `json:"durable"`
		} `json:"ack"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ackResp); err != nil {
		t.Fatal(err)
	}
	if ackResp.Status != "committed" || ackResp.Ack.SHA256 != rawSHA || ackResp.Ack.Bytes != int64(len(rawBytes)) || !ackResp.Ack.Durable {
		t.Fatalf("unexpected ack response: %+v", ackResp)
	}

	// Verify asset is immediately queryable and carries the provisional recipe.
	rec = doReq(t, srv, http.MethodGet, "/assets/"+rawAssetID+"/recipe", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET recipe after commit status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var gotRecipe struct {
		Recipe map[string]any `json:"recipe"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &gotRecipe)
	if gotRecipe.Recipe["exposure"] != 0.75 {
		t.Fatalf("provisional recipe not persisted on commit: %+v", gotRecipe)
	}

	// Re-PUT of committed item with same hash is idempotent.
	rec = doReq(t, srv, http.MethodPut, "/imports/"+created.ImportID+"/items/raw_1", rawBytes, map[string]string{
		"Content-Type":     "application/octet-stream",
		"X-Content-SHA256": rawSHA,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent re-PUT status = %d, want 200", rec.Code)
	}

	// Upload JPEG sibling too.
	rec = doReq(t, srv, http.MethodPut, "/imports/"+created.ImportID+"/items/jpg_1", jpgBytes, map[string]string{
		"Content-Type":     "application/octet-stream",
		"X-Content-SHA256": jpgSHA,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("JPEG upload status = %d; body=%s", rec.Code, rec.Body.String())
	}

	// 5. GET /imports/{importId} reports 2 committed, 0 pending.
	rec = doReq(t, srv, http.MethodGet, "/imports/"+created.ImportID, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET import status = %d", rec.Code)
	}
	var sessStatus struct {
		Total         int   `json:"total"`
		Committed     int   `json:"committed"`
		Duplicates    int   `json:"duplicates"`
		Pending       int   `json:"pending"`
		BytesReceived int64 `json:"bytesReceived"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sessStatus)
	if sessStatus.Total != 2 || sessStatus.Committed != 2 || sessStatus.Pending != 0 || sessStatus.BytesReceived != int64(len(rawBytes)+len(jpgBytes)) {
		t.Fatalf("unexpected session status: %+v", sessStatus)
	}

	// 6. Content-hash deduplication: re-importing same RAW bytes creates a virtual-copy variant, no second file on disk.
	dupBody, _ := json.Marshal(map[string]any{
		"source": "remote",
		"items": []map[string]any{{
			"clientId": "dup_1",
			"name":     "RENAMED_COPY.ARW",
			"size":     len(rawBytes),
			"sha256":   rawSHA,
		}},
	})
	rec = doReq(t, srv, http.MethodPost, "/imports", dupBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("duplicate POST /imports status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var dupResp struct {
		ImportID string `json:"importId"`
		Items    []struct {
			Status      string `json:"status"`
			AssetID     string `json:"assetId"`
			DuplicateOf string `json:"duplicateOf"`
			VariantID   string `json:"variantId"`
		} `json:"items"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &dupResp)
	if len(dupResp.Items) != 1 || dupResp.Items[0].Status != "duplicate" || dupResp.Items[0].DuplicateOf != rawAssetID || dupResp.Items[0].VariantID == "" {
		t.Fatalf("expected virtual copy duplicate response: %+v", dupResp)
	}

	// Confirm no duplicate file was created on disk and asset count stayed 2.
	cnt, err := idx.Count(context.Background(), index.Filter{})
	if err != nil || cnt != 2 {
		t.Fatalf("asset count = %d (err=%v), want 2", cnt, err)
	}

	// Updating recipe on duplicate item targets its virtual-copy variant.
	dupRecipeBody, _ := json.Marshal(map[string]any{
		"recipe": map[string]any{"exposure": -0.5},
	})
	rec = doReq(t, srv, http.MethodPut, "/imports/"+dupResp.ImportID+"/items/dup_1/recipe", dupRecipeBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("duplicate item recipe status = %d; body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, srv, http.MethodGet, "/assets/"+rawAssetID+"/variants/"+dupResp.Items[0].VariantID+"/recipe", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET virtual copy variant recipe status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var varRecipe map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &varRecipe)
	if varRecipe["exposure"] != -0.5 {
		t.Fatalf("virtual copy variant recipe mismatch: %+v", varRecipe)
	}
}
