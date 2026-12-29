package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

// Finding 1 / Round 2 Finding 5 (P0): Raw converters and users write standalone
// photos named like "Holiday.denoised.dng", "Holiday.depth.jpg",
// "Costume.mask.jpg", "IMG_0002.mask.party.jpg", an orphaned
// "Orphan.ARW.denoised.dng", or an own "IMG_0001.JPG.mask.jpg" /
// "IMG_0001.JPG.denoised.dng" beside "IMG_0001.JPG" (with no hdr.toys
// .meta.json). Those photos belong to the user and must never vanish from the
// library. Only genuine hdr.toys colocated artifacts (with sibling source photo
// AND companion .meta.json for denoised/mask) are excluded as derived files.
func TestOwnPhotosNamedLikeArtifactsStayInLibrary(t *testing.T) {
	srv, photoDir, assetID := newTestServer(t, "")
	userPhotos := []string{
		"Holiday.denoised.dng",
		"Holiday.depth.jpg",
		"Holiday.depth.png",
		"Costume.mask.jpg",
		"IMG_0002.mask.party.jpg",
		"Scene.denoised.exr",
		"Orphan.ARW.denoised.dng",
		"Orphan.JPG.mask.sky.png",
		// Own user files beside IMG_0001.JPG without hdr.toys .meta.json:
		"IMG_0001.JPG.mask.jpg",
		"IMG_0001.JPG.denoised.dng",
	}
	for _, name := range userPhotos {
		if err := os.WriteFile(filepath.Join(photoDir, name), sampleJPEG(t, 80, 60, color.RGBA{9, 9, 9, 255}), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Genuine hdr.toys colocated artifacts beside existing IMG_0001.JPG (with
	// companion .meta.json) MUST still be excluded from standalone photo listing
	// while remaining readable as artifacts of IMG_0001.JPG.
	colEXR := filepath.Join(photoDir, "IMG_0001.JPG.denoised.exr")
	if err := os.WriteFile(colEXR, sampleEXRWithDims(800, 600), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(colEXR+".meta.json", []byte(`{"fullSize":true,"width":800,"height":600}`), 0o644); err != nil {
		t.Fatal(err)
	}
	colMask := filepath.Join(photoDir, "IMG_0001.JPG.mask.sky.png")
	if err := os.WriteFile(colMask, samplePNG(t, 8, 8, color.RGBA{1, 2, 3, 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(colMask+".meta.json", []byte(`{"width":8,"height":8}`), 0o644); err != nil {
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
	// Own IMG_0001.JPG.mask.jpg without .meta.json must NOT be hijacked as IMG_0001.JPG's mask artifact.
	if rec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/mask.jpg", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("user-owned IMG_0001.JPG.mask.jpg was hijacked as mask artifact: %d", rec.Code)
	}
	// Genuine colocated artifact still resolves on IMG_0001.JPG.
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

func SampleMultiIFDDNG(previewW, previewH, fullW, fullH uint32) []byte {
	var dng bytes.Buffer
	dng.Write([]byte{'I', 'I'})
	_ = binary.Write(&dng, binary.LittleEndian, uint16(42))
	_ = binary.Write(&dng, binary.LittleEndian, uint32(8))
	subIFDOff := uint32(8 + 2 + 4*12 + 4)
	_ = binary.Write(&dng, binary.LittleEndian, uint16(4))
	writeEntry := func(tag, typ uint16, cnt, val uint32) {
		_ = binary.Write(&dng, binary.LittleEndian, tag)
		_ = binary.Write(&dng, binary.LittleEndian, typ)
		_ = binary.Write(&dng, binary.LittleEndian, cnt)
		_ = binary.Write(&dng, binary.LittleEndian, val)
	}
	writeEntry(254, 4, 1, 1) // NewSubfileType = reduced preview
	writeEntry(256, 4, 1, previewW)
	writeEntry(257, 4, 1, previewH)
	writeEntry(330, 4, 1, subIFDOff) // SubIFDs
	_ = binary.Write(&dng, binary.LittleEndian, uint32(0))
	_ = binary.Write(&dng, binary.LittleEndian, uint16(3))
	writeEntry(254, 4, 1, 0) // NewSubfileType = full sensor resolution
	writeEntry(256, 4, 1, fullW)
	writeEntry(257, 4, 1, fullH)
	_ = binary.Write(&dng, binary.LittleEndian, uint32(0))
	return dng.Bytes()
}

// Round 2 Finding 1 (P0):
// (a) When source dimensions are unknown (e.g. CR3, RAF, HEIC, JXL, AVIF whose
// headers cannot be measured), denoised uploads MUST be refused with 422 rather
// than letting 16x9 pass with 200.
// (b) Pre-PR13 index rows holding a DNG preview size (256x171 of 6000x4000)
// must be re-measured from live TIFF/DNG headers so 6000x4000 succeeds (200)
// and 256x171 is refused (422).
func TestDenoisedRefusesUnknownSourceDimensionsAndRemeasuresOldDNGIndexRows(t *testing.T) {
	// Part (a): Unknown source dimensions refused across CR3, RAF, HEIC, JXL, AVIF.
	srv, photoDir, _ := newTestServer(t, "")
	unknownFiles := []struct {
		name  string
		bytes []byte
	}{
		{"shot.cr3", []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'c', 'r', 'x', ' ', 0, 0, 0, 1}},
		{"shot.raf", []byte("FUJIFILMCCD-RAW 0201FF00000000000000")},
		{"preview-only.dng", SampleMultiIFDDNG(16, 9, 6000, 4000)[:62]},
		{"shot.heic", []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c', 0, 0, 0, 0}},
		{"shot.jxl", []byte{0xFF, 0x0A, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}},
		{"shot.avif", []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'a', 'v', 'i', 'f', 0, 0, 0, 0}},
	}
	for _, uf := range unknownFiles {
		if err := os.WriteFile(filepath.Join(photoDir, uf.name), uf.bytes, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := srv.idx.ScanAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, uf := range unknownFiles {
		aid := index.MakeAssetID("main", uf.name)
		for _, tc := range []struct {
			key     string
			payload []byte
		}{
			{"denoised.exr", sampleEXRWithDims(16, 9)},
			{"denoised.dng", sampleDNGWithDims(16, 9)},
		} {
			rec := doLocalReq(srv, http.MethodPut, "/assets/"+aid+"/artifacts/"+tc.key, tc.payload, nil)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("PUT %s on unknown-dim %s returned %d (%s), want 422", tc.key, uf.name, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "denoised-dimension-mismatch") {
				t.Errorf("PUT %s on %s missing denoised-dimension-mismatch code: %s", tc.key, uf.name, rec.Body.String())
			}
		}
	}

	// Part (b): Old pre-PR13 index row holds 256x171 DNG preview size for a 6000x4000 DNG.
	root := t.TempDir()
	photos := filepath.Join(root, "photos")
	if err := os.MkdirAll(photos, 0o755); err != nil {
		t.Fatal(err)
	}
	dngPath := filepath.Join(photos, "RAW_0001.DNG")
	if err := os.WriteFile(dngPath, SampleMultiIFDDNG(256, 171, 6000, 4000), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "index.db")
	folders := []config.FolderConfig{{ID: "main", Path: photos, Label: "Photos"}}

	idx1, err := index.Open(dbPath, "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := idx1.ScanAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	dngID := index.MakeAssetID("main", "RAW_0001.DNG")
	if err := idx1.Close(); err != nil {
		t.Fatal(err)
	}

	// Overwrite SQLite width/height to 256x171 (simulating a pre-PR13 index from main)
	// while keeping file mtime/size/source_revision completely unchanged.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`UPDATE assets SET width = 256, height = 171 WHERE id = ?`, dngID); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	idx2, err := index.Open(dbPath, "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx2.Close() }()
	// Rescan unchanged folder: fileStamp matches so SQLite row still has 256x171.
	if err := idx2.ScanAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	aBefore, err := idx2.GetAsset(t.Context(), dngID)
	if err != nil || aBefore.Width != 256 || aBefore.Height != 171 {
		t.Fatalf("expected pre-PR13 row to hold 256x171 before live re-measure, got %dx%d err=%v", aBefore.Width, aBefore.Height, err)
	}
	srv2, err := New(Options{LibraryID: "lib", Index: idx2})
	if err != nil {
		t.Fatal(err)
	}

	// Preview-sized 256x171 denoise MUST be rejected with 422!
	if rec := doLocalReq(srv2, http.MethodPut, "/assets/"+dngID+"/artifacts/denoised.dng", sampleDNGWithDims(256, 171), nil); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("PUT 256x171 preview-sized denoise on 6000x4000 DNG: status=%d body=%s, want 422", rec.Code, rec.Body.String())
	}
	// Real full-res 6000x4000 denoise MUST succeed with 200!
	if rec := doLocalReq(srv2, http.MethodPut, "/assets/"+dngID+"/artifacts/denoised.dng", sampleDNGWithDims(6000, 4000), nil); rec.Code != http.StatusOK {
		t.Fatalf("PUT 6000x4000 full-res denoise on 6000x4000 DNG: status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}
	// Transposed full-res 4000x6000 denoise MUST succeed with 200!
	if rec := doLocalReq(srv2, http.MethodPut, "/assets/"+dngID+"/artifacts/denoised.exr", sampleEXRWithDims(4000, 6000), nil); rec.Code != http.StatusOK {
		t.Fatalf("PUT 4000x6000 transposed full-res denoise on 6000x4000 DNG: status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}
}

// Round 2 Finding 2 (P0):
// (a) Mtime-only changes (same photo bytes, different mtime from touch/copy/sync)
// must NOT hide user-painted masks (or other valid artifacts) with 404 or empty
// lists; genuine byte replacement still invalidates immediately.
// (b) If-Match ETag precondition on PUT (and DELETE) must be strictly enforced
// with 412 Precondition Failed + current ETag + X-HDRT-Source-Revision so
// concurrent writers never silently overwrite each other.
func TestPaintedMasksSurviveMtimeOnlyChangeAndIfMatchEnforced(t *testing.T) {
	srv, photoDir, assetID := newTestServer(t, "")
	origPath := filepath.Join(photoDir, "IMG_0001.JPG")

	maskV1 := samplePNG(t, 16, 16, color.RGBA{255, 200, 100, 255})
	maskV2 := samplePNG(t, 16, 16, color.RGBA{50, 150, 250, 255})
	maskV3 := samplePNG(t, 16, 16, color.RGBA{10, 240, 80, 255})
	depthPNG := samplePNG(t, 16, 16, color.RGBA{40, 80, 120, 255})
	thumbJPG := sampleJPEG(t, 64, 48, color.RGBA{220, 30, 30, 255})

	// If-Match on absent artifact MUST fail with 412 (both concrete tag and "*").
	for _, hdr := range []string{`"sha256-00000000000000000000000000000000"`, `*`} {
		rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/mask.sky.png", maskV1, map[string]string{
			"Content-Type": "image/png",
			"If-Match":     hdr,
		})
		if rec.Code != http.StatusPreconditionFailed {
			t.Fatalf("PUT absent mask with If-Match=%s: status=%d body=%s, want 412", hdr, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-HDRT-Source-Revision") == "" {
			t.Fatalf("412 missing X-HDRT-Source-Revision header")
		}
	}

	// Upload mask, depth, denoised, and edit_thumbnail.
	putMask := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/mask.sky.png", maskV1, map[string]string{"Content-Type": "image/png"})
	if putMask.Code != http.StatusOK {
		t.Fatalf("PUT mask.sky.png v1: %d %s", putMask.Code, putMask.Body.String())
	}
	etagV1 := putMask.Header().Get("ETag")
	if etagV1 == "" {
		t.Fatal("PUT mask.sky.png missing ETag")
	}
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/depth.png", depthPNG, map[string]string{"Content-Type": "image/png"}); rec.Code != http.StatusOK {
		t.Fatalf("PUT depth.png: %d", rec.Code)
	}
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/denoised.exr", sampleEXRWithDims(800, 600), nil); rec.Code != http.StatusOK {
		t.Fatalf("PUT denoised.exr: %d", rec.Code)
	}
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/edit_thumbnail.jpg", thumbJPG, nil); rec.Code != http.StatusOK {
		t.Fatalf("PUT edit_thumbnail.jpg: %d", rec.Code)
	}

	// Part (a): Touch IMG_0001.JPG (mtime +2 hours, identical bytes).
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(origPath, future, future); err != nil {
		t.Fatal(err)
	}
	checkAllPreserved := func(phase string) {
		t.Helper()
		getMask := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/mask.sky.png", nil, nil)
		if getMask.Code != http.StatusOK || !bytes.Equal(getMask.Body.Bytes(), maskV1) {
			t.Fatalf("[%s] GET mask.sky.png after mtime-only change: code=%d len=%d, want 200", phase, getMask.Code, getMask.Body.Len())
		}
		if headMask := doLocalReq(srv, http.MethodHead, "/assets/"+assetID+"/artifacts/mask.sky.png", nil, nil); headMask.Code != http.StatusOK {
			t.Fatalf("[%s] HEAD mask.sky.png after mtime-only change: code=%d, want 200", phase, headMask.Code)
		}
		listRec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts", nil, nil)
		if listRec.Code != http.StatusOK {
			t.Fatalf("[%s] GET /artifacts: %d", phase, listRec.Code)
		}
		var listBody struct {
			SourceRevision string `json:"sourceRevision"`
			Artifacts      []struct {
				Key            string `json:"key"`
				SourceRevision string `json:"sourceRevision"`
			} `json:"artifacts"`
		}
		if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
			t.Fatal(err)
		}
		if len(listBody.Artifacts) != 4 {
			t.Fatalf("[%s] GET /artifacts after mtime-only change returned %d artifacts, want 4: %+v", phase, len(listBody.Artifacts), listBody.Artifacts)
		}
		for _, it := range listBody.Artifacts {
			if it.SourceRevision != listBody.SourceRevision {
				t.Errorf("[%s] artifact %s sourceRevision=%q != live %q", phase, it.Key, it.SourceRevision, listBody.SourceRevision)
			}
		}
		if auxRec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/aux/depth", nil, nil); auxRec.Code != http.StatusOK {
			t.Fatalf("[%s] GET /aux/depth after mtime-only change: %d, want 200", phase, auxRec.Code)
		}
		if thumbRec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/blob?tier=thumb", nil, nil); thumbRec.Code != http.StatusOK || thumbRec.Header().Get("X-HDRT-Tier-Source") != "edit-thumbnail" {
			t.Fatalf("[%s] GET /blob?tier=thumb after mtime-only change: code=%d src=%q", phase, thumbRec.Code, thumbRec.Header().Get("X-HDRT-Tier-Source"))
		}
	}
	checkAllPreserved("before-rescan")
	if err := srv.idx.ScanAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkAllPreserved("after-rescan")

	// Part (b): Enforce If-Match ETag on PUT & DELETE (sequential + concurrent CAS).
	stalePut := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/mask.sky.png", maskV2, map[string]string{
		"Content-Type": "image/png",
		"If-Match":     `"sha256-stale00000000000000000000000000"`,
	})
	if stalePut.Code != http.StatusPreconditionFailed {
		t.Fatalf("PUT with stale If-Match: status=%d body=%s, want 412", stalePut.Code, stalePut.Body.String())
	}
	if stalePut.Header().Get("ETag") != etagV1 {
		t.Fatalf("412 ETag=%q, want current %q", stalePut.Header().Get("ETag"), etagV1)
	}
	if stalePut.Header().Get("X-HDRT-Source-Revision") == "" {
		t.Fatalf("412 missing X-HDRT-Source-Revision")
	}
	// Existing mask v1 must be completely untouched.
	if got := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/mask.sky.png", nil, nil); !bytes.Equal(got.Body.Bytes(), maskV1) {
		t.Fatalf("stale If-Match overwrote mask v1")
	}

	// Matching If-Match succeeds and returns new ETag.
	goodPut := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/mask.sky.png", maskV2, map[string]string{
		"Content-Type": "image/png",
		"If-Match":     etagV1,
	})
	if goodPut.Code != http.StatusOK {
		t.Fatalf("PUT with matching If-Match: status=%d body=%s, want 200", goodPut.Code, goodPut.Body.String())
	}
	etagV2 := goodPut.Header().Get("ETag")
	if etagV2 == "" || etagV2 == etagV1 {
		t.Fatalf("expected new ETag after update, got %q (prev %q)", etagV2, etagV1)
	}

	// Concurrent CAS: two writers both send If-Match: etagV2 -> exactly one 200, one 412!
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]*httptest.ResponseRecorder, 2)
	payloads := [][]byte{maskV1, maskV3}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/mask.sky.png", payloads[idx], map[string]string{
				"Content-Type": "image/png",
				"If-Match":     etagV2,
			})
		}(i)
	}
	close(start)
	wg.Wait()

	okCount, preCount := 0, 0
	var winnerETag, loserSeenETag string
	for _, r := range results {
		switch r.Code {
		case http.StatusOK:
			okCount++
			winnerETag = r.Header().Get("ETag")
		case http.StatusPreconditionFailed:
			preCount++
			loserSeenETag = r.Header().Get("ETag")
		default:
			t.Fatalf("unexpected concurrent CAS status %d: %s", r.Code, r.Body.String())
		}
	}
	if okCount != 1 || preCount != 1 {
		t.Fatalf("concurrent If-Match CAS: ok=%d preconditionFailed=%d, want 1 and 1", okCount, preCount)
	}
	if loserSeenETag != winnerETag {
		t.Fatalf("concurrent CAS loser 412 ETag=%q, want winner ETag=%q", loserSeenETag, winnerETag)
	}

	// Stale If-Match on DELETE also returns 412 and preserves the mask.
	staleDel := doLocalReq(srv, http.MethodDelete, "/assets/"+assetID+"/artifacts/mask.sky.png", nil, map[string]string{
		"If-Match": `"sha256-stale00000000000000000000000000"`,
	})
	if staleDel.Code != http.StatusPreconditionFailed || staleDel.Header().Get("ETag") != winnerETag {
		t.Fatalf("DELETE stale If-Match: code=%d etag=%q, want 412 %q", staleDel.Code, staleDel.Header().Get("ETag"), winnerETag)
	}

	// Genuine byte replacement still invalidates the mask immediately.
	if err := os.WriteFile(origPath, sampleJPEG(t, 320, 240, color.RGBA{9, 80, 170, 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/mask.sky.png", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET mask after genuine photo replacement: %d, want 404", rec.Code)
	}
}

// Round 2 Finding 3: Top-level user folders named exports, presets, blobs,
// inference must NOT be skipped for edited previews.
func TestTopLevelUserFoldersKeepEditedPreviews(t *testing.T) {
	srv, photoDir, _ := newTestServer(t, "")
	topDirs := []string{"exports", "presets", "blobs", "inference"}
	photoBytes := sampleJPEG(t, 120, 90, color.RGBA{10, 40, 80, 255})
	thumbBytes := sampleJPEG(t, 64, 48, color.RGBA{240, 120, 20, 255})
	for _, dir := range topDirs {
		p := filepath.Join(photoDir, dir, "shot.jpg")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, photoBytes, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := srv.idx.ScanAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range topDirs {
		aid := index.MakeAssetID("main", dir+"/shot.jpg")
		if rec := doLocalReq(srv, http.MethodPut, "/assets/"+aid+"/artifacts/edit_thumbnail.jpg", thumbBytes, map[string]string{"Content-Type": "image/jpeg"}); rec.Code != http.StatusOK {
			t.Fatalf("PUT edit_thumbnail for %s/shot.jpg: %d %s", dir, rec.Code, rec.Body.String())
		}
	}
	stamps := sidecar.EditThumbnailStamps(filepath.Join(photoDir, ".hdrtoys"))
	for _, dir := range topDirs {
		rel := dir + "/shot.jpg"
		if stamps[rel] == 0 {
			t.Errorf("EditThumbnailStamps skipped top-level user folder %q", rel)
		}
	}
	if err := srv.idx.ScanAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range topDirs {
		aid := index.MakeAssetID("main", dir+"/shot.jpg")
		rec := doLocalReq(srv, http.MethodGet, "/assets/"+aid+"/blob?tier=thumb", nil, nil)
		if rec.Code != http.StatusOK || rec.Header().Get("X-HDRT-Tier-Source") != "edit-thumbnail" {
			t.Errorf("GET thumb for %s/shot.jpg: code=%d tierSource=%q", dir, rec.Code, rec.Header().Get("X-HDRT-Tier-Source"))
		}
	}
}

// Round 2 Finding 6: Every 409 source-revision-mismatch response MUST carry the
// live X-HDRT-Source-Revision header so client onStaleRevision always receives it.
func TestStaleRevision409AlwaysIncludesLiveSourceRevisionHeader(t *testing.T) {
	srv, photoDir, assetID := newTestServer(t, "")
	asset, err := srv.idx.GetAsset(t.Context(), assetID)
	if err != nil {
		t.Fatal(err)
	}
	liveRev := asset.SourceRevision
	staleHdr := map[string]string{"X-HDRT-Source-Revision": "000000000000000000000000"}
	pngBytes := samplePNG(t, 12, 12, color.RGBA{1, 2, 3, 255})
	jpgBytes := sampleJPEG(t, 16, 16, color.RGBA{4, 5, 6, 255})

	cases := []struct {
		name   string
		method string
		path   string
		body   []byte
	}{
		{"GET artifacts list", http.MethodGet, "/assets/" + assetID + "/artifacts", nil},
		{"HEAD artifact", http.MethodHead, "/assets/" + assetID + "/artifacts/depth.png", nil},
		{"GET artifact", http.MethodGet, "/assets/" + assetID + "/artifacts/depth.png", nil},
		{"PUT artifact", http.MethodPut, "/assets/" + assetID + "/artifacts/depth.png", pngBytes},
		{"PUT edit-thumbnail", http.MethodPut, "/assets/" + assetID + "/edit-thumbnail", jpgBytes},
		{"GET aux depth", http.MethodGet, "/assets/" + assetID + "/aux/depth", nil},
		{"PUT aux depth", http.MethodPut, "/assets/" + assetID + "/aux/depth", pngBytes},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doLocalReq(srv, tc.method, tc.path, tc.body, staleHdr)
			if rec.Code != http.StatusConflict {
				t.Fatalf("%s: status=%d body=%s, want 409", tc.name, rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("X-HDRT-Source-Revision"); got != liveRev {
				t.Fatalf("%s: 409 X-HDRT-Source-Revision=%q, want live %q", tc.name, got, liveRev)
			}
		})
	}

	// Mid-upload replacement 409 MUST carry the NEW replacement photo's live revision.
	origPath := filepath.Join(photoDir, "IMG_0001.JPG")
	slow, writer := io.Pipe()
	putDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8787/assets/"+assetID+"/artifacts/mask.race.png", slow)
		req.RemoteAddr = "127.0.0.1:50000"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		putDone <- rec
	}()
	_, _ = writer.Write(pngBytes[:16])
	time.Sleep(30 * time.Millisecond)
	if err := os.WriteFile(origPath, sampleJPEG(t, 200, 150, color.RGBA{7, 8, 9, 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	newRev, _, err := liveSourceRevision(asset)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = writer.Write(pngBytes[16:])
	_ = writer.Close()
	midRec := <-putDone
	if midRec.Code != http.StatusConflict {
		t.Fatalf("mid-upload 409: status=%d, want 409", midRec.Code)
	}
	if got := midRec.Header().Get("X-HDRT-Source-Revision"); got != newRev {
		t.Fatalf("mid-upload 409 X-HDRT-Source-Revision=%q, want new live %q", got, newRev)
	}
}
