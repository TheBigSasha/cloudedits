package sidecar

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/thebigsasha/cloudedits/internal/formats"
	"github.com/thebigsasha/cloudedits/internal/safefile"
)

const (
	// MaxEditThumbnailBytes caps edited preview JPEG sidecars (4 MiB).
	MaxEditThumbnailBytes = 4 * 1024 * 1024
	// MaxDenoisedArtifactBytes caps denoised DNG/EXR photo artifacts (256 MiB).
	MaxDenoisedArtifactBytes = 256 * 1024 * 1024
	// MaxMaskArtifactBytes caps per-photo mask artifacts (16 MiB).
	MaxMaskArtifactBytes = 16 * 1024 * 1024
	// MaxCubeBlobBytes caps content-addressed .cube LUT blobs (16 MiB).
	MaxCubeBlobBytes = 16 * 1024 * 1024

	cubeBlobsRelDir      = "blobs/cube"
	artifactMetaSuffix   = ".meta.json"
	maxArtifactMetaBytes = 4096
)

var (
	// ErrInvalidArtifact indicates an empty, syntactically invalid, or
	// unrecognized photo artifact key or content-addressed blob digest.
	ErrInvalidArtifact = errors.New("invalid artifact key")
	// ErrUnsupportedArtifactFormat indicates an artifact payload whose format
	// or magic bytes are not permitted for that artifact key.
	ErrUnsupportedArtifactFormat = errors.New("unsupported artifact format")
	// ErrArtifactTooLarge indicates an artifact payload exceeding its type's cap.
	ErrArtifactTooLarge = errors.New("artifact exceeds size limit")
	// ErrArtifactDimensionMismatch indicates a denoised artifact whose header
	// lacks valid dimensions or does not match the full-size source image.
	ErrArtifactDimensionMismatch = errors.New("denoised artifact dimensions do not match full-size source")
	// ErrChecksumMismatch indicates a content-addressed blob whose payload
	// SHA-256 digest does not match the requested digest.
	ErrChecksumMismatch = errors.New("content sha256 mismatch")
	// ErrPreconditionFailed indicates that an HTTP If-Match precondition did
	// not match the currently stored artifact ETag.
	ErrPreconditionFailed = errors.New("artifact precondition failed")
)

// PreconditionFailedError wraps ErrPreconditionFailed with the current stored
// artifact ETag (empty when absent) so callers can include it on HTTP 412.
type PreconditionFailedError struct {
	CurrentETag string
}

func (e *PreconditionFailedError) Error() string {
	return ErrPreconditionFailed.Error()
}

func (e *PreconditionFailedError) Unwrap() error {
	return ErrPreconditionFailed
}

// PhotoArtifactWriteOptions controls source-revision binding, optional
// If-Match ETag CAS enforcement, precommit checks, and full-size dimension
// enforcement on write.
type PhotoArtifactWriteOptions struct {
	SourceRevision    string
	SourceContentHash string
	ExpectedWidth     int
	ExpectedHeight    int
	RequireFullSize   bool
	// IfMatch enforces an HTTP If-Match ETag precondition against the currently
	// stored artifact in this slot under the slot's write lock before commit.
	IfMatch string
	// FolderRoot and ReadOptions are used alongside IfMatch to evaluate the
	// current slot's ETag (including colocated fallbacks and freshness).
	FolderRoot  string
	ReadOptions PhotoArtifactReadOptions
	// Precommit runs under the artifact slot's write lock immediately before
	// atomic rename. Returning a non-nil error aborts the commit cleanly.
	Precommit func() error
}

// PhotoArtifactDeleteOptions controls optional If-Match enforcement on delete.
type PhotoArtifactDeleteOptions struct {
	IfMatch     string
	ReadOptions PhotoArtifactReadOptions
}

// PhotoArtifactReadOptions controls source-revision freshness validation when
// opening, stating, or listing per-photo artifacts.
type PhotoArtifactReadOptions struct {
	SourceRevision string
	SourceModTime  time.Time
	// SourceContentHash lazily returns the live source photo's SHA-256 content
	// hash when SourceRevision differs (e.g. mtime-only touch/copy/sync) so
	// byte-identical photos keep their painted masks and valid artifacts.
	SourceContentHash func() (string, error)
}

type photoArtifactMetaFile struct {
	SourceRevision    string `json:"sourceRevision,omitempty"`
	SourceContentHash string `json:"sourceContentHash,omitempty"`
	Width             int    `json:"width,omitempty"`
	Height            int    `json:"height,omitempty"`
	FullSize          *bool  `json:"fullSize,omitempty"`
}

func (m photoArtifactMetaFile) hasAnyKnownField() bool {
	return m.SourceRevision != "" || m.SourceContentHash != "" || m.Width > 0 || m.Height > 0 || m.FullSize != nil
}

// HasColocatedPhotoArtifactMeta reports whether name inside dir has a valid
// hdr.toys "<name>.meta.json" companion metadata file. Used by folder scanners
// and colocated readers so a user's own file beside a photo (such as
// "IMG_0001.JPG.mask.jpg" or "IMG_0001.ARW.denoised.dng") is never hidden or
// hijacked as a derived artifact.
func HasColocatedPhotoArtifactMeta(dir, name string) bool {
	if dir == "" || name == "" {
		return false
	}
	raw, _, err := safefile.ReadRegular(filepath.Join(dir, name+artifactMetaSuffix), maxArtifactMetaBytes)
	if err != nil {
		return false
	}
	var mf photoArtifactMetaFile
	if err := json.Unmarshal(raw, &mf); err != nil {
		return false
	}
	return mf.hasAnyKnownField()
}

// IfMatchSatisfied evaluates an HTTP If-Match header using RFC 9110 strong
// comparison against currentETag and exists.
func IfMatchSatisfied(header, currentETag string, exists bool) bool {
	h := strings.TrimSpace(header)
	if h == "" {
		return true
	}
	if h == "*" {
		return exists
	}
	if !exists || currentETag == "" {
		return false
	}
	for _, part := range strings.Split(h, ",") {
		tag := strings.TrimSpace(part)
		if tag == "" || strings.HasPrefix(tag, "W/") {
			continue
		}
		if tag == currentETag {
			return true
		}
	}
	return false
}

// PhotoArtifactMeta describes one stored per-photo artifact.
type PhotoArtifactMeta struct {
	Key            string    `json:"key"`
	Family         string    `json:"family"`
	MaskID         string    `json:"maskId,omitempty"`
	Suffix         string    `json:"-"`
	ContentType    string    `json:"contentType"`
	Bytes          int64     `json:"bytes"`
	ETag           string    `json:"etag"`
	SourceRevision string    `json:"sourceRevision,omitempty"`
	Width          int       `json:"width,omitempty"`
	Height         int       `json:"height,omitempty"`
	UpdatedAt      string    `json:"updatedAt"`
	ModTime        time.Time `json:"-"`
	SourcePath     string    `json:"-"`
	Colocated      bool      `json:"colocated,omitempty"`
}

// CubeBlobMeta describes one content-addressed .cube LUT blob.
type CubeBlobMeta struct {
	SHA256      string    `json:"sha256"`
	ContentType string    `json:"contentType"`
	Bytes       int64     `json:"bytes"`
	ETag        string    `json:"etag"`
	UpdatedAt   string    `json:"updatedAt"`
	ModTime     time.Time `json:"-"`
}

// MaxPhotoArtifactBytesFor returns the strict byte cap for spec.
func MaxPhotoArtifactBytesFor(spec formats.PhotoArtifactSpec) int64 {
	switch spec.Family {
	case formats.ArtifactFamilyEditThumbnail:
		return MaxEditThumbnailBytes
	case formats.ArtifactFamilyDepth:
		return MaxAuxChannelBytes
	case formats.ArtifactFamilyMask:
		return MaxMaskArtifactBytes
	case formats.ArtifactFamilyDenoised:
		return MaxDenoisedArtifactBytes
	default:
		return MaxAuxChannelBytes
	}
}

// ArtifactETag formats the strong ETag used for per-photo artifacts, matching
// the existing auxiliary channel ETag convention ("sha256-<first 16 bytes>").
func ArtifactETag(sum [32]byte) string {
	return fmt.Sprintf(`"sha256-%x"`, sum[:16])
}

// CubeBlobETag formats the strong content-addressed ETag for a .cube blob.
func CubeBlobETag(sha256Hex string) string {
	return fmt.Sprintf(`"sha256-%s"`, sha256Hex)
}

// photoArtifactLockKey returns the per-asset mutex key shared with legacy
// /aux/depth and /edit-thumbnail endpoints so concurrent commits serialize.
func photoArtifactLockKey(sidecarRoot, relPosix string, spec formats.PhotoArtifactSpec) (string, error) {
	switch spec.Family {
	case formats.ArtifactFamilyDepth:
		return auxChannelLockKey(sidecarRoot, relPosix, "depth")
	case formats.ArtifactFamilyEditThumbnail:
		return EditThumbnailPath(sidecarRoot, relPosix)
	default:
		base, err := SafeJoinRel(sidecarRoot, relPosix)
		if err != nil {
			return "", err
		}
		if spec.MaskID != "" {
			return "artifact:" + base + "\x00" + spec.Family + ":" + spec.MaskID, nil
		}
		return "artifact:" + base + "\x00" + spec.Family, nil
	}
}

func validateArtifactFile(f *os.File, info os.FileInfo, suffix string, limit int64) ([32]byte, error) {
	var zero [32]byte
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return zero, os.ErrNotExist
	}
	var head [16]byte
	n, err := io.ReadFull(f, head[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return zero, err
	}
	if !formats.PhotoArtifactMagicMatchesSuffix(suffix, head[:n]) {
		return zero, os.ErrNotExist
	}
	h := sha256.New()
	_, _ = h.Write(head[:n])
	copied, err := io.Copy(h, io.LimitReader(f, limit-int64(n)+1))
	if err != nil {
		return zero, err
	}
	if int64(n)+copied > limit {
		return zero, os.ErrNotExist
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return zero, err
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// artifactFreshInRoot validates that a stored artifact file matches opts.
//
// Artifacts carrying a .meta.json record match when SourceRevision matches
// exactly (fast path, zero extra disk I/O) OR when SourceContentHash matches
// the live source file's SHA-256 digest (mtime-only touch/copy/sync with
// identical bytes). Genuine source replacements carry a different content hash
// and are rejected.
//
// Colocated denoised and mask files require a valid companion .meta.json so
// user-owned files beside a photo (such as "IMG_0001.JPG.mask.jpg") are never
// mistaken for derived artifacts. Untagged canonical legacy masks are never
// hidden solely because the photo's mtime moved forward.
func artifactFreshInRoot(root *os.Root, rel string, spec formats.PhotoArtifactSpec, info os.FileInfo, opts PhotoArtifactReadOptions, colocated bool) (photoArtifactMetaFile, bool) {
	raw, _, err := safefile.ReadRegularInRoot(root, rel+artifactMetaSuffix, maxArtifactMetaBytes)
	if err == nil {
		var mf photoArtifactMetaFile
		if uErr := json.Unmarshal(raw, &mf); uErr != nil {
			return photoArtifactMetaFile{}, false
		}
		if colocated && (spec.Family == formats.ArtifactFamilyDenoised || spec.Family == formats.ArtifactFamilyMask) && !mf.hasAnyKnownField() {
			return photoArtifactMetaFile{}, false
		}
		if opts.SourceRevision != "" {
			if mf.SourceRevision != "" || mf.SourceContentHash != "" {
				if mf.SourceRevision != "" && mf.SourceRevision == opts.SourceRevision {
					return mf, true
				}
				if mf.SourceContentHash != "" && opts.SourceContentHash != nil {
					if liveHash, hErr := opts.SourceContentHash(); hErr == nil && liveHash != "" && liveHash == mf.SourceContentHash {
						mf.SourceRevision = opts.SourceRevision
						return mf, true
					}
				}
				return photoArtifactMetaFile{}, false
			}
			// Metadata carries only dimension/fullSize info without a bound
			// source revision or content hash: preserve masks, apply mtime
			// check for derived artifacts.
			if spec.Family != formats.ArtifactFamilyMask && !opts.SourceModTime.IsZero() && info.ModTime().Before(opts.SourceModTime) {
				return photoArtifactMetaFile{}, false
			}
		}
		return mf, true
	}
	if colocated && (spec.Family == formats.ArtifactFamilyDenoised || spec.Family == formats.ArtifactFamilyMask) {
		return photoArtifactMetaFile{}, false
	}
	if !colocated && !errors.Is(err, os.ErrNotExist) && opts.SourceRevision != "" {
		return photoArtifactMetaFile{}, false
	}
	// Untagged canonical legacy masks belong to the user and must not vanish
	// purely because the source photo's modification time changed.
	if spec.Family == formats.ArtifactFamilyMask {
		return photoArtifactMetaFile{}, true
	}
	if opts.SourceRevision != "" && !opts.SourceModTime.IsZero() && info.ModTime().Before(opts.SourceModTime) {
		return photoArtifactMetaFile{}, false
	}
	return photoArtifactMetaFile{}, true
}

func buildArtifactMeta(spec formats.PhotoArtifactSpec, suffix, srcPath string, info os.FileInfo, sum [32]byte, mf photoArtifactMetaFile, colocated bool) *PhotoArtifactMeta {
	key := strings.TrimPrefix(suffix, ".")
	return &PhotoArtifactMeta{
		Key:            key,
		Family:         spec.Family,
		MaskID:         spec.MaskID,
		Suffix:         suffix,
		ContentType:    formats.PhotoArtifactContentType(suffix),
		Bytes:          info.Size(),
		ETag:           ArtifactETag(sum),
		SourceRevision: mf.SourceRevision,
		Width:          mf.Width,
		Height:         mf.Height,
		UpdatedAt:      info.ModTime().UTC().Format(time.RFC3339),
		ModTime:        info.ModTime().UTC(),
		SourcePath:     srcPath,
		Colocated:      colocated,
	}
}

// OpenPhotoArtifact opens a per-photo artifact for streaming read without
// enforcing source-revision freshness. Prefer OpenPhotoArtifactWithOptions
// when serving live HTTP API requests.
func (s *Store) OpenPhotoArtifact(folderRoot, sidecarRoot, relPosix, key string) (*os.File, *PhotoArtifactMeta, error) {
	return s.OpenPhotoArtifactWithOptions(folderRoot, sidecarRoot, relPosix, key, PhotoArtifactReadOptions{})
}

// OpenPhotoArtifactWithOptions opens a per-photo artifact for streaming read
// (seeking back to offset 0 after verifying regular file, freshness against
// opts, size cap, and magic bytes). It checks <sidecarRoot> via os.Root first
// (preferring newest mtime across candidate suffixes), then falls back to a
// strictly read-only colocated copy under <folderRoot> via os.Root.
// Concurrent readers run in parallel under RLock and are never blocked by
// in-progress uploads staging bytes from the network.
func (s *Store) OpenPhotoArtifactWithOptions(folderRoot, sidecarRoot, relPosix, key string, opts PhotoArtifactReadOptions) (*os.File, *PhotoArtifactMeta, error) {
	spec, ok := formats.ParsePhotoArtifactKey(key)
	if !ok {
		return nil, nil, fmt.Errorf("%w: %q", ErrInvalidArtifact, key)
	}
	lockKey, err := photoArtifactLockKey(sidecarRoot, relPosix, spec)
	if err != nil {
		return nil, nil, err
	}
	limit := MaxPhotoArtifactBytesFor(spec)

	lk := s.lockFor(lockKey)
	lk.mu.RLock()
	defer lk.mu.RUnlock()

	if f, meta, err := openNewestArtifactInRoot(sidecarRoot, relPosix, spec, limit, opts, false); err == nil {
		return f, meta, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}

	if folderRoot != "" {
		if f, meta, err := openNewestArtifactInRoot(folderRoot, relPosix, spec, limit, opts, true); err == nil {
			return f, meta, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, nil, err
		}
	}
	return nil, nil, os.ErrNotExist
}

// StatPhotoArtifact inspects a per-photo artifact and returns its verified
// metadata without keeping a file descriptor open.
func (s *Store) StatPhotoArtifact(folderRoot, sidecarRoot, relPosix, key string) (*PhotoArtifactMeta, error) {
	return s.StatPhotoArtifactWithOptions(folderRoot, sidecarRoot, relPosix, key, PhotoArtifactReadOptions{})
}

// StatPhotoArtifactWithOptions inspects a per-photo artifact with
// source-revision freshness validation. Used for HEAD requests.
func (s *Store) StatPhotoArtifactWithOptions(folderRoot, sidecarRoot, relPosix, key string, opts PhotoArtifactReadOptions) (*PhotoArtifactMeta, error) {
	f, meta, err := s.OpenPhotoArtifactWithOptions(folderRoot, sidecarRoot, relPosix, key, opts)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	return meta, nil
}

// ReadPhotoArtifact reads a per-photo artifact's bytes and verified metadata.
func (s *Store) ReadPhotoArtifact(folderRoot, sidecarRoot, relPosix, key string) ([]byte, *PhotoArtifactMeta, error) {
	return s.ReadPhotoArtifactWithOptions(folderRoot, sidecarRoot, relPosix, key, PhotoArtifactReadOptions{})
}

// ReadPhotoArtifactWithOptions reads a per-photo artifact's bytes and verified
// metadata with source-revision freshness validation.
func (s *Store) ReadPhotoArtifactWithOptions(folderRoot, sidecarRoot, relPosix, key string, opts PhotoArtifactReadOptions) ([]byte, *PhotoArtifactMeta, error) {
	f, meta, err := s.OpenPhotoArtifactWithOptions(folderRoot, sidecarRoot, relPosix, key, opts)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	return data, meta, nil
}

func openNewestArtifactInRoot(rootDir, relPosix string, spec formats.PhotoArtifactSpec, limit int64, opts PhotoArtifactReadOptions, colocated bool) (*os.File, *PhotoArtifactMeta, error) {
	root, err := openSidecarRoot(rootDir, false, false)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()

	var (
		bestFile *os.File
		bestMeta *PhotoArtifactMeta
	)
	for _, suffix := range spec.Suffixes {
		target, err := SafeJoinRel(rootDir, relPosix+suffix)
		if err != nil {
			if colocated {
				continue
			}
			if bestFile != nil {
				_ = bestFile.Close()
			}
			return nil, nil, err
		}
		rel, err := relWithinRoot(rootDir, target)
		if err != nil {
			if colocated {
				continue
			}
			if bestFile != nil {
				_ = bestFile.Close()
			}
			return nil, nil, err
		}
		f, info, err := safefile.OpenRegularInOSRoot(root, rel, limit)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, safefile.ErrNotRegular) || errors.Is(err, safefile.ErrTooLarge) {
			continue
		}
		if err != nil {
			if bestFile != nil {
				_ = bestFile.Close()
			}
			return nil, nil, err
		}
		mf, fresh := artifactFreshInRoot(root, rel, spec, info, opts, colocated)
		if !fresh {
			_ = f.Close()
			continue
		}
		sum, err := validateArtifactFile(f, info, suffix, limit)
		if err != nil {
			_ = f.Close()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if bestFile != nil {
				_ = bestFile.Close()
			}
			return nil, nil, err
		}
		meta := buildArtifactMeta(spec, suffix, target, info, sum, mf, colocated)
		if bestFile == nil || meta.ModTime.After(bestMeta.ModTime) {
			if bestFile != nil {
				_ = bestFile.Close()
			}
			bestFile = f
			bestMeta = meta
		} else {
			_ = f.Close()
		}
	}
	if bestFile == nil {
		return nil, nil, os.ErrNotExist
	}
	return bestFile, bestMeta, nil
}

// WritePhotoArtifact atomically writes a typed per-photo artifact under
// <sidecarRoot>. Source photo folders are never modified.
func (s *Store) WritePhotoArtifact(sidecarRoot, relPosix, key string, data []byte) (*PhotoArtifactMeta, error) {
	return s.WritePhotoArtifactWithOptions(sidecarRoot, relPosix, key, data, PhotoArtifactWriteOptions{})
}

// WritePhotoArtifactWithOptions atomically writes a typed per-photo artifact
// with source-revision metadata and optional full-size dimension enforcement.
func (s *Store) WritePhotoArtifactWithOptions(sidecarRoot, relPosix, key string, data []byte, opts PhotoArtifactWriteOptions) (*PhotoArtifactMeta, error) {
	return s.stageAndCommitPhotoArtifact(sidecarRoot, relPosix, key, bytes.NewReader(data), opts)
}

// WritePhotoArtifactStream reads a typed per-photo artifact from r, validates
// its leading magic bytes and strict size limit, computes its SHA-256 digest,
// and commits it atomically into <sidecarRoot> via os.Root with bounded memory.
func (s *Store) WritePhotoArtifactStream(sidecarRoot, relPosix, key string, r io.Reader) (*PhotoArtifactMeta, error) {
	return s.WritePhotoArtifactStreamWithOptions(sidecarRoot, relPosix, key, r, PhotoArtifactWriteOptions{})
}

// WritePhotoArtifactStreamWithOptions streams a typed per-photo artifact from r
// into a private staging file WITHOUT holding any lock (so slow uploads never
// block readers), validates magic bytes, size limits, and optional full-size
// denoise dimensions, and acquires the slot's write lock only for the atomic
// rename + metadata commit + stale sibling cleanup.
func (s *Store) WritePhotoArtifactStreamWithOptions(sidecarRoot, relPosix, key string, r io.Reader, opts PhotoArtifactWriteOptions) (*PhotoArtifactMeta, error) {
	return s.stageAndCommitPhotoArtifact(sidecarRoot, relPosix, key, r, opts)
}

// CommitPhotoArtifactFile validates a staged artifact file and commits it
// atomically into <sidecarRoot> via os.Root without buffering large outputs.
func (s *Store) CommitPhotoArtifactFile(sidecarRoot, relPosix, key, stagedPath string) (*PhotoArtifactMeta, error) {
	return s.CommitPhotoArtifactFileWithOptions(sidecarRoot, relPosix, key, stagedPath, PhotoArtifactWriteOptions{})
}

// CommitPhotoArtifactFileWithOptions validates a staged artifact file (magic,
// size limit, SHA-256, and optional full-size denoise dimensions) without
// holding locks across file copy/fsync, then commits it atomically with its
// source-revision metadata under the slot's write lock.
func (s *Store) CommitPhotoArtifactFileWithOptions(sidecarRoot, relPosix, key, stagedPath string, opts PhotoArtifactWriteOptions) (*PhotoArtifactMeta, error) {
	spec, ok := formats.ParsePhotoArtifactKey(key)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrInvalidArtifact, key)
	}
	limit := MaxPhotoArtifactBytesFor(spec)

	srcInfo, err := os.Lstat(stagedPath)
	if err != nil {
		return nil, err
	}
	if !srcInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: staged output is not a regular file", ErrUnsupportedArtifactFormat)
	}
	if srcInfo.Size() <= 0 {
		return nil, fmt.Errorf("%w: staged output is empty", ErrUnsupportedArtifactFormat)
	}
	if srcInfo.Size() > limit {
		return nil, fmt.Errorf("%w: staged output is %d bytes (limit %d)", ErrArtifactTooLarge, srcInfo.Size(), limit)
	}

	srcFile, err := os.Open(stagedPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = srcFile.Close() }()

	return s.stageAndCommitPhotoArtifact(sidecarRoot, relPosix, key, srcFile, opts)
}

func (s *Store) stageAndCommitPhotoArtifact(
	sidecarRoot, relPosix, key string,
	r io.Reader,
	opts PhotoArtifactWriteOptions,
) (*PhotoArtifactMeta, error) {
	spec, ok := formats.ParsePhotoArtifactKey(key)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrInvalidArtifact, key)
	}
	limit := MaxPhotoArtifactBytesFor(spec)

	// 1. Read leading bytes and verify format magic BEFORE taking any lock.
	var head [16]byte
	n, err := io.ReadFull(r, head[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: empty payload for %q", ErrUnsupportedArtifactFormat, key)
	}
	suffix, _, matched := formats.PhotoArtifactMatchData(spec, head[:n])
	if !matched {
		return nil, fmt.Errorf("%w: payload does not match %q", ErrUnsupportedArtifactFormat, key)
	}

	lockKey, err := photoArtifactLockKey(sidecarRoot, relPosix, spec)
	if err != nil {
		return nil, err
	}

	// 1b. Fast-fail stale If-Match preconditions before staging large bodies.
	// The same check is re-evaluated atomically under the write lock before rename.
	if strings.TrimSpace(opts.IfMatch) != "" {
		lk := s.lockFor(lockKey)
		lk.mu.RLock()
		curETag, exists, cErr := currentArtifactETagLocked(opts.FolderRoot, sidecarRoot, relPosix, spec, limit, opts.ReadOptions)
		lk.mu.RUnlock()
		if cErr != nil {
			return nil, cErr
		}
		if !IfMatchSatisfied(opts.IfMatch, curETag, exists) {
			return nil, &PreconditionFailedError{CurrentETag: curETag}
		}
	}

	target, err := SafeJoinRel(sidecarRoot, relPosix+suffix)
	if err != nil {
		return nil, err
	}
	relTarget, err := relWithinRoot(sidecarRoot, target)
	if err != nil {
		return nil, err
	}
	relTargetDir := filepath.Dir(relTarget)

	// 2. Stage payload into a unique private .tmp file WITHOUT holding any lock.
	// Slow network uploads or large 256 MiB copies never block concurrent readers.
	durable := durableWrites && spec.Family != formats.ArtifactFamilyEditThumbnail
	root, err := openSidecarRoot(sidecarRoot, true, durable)
	if err != nil {
		return nil, fmt.Errorf("open sidecar root: %w", err)
	}
	defer func() { _ = root.Close() }()

	if err := ensureDirInRoot(root, sidecarRoot, ".tmp", durable); err != nil {
		return nil, fmt.Errorf("create .tmp dir: %w", err)
	}
	if err := ensureDirInRoot(root, sidecarRoot, relTargetDir, durable); err != nil {
		return nil, fmt.Errorf("create target dir: %w", err)
	}

	tmpRel := filepath.Join(".tmp", randomHex(16)+".tmp")
	dst, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("create staging file: %w", err)
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = root.Remove(tmpRel)
		}
	}()

	h := sha256.New()
	mw := io.MultiWriter(dst, h)
	if _, err := mw.Write(head[:n]); err != nil {
		_ = dst.Close()
		return nil, fmt.Errorf("write staging header: %w", err)
	}
	copied, err := io.Copy(mw, io.LimitReader(r, limit-int64(n)+1))
	if err != nil {
		_ = dst.Close()
		return nil, err
	}
	totalBytes := int64(n) + copied
	if totalBytes > limit {
		_ = dst.Close()
		return nil, fmt.Errorf("%w: artifact %q exceeds %d bytes", ErrArtifactTooLarge, key, limit)
	}

	// 3. Enforce full-size dimensions on denoised outputs BEFORE committing.
	var outW, outH int
	if spec.Family == formats.ArtifactFamilyDenoised {
		parsedW, parsedH, parsedOK := formats.ParsePhotoArtifactDimensions(suffix, dst, totalBytes)
		if opts.RequireFullSize {
			if !parsedOK {
				_ = dst.Close()
				return nil, fmt.Errorf("%w: denoised %s payload missing valid image dimensions", ErrArtifactDimensionMismatch, suffix)
			}
			if opts.ExpectedWidth <= 0 || opts.ExpectedHeight <= 0 {
				_ = dst.Close()
				return nil, fmt.Errorf("%w: source image dimensions are unknown; cannot verify full-size denoise for %s", ErrArtifactDimensionMismatch, suffix)
			}
			if !formats.DimensionsMatchFullSize(parsedW, parsedH, opts.ExpectedWidth, opts.ExpectedHeight) {
				_ = dst.Close()
				return nil, fmt.Errorf("%w: denoised %s is %dx%d, source is %dx%d", ErrArtifactDimensionMismatch, suffix, parsedW, parsedH, opts.ExpectedWidth, opts.ExpectedHeight)
			}
		}
		if parsedOK {
			outW, outH = parsedW, parsedH
		}
	}

	if durable {
		if err := syncFile(dst); err != nil {
			_ = dst.Close()
			return nil, fmt.Errorf("fsync staging file: %w", err)
		}
	}
	if err := dst.Close(); err != nil {
		return nil, fmt.Errorf("close staging file: %w", err)
	}

	// 4. Stage companion .meta.json (if recording revision, content hash, or dimensions) WITHOUT lock.
	var tmpMetaRel string
	metaRenamed := false
	if opts.SourceRevision != "" || opts.SourceContentHash != "" || outW > 0 || outH > 0 {
		var fullSize *bool
		if spec.Family == formats.ArtifactFamilyDenoised && opts.RequireFullSize && outW > 0 && outH > 0 {
			v := true
			fullSize = &v
		}
		mfBytes, mErr := json.Marshal(photoArtifactMetaFile{
			SourceRevision:    opts.SourceRevision,
			SourceContentHash: opts.SourceContentHash,
			Width:             outW,
			Height:            outH,
			FullSize:          fullSize,
		})
		if mErr != nil {
			return nil, fmt.Errorf("marshal artifact metadata: %w", mErr)
		}
		tmpMetaRel = filepath.Join(".tmp", randomHex(16)+".tmp")
		mf, fErr := root.OpenFile(tmpMetaRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if fErr != nil {
			return nil, fmt.Errorf("create metadata staging file: %w", fErr)
		}
		defer func() {
			if !metaRenamed {
				_ = root.Remove(tmpMetaRel)
			}
		}()
		if _, wErr := mf.Write(mfBytes); wErr != nil {
			_ = mf.Close()
			return nil, fmt.Errorf("write metadata staging file: %w", wErr)
		}
		if durable {
			if sErr := syncFile(mf); sErr != nil {
				_ = mf.Close()
				return nil, fmt.Errorf("fsync metadata staging file: %w", sErr)
			}
		}
		if cErr := mf.Close(); cErr != nil {
			return nil, fmt.Errorf("close metadata staging file: %w", cErr)
		}
	}

	// 5. Acquire per-slot write lock ONLY for the instant atomic commit:
	// precommit check -> If-Match CAS check -> install metadata -> rename payload -> remove stale siblings.
	lk := s.lockFor(lockKey)
	lk.mu.Lock()
	defer lk.mu.Unlock()

	if opts.Precommit != nil {
		if err := opts.Precommit(); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(opts.IfMatch) != "" {
		curETag, exists, cErr := currentArtifactETagLocked(opts.FolderRoot, sidecarRoot, relPosix, spec, limit, opts.ReadOptions)
		if cErr != nil {
			return nil, cErr
		}
		if !IfMatchSatisfied(opts.IfMatch, curETag, exists) {
			return nil, &PreconditionFailedError{CurrentETag: curETag}
		}
	}

	// Hold the slot lock across both renames. Commit the payload last so a
	// refused metadata update cannot destroy the previous painted mask.
	metaTarget := relTarget + artifactMetaSuffix
	backup := ""
	if info, statErr := root.Lstat(metaTarget); statErr == nil {
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("artifact metadata is not a regular file")
		}
		backup = tmpRel + ".previous-meta"
		if err := root.Rename(metaTarget, backup); err != nil {
			return nil, fmt.Errorf("preserve artifact metadata: %w", err)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect artifact metadata: %w", statErr)
	}
	rollback := func(cause error) error {
		var restoreErr error
		if backup != "" {
			restoreErr = root.Rename(backup, metaTarget)
		} else if metaRenamed {
			restoreErr = root.Remove(metaTarget)
		}
		if restoreErr != nil {
			return errors.Join(cause, fmt.Errorf("restore artifact metadata: %w", restoreErr))
		}
		return cause
	}
	if tmpMetaRel != "" {
		if err := root.Rename(tmpMetaRel, metaTarget); err != nil {
			return nil, rollback(fmt.Errorf("atomic rename metadata: %w", err))
		}
		metaRenamed = true
	}
	if err := root.Rename(tmpRel, relTarget); err != nil {
		return nil, rollback(fmt.Errorf("atomic rename: %w", err))
	}
	renamed = true
	if backup != "" {
		_ = root.Remove(backup)
	}
	if err := cleanupSiblingArtifactsInRoot(root, sidecarRoot, relPosix, suffix, spec.AllFamilySuffixes); err != nil {
		return nil, err
	}
	if durable {
		if err := syncDir(filepath.Join(sidecarRoot, relTargetDir)); err != nil {
			return nil, fmt.Errorf("fsync target directory: %w", err)
		}
	}

	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	now := time.Now().UTC()
	if info, serr := root.Stat(relTarget); serr == nil {
		now = info.ModTime().UTC()
	}
	return &PhotoArtifactMeta{
		Key:            strings.TrimPrefix(suffix, "."),
		Family:         spec.Family,
		MaskID:         spec.MaskID,
		Suffix:         suffix,
		ContentType:    formats.PhotoArtifactContentType(suffix),
		Bytes:          totalBytes,
		ETag:           ArtifactETag(sum),
		SourceRevision: opts.SourceRevision,
		Width:          outW,
		Height:         outH,
		UpdatedAt:      now.Format(time.RFC3339),
		ModTime:        now,
		SourcePath:     target,
	}, nil
}

func cleanupSiblingArtifactsInRoot(root *os.Root, sidecarRoot, relPosix, keptSuffix string, familySuffixes []string) error {
	if len(familySuffixes) <= 1 {
		return nil
	}
	for _, otherSuffix := range familySuffixes {
		if otherSuffix == keptSuffix {
			continue
		}
		otherPath, err := SafeJoinRel(sidecarRoot, relPosix+otherSuffix)
		if err != nil {
			return err
		}
		relOther, err := relWithinRoot(sidecarRoot, otherPath)
		if err != nil {
			return err
		}
		_ = root.Remove(relOther + artifactMetaSuffix)
		if err := root.Remove(relOther); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func currentArtifactETagLocked(folderRoot, sidecarRoot, relPosix string, spec formats.PhotoArtifactSpec, limit int64, opts PhotoArtifactReadOptions) (string, bool, error) {
	slotSpec := spec
	if len(spec.AllFamilySuffixes) > 0 {
		slotSpec.Suffixes = spec.AllFamilySuffixes
	}
	if f, meta, err := openNewestArtifactInRoot(sidecarRoot, relPosix, slotSpec, limit, opts, false); err == nil {
		_ = f.Close()
		return meta.ETag, true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	if folderRoot != "" {
		if f, meta, err := openNewestArtifactInRoot(folderRoot, relPosix, slotSpec, limit, opts, true); err == nil {
			_ = f.Close()
			return meta.ETag, true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
	}
	return "", false, nil
}

// DeletePhotoArtifact removes disposable per-photo artifact files (and their
// companion .meta.json files) matching key strictly under <sidecarRoot>.
// Source photo folders and colocated files are never modified.
func (s *Store) DeletePhotoArtifact(sidecarRoot, relPosix, key string) (bool, error) {
	return s.DeletePhotoArtifactWithOptions("", sidecarRoot, relPosix, key, PhotoArtifactDeleteOptions{})
}

// DeletePhotoArtifactWithOptions is DeletePhotoArtifact with optional If-Match
// ETag precondition enforcement under the slot's write lock.
func (s *Store) DeletePhotoArtifactWithOptions(folderRoot, sidecarRoot, relPosix, key string, opts PhotoArtifactDeleteOptions) (bool, error) {
	spec, ok := formats.ParsePhotoArtifactKey(key)
	if !ok {
		return false, fmt.Errorf("%w: %q", ErrInvalidArtifact, key)
	}
	lockKey, err := photoArtifactLockKey(sidecarRoot, relPosix, spec)
	if err != nil {
		return false, err
	}

	lk := s.lockFor(lockKey)
	lk.mu.Lock()
	defer lk.mu.Unlock()

	if strings.TrimSpace(opts.IfMatch) != "" {
		limit := MaxPhotoArtifactBytesFor(spec)
		curETag, exists, cErr := currentArtifactETagLocked(folderRoot, sidecarRoot, relPosix, spec, limit, opts.ReadOptions)
		if cErr != nil {
			return false, cErr
		}
		if !IfMatchSatisfied(opts.IfMatch, curETag, exists) {
			return false, &PreconditionFailedError{CurrentETag: curETag}
		}
	}

	root, err := openSidecarRoot(sidecarRoot, false, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = root.Close() }()

	deleted := false
	var syncTargetDir string
	for _, suffix := range spec.Suffixes {
		target, err := SafeJoinRel(sidecarRoot, relPosix+suffix)
		if err != nil {
			return deleted, err
		}
		relTarget, err := relWithinRoot(sidecarRoot, target)
		if err != nil {
			return deleted, err
		}
		_ = root.Remove(relTarget + artifactMetaSuffix)
		if err := root.Remove(relTarget); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return deleted, err
		}
		deleted = true
		syncTargetDir = filepath.Join(sidecarRoot, filepath.Dir(relTarget))
	}
	if deleted && durableWrites && spec.Family != formats.ArtifactFamilyEditThumbnail {
		if err := syncDir(syncTargetDir); err != nil {
			return true, fmt.Errorf("fsync target directory after artifact delete: %w", err)
		}
	}
	return deleted, nil
}

// ListPhotoArtifacts returns all valid per-photo artifacts present for an asset
// under <sidecarRoot> (and read-only colocated fallbacks under <folderRoot>).
func (s *Store) ListPhotoArtifacts(folderRoot, sidecarRoot, relPosix string) ([]PhotoArtifactMeta, error) {
	return s.ListPhotoArtifactsWithOptions(folderRoot, sidecarRoot, relPosix, PhotoArtifactReadOptions{})
}

// ListPhotoArtifactsWithOptions returns all valid, fresh per-photo artifacts
// present for an asset under <sidecarRoot> (and read-only colocated fallbacks
// under <folderRoot> when not overridden by a canonical sidecar file).
func (s *Store) ListPhotoArtifactsWithOptions(folderRoot, sidecarRoot, relPosix string, opts PhotoArtifactReadOptions) ([]PhotoArtifactMeta, error) {
	if _, err := SafeJoinRel(sidecarRoot, relPosix); err != nil {
		return nil, err
	}
	byKey := map[string]PhotoArtifactMeta{}
	scanDir := func(rootDir string, colocated bool) {
		if rootDir == "" {
			return
		}
		root, err := openSidecarRoot(rootDir, false, false)
		if err != nil {
			return
		}
		defer func() { _ = root.Close() }()

		relDir := path.Dir(relPosix)
		baseName := path.Base(relPosix)
		openRelDir := "."
		if relDir != "." && relDir != "" {
			openRelDir = filepath.FromSlash(relDir)
		}
		d, err := root.Open(openRelDir)
		if err != nil {
			return
		}
		entries, err := d.ReadDir(-1)
		_ = d.Close()
		if err != nil {
			return
		}
		prefix := baseName + "."
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			suffix := name[len(baseName):]
			spec, ok := formats.ParsePhotoArtifactSuffix(suffix)
			if !ok {
				continue
			}
			if colocated {
				if _, exists := byKey[spec.Key]; exists {
					continue
				}
			}
			relEntry := name
			if openRelDir != "." {
				relEntry = filepath.Join(openRelDir, name)
			}
			limit := MaxPhotoArtifactBytesFor(spec)

			lockKey, lErr := photoArtifactLockKey(sidecarRoot, relPosix, spec)
			if lErr != nil {
				continue
			}
			lk := s.lockFor(lockKey)
			lk.mu.RLock()
			f, info, oErr := safefile.OpenRegularInOSRoot(root, relEntry, limit)
			if oErr != nil {
				lk.mu.RUnlock()
				continue
			}
			mf, fresh := artifactFreshInRoot(root, relEntry, spec, info, opts, colocated)
			if !fresh {
				_ = f.Close()
				lk.mu.RUnlock()
				continue
			}
			sum, vErr := validateArtifactFile(f, info, suffix, limit)
			_ = f.Close()
			lk.mu.RUnlock()
			if vErr != nil {
				continue
			}
			target := filepath.Join(rootDir, relEntry)
			meta := buildArtifactMeta(spec, suffix, target, info, sum, mf, colocated)
			byKey[meta.Key] = *meta
		}
	}

	scanDir(sidecarRoot, false)
	scanDir(folderRoot, true)

	out := make([]PhotoArtifactMeta, 0, len(byKey))
	for _, m := range byKey {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// ---------------------------------------------------------------------------
// Content-addressed .cube LUT blobs (<sidecarRoot>/blobs/cube/<sha256>.cube)

func cubeBlobPath(sidecarRoot, sha256Hex string) (string, error) {
	if !formats.IsValidSHA256Hex(sha256Hex) {
		return "", fmt.Errorf("%w: invalid sha256 digest %q", ErrInvalidArtifact, sha256Hex)
	}
	return SafeJoinRel(sidecarRoot, path.Join(cubeBlobsRelDir, sha256Hex+".cube"))
}

// WriteCubeBlob validates a .cube LUT payload, verifies expectedSHA256 when
// non-empty, and atomically persists it under <sidecarRoot>/blobs/cube/<sha256>.cube.
// Returns (meta, created, err) where created is false when the blob already existed.
func (s *Store) WriteCubeBlob(sidecarRoot, expectedSHA256 string, data []byte) (*CubeBlobMeta, bool, error) {
	if expectedSHA256 != "" && !formats.IsValidSHA256Hex(expectedSHA256) {
		return nil, false, fmt.Errorf("%w: invalid sha256 digest %q", ErrInvalidArtifact, expectedSHA256)
	}
	if int64(len(data)) > MaxCubeBlobBytes {
		return nil, false, fmt.Errorf("%w: .cube blob exceeds %d bytes", ErrArtifactTooLarge, MaxCubeBlobBytes)
	}
	if !formats.IsCubeLUT(data) {
		return nil, false, fmt.Errorf("%w: payload is not a valid .cube LUT", ErrUnsupportedArtifactFormat)
	}
	sum := sha256.Sum256(data)
	actualHex := hex.EncodeToString(sum[:])
	if expectedSHA256 != "" && expectedSHA256 != actualHex {
		return nil, false, fmt.Errorf("%w: expected %s, got %s", ErrChecksumMismatch, expectedSHA256, actualHex)
	}
	target, err := cubeBlobPath(sidecarRoot, actualHex)
	if err != nil {
		return nil, false, err
	}
	lk := s.lockFor("blob:cube:" + target)
	lk.mu.Lock()
	defer lk.mu.Unlock()

	if existing, err := readRegularUnderRoot(sidecarRoot, target, MaxCubeBlobBytes); err == nil {
		if exSum := sha256.Sum256(existing); hex.EncodeToString(exSum[:]) == actualHex {
			mod := time.Now().UTC()
			if info, serr := os.Stat(target); serr == nil {
				mod = info.ModTime().UTC()
			}
			return &CubeBlobMeta{
				SHA256:      actualHex,
				ContentType: formats.CubeContentType,
				Bytes:       int64(len(existing)),
				ETag:        CubeBlobETag(actualHex),
				UpdatedAt:   mod.Format(time.RFC3339),
				ModTime:     mod,
			}, false, nil
		}
	}

	if err := WriteAtomic(sidecarRoot, target, data); err != nil {
		return nil, false, err
	}
	mod := time.Now().UTC()
	if info, serr := os.Stat(target); serr == nil {
		mod = info.ModTime().UTC()
	}
	return &CubeBlobMeta{
		SHA256:      actualHex,
		ContentType: formats.CubeContentType,
		Bytes:       int64(len(data)),
		ETag:        CubeBlobETag(actualHex),
		UpdatedAt:   mod.Format(time.RFC3339),
		ModTime:     mod,
	}, true, nil
}

// ReadCubeBlob loads and verifies a content-addressed .cube blob strictly under
// <sidecarRoot>/blobs/cube/<sha256>.cube via os.Root.
func (s *Store) ReadCubeBlob(sidecarRoot, sha256Hex string) ([]byte, *CubeBlobMeta, error) {
	target, err := cubeBlobPath(sidecarRoot, sha256Hex)
	if err != nil {
		return nil, nil, err
	}
	rel, err := relWithinRoot(sidecarRoot, target)
	if err != nil {
		return nil, nil, err
	}
	lk := s.lockFor("blob:cube:" + target)
	lk.mu.RLock()
	defer lk.mu.RUnlock()

	root, err := openSidecarRoot(sidecarRoot, false, false)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()

	data, info, err := safefile.ReadRegularInRoot(root, rel, MaxCubeBlobBytes)
	if errors.Is(err, safefile.ErrNotRegular) || errors.Is(err, safefile.ErrTooLarge) {
		return nil, nil, os.ErrNotExist
	}
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != sha256Hex || !formats.IsCubeLUT(data) {
		return nil, nil, os.ErrNotExist
	}
	mod := info.ModTime().UTC()
	return data, &CubeBlobMeta{
		SHA256:      sha256Hex,
		ContentType: formats.CubeContentType,
		Bytes:       int64(len(data)),
		ETag:        CubeBlobETag(sha256Hex),
		UpdatedAt:   mod.Format(time.RFC3339),
		ModTime:     mod,
	}, nil
}

// StatCubeBlob verifies existence and integrity of a content-addressed .cube blob.
func (s *Store) StatCubeBlob(sidecarRoot, sha256Hex string) (*CubeBlobMeta, error) {
	_, meta, err := s.ReadCubeBlob(sidecarRoot, sha256Hex)
	return meta, err
}

// DeleteCubeBlob removes a content-addressed .cube blob under <sidecarRoot>/blobs/cube/.
func (s *Store) DeleteCubeBlob(sidecarRoot, sha256Hex string) (bool, error) {
	target, err := cubeBlobPath(sidecarRoot, sha256Hex)
	if err != nil {
		return false, err
	}
	rel, err := relWithinRoot(sidecarRoot, target)
	if err != nil {
		return false, err
	}
	lk := s.lockFor("blob:cube:" + target)
	lk.mu.Lock()
	defer lk.mu.Unlock()

	root, err := openSidecarRoot(sidecarRoot, false, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = root.Close() }()

	if err := root.Remove(rel); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if durableWrites {
		if err := syncDir(filepath.Join(sidecarRoot, filepath.Dir(rel))); err != nil {
			return true, fmt.Errorf("fsync cube blobs dir after delete: %w", err)
		}
	}
	return true, nil
}

// ListCubeBlobs returns all valid content-addressed .cube blobs stored under
// <sidecarRoot>/blobs/cube/, sorted by sha256 ascending.
func (s *Store) ListCubeBlobs(sidecarRoot string) ([]CubeBlobMeta, error) {
	root, err := openSidecarRoot(sidecarRoot, false, false)
	if errors.Is(err, os.ErrNotExist) {
		return []CubeBlobMeta{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	d, err := root.Open(filepath.FromSlash(cubeBlobsRelDir))
	if errors.Is(err, os.ErrNotExist) {
		return []CubeBlobMeta{}, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return nil, err
	}

	out := make([]CubeBlobMeta, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".cube") {
			continue
		}
		digest := strings.TrimSuffix(e.Name(), ".cube")
		if !formats.IsValidSHA256Hex(digest) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > MaxCubeBlobBytes {
			continue
		}
		mod := info.ModTime().UTC()
		out = append(out, CubeBlobMeta{
			SHA256:      digest,
			ContentType: formats.CubeContentType,
			Bytes:       info.Size(),
			ETag:        CubeBlobETag(digest),
			UpdatedAt:   mod.Format(time.RFC3339),
			ModTime:     mod,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SHA256 < out[j].SHA256 })
	return out, nil
}
