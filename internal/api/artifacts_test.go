package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/auth"
)

func sampleDNGWithDims(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{'I', 'I'})
	_ = binary.Write(&buf, binary.LittleEndian, uint16(42))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(8))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(256))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(4))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(1))
	_ = binary.Write(&buf, binary.LittleEndian, w)
	_ = binary.Write(&buf, binary.LittleEndian, uint16(257))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(4))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(1))
	_ = binary.Write(&buf, binary.LittleEndian, h)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))
	return buf.Bytes()
}

func sampleEXRWithDims(w, h int32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x76, 0x2F, 0x31, 0x01, 0x02, 0x00, 0x00, 0x00})
	buf.WriteString("dataWindow\x00box2i\x00")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, int32(0))
	_ = binary.Write(&buf, binary.LittleEndian, int32(0))
	_ = binary.Write(&buf, binary.LittleEndian, w-1)
	_ = binary.Write(&buf, binary.LittleEndian, h-1)
	buf.WriteByte(0)
	buf.Write([]byte{0xAA, 0xBB, 0xCC, 0xDD})
	return buf.Bytes()
}

var (
	sampleDNGBytes = sampleDNGWithDims(800, 600)
	sampleEXRBytes = sampleEXRWithDims(800, 600)
	sampleCubeLUT  = []byte("TITLE \"Film Warm\"\nLUT_3D_SIZE 2\n0.0 0.0 0.0\n1.0 0.0 0.0\n0.0 1.0 0.0\n1.0 1.0 0.0\n0.0 0.0 1.0\n1.0 0.0 1.0\n0.0 1.0 1.0\n1.0 1.0 1.0\n")
)

func doLocalReq(srv http.Handler, method, target string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:8787"+target, r)
	req.RemoteAddr = "127.0.0.1:50000"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestPhotoArtifactsCapabilitiesAndBackwardCompat(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	code, body := getJSON(t, srv, "/capabilities")
	if code != http.StatusOK {
		t.Fatalf("GET /capabilities status=%d", code)
	}
	caps, _ := body["caps"].(map[string]any)
	// Existing capabilities must remain 100% intact.
	for _, k := range []string{"thumbnails", "editThumbnails", "auxiliaryChannels", "ratings", "ops", "changes", "presets", "ingest", "serverExport"} {
		if _, ok := caps[k]; !ok {
			t.Errorf("existing capability %q missing from /capabilities", k)
		}
	}
	pa, ok := caps["photoArtifacts"].(map[string]any)
	if !ok || pa["enabled"] != true || pa["namedMasks"] != true || pa["cubeBlobs"] != true {
		t.Fatalf("unexpected caps.photoArtifacts: %#v", caps["photoArtifacts"])
	}
	limits, _ := body["limits"].(map[string]any)
	if limits["maxDenoisedArtifactBytes"] != float64(MaxDenoisedArtifactBytes) || limits["maxCubeBlobBytes"] != float64(MaxCubeBlobBytes) || limits["maxMaskArtifactBytes"] != float64(MaxMaskArtifactBytes) {
		t.Fatalf("unexpected artifact limits: %#v", limits)
	}
}

func TestPhotoArtifactsFullCRUDAllTypesAndCompat(t *testing.T) {
	srv, photoDir, assetID := newTestServer(t, "")
	origPath := filepath.Join(photoDir, "IMG_0001.JPG")
	origBefore, err := os.ReadFile(origPath)
	if err != nil {
		t.Fatal(err)
	}
	origStatBefore, err := os.Stat(origPath)
	if err != nil {
		t.Fatal(err)
	}

	depthPNG := samplePNG(t, 12, 12, color.RGBA{40, 80, 120, 255})
	depthJPG := sampleJPEG(t, 12, 12, color.RGBA{90, 90, 90, 255})
	thumbJPG := sampleJPEG(t, 16, 16, color.RGBA{200, 100, 50, 255})
	maskPNG := samplePNG(t, 8, 8, color.RGBA{255, 255, 255, 255})

	// 1. PUT + HEAD + GET + Range + 304 for denoised.dng, then switch to denoised.exr.
	rec := doLocalReq(srv, http.MethodHead, "/assets/"+assetID+"/artifacts/denoised.dng", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("HEAD missing denoised.dng: %d, want 404", rec.Code)
	}

	putDNG := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/denoised.dng", sampleDNGBytes, map[string]string{
		"Content-Type": "image/x-adobe-dng",
		"Origin":       "https://hdr.toys",
	})
	if putDNG.Code != http.StatusOK {
		t.Fatalf("PUT denoised.dng: %d %s", putDNG.Code, putDNG.Body.String())
	}
	if !strings.Contains(putDNG.Header().Get("Access-Control-Allow-Methods"), "HEAD") {
		t.Fatalf("CORS Allow-Methods missing HEAD: %q", putDNG.Header().Get("Access-Control-Allow-Methods"))
	}
	if !strings.Contains(putDNG.Header().Get("Access-Control-Expose-Headers"), "X-HDRT-Artifact") {
		t.Fatalf("CORS Expose-Headers missing X-HDRT-Artifact: %q", putDNG.Header().Get("Access-Control-Expose-Headers"))
	}
	var dngResp struct {
		OK          bool   `json:"ok"`
		Artifact    string `json:"artifact"`
		Family      string `json:"family"`
		ContentType string `json:"contentType"`
		Bytes       int64  `json:"bytes"`
		ETag        string `json:"etag"`
	}
	_ = json.Unmarshal(putDNG.Body.Bytes(), &dngResp)
	if !dngResp.OK || dngResp.Artifact != "denoised.dng" || dngResp.Family != "denoised" || dngResp.ContentType != "image/x-adobe-dng" || dngResp.Bytes != int64(len(sampleDNGBytes)) {
		t.Fatalf("unexpected PUT denoised.dng body: %+v", dngResp)
	}

	// HEAD returns headers and empty body, plus 304 on If-None-Match.
	headDNG := doLocalReq(srv, http.MethodHead, "/assets/"+assetID+"/artifacts/denoised", nil, nil)
	if headDNG.Code != http.StatusOK || headDNG.Body.Len() != 0 || headDNG.Header().Get("ETag") != dngResp.ETag || headDNG.Header().Get("X-HDRT-Artifact") != "denoised.dng" {
		t.Fatalf("HEAD denoised: code=%d len=%d hdr=%v", headDNG.Code, headDNG.Body.Len(), headDNG.Header())
	}
	head304 := doLocalReq(srv, http.MethodHead, "/assets/"+assetID+"/artifacts/denoised", nil, map[string]string{"If-None-Match": dngResp.ETag})
	if head304.Code != http.StatusNotModified {
		t.Fatalf("HEAD If-None-Match: %d, want 304", head304.Code)
	}

	// GET supports Range (206 Partial Content) for large denoised outputs.
	rangeGet := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/denoised.dng", nil, map[string]string{"Range": "bytes=0-3"})
	if rangeGet.Code != http.StatusPartialContent || !bytes.Equal(rangeGet.Body.Bytes(), sampleDNGBytes[:4]) {
		t.Fatalf("GET Range denoised.dng: code=%d body=%x", rangeGet.Code, rangeGet.Body.Bytes())
	}

	// Switch to denoised.exr via family key -> stale .denoised.dng removed.
	putEXR := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/denoised", sampleEXRBytes, map[string]string{"Content-Type": "image/x-exr"})
	if putEXR.Code != http.StatusOK || !strings.Contains(putEXR.Body.String(), `"denoised.exr"`) {
		t.Fatalf("PUT denoised (EXR): %d %s", putEXR.Code, putEXR.Body.String())
	}
	if _, err := os.Stat(filepath.Join(photoDir, ".hdrtoys", "IMG_0001.JPG.denoised.dng")); !os.IsNotExist(err) {
		t.Fatalf("expected stale .denoised.dng cleaned up, err=%v", err)
	}
	getEXR := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/denoised", nil, nil)
	if getEXR.Code != http.StatusOK || getEXR.Header().Get("Content-Type") != "image/x-exr" || !bytes.Equal(getEXR.Body.Bytes(), sampleEXRBytes) {
		t.Fatalf("GET denoised (EXR): code=%d ct=%q len=%d", getEXR.Code, getEXR.Header().Get("Content-Type"), getEXR.Body.Len())
	}

	// 2. Depth artifact is 100% unified with legacy /assets/{id}/aux/depth.
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/depth.png", depthPNG, map[string]string{"Content-Type": "image/png"}); rec.Code != http.StatusOK {
		t.Fatalf("PUT depth.png: %d %s", rec.Code, rec.Body.String())
	}
	auxGet := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/aux/depth", nil, nil)
	if auxGet.Code != http.StatusOK || auxGet.Header().Get("Content-Type") != "image/png" || !bytes.Equal(auxGet.Body.Bytes(), depthPNG) {
		t.Fatalf("legacy GET /aux/depth mismatch: code=%d ct=%q", auxGet.Code, auxGet.Header().Get("Content-Type"))
	}
	// Overwrite via legacy /aux/depth with JPEG -> /artifacts/depth immediately serves depth.jpg.
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/aux/depth", depthJPG, map[string]string{"Content-Type": "image/jpeg"}); rec.Code != http.StatusOK {
		t.Fatalf("legacy PUT /aux/depth JPEG: %d %s", rec.Code, rec.Body.String())
	}
	artDepth := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/depth", nil, nil)
	if artDepth.Code != http.StatusOK || artDepth.Header().Get("X-HDRT-Artifact") != "depth.jpg" || !bytes.Equal(artDepth.Body.Bytes(), depthJPG) {
		t.Fatalf("GET /artifacts/depth after legacy PUT: code=%d art=%q", artDepth.Code, artDepth.Header().Get("X-HDRT-Artifact"))
	}

	// 3. Edit thumbnail artifact updates /blob?tier=thumb and /changes.
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/edit_thumbnail.jpg", thumbJPG, map[string]string{"Content-Type": "image/jpeg"}); rec.Code != http.StatusOK {
		t.Fatalf("PUT edit_thumbnail.jpg: %d %s", rec.Code, rec.Body.String())
	}
	blobThumb := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/blob?tier=thumb", nil, nil)
	if blobThumb.Code != http.StatusOK || blobThumb.Header().Get("X-HDRT-Tier-Source") != "edit-thumbnail" || !bytes.Equal(blobThumb.Body.Bytes(), thumbJPG) {
		t.Fatalf("GET /blob?tier=thumb after artifact PUT: code=%d src=%q", blobThumb.Code, blobThumb.Header().Get("X-HDRT-Tier-Source"))
	}

	// 4. Unnamed and named masks.
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/mask.png", maskPNG, map[string]string{"Content-Type": "image/png"}); rec.Code != http.StatusOK {
		t.Fatalf("PUT mask.png: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/mask.subject_1.png", maskPNG, map[string]string{"Content-Type": "image/png"}); rec.Code != http.StatusOK {
		t.Fatalf("PUT mask.subject_1.png: %d %s", rec.Code, rec.Body.String())
	}

	// 5. List all stored artifacts for the asset.
	listRec := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts", nil, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /artifacts list: %d %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		AssetID   string `json:"assetId"`
		Artifacts []struct {
			Key    string `json:"key"`
			Family string `json:"family"`
			MaskID string `json:"maskId"`
			URL    string `json:"url"`
		} `json:"artifacts"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	if listResp.AssetID != assetID || len(listResp.Artifacts) != 5 {
		t.Fatalf("expected 5 artifacts in list, got %+v", listResp)
	}

	// 6. DELETE removes disposable sidecar artifact and leaves original untouched.
	delRec := doLocalReq(srv, http.MethodDelete, "/assets/"+assetID+"/artifacts/mask.subject_1", nil, nil)
	if delRec.Code != http.StatusOK || !strings.Contains(delRec.Body.String(), `"deleted":true`) {
		t.Fatalf("DELETE mask.subject_1: %d %s", delRec.Code, delRec.Body.String())
	}
	if rec := doLocalReq(srv, http.MethodHead, "/assets/"+assetID+"/artifacts/mask.subject_1", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("HEAD after DELETE: %d, want 404", rec.Code)
	}

	origAfter, err := os.ReadFile(origPath)
	if err != nil || !bytes.Equal(origAfter, origBefore) {
		t.Fatalf("original photo bytes altered!")
	}
	origStatAfter, _ := os.Stat(origPath)
	if !origStatAfter.ModTime().Equal(origStatBefore.ModTime()) {
		t.Fatalf("original photo mtime altered!")
	}
}

func TestPhotoArtifactsSecurityTraversalBadMagicAndColocatedSacred(t *testing.T) {
	srv, photoDir, assetID := newTestServer(t, "")

	// Traversal & invalid artifact keys rejected with 400.
	badKeys := []string{
		"../IMG_0001.JPG",
		"..%2fIMG_0001.JPG",
		"IMG_0001.JPG",
		"edits",
		"unknown.png",
		"denoised.jpg",
		"mask.UPPER.png",
		"mask..png",
		"depth.webp",
	}
	for _, k := range badKeys {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete} {
			rec := doLocalReq(srv, method, "/assets/"+assetID+"/artifacts/"+k, sampleEXRBytes, nil)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s /artifacts/%s -> %d, want 400", method, k, rec.Code)
			}
		}
	}

	// Magic-byte mismatch rejected with 415.
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/denoised.exr", sampleDNGBytes, nil); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("PUT DNG bytes to denoised.exr: %d, want 415", rec.Code)
	}
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/denoised.dng", sampleEXRBytes, nil); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("PUT EXR bytes to denoised.dng: %d, want 415", rec.Code)
	}
	if rec := doLocalReq(srv, http.MethodPut, "/assets/"+assetID+"/artifacts/depth.png", sampleDNGBytes, nil); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("PUT DNG bytes to depth.png: %d, want 415", rec.Code)
	}

	// Colocated artifacts beside photo (with hdr.toys .meta.json) are read-only,
	// never indexed as assets, and never deleted.
	colocatedEXR := filepath.Join(photoDir, "IMG_0001.JPG.denoised.exr")
	colocatedMask := filepath.Join(photoDir, "IMG_0001.JPG.mask.sky.png")
	if err := os.WriteFile(colocatedEXR, sampleEXRBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(colocatedEXR+".meta.json", []byte(`{"fullSize":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(colocatedMask, samplePNG(t, 4, 4, color.RGBA{1, 2, 3, 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(colocatedMask+".meta.json", []byte(`{"width":4,"height":4}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := srv.idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Count must still be 1 (colocated artifacts excluded from photo index).
	cntRec := doLocalReq(srv, http.MethodGet, "/assets/count", nil, nil)
	var cntBody struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(cntRec.Body.Bytes(), &cntBody)
	if cntBody.Count != 1 {
		t.Fatalf("scanner indexed colocated derived artifacts! count=%d, want 1", cntBody.Count)
	}

	// GET reads colocated fallback; DELETE leaves colocated file untouched!
	getCol := doLocalReq(srv, http.MethodGet, "/assets/"+assetID+"/artifacts/denoised.exr", nil, nil)
	if getCol.Code != http.StatusOK || !bytes.Equal(getCol.Body.Bytes(), sampleEXRBytes) {
		t.Fatalf("GET colocated denoised.exr: code=%d", getCol.Code)
	}
	delCol := doLocalReq(srv, http.MethodDelete, "/assets/"+assetID+"/artifacts/denoised.exr", nil, nil)
	if delCol.Code != http.StatusOK || !strings.Contains(delCol.Body.String(), `"deleted":false`) {
		t.Fatalf("DELETE colocated-only artifact: %d %s", delCol.Code, delCol.Body.String())
	}
	if _, err := os.Stat(colocatedEXR); err != nil {
		t.Fatalf("colocated file in source folder was removed: %v", err)
	}
}

func TestCubeBlobsContentAddressedHTTPFlow(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	sum := sha256.Sum256(sampleCubeLUT)
	digest := hex.EncodeToString(sum[:])
	wrongDigest := strings.Repeat("a", 64)

	// 1. Reject invalid digests, traversal, bad LUT content, and checksum mismatch.
	if rec := doLocalReq(srv, http.MethodGet, "/blobs/cube/not-a-sha256", nil, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("GET invalid sha256: %d, want 400", rec.Code)
	}
	if rec := doLocalReq(srv, http.MethodPut, "/blobs/cube/../evil", sampleCubeLUT, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT traversal sha256: %d, want 400", rec.Code)
	}
	if rec := doLocalReq(srv, http.MethodPut, "/blobs/cube/"+digest, []byte("not a cube file"), nil); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("PUT non-cube body: %d, want 415", rec.Code)
	}
	if rec := doLocalReq(srv, http.MethodPut, "/blobs/cube/"+wrongDigest, sampleCubeLUT, nil); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("PUT mismatched sha256: %d, want 422", rec.Code)
	}

	// 2. HEAD before upload -> 404.
	if rec := doLocalReq(srv, http.MethodHead, "/blobs/cube/"+digest, nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("HEAD missing cube: %d, want 404", rec.Code)
	}

	// 3. PUT with matching digest -> 200 created=true.
	put1 := doLocalReq(srv, http.MethodPut, "/blobs/cube/"+digest, sampleCubeLUT, map[string]string{"Content-Type": "text/plain"})
	if put1.Code != http.StatusOK || !strings.Contains(put1.Body.String(), `"created":true`) {
		t.Fatalf("PUT cube first: %d %s", put1.Code, put1.Body.String())
	}
	etag := put1.Header().Get("ETag")
	if etag != `"sha256-`+digest+`"` || put1.Header().Get("X-Content-SHA256") != digest {
		t.Fatalf("unexpected cube headers: ETag=%q SHA=%q", etag, put1.Header().Get("X-Content-SHA256"))
	}

	// 4. POST same LUT -> idempotent created=false with same sha256.
	post2 := doLocalReq(srv, http.MethodPost, "/blobs/cube", sampleCubeLUT, map[string]string{"Content-Type": "text/plain"})
	if post2.Code != http.StatusOK || !strings.Contains(post2.Body.String(), `"created":false`) || !strings.Contains(post2.Body.String(), digest) {
		t.Fatalf("POST cube idempotent: %d %s", post2.Code, post2.Body.String())
	}

	// 5. HEAD + GET + 304 + List.
	headOK := doLocalReq(srv, http.MethodHead, "/blobs/cube/"+digest, nil, nil)
	if headOK.Code != http.StatusOK || headOK.Body.Len() != 0 || !strings.Contains(headOK.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("HEAD cube: code=%d len=%d cc=%q", headOK.Code, headOK.Body.Len(), headOK.Header().Get("Cache-Control"))
	}
	getOK := doLocalReq(srv, http.MethodGet, "/blobs/cube/"+digest, nil, nil)
	if getOK.Code != http.StatusOK || !bytes.Equal(getOK.Body.Bytes(), sampleCubeLUT) {
		t.Fatalf("GET cube: code=%d len=%d", getOK.Code, getOK.Body.Len())
	}
	get304 := doLocalReq(srv, http.MethodGet, "/blobs/cube/"+digest, nil, map[string]string{"If-None-Match": etag})
	if get304.Code != http.StatusNotModified {
		t.Fatalf("GET cube 304: %d", get304.Code)
	}
	listRec := doLocalReq(srv, http.MethodGet, "/blobs/cube", nil, nil)
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), digest) {
		t.Fatalf("GET /blobs/cube: %d %s", listRec.Code, listRec.Body.String())
	}

	// 6. DELETE + verify 404.
	delRec := doLocalReq(srv, http.MethodDelete, "/blobs/cube/"+digest, nil, nil)
	if delRec.Code != http.StatusOK || !strings.Contains(delRec.Body.String(), `"deleted":true`) {
		t.Fatalf("DELETE cube: %d %s", delRec.Code, delRec.Body.String())
	}
	if rec := doLocalReq(srv, http.MethodGet, "/blobs/cube/"+digest, nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET after DELETE cube: %d, want 404", rec.Code)
	}
}

func TestPhotoArtifactsAndBlobsPermissions(t *testing.T) {
	srv, _, assetID := newTestServer(t, "secret-tok")
	readOnlyToken, _ := srv.gate.Sessions().Issue(&auth.Principal{
		Subject: "viewer",
		Scopes: map[auth.Permission]bool{
			auth.PermAssetRead:   true,
			auth.PermLibraryRead: true,
		},
	})
	sum := sha256.Sum256(sampleCubeLUT)
	digest := hex.EncodeToString(sum[:])

	// Unauthenticated network request -> 401.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/assets/" + assetID + "/artifacts"},
		{http.MethodHead, "/assets/" + assetID + "/artifacts/depth.png"},
		{http.MethodPut, "/assets/" + assetID + "/artifacts/depth.png"},
		{http.MethodGet, "/blobs/cube"},
		{http.MethodPut, "/blobs/cube/" + digest},
	} {
		req := httptest.NewRequest(tc.method, "http://library.example"+tc.path, nil)
		req.RemoteAddr = "203.0.113.9:40000"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("anon %s %s -> %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// Read-only session: PUT/DELETE forbidden (403), GET allowed (200/404).
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/assets/" + assetID + "/artifacts", http.StatusOK},
		{http.MethodGet, "/blobs/cube", http.StatusOK},
		{http.MethodPut, "/assets/" + assetID + "/artifacts/depth.png", http.StatusForbidden},
		{http.MethodDelete, "/assets/" + assetID + "/artifacts/depth.png", http.StatusForbidden},
		{http.MethodPost, "/blobs/cube", http.StatusForbidden},
		{http.MethodPut, "/blobs/cube/" + digest, http.StatusForbidden},
		{http.MethodDelete, "/blobs/cube/" + digest, http.StatusForbidden},
	} {
		req := httptest.NewRequest(tc.method, "http://library.example"+tc.path, bytes.NewReader(sampleCubeLUT))
		req.RemoteAddr = "203.0.113.9:40000"
		req.Header.Set("Authorization", "Bearer "+readOnlyToken)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("viewer %s %s -> %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
}
