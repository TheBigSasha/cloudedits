package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/thebigsasha/cloudedits/internal/formats"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
	"github.com/thebigsasha/cloudedits/internal/thumb"
)

var errSourceRevisionConflict = errors.New("source file revision changed")

func liveSourceRevision(asset *index.Asset) (string, os.FileInfo, error) {
	src, info, err := openSource(asset)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = src.Close() }()
	rev, err := index.SourceRevisionOf(src, info)
	if err != nil {
		return "", nil, err
	}
	return rev, info, nil
}

func liveSourceDimensions(asset *index.Asset, liveRev string) (int, int) {
	if liveRev == asset.SourceRevision && asset.Width > 0 && asset.Height > 0 {
		return asset.Width, asset.Height
	}
	if asset.AbsPath == "" {
		return asset.Width, asset.Height
	}
	probe := thumb.ProbeAsset(asset.AbsPath)
	return probe.Width, probe.Height
}

func requestedSourceRevision(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-HDRT-Source-Revision")); v != "" {
		return v
	}
	return strings.TrimSpace(r.URL.Query().Get("revision"))
}

const (
	// MaxDenoisedArtifactBytes caps uploaded denoised DNG/EXR artifacts (256 MiB).
	MaxDenoisedArtifactBytes = sidecar.MaxDenoisedArtifactBytes
	// MaxMaskArtifactBytes caps uploaded per-photo mask artifacts (16 MiB).
	MaxMaskArtifactBytes = sidecar.MaxMaskArtifactBytes
	// MaxCubeBlobBytes caps content-addressed .cube LUT blobs (16 MiB).
	MaxCubeBlobBytes = sidecar.MaxCubeBlobBytes
)

func (s *Server) photoArtifactsCaps() map[string]any {
	return map[string]any{
		"enabled": true,
		"types": []string{
			formats.ArtifactFamilyDepth,
			formats.ArtifactFamilyDenoised,
			formats.ArtifactFamilyEditThumbnail,
			formats.ArtifactFamilyMask,
		},
		"formats": map[string][]string{
			formats.ArtifactFamilyDepth:         {"jpg", "png"},
			formats.ArtifactFamilyDenoised:      {"dng", "exr"},
			formats.ArtifactFamilyEditThumbnail: {"jpg"},
			formats.ArtifactFamilyMask:          {"png", "jpg"},
		},
		"namedMasks": true,
		"cubeBlobs":  true,
	}
}

func (s *Server) assetArtifactURL(r *http.Request, assetID, key string) string {
	return s.selfOrigin(r) + "/assets/" + url.PathEscape(assetID) + "/artifacts/" + url.PathEscape(key)
}

func (s *Server) cubeBlobURL(r *http.Request, sha256Hex string) string {
	return s.selfOrigin(r) + "/blobs/cube/" + url.PathEscape(sha256Hex)
}

func (s *Server) librarySidecarRoot() (string, error) {
	folders := s.idx.Folders()
	if len(folders) == 0 {
		return "", errors.New("no library folder is configured")
	}
	return s.idx.SidecarRootFor(folders[0].ID)
}

func (s *Server) handleListAssetArtifacts(w http.ResponseWriter, r *http.Request) {
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	liveRev, srcInfo, err := liveSourceRevision(asset)
	if err != nil {
		writeError(w, http.StatusNotFound, "source file missing")
		return
	}
	if want := requestedSourceRevision(r); want != "" && want != liveRev {
		writeAPIError(w, http.StatusConflict, "source-revision-mismatch", "source photo has a different revision than requested")
		return
	}

	readOpts := sidecar.PhotoArtifactReadOptions{
		SourceRevision: liveRev,
		SourceModTime:  srcInfo.ModTime(),
	}
	items, err := s.idx.Sidecars().ListPhotoArtifactsWithOptions(asset.FolderRoot, asset.SidecarRoot, asset.RelPath, readOpts)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		rev := it.SourceRevision
		if rev == "" {
			rev = liveRev
		}
		m := map[string]any{
			"key":            it.Key,
			"family":         it.Family,
			"contentType":    it.ContentType,
			"bytes":          it.Bytes,
			"etag":           it.ETag,
			"sourceRevision": rev,
			"updatedAt":      it.UpdatedAt,
			"url":            s.assetArtifactURL(r, asset.ID, it.Key),
		}
		if it.MaskID != "" {
			m["maskId"] = it.MaskID
		}
		if it.Width > 0 && it.Height > 0 {
			m["width"] = it.Width
			m["height"] = it.Height
		}
		if it.Colocated {
			m["colocated"] = true
		}
		out = append(out, m)
	}
	w.Header().Set("X-HDRT-Source-Revision", liveRev)
	writeJSON(w, http.StatusOK, map[string]any{
		"assetId":        asset.ID,
		"sourceRevision": liveRev,
		"artifacts":      out,
	})
}

func (s *Server) handleHeadAssetArtifact(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("artifact")
	if _, ok := formats.ParsePhotoArtifactKey(key); !ok {
		writeError(w, http.StatusBadRequest, "invalid photo artifact key")
		return
	}
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	liveRev, srcInfo, err := liveSourceRevision(asset)
	if err != nil {
		writeError(w, http.StatusNotFound, "source file missing")
		return
	}
	if want := requestedSourceRevision(r); want != "" && want != liveRev {
		writeAPIError(w, http.StatusConflict, "source-revision-mismatch", "source photo has a different revision than requested")
		return
	}

	meta, err := s.idx.Sidecars().StatPhotoArtifactWithOptions(asset.FolderRoot, asset.SidecarRoot, asset.RelPath, key, sidecar.PhotoArtifactReadOptions{
		SourceRevision: liveRev,
		SourceModTime:  srcInfo.ModTime(),
	})
	if errors.Is(err, sidecar.ErrInvalidArtifact) {
		writeError(w, http.StatusBadRequest, "invalid photo artifact key")
		return
	}
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "photo artifact not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("ETag", meta.ETag)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-HDRT-Artifact", meta.Key)
	w.Header().Set("X-HDRT-Source-Revision", liveRev)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(meta.Bytes, 10))
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), meta.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleGetAssetArtifact(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("artifact")
	if _, ok := formats.ParsePhotoArtifactKey(key); !ok {
		writeError(w, http.StatusBadRequest, "invalid photo artifact key")
		return
	}
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	liveRev, srcInfo, err := liveSourceRevision(asset)
	if err != nil {
		writeError(w, http.StatusNotFound, "source file missing")
		return
	}
	if want := requestedSourceRevision(r); want != "" && want != liveRev {
		writeAPIError(w, http.StatusConflict, "source-revision-mismatch", "source photo has a different revision than requested")
		return
	}

	f, meta, err := s.idx.Sidecars().OpenPhotoArtifactWithOptions(asset.FolderRoot, asset.SidecarRoot, asset.RelPath, key, sidecar.PhotoArtifactReadOptions{
		SourceRevision: liveRev,
		SourceModTime:  srcInfo.ModTime(),
	})
	if errors.Is(err, sidecar.ErrInvalidArtifact) {
		writeError(w, http.StatusBadRequest, "invalid photo artifact key")
		return
	}
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "photo artifact not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = f.Close() }()

	serveOpenedPhotoArtifact(w, r, f, meta, liveRev)
}

func serveOpenedPhotoArtifact(w http.ResponseWriter, r *http.Request, f *os.File, meta *sidecar.PhotoArtifactMeta, sourceRevision string) {
	w.Header().Set("ETag", meta.ETag)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-HDRT-Artifact", meta.Key)
	if sourceRevision != "" {
		w.Header().Set("X-HDRT-Source-Revision", sourceRevision)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", meta.ContentType)
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), meta.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	http.ServeContent(w, r, meta.Key, meta.ModTime, f)
}

func (s *Server) handlePutAssetArtifact(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("artifact")
	spec, ok := formats.ParsePhotoArtifactKey(key)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid photo artifact key")
		return
	}
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	liveRev, _, err := liveSourceRevision(asset)
	if err != nil {
		writeError(w, http.StatusNotFound, "source file missing")
		return
	}
	if want := requestedSourceRevision(r); want != "" && want != liveRev {
		writeAPIError(w, http.StatusConflict, "source-revision-mismatch", "source photo has a different revision than requested")
		return
	}

	writeOpts := sidecar.PhotoArtifactWriteOptions{
		SourceRevision: liveRev,
		Precommit: func() error {
			curRev, _, rErr := liveSourceRevision(asset)
			if rErr != nil {
				return rErr
			}
			if curRev != liveRev {
				return errSourceRevisionConflict
			}
			return nil
		},
	}
	if spec.Family == formats.ArtifactFamilyDenoised {
		srcW, srcH := liveSourceDimensions(asset, liveRev)
		writeOpts.ExpectedWidth = srcW
		writeOpts.ExpectedHeight = srcH
		writeOpts.RequireFullSize = true
	}

	limit := sidecar.MaxPhotoArtifactBytesFor(spec)
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	meta, err := s.idx.Sidecars().WritePhotoArtifactStreamWithOptions(asset.SidecarRoot, asset.RelPath, key, r.Body, writeOpts)
	if err != nil {
		var maxErr *http.MaxBytesError
		switch {
		case errors.As(err, &maxErr), errors.Is(err, sidecar.ErrArtifactTooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("photo artifact %q exceeds %d bytes", key, limit))
		case errors.Is(err, sidecar.ErrInvalidArtifact):
			writeError(w, http.StatusBadRequest, "invalid photo artifact key")
		case errors.Is(err, sidecar.ErrUnsupportedArtifactFormat):
			writeError(w, http.StatusUnsupportedMediaType, fmt.Sprintf("payload does not match artifact format %q", key))
		case errors.Is(err, sidecar.ErrArtifactDimensionMismatch):
			writeAPIError(w, http.StatusUnprocessableEntity, "denoised-dimension-mismatch", err.Error())
		case errors.Is(err, errSourceRevisionConflict):
			writeAPIError(w, http.StatusConflict, "source-revision-mismatch", "source photo changed while artifact was uploading")
		case errors.Is(err, os.ErrNotExist):
			writeError(w, http.StatusNotFound, "source file missing")
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	if spec.Family == formats.ArtifactFamilyEditThumbnail {
		_ = s.idx.NoteEditThumbnail(r.Context(), asset)
	}

	w.Header().Set("ETag", meta.ETag)
	w.Header().Set("X-HDRT-Artifact", meta.Key)
	w.Header().Set("X-HDRT-Source-Revision", liveRev)
	resp := map[string]any{
		"ok":             true,
		"assetId":        asset.ID,
		"artifact":       meta.Key,
		"family":         meta.Family,
		"bytes":          meta.Bytes,
		"contentType":    meta.ContentType,
		"etag":           meta.ETag,
		"sourceRevision": liveRev,
		"updatedAt":      meta.UpdatedAt,
		"url":            s.assetArtifactURL(r, asset.ID, meta.Key),
	}
	if meta.MaskID != "" {
		resp["maskId"] = meta.MaskID
	}
	if meta.Width > 0 && meta.Height > 0 {
		resp["width"] = meta.Width
		resp["height"] = meta.Height
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteAssetArtifact(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("artifact")
	spec, ok := formats.ParsePhotoArtifactKey(key)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid photo artifact key")
		return
	}
	asset, err := s.idx.GetAsset(r.Context(), r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	deleted, err := s.idx.Sidecars().DeletePhotoArtifact(asset.SidecarRoot, asset.RelPath, key)
	if errors.Is(err, sidecar.ErrInvalidArtifact) {
		writeError(w, http.StatusBadRequest, "invalid photo artifact key")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if deleted && spec.Family == formats.ArtifactFamilyEditThumbnail {
		_ = s.idx.NoteEditThumbnail(r.Context(), asset)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"assetId":  asset.ID,
		"artifact": spec.Key,
		"deleted":  deleted,
	})
}

// ---------------------------------------------------------------------------
// Content-addressed .cube LUT blobs (/blobs/cube, /blobs/cube/{sha256})

func (s *Server) handleListCubeBlobs(w http.ResponseWriter, r *http.Request) {
	root, err := s.librarySidecarRoot()
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "blobs-unavailable", err.Error())
		return
	}
	items, err := s.idx.Sidecars().ListCubeBlobs(root)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{
			"sha256":      it.SHA256,
			"bytes":       it.Bytes,
			"contentType": it.ContentType,
			"etag":        it.ETag,
			"updatedAt":   it.UpdatedAt,
			"url":         s.cubeBlobURL(r, it.SHA256),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"blobs": out})
}

func (s *Server) handlePostCubeBlob(w http.ResponseWriter, r *http.Request) {
	expected := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Content-SHA256")))
	if expected != "" && !formats.IsValidSHA256Hex(expected) {
		writeError(w, http.StatusBadRequest, "X-Content-SHA256 must be 64 lowercase hex characters")
		return
	}
	s.writeCubeBlobResponse(w, r, expected)
}

func (s *Server) handlePutCubeBlob(w http.ResponseWriter, r *http.Request) {
	digest := r.PathValue("sha256")
	if !formats.IsValidSHA256Hex(digest) {
		writeError(w, http.StatusBadRequest, "sha256 must be 64 lowercase hex characters")
		return
	}
	s.writeCubeBlobResponse(w, r, digest)
}

func (s *Server) writeCubeBlobResponse(w http.ResponseWriter, r *http.Request, expectedSHA256 string) {
	root, err := s.librarySidecarRoot()
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "blobs-unavailable", err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxCubeBlobBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf(".cube blob exceeds %d bytes", MaxCubeBlobBytes))
			return
		}
		writeError(w, http.StatusBadRequest, "read body failed")
		return
	}
	meta, created, err := s.idx.Sidecars().WriteCubeBlob(root, expectedSHA256, data)
	if err != nil {
		switch {
		case errors.Is(err, sidecar.ErrInvalidArtifact):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, sidecar.ErrArtifactTooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, err.Error())
		case errors.Is(err, sidecar.ErrUnsupportedArtifactFormat):
			writeError(w, http.StatusUnsupportedMediaType, "payload must be a valid .cube LUT")
		case errors.Is(err, sidecar.ErrChecksumMismatch):
			writeAPIError(w, http.StatusUnprocessableEntity, "checksum-mismatch", err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	w.Header().Set("ETag", meta.ETag)
	w.Header().Set("X-Content-SHA256", meta.SHA256)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"sha256":      meta.SHA256,
		"bytes":       meta.Bytes,
		"contentType": meta.ContentType,
		"etag":        meta.ETag,
		"created":     created,
		"updatedAt":   meta.UpdatedAt,
		"url":         s.cubeBlobURL(r, meta.SHA256),
	})
}

func (s *Server) handleHeadCubeBlob(w http.ResponseWriter, r *http.Request) {
	digest := r.PathValue("sha256")
	if !formats.IsValidSHA256Hex(digest) {
		writeError(w, http.StatusBadRequest, "sha256 must be 64 lowercase hex characters")
		return
	}
	root, err := s.librarySidecarRoot()
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "blobs-unavailable", err.Error())
		return
	}
	meta, err := s.idx.Sidecars().StatCubeBlob(root, digest)
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "cube blob not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("ETag", meta.ETag)
	w.Header().Set("X-Content-SHA256", meta.SHA256)
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(meta.Bytes, 10))
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), meta.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleGetCubeBlob(w http.ResponseWriter, r *http.Request) {
	digest := r.PathValue("sha256")
	if !formats.IsValidSHA256Hex(digest) {
		writeError(w, http.StatusBadRequest, "sha256 must be 64 lowercase hex characters")
		return
	}
	root, err := s.librarySidecarRoot()
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "blobs-unavailable", err.Error())
		return
	}
	data, meta, err := s.idx.Sidecars().ReadCubeBlob(root, digest)
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "cube blob not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("ETag", meta.ETag)
	w.Header().Set("X-Content-SHA256", meta.SHA256)
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), meta.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleDeleteCubeBlob(w http.ResponseWriter, r *http.Request) {
	digest := r.PathValue("sha256")
	if !formats.IsValidSHA256Hex(digest) {
		writeError(w, http.StatusBadRequest, "sha256 must be 64 lowercase hex characters")
		return
	}
	root, err := s.librarySidecarRoot()
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "blobs-unavailable", err.Error())
		return
	}
	deleted, err := s.idx.Sidecars().DeleteCubeBlob(root, digest)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"sha256":  digest,
		"deleted": deleted,
	})
}
