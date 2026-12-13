package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/api"
)

func TestPresetsCRUDIfMatchAndChangesFeed(t *testing.T) {
	srv, _, _ := newTestServerWithStorage(t, api.StorageOptions{})

	// Initially empty.
	rec := doReq(t, srv, http.MethodGet, "/presets", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /presets status = %d", rec.Code)
	}
	var listResp struct {
		Presets []map[string]any `json:"presets"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if len(listResp.Presets) != 0 {
		t.Fatalf("expected 0 presets, got %d", len(listResp.Presets))
	}

	// PUT creates preset.
	createBody, _ := json.Marshal(map[string]any{
		"name":   "Warm Portra",
		"group":  "Film",
		"recipe": map[string]any{"temperature": 4, "saturation": 0.15},
	})
	rec = doReq(t, srv, http.MethodPut, "/presets/warm_portra", createBody, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /presets/warm_portra status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID        string         `json:"id"`
		Name      string         `json:"name"`
		Group     string         `json:"group"`
		Recipe    map[string]any `json:"recipe"`
		CreatedAt string         `json:"createdAt"`
		UpdatedAt string         `json:"updatedAt"`
		ETag      string         `json:"etag"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID != "warm_portra" || created.Name != "Warm Portra" || created.Group != "Film" || created.ETag == "" {
		t.Fatalf("unexpected preset response: %+v", created)
	}

	// GET single preset returns ETag header.
	rec = doReq(t, srv, http.MethodGet, "/presets/warm_portra", nil, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != created.ETag {
		t.Fatalf("GET preset status=%d etag=%q want %q", rec.Code, rec.Header().Get("ETag"), created.ETag)
	}

	// Stale If-Match -> 412.
	updateBody, _ := json.Marshal(map[string]any{
		"name":   "Warm Portra v2",
		"recipe": map[string]any{"temperature": 6},
	})
	rec = doReq(t, srv, http.MethodPut, "/presets/warm_portra", updateBody, map[string]string{
		"Content-Type": "application/json",
		"If-Match":     `"stale-etag"`,
	})
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match status = %d, want 412", rec.Code)
	}

	// Matching If-Match -> 200 and preserves createdAt.
	rec = doReq(t, srv, http.MethodPut, "/presets/warm_portra", updateBody, map[string]string{
		"Content-Type": "application/json",
		"If-Match":     created.ETag,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("matching If-Match status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var updated struct {
		Name      string `json:"name"`
		CreatedAt string `json:"createdAt"`
		ETag      string `json:"etag"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Name != "Warm Portra v2" || updated.CreatedAt != created.CreatedAt || updated.ETag == created.ETag {
		t.Fatalf("unexpected updated preset: %+v", updated)
	}

	// DELETE removes preset.
	rec = doReq(t, srv, http.MethodDelete, "/presets/warm_portra", nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE preset status = %d, want 204", rec.Code)
	}
	rec = doReq(t, srv, http.MethodGet, "/presets/warm_portra", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET deleted preset status = %d, want 404", rec.Code)
	}

	// Changes feed recorded preset events.
	rec = doReq(t, srv, http.MethodGet, "/changes", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /changes status = %d", rec.Code)
	}
	var feed struct {
		Ops []struct {
			Field string         `json:"field"`
			Value map[string]any `json:"value"`
		} `json:"ops"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &feed)
	foundPresetEvent := false
	for _, op := range feed.Ops {
		if op.Field == "preset" && op.Value["id"] == "warm_portra" {
			foundPresetEvent = true
			break
		}
	}
	if !foundPresetEvent {
		t.Fatalf("expected preset event in /changes feed, got: %+v", feed.Ops)
	}
}
