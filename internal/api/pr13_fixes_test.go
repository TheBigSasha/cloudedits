package api

import (
	"bytes"
	"context"
	"encoding/json"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/index"
)

// Finding 1 (P0): Raw converters and users write standalone photos named like
// "Holiday.denoised.dng", "Costume.mask.jpg", "IMG_0002.mask.party.jpg", or an
// orphaned "Orphan.ARW.denoised.dng" without an "Orphan.ARW" sibling. Those
// photos belong to the user and must never vanish from the library. Only
// colocated artifacts whose exact sibling source photo exists beside them are
// excluded as derived files.
func TestOwnPhotosNamedLikeArtifactsStayInLibrary(t *testing.T) {
	srv, photoDir, assetID := newTestServer(t, "")
	userPhotos := []string{
		"Holiday.denoised.dng",
		"Costume.mask.jpg",
		"IMG_0002.mask.party.jpg",
		"Scene.denoised.exr",
		"Orphan.ARW.denoised.dng",
		"Orphan.JPG.mask.sky.png",
	}
	for _, name := range userPhotos {
		if err := os.WriteFile(filepath.Join(photoDir, name), sampleJPEG(t, 80, 60, color.RGBA{9, 9, 9, 255}), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Genuine colocated artifacts beside existing IMG_0001.JPG MUST still be
	// excluded from standalone photo listing while remaining readable as
	// artifacts of IMG_0001.JPG.
	if err := os.WriteFile(filepath.Join(photoDir, "IMG_0001.JPG.denoised.exr"), sampleEXRWithDims(800, 600), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photoDir, "IMG_0001.JPG.mask.sky.png"), samplePNG(t, 8, 8, color.RGBA{1, 2, 3, 255}), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := srv.idx.ScanAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, name := range userPhotos {
		if _, err := srv.idx.GetAsset(t.Context(), index.MakeAssetID("main", name)); err != nil {
			t.Errorf("user photo %s vanished from library: %v", name, err)
		}
	}
	for _, colocated := range []string{"IMG_0001.JPG.denoised.exr", "IMG_0001.JPG.mask.sky.png"} {
		if _, err := srv.idx.GetAsset(t.Context(), index.MakeAssetID("main", colocated)); err == nil {
			t.Errorf("genuine colocated artifact %s was indexed as a standalone asset", colocated)
		}
	}
	// Colocated artifact still resolves on IMG_0001.JPG.
	if rec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/denoised.exr", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("GET colocated denoised.exr: %d", rec.Code)
	}
}

// Finding 2: A slow client uploading an artifact must never hold a lock that
// blocks concurrent GET or HEAD readers on the same asset's artifact.
func TestSlowArtifactUploadDoesNotBlockConcurrentReaders(t *testing.T) {
	srv, _, id := newTestServer(t, t.TempDir())
	picture := sampleJPEG(t, 80, 60, color.RGBA{9, 9, 9, 255})
	pictureV2 := sampleJPEG(t, 80, 60, color.RGBA{200, 120, 40, 255})
	request := func(method, key string, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8787/assets/"+id+"/artifacts/"+key, body)
		req.RemoteAddr = "127.0.0.1:50000"
		req.Header.Set("Authorization", "Bearer tok-123")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Seed edit_thumbnail and denoised.exr so readers have committed data.
	if rec := request(http.MethodPut, "edit_thumbnail", bytes.NewReader(picture)); rec.Code != http.StatusOK {
		t.Fatalf("seed edit_thumbnail PUT %d %s", rec.Code, rec.Body)
	}
	exrV1 := sampleEXRWithDims(800, 600)
	if rec := request(http.MethodPut, "denoised.exr", bytes.NewReader(exrV1)); rec.Code != http.StatusOK {
		t.Fatalf("seed denoised.exr PUT %d %s", rec.Code, rec.Body)
	}

	for _, tc := range []struct {
		key     string
		initial []byte
		next    []byte
	}{
		{"edit_thumbnail", picture, pictureV2},
		{"denoised.exr", exrV1, append(sampleEXRWithDims(800, 600), []byte("v2-payload-bytes")...)},
	} {
		t.Run(tc.key, func(t *testing.T) {
			slow, writer := io.Pipe()
			uploaded := make(chan int, 1)
			go func() {
				uploaded <- request(http.MethodPut, tc.key, slow).Code
			}()
			// Send leading header bytes so staging starts, then stall the pipe.
			if _, err := writer.Write(tc.next[:min(32, len(tc.next))]); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)

			for _, method := range []string{http.MethodGet, http.MethodHead} {
				done := make(chan *httptest.ResponseRecorder, 1)
				go func(m string) { done <- request(m, tc.key, nil) }(method)
				select {
				case rec := <-done:
					if rec.Code != http.StatusOK {
						t.Errorf("%s during slow upload returned %d, want 200", method, rec.Code)
					}
					if method == http.MethodGet && !bytes.Equal(rec.Body.Bytes(), tc.initial) {
						t.Errorf("GET during slow upload saw partial/wrong bytes (%d vs %d)", rec.Body.Len(), len(tc.initial))
					}
				case <-time.After(time.Second):
					t.Fatalf("%s on %s blocked behind slow upload", method, tc.key)
				}
			}

			// Finish slow upload and confirm new bytes atomically appear.
			if _, err := writer.Write(tc.next[min(32, len(tc.next)):]); err != nil {
				t.Fatal(err)
			}
			_ = writer.Close()
			if code := <-uploaded; code != http.StatusOK {
				t.Fatalf("slow upload finished with %d, want 200", code)
			}
			after := request(http.MethodGet, tc.key, nil)
			if after.Code != http.StatusOK || !bytes.Equal(after.Body.Bytes(), tc.next) {
				t.Fatalf("GET after slow upload: code=%d len=%d want %d", after.Code, after.Body.Len(), len(tc.next))
			}
		})
	}
}

// Finding 3: Every stored artifact (depth, mask, denoised, edit_thumbnail)
// records the live source revision of the photo and validates it on read/write.
// Replacing the source photo at the same path must immediately invalidate old
// artifacts (both before and after a rescan) instead of silently serving stale
// depth/mask/denoised/edit_thumbnail outputs for the new photo.
func TestArtifactsRecordAndInvalidateOnSourceRevisionChange(t *testing.T) {
	srv, photoDir, assetID := newTestServer(t, "")
	origPath := filepath.Join(photoDir, "IMG_0001.JPG")

	assetA, err := srv.idx.GetAsset(t.Context(), assetID)
	if err != nil {
		t.Fatal(err)
	}
	revA := assetA.SourceRevision

	// Mismatched caller X-HDRT-Source-Revision is rejected with 409 Conflict.
	depthPNG := samplePNG(t, 16, 16, color.RGBA{40, 80, 120, 255})
	badRevPut := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/depth.png", depthPNG, map[string]string{
		"Content-Type":           "image/png",
		"X-HDRT-Source-Revision": "000000000000000000000000",
	})
	if badRevPut.Code != http.StatusConflict {
		t.Fatalf("PUT with stale X-HDRT-Source-Revision: %d, want 409", badRevPut.Code)
	}

	// Upload all four artifact families for photo A.
	uploads := []struct {
		key  string
		body []byte
		ct   string
	}{
		{"depth.png", depthPNG, "image/png"},
		{"mask.sky.png", samplePNG(t, 16, 16, color.RGBA{255, 255, 255, 255}), "image/png"},
		{"denoised.exr", sampleEXRWithDims(800, 600), "image/x-exr"},
		{"edit_thumbnail.jpg", sampleJPEG(t, 64, 48, color.RGBA{250, 10, 10, 255}), "image/jpeg"},
	}
	for _, u := range uploads {
		rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/"+u.key, u.body, map[string]string{
			"Content-Type":           u.ct,
			"X-HDRT-Source-Revision": revA,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", u.key, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-HDRT-Source-Revision") != revA {
			t.Fatalf("PUT %s X-HDRT-Source-Revision=%q, want %q", u.key, rec.Header().Get("X-HDRT-Source-Revision"), revA)
		}
	}

	// Replace IMG_0001.JPG on disk with a different photo B (distinct pixels & size).
	photoB := sampleJPEG(t, 640, 480, color.RGBA{20, 140, 220, 255})
	if err := os.WriteFile(origPath, photoB, 0o644); err != nil {
		t.Fatal(err)
	}

	checkAllStaleRejected := func(phase string) {
		t.Helper()
		for _, u := range uploads {
			if rec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/"+u.key, nil, nil); rec.Code != http.StatusNotFound {
				t.Errorf("[%s] GET stale %s returned %d, want 404", phase, u.key, rec.Code)
			}
			if rec := doLocalReq(srv, http.MethodHead, "/assets/"+assetID+"/artifacts/"+u.key, nil, nil); rec.Code != http.StatusNotFound {
				t.Errorf("[%s] HEAD stale %s returned %d, want 404", phase, u.key, rec.Code)
			}
		}
		if rec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/aux/depth", nil, nil); rec.Code != http.StatusNotFound {
			t.Errorf("[%s] GET stale /aux/depth returned %d, want 404", phase, rec.Code)
		}
		listRec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts", nil, nil)
		if listRec.Code != http.StatusOK {
			t.Fatalf("[%s] GET /artifacts list: %d", phase, listRec.Code)
		}
		var listBody struct {
			SourceRevision string           `json:"sourceRevision"`
			Artifacts      []map[string]any `json:"artifacts"`
		}
		if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
			t.Fatal(err)
		}
		if len(listBody.Artifacts) != 0 {
			t.Errorf("[%s] GET /artifacts listed %d stale artifacts: %+v", phase, len(listBody.Artifacts), listBody.Artifacts)
		}
		if listBody.SourceRevision == revA {
			t.Errorf("[%s] GET /artifacts still reported old revision %q", phase, revA)
		}
		// Thumbnail tier must NOT serve photo A's stale edit_thumbnail.
		thumbRec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/blob?tier=thumb", nil, nil)
		if thumbRec.Code != http.StatusOK || thumbRec.Header().Get("X-HDRT-Tier-Source") == "edit-thumbnail" {
			t.Errorf("[%s] GET /blob?tier=thumb served stale edit-thumbnail: code=%d src=%q", phase, thumbRec.Code, thumbRec.Header().Get("X-HDRT-Tier-Source"))
		}
	}

	// Must reject stale artifacts IMMEDIATELY even before ScanAll runs.
	checkAllStaleRejected("before-rescan")

	// Must still reject stale artifacts after ScanAll updates the index.
	if err := srv.idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkAllStaleRejected("after-rescan")

	// Uploading a fresh artifact for photo B succeeds and is served cleanly.
	freshDepth := samplePNG(t, 16, 16, color.RGBA{99, 88, 77, 255})
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/depth.png", freshDepth, map[string]string{"Content-Type": "image/png"}); rec.Code != http.StatusOK {
		t.Fatalf("PUT fresh depth for photo B: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/depth.png", nil, nil); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), freshDepth) {
		t.Fatalf("GET fresh depth for photo B: code=%d", rec.Code)
	}

	// Replacing the source file mid-upload must abort commit with 409 Conflict.
	slow, writer := io.Pipe()
	putDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8787/assets/"+assetID+"/artifacts/mask.mid.png", slow)
		req.RemoteAddr = "127.0.0.1:50000"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		putDone <- rec
	}()
	maskBytes := samplePNG(t, 12, 12, color.RGBA{1, 2, 3, 255})
	_, _ = writer.Write(maskBytes[:16])
	time.Sleep(30 * time.Millisecond)
	photoC := sampleJPEG(t, 320, 240, color.RGBA{5, 5, 5, 255})
	if err := os.WriteFile(origPath, photoC, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = writer.Write(maskBytes[16:])
	_ = writer.Close()
	midRec := <-putDone
	if midRec.Code != http.StatusConflict {
		t.Fatalf("mid-upload source replacement: status=%d body=%s, want 409", midRec.Code, midRec.Body.String())
	}
	if head := doLocalReq(srv, http.MethodHead, "/assets/"+assetID+"/artifacts/mask.mid.png", nil, nil); head.Code != http.StatusNotFound {
		t.Fatalf("mid-upload aborted mask should not exist, HEAD=%d", head.Code)
	}
}

// Finding 4 (P0): Denoised artifacts (denoised.{exr,dng}) must be full-size.
// Downscaled or header-less denoised uploads are rejected with 422 instead of
// being stored as the canonical denoised output.
func TestDenoisedArtifactFullSizeGuard(t *testing.T) {
	srv, _, assetID := newTestServer(t, "") // IMG_0001.JPG is 800x600.

	cases := []struct {
		name    string
		key     string
		payload []byte
	}{
		{"half-res EXR", "denoised.exr", sampleEXRWithDims(400, 300)},
		{"half-res DNG", "denoised.dng", sampleDNGWithDims(400, 300)},
		{"slightly reduced EXR", "denoised.exr", sampleEXRWithDims(799, 600)},
		{"slightly reduced DNG", "denoised.dng", sampleDNGWithDims(800, 599)},
		{"header-less EXR", "denoised.exr", []byte{0x76, 0x2F, 0x31, 0x01, 0x02, 0x00, 0x00, 0x00, 0x00}},
		{"header-less DNG", "denoised.dng", []byte{'I', 'I', 0x2A, 0x00, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/"+tc.key, tc.payload, nil)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("PUT %s (%s): status=%d body=%s, want 422", tc.key, tc.name, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "denoised-dimension-mismatch") {
				t.Errorf("expected denoised-dimension-mismatch error code, got %s", rec.Body.String())
			}
			if head := doLocalReq(srv, http.MethodHead, "/assets/"+assetID+"/artifacts/"+tc.key, nil, nil); head.Code != http.StatusNotFound {
				t.Errorf("rejected %s must not be stored on disk (HEAD=%d)", tc.key, head.Code)
			}
		})
	}

	// Exact 800x600 EXR succeeds.
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/denoised.exr", sampleEXRWithDims(800, 600), nil); rec.Code != http.StatusOK {
		t.Fatalf("PUT full-size 800x600 denoised.exr: %d %s", rec.Code, rec.Body.String())
	}
	// Exact 90-degree rotated 600x800 DNG succeeds.
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/denoised.dng", sampleDNGWithDims(600, 800), nil); rec.Code != http.StatusOK {
		t.Fatalf("PUT full-size transposed 600x800 denoised.dng: %d %s", rec.Code, rec.Body.String())
	}
}
