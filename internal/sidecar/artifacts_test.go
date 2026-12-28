package sidecar

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

var (
	testPNGBytes  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00, 0x00, 0x00, 0x0D, 'I', 'H', 'D', 'R'}
	testJPGBytes  = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0xFF, 0xD9}
	testDNGBytes  = []byte{'I', 'I', 0x2A, 0x00, 0x08, 0x00, 0x00, 0x00, 0x01, 0x02, 0x03, 0x04}
	testEXRBytes  = []byte{0x76, 0x2F, 0x31, 0x01, 0x02, 0x00, 0x00, 0x00, 0xAA, 0xBB}
	testCubeBytes = []byte("TITLE \"Test LUT\"\nLUT_3D_SIZE 2\n0.0 0.0 0.0\n1.0 0.0 0.0\n0.0 1.0 0.0\n1.0 1.0 0.0\n0.0 0.0 1.0\n1.0 0.0 1.0\n0.0 1.0 1.0\n1.0 1.0 1.0\n")
)

func TestPhotoArtifactsCRUDFormatSwitchAndSacredOriginals(t *testing.T) {
	store := NewStore()
	photoDir := t.TempDir()
	sidecarRoot := filepath.Join(photoDir, ".hdrtoys")
	rel := "DCIM/IMG_0001.ARW"

	origPath := filepath.Join(photoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(origPath), 0o755); err != nil {
		t.Fatal(err)
	}
	origBytes := []byte("ORIGINAL-RAW-DATA-DO-NOT-TOUCH")
	if err := os.WriteFile(origPath, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Write denoised.dng, then switch to denoised.exr via family key -> stale .dng removed.
	metaDNG, err := store.WritePhotoArtifact(sidecarRoot, rel, "denoised.dng", testDNGBytes)
	if err != nil {
		t.Fatalf("WritePhotoArtifact(denoised.dng): %v", err)
	}
	if metaDNG.Key != "denoised.dng" || metaDNG.ContentType != "image/x-adobe-dng" || metaDNG.Bytes != int64(len(testDNGBytes)) {
		t.Fatalf("unexpected DNG meta: %+v", metaDNG)
	}
	gotDNG, statDNG, err := store.ReadPhotoArtifact(photoDir, sidecarRoot, rel, "denoised")
	if err != nil || !bytes.Equal(gotDNG, testDNGBytes) || statDNG.ETag != metaDNG.ETag {
		t.Fatalf("ReadPhotoArtifact(denoised): err=%v meta=%+v", err, statDNG)
	}

	metaEXR, err := store.WritePhotoArtifact(sidecarRoot, rel, "denoised", testEXRBytes)
	if err != nil {
		t.Fatalf("WritePhotoArtifact(denoised EXR): %v", err)
	}
	if metaEXR.Key != "denoised.exr" || metaEXR.ContentType != "image/x-exr" {
		t.Fatalf("unexpected EXR meta: %+v", metaEXR)
	}
	if _, err := os.Stat(filepath.Join(sidecarRoot, "DCIM", "IMG_0001.ARW.denoised.dng")); !os.IsNotExist(err) {
		t.Fatalf("expected stale .denoised.dng cleaned up, stat err=%v", err)
	}

	// 2. Write depth.png, edit_thumbnail.jpg, and named mask.sky.png.
	if _, err := store.WritePhotoArtifact(sidecarRoot, rel, "depth.png", testPNGBytes); err != nil {
		t.Fatalf("WritePhotoArtifact(depth.png): %v", err)
	}
	if _, err := store.WritePhotoArtifact(sidecarRoot, rel, "edit_thumbnail.jpg", testJPGBytes); err != nil {
		t.Fatalf("WritePhotoArtifact(edit_thumbnail.jpg): %v", err)
	}
	if _, err := store.WritePhotoArtifact(sidecarRoot, rel, "mask.sky.png", testPNGBytes); err != nil {
		t.Fatalf("WritePhotoArtifact(mask.sky.png): %v", err)
	}

	// Cross-check compatibility with legacy ReadAuxChannel.
	auxData, _, err := store.ReadAuxChannel(photoDir, sidecarRoot, rel, "depth")
	if err != nil || !bytes.Equal(auxData, testPNGBytes) {
		t.Fatalf("ReadAuxChannel(depth) did not see artifact written via WritePhotoArtifact: err=%v", err)
	}

	// 3. List artifacts returns all 4 sorted by key.
	list, err := store.ListPhotoArtifacts(photoDir, sidecarRoot, rel)
	if err != nil {
		t.Fatalf("ListPhotoArtifacts: %v", err)
	}
	if len(list) != 4 {
		t.Fatalf("ListPhotoArtifacts len=%d, want 4 (%+v)", len(list), list)
	}
	wantKeys := []string{"denoised.exr", "depth.png", "edit_thumbnail.jpg", "mask.sky.png"}
	for i, wk := range wantKeys {
		if list[i].Key != wk {
			t.Errorf("list[%d].Key = %q, want %q", i, list[i].Key, wk)
		}
	}

	// 4. CommitPhotoArtifactFile streams staged file atomically.
	staged := filepath.Join(t.TempDir(), "out.dng")
	if err := os.WriteFile(staged, testDNGBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	committed, err := store.CommitPhotoArtifactFile(sidecarRoot, rel, "denoised.dng", staged)
	if err != nil || committed.Key != "denoised.dng" || committed.Bytes != int64(len(testDNGBytes)) {
		t.Fatalf("CommitPhotoArtifactFile: err=%v meta=%+v", err, committed)
	}

	// 5. Reject mismatched magic, invalid keys, and traversal.
	if _, err := store.WritePhotoArtifact(sidecarRoot, rel, "denoised.exr", testJPGBytes); !errors.Is(err, ErrUnsupportedArtifactFormat) {
		t.Fatalf("expected ErrUnsupportedArtifactFormat for JPEG written to denoised.exr, got %v", err)
	}
	if _, err := store.WritePhotoArtifact(sidecarRoot, rel, "../escape.png", testPNGBytes); !errors.Is(err, ErrInvalidArtifact) {
		t.Fatalf("expected ErrInvalidArtifact for traversal key, got %v", err)
	}

	// 6. Delete removes sidecar artifacts only; original photo is untouched.
	deleted, err := store.DeletePhotoArtifact(sidecarRoot, rel, "mask.sky")
	if err != nil || !deleted {
		t.Fatalf("DeletePhotoArtifact(mask.sky): deleted=%v err=%v", deleted, err)
	}
	gotOrig, err := os.ReadFile(origPath)
	if err != nil || !bytes.Equal(gotOrig, origBytes) {
		t.Fatalf("original photo was modified! err=%v", err)
	}
}

func TestPhotoArtifactsColocatedFallbackAndSymlinkEscapeRejected(t *testing.T) {
	store := NewStore()
	photoDir := t.TempDir()
	sidecarRoot := filepath.Join(photoDir, ".hdrtoys")
	rel := "IMG_0001.ARW"

	// Colocated read-only fallback beside source photo (requires hdr.toys .meta.json
	// for denoised/mask so a user's own file beside a photo is never hijacked).
	colocatedPath := filepath.Join(photoDir, rel+".denoised.exr")
	if err := os.WriteFile(colocatedPath, testEXRBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(colocatedPath+artifactMetaSuffix, []byte(`{"fullSize":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, meta, err := store.ReadPhotoArtifact(photoDir, sidecarRoot, rel, "denoised")
	if err != nil || !bytes.Equal(got, testEXRBytes) || !meta.Colocated {
		t.Fatalf("expected colocated fallback: err=%v meta=%+v", err, meta)
	}

	// User-owned colocated file without .meta.json must NOT be treated as a colocated mask artifact.
	userMaskPath := filepath.Join(photoDir, rel+".mask.jpg")
	if err := os.WriteFile(userMaskPath, testJPGBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReadPhotoArtifact(photoDir, sidecarRoot, rel, "mask.jpg"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("user-owned colocated mask.jpg without .meta.json must not be hijacked as artifact, got err=%v", err)
	}

	// DELETE must NEVER remove colocated file in source folder!
	deleted, err := store.DeletePhotoArtifact(sidecarRoot, rel, "denoised")
	if err != nil || deleted {
		t.Fatalf("DeletePhotoArtifact on colocated-only artifact: deleted=%v err=%v, want false/nil", deleted, err)
	}
	if _, err := os.Stat(colocatedPath); err != nil {
		t.Fatalf("colocated file in source folder was touched: %v", err)
	}

	// Symlink escape inside sidecarRoot must be refused.
	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		secret := filepath.Join(outside, "secret.exr")
		if err := os.WriteFile(secret, testEXRBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(sidecarRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(sidecarRoot, "IMG_0002.ARW.denoised.exr")
		if err := os.Symlink(secret, linkPath); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.ReadPhotoArtifact(photoDir, sidecarRoot, "IMG_0002.ARW", "denoised.exr"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("symlink artifact must not be followed, got err=%v", err)
		}
	}
}

func TestCubeBlobsContentAddressedLifecycle(t *testing.T) {
	store := NewStore()
	sidecarRoot := filepath.Join(t.TempDir(), ".hdrtoys")

	sum := sha256.Sum256(testCubeBytes)
	digest := hex.EncodeToString(sum[:])

	// Reject checksum mismatch.
	wrongDigest := "0000000000000000000000000000000000000000000000000000000000000000"
	if _, _, err := store.WriteCubeBlob(sidecarRoot, wrongDigest, testCubeBytes); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch, got %v", err)
	}

	// Reject invalid digest syntax.
	if _, _, err := store.WriteCubeBlob(sidecarRoot, "../evil", testCubeBytes); !errors.Is(err, ErrInvalidArtifact) {
		t.Fatalf("expected ErrInvalidArtifact, got %v", err)
	}

	// Reject non-cube payload.
	if _, _, err := store.WriteCubeBlob(sidecarRoot, "", testJPGBytes); !errors.Is(err, ErrUnsupportedArtifactFormat) {
		t.Fatalf("expected ErrUnsupportedArtifactFormat for JPEG, got %v", err)
	}

	// Write with matching digest -> created=true.
	meta, created, err := store.WriteCubeBlob(sidecarRoot, digest, testCubeBytes)
	if err != nil || !created || meta.SHA256 != digest {
		t.Fatalf("WriteCubeBlob first: created=%v meta=%+v err=%v", created, meta, err)
	}

	// Idempotent rewrite -> created=false.
	meta2, created2, err := store.WriteCubeBlob(sidecarRoot, digest, testCubeBytes)
	if err != nil || created2 || meta2.ETag != meta.ETag {
		t.Fatalf("WriteCubeBlob second: created=%v meta=%+v err=%v", created2, meta2, err)
	}

	// Read, Stat, List.
	got, rmeta, err := store.ReadCubeBlob(sidecarRoot, digest)
	if err != nil || !bytes.Equal(got, testCubeBytes) || rmeta.SHA256 != digest {
		t.Fatalf("ReadCubeBlob: err=%v meta=%+v", err, rmeta)
	}
	if _, err := store.StatCubeBlob(sidecarRoot, digest); err != nil {
		t.Fatalf("StatCubeBlob: %v", err)
	}
	list, err := store.ListCubeBlobs(sidecarRoot)
	if err != nil || len(list) != 1 || list[0].SHA256 != digest {
		t.Fatalf("ListCubeBlobs: len=%d err=%v", len(list), err)
	}

	// Delete + idempotent second delete.
	deleted, err := store.DeleteCubeBlob(sidecarRoot, digest)
	if err != nil || !deleted {
		t.Fatalf("DeleteCubeBlob first: deleted=%v err=%v", deleted, err)
	}
	deleted2, err := store.DeleteCubeBlob(sidecarRoot, digest)
	if err != nil || deleted2 {
		t.Fatalf("DeleteCubeBlob second: deleted=%v err=%v", deleted2, err)
	}
}

func TestEditThumbnailStampsIncludesUserTopLevelFolders(t *testing.T) {
	store := NewStore()
	sidecarRoot := filepath.Join(t.TempDir(), ".hdrtoys")

	userRels := []string{
		"exports/a.jpg",
		"presets/b.jpg",
		"blobs/c.jpg",
		"inference/d.jpg",
		"DCIM/e.jpg",
	}
	for _, rel := range userRels {
		if _, err := store.WriteEditThumbnail(sidecarRoot, rel, testJPGBytes); err != nil {
			t.Fatalf("WriteEditThumbnail(%s): %v", rel, err)
		}
	}
	// Reserved internal dirs must still be skipped and non-preview files ignored.
	for _, internalRel := range []string{
		".tmp/stale.jpg.edit_thumbnail.jpg",
		".quarantine/q.jpg.edit_thumbnail.jpg",
		"renders/r.jpg.edit_thumbnail.jpg",
		"presets/warm.json",
		"blobs/cube/0000000000000000000000000000000000000000000000000000000000000000.cube",
	} {
		full := filepath.Join(sidecarRoot, filepath.FromSlash(internalRel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, testJPGBytes, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	stamps := EditThumbnailStamps(sidecarRoot)
	for _, rel := range userRels {
		if stamps[rel] == 0 {
			t.Errorf("EditThumbnailStamps missed user top-level folder preview %q (got %v)", rel, stamps)
		}
	}
	if len(stamps) != len(userRels) {
		t.Fatalf("EditThumbnailStamps returned %d entries (%v), want %d", len(stamps), stamps, len(userRels))
	}
}

func TestIfMatchSatisfiedRules(t *testing.T) {
	tag := `"sha256-0123456789abcdef0123456789abcdef"`
	if !IfMatchSatisfied("", "", false) || !IfMatchSatisfied("", tag, true) {
		t.Fatal("empty If-Match must always pass")
	}
	if IfMatchSatisfied("*", "", false) {
		t.Fatal("If-Match: * must fail when resource does not exist")
	}
	if !IfMatchSatisfied("*", tag, true) {
		t.Fatal("If-Match: * must pass when resource exists")
	}
	if !IfMatchSatisfied(tag, tag, true) || !IfMatchSatisfied(`"other", `+tag, tag, true) {
		t.Fatal("matching strong ETag must pass")
	}
	if IfMatchSatisfied("W/"+tag, tag, true) {
		t.Fatal("weak ETag must fail strong If-Match comparison")
	}
	if IfMatchSatisfied(`"stale"`, tag, true) || IfMatchSatisfied(tag, "", false) {
		t.Fatal("mismatched or absent resource ETag must fail If-Match")
	}
}

func TestFailedMaskMetadataCommitKeepsPaint(t *testing.T) {
	store := NewStore()
	dir := t.TempDir()
	const rel = "photo.jpg"
	const key = "mask.sky.png"
	target := filepath.Join(dir, rel+"."+key)
	if _, err := store.WritePhotoArtifact(dir, rel, key, testPNGBytes); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(target+artifactMetaSuffix, 0755); err != nil {
		t.Fatal(err)
	}
	changed := append(bytes.Clone(testPNGBytes), 1)
	_, err := store.WritePhotoArtifactWithOptions(dir, rel, key, changed, PhotoArtifactWriteOptions{SourceRevision: "next"})
	if err == nil {
		t.Fatal("metadata destination is a directory")
	}
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, testPNGBytes) {
		t.Fatalf("failed replacement lost previous paint: %x, %v", got, err)
	}
}

func TestRefusedPayloadRenameRestoresMetadata(t *testing.T) {
	for _, prior := range []string{"", `{"sourceRevision":"old"}`} {
		dir := t.TempDir()
		target := filepath.Join(dir, "photo.jpg.mask.sky.png")
		meta := target + artifactMetaSuffix
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatal(err)
		}
		if prior != "" {
			if err := os.WriteFile(meta, []byte(prior), 0644); err != nil {
				t.Fatal(err)
			}
		}
		_, err := NewStore().WritePhotoArtifactWithOptions(dir, "photo.jpg", "mask.sky.png", testPNGBytes, PhotoArtifactWriteOptions{SourceRevision: "next"})
		if err == nil {
			t.Fatal("payload destination is a directory")
		}
		got, err := os.ReadFile(meta)
		if prior == "" && !os.IsNotExist(err) || prior != "" && (err != nil || string(got) != prior) {
			t.Fatalf("expected previous metadata %q, got %q, %v", prior, got, err)
		}
		entries, err := os.ReadDir(filepath.Join(dir, ".tmp"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("unexpected staging files %v, %v", entries, err)
		}
	}
}
