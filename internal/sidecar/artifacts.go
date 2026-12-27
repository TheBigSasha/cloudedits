package sidecar

import (
	"crypto/sha256"
	"encoding/hex"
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

	cubeBlobsRelDir = "blobs/cube"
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
	// ErrChecksumMismatch indicates a content-addressed blob whose payload
	// SHA-256 digest does not match the requested digest.
	ErrChecksumMismatch = errors.New("content sha256 mismatch")
)

// PhotoArtifactMeta describes one stored per-photo artifact.
type PhotoArtifactMeta struct {
	Key         string    `json:"key"`
	Family      string    `json:"family"`
	MaskID      string    `json:"maskId,omitempty"`
	Suffix      string    `json:"-"`
	ContentType string    `json:"contentType"`
	Bytes       int64     `json:"bytes"`
	ETag        string    `json:"etag"`
	UpdatedAt   string    `json:"updatedAt"`
	ModTime     time.Time `json:"-"`
	SourcePath  string    `json:"-"`
	Colocated   bool      `json:"colocated,omitempty"`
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
// /aux/depth and /edit-thumbnail endpoints so concurrent writes serialize.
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

func buildArtifactMeta(spec formats.PhotoArtifactSpec, suffix, srcPath string, info os.FileInfo, sum [32]byte, colocated bool) *PhotoArtifactMeta {
	key := strings.TrimPrefix(suffix, ".")
	return &PhotoArtifactMeta{
		Key:         key,
		Family:      spec.Family,
		MaskID:      spec.MaskID,
		Suffix:      suffix,
		ContentType: formats.PhotoArtifactContentType(suffix),
		Bytes:       info.Size(),
		ETag:        ArtifactETag(sum),
		UpdatedAt:   info.ModTime().UTC().Format(time.RFC3339),
		ModTime:     info.ModTime().UTC(),
		SourcePath:  srcPath,
		Colocated:   colocated,
	}
}

// OpenPhotoArtifact opens a per-photo artifact for streaming read (seeking
// back to offset 0 after verifying regular file, size cap, and magic bytes).
// It checks <sidecarRoot> via os.Root first (preferring newest mtime across
// candidate suffixes), then falls back to a strictly read-only colocated copy
// under <folderRoot> via os.Root. The caller must close the returned *os.File.
func (s *Store) OpenPhotoArtifact(folderRoot, sidecarRoot, relPosix, key string) (*os.File, *PhotoArtifactMeta, error) {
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
	lk.mu.Lock()
	defer lk.mu.Unlock()

	if f, meta, err := openNewestArtifactInRoot(sidecarRoot, relPosix, spec, limit, false); err == nil {
		return f, meta, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}

	if folderRoot != "" {
		if f, meta, err := openNewestArtifactInRoot(folderRoot, relPosix, spec, limit, true); err == nil {
			return f, meta, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, nil, err
		}
	}
	return nil, nil, os.ErrNotExist
}

// StatPhotoArtifact inspects a per-photo artifact and returns its verified
// metadata (Content-Type, byte size, strong ETag, UpdatedAt) without keeping a
// file descriptor open. Used for HEAD requests.
func (s *Store) StatPhotoArtifact(folderRoot, sidecarRoot, relPosix, key string) (*PhotoArtifactMeta, error) {
	f, meta, err := s.OpenPhotoArtifact(folderRoot, sidecarRoot, relPosix, key)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	return meta, nil
}

// ReadPhotoArtifact reads a per-photo artifact's bytes and verified metadata.
func (s *Store) ReadPhotoArtifact(folderRoot, sidecarRoot, relPosix, key string) ([]byte, *PhotoArtifactMeta, error) {
	f, meta, err := s.OpenPhotoArtifact(folderRoot, sidecarRoot, relPosix, key)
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

func openNewestArtifactInRoot(rootDir, relPosix string, spec formats.PhotoArtifactSpec, limit int64, colocated bool) (*os.File, *PhotoArtifactMeta, error) {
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
		meta := buildArtifactMeta(spec, suffix, target, info, sum, colocated)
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
// <sidecarRoot>, validating magic bytes and size limits and removing any stale
// opposite-format sibling in the same slot under the shared per-asset lock.
// Source photo folders are never modified.
func (s *Store) WritePhotoArtifact(sidecarRoot, relPosix, key string, data []byte) (*PhotoArtifactMeta, error) {
	spec, ok := formats.ParsePhotoArtifactKey(key)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrInvalidArtifact, key)
	}
	limit := MaxPhotoArtifactBytesFor(spec)
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: artifact %q exceeds %d bytes", ErrArtifactTooLarge, key, limit)
	}
	suffix, _, matched := formats.PhotoArtifactMatchData(spec, data)
	if !matched {
		return nil, fmt.Errorf("%w: payload does not match %q", ErrUnsupportedArtifactFormat, key)
	}
	lockKey, err := photoArtifactLockKey(sidecarRoot, relPosix, spec)
	if err != nil {
		return nil, err
	}
	target, err := SafeJoinRel(sidecarRoot, relPosix+suffix)
	if err != nil {
		return nil, err
	}

	lk := s.lockFor(lockKey)
	lk.mu.Lock()
	defer lk.mu.Unlock()

	durable := durableWrites && spec.Family != formats.ArtifactFamilyEditThumbnail
	if err := writeAtomic(sidecarRoot, target, data, durable); err != nil {
		return nil, err
	}
	if err := cleanupSiblingArtifacts(sidecarRoot, relPosix, suffix, spec.AllFamilySuffixes, durable); err != nil {
		return nil, err
	}

	sum := sha256.Sum256(data)
	now := time.Now().UTC()
	if info, serr := os.Stat(target); serr == nil {
		now = info.ModTime().UTC()
	}
	return &PhotoArtifactMeta{
		Key:         strings.TrimPrefix(suffix, "."),
		Family:      spec.Family,
		MaskID:      spec.MaskID,
		Suffix:      suffix,
		ContentType: formats.PhotoArtifactContentType(suffix),
		Bytes:       int64(len(data)),
		ETag:        ArtifactETag(sum),
		UpdatedAt:   now.Format(time.RFC3339),
		ModTime:     now,
		SourcePath:  target,
	}, nil
}

// WritePhotoArtifactStream reads a typed per-photo artifact from r, validates
// its leading magic bytes and strict size limit, computes its SHA-256 digest,
// and commits it atomically into <sidecarRoot> via os.Root with bounded memory.
// Source photo folders are never modified.
func (s *Store) WritePhotoArtifactStream(sidecarRoot, relPosix, key string, r io.Reader) (*PhotoArtifactMeta, error) {
	spec, ok := formats.ParsePhotoArtifactKey(key)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrInvalidArtifact, key)
	}
	limit := MaxPhotoArtifactBytesFor(spec)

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
	target, err := SafeJoinRel(sidecarRoot, relPosix+suffix)
	if err != nil {
		return nil, err
	}
	relTarget, err := relWithinRoot(sidecarRoot, target)
	if err != nil {
		return nil, err
	}

	lk := s.lockFor(lockKey)
	lk.mu.Lock()
	defer lk.mu.Unlock()

	durable := durableWrites && spec.Family != formats.ArtifactFamilyEditThumbnail
	root, err := openSidecarRoot(sidecarRoot, true, durable)
	if err != nil {
		return nil, fmt.Errorf("open sidecar root: %w", err)
	}
	defer func() { _ = root.Close() }()

	if err := ensureDirInRoot(root, sidecarRoot, ".tmp", durable); err != nil {
		return nil, fmt.Errorf("create .tmp dir: %w", err)
	}
	relTargetDir := filepath.Dir(relTarget)
	if err := ensureDirInRoot(root, sidecarRoot, relTargetDir, durable); err != nil {
		return nil, fmt.Errorf("create target dir: %w", err)
	}

	tmpRel := filepath.Join(".tmp", randomHex(16)+".tmp")
	dst, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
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
	if durable {
		if err := syncFile(dst); err != nil {
			_ = dst.Close()
			return nil, fmt.Errorf("fsync staging file: %w", err)
		}
	}
	if err := dst.Close(); err != nil {
		return nil, fmt.Errorf("close staging file: %w", err)
	}
	if err := root.Rename(tmpRel, relTarget); err != nil {
		return nil, fmt.Errorf("atomic rename: %w", err)
	}
	renamed = true
	if durable {
		if err := syncDir(filepath.Join(sidecarRoot, relTargetDir)); err != nil {
			return nil, fmt.Errorf("fsync target directory: %w", err)
		}
	}
	if err := cleanupSiblingArtifacts(sidecarRoot, relPosix, suffix, spec.AllFamilySuffixes, durable); err != nil {
		return nil, err
	}

	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	now := time.Now().UTC()
	if info, serr := root.Stat(relTarget); serr == nil {
		now = info.ModTime().UTC()
	}
	return &PhotoArtifactMeta{
		Key:         strings.TrimPrefix(suffix, "."),
		Family:      spec.Family,
		MaskID:      spec.MaskID,
		Suffix:      suffix,
		ContentType: formats.PhotoArtifactContentType(suffix),
		Bytes:       totalBytes,
		ETag:        ArtifactETag(sum),
		UpdatedAt:   now.Format(time.RFC3339),
		ModTime:     now,
		SourcePath:  target,
	}, nil
}

// CommitPhotoArtifactFile validates a staged artifact file (streaming magic
// check, byte cap, and SHA-256 digest) and commits it atomically into
// <sidecarRoot> via os.Root without buffering large outputs in RAM.
func (s *Store) CommitPhotoArtifactFile(sidecarRoot, relPosix, key, stagedPath string) (*PhotoArtifactMeta, error) {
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

	var head [16]byte
	n, err := io.ReadFull(srcFile, head[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	suffix, _, matched := formats.PhotoArtifactMatchData(spec, head[:n])
	if !matched {
		return nil, fmt.Errorf("%w: staged output does not match %q", ErrUnsupportedArtifactFormat, key)
	}

	lockKey, err := photoArtifactLockKey(sidecarRoot, relPosix, spec)
	if err != nil {
		return nil, err
	}
	target, err := SafeJoinRel(sidecarRoot, relPosix+suffix)
	if err != nil {
		return nil, err
	}
	relTarget, err := relWithinRoot(sidecarRoot, target)
	if err != nil {
		return nil, err
	}

	lk := s.lockFor(lockKey)
	lk.mu.Lock()
	defer lk.mu.Unlock()

	durable := durableWrites && spec.Family != formats.ArtifactFamilyEditThumbnail
	root, err := openSidecarRoot(sidecarRoot, true, durable)
	if err != nil {
		return nil, fmt.Errorf("open sidecar root: %w", err)
	}
	defer func() { _ = root.Close() }()

	if err := ensureDirInRoot(root, sidecarRoot, ".tmp", durable); err != nil {
		return nil, fmt.Errorf("create .tmp dir: %w", err)
	}
	relTargetDir := filepath.Dir(relTarget)
	if err := ensureDirInRoot(root, sidecarRoot, relTargetDir, durable); err != nil {
		return nil, fmt.Errorf("create target dir: %w", err)
	}

	tmpRel := filepath.Join(".tmp", randomHex(16)+".tmp")
	dst, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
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
	copied, err := io.Copy(mw, io.LimitReader(srcFile, limit-int64(n)+1))
	if err != nil {
		_ = dst.Close()
		return nil, fmt.Errorf("copy staged artifact: %w", err)
	}
	totalBytes := int64(n) + copied
	if totalBytes > limit {
		_ = dst.Close()
		return nil, fmt.Errorf("%w: staged output exceeds %d bytes", ErrArtifactTooLarge, limit)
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
	if err := root.Rename(tmpRel, relTarget); err != nil {
		return nil, fmt.Errorf("atomic rename: %w", err)
	}
	renamed = true
	if durable {
		if err := syncDir(filepath.Join(sidecarRoot, relTargetDir)); err != nil {
			return nil, fmt.Errorf("fsync target directory: %w", err)
		}
	}
	if err := cleanupSiblingArtifacts(sidecarRoot, relPosix, suffix, spec.AllFamilySuffixes, durable); err != nil {
		return nil, err
	}

	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	now := time.Now().UTC()
	if info, serr := root.Stat(relTarget); serr == nil {
		now = info.ModTime().UTC()
	}
	return &PhotoArtifactMeta{
		Key:         strings.TrimPrefix(suffix, "."),
		Family:      spec.Family,
		MaskID:      spec.MaskID,
		Suffix:      suffix,
		ContentType: formats.PhotoArtifactContentType(suffix),
		Bytes:       totalBytes,
		ETag:        ArtifactETag(sum),
		UpdatedAt:   now.Format(time.RFC3339),
		ModTime:     now,
		SourcePath:  target,
	}, nil
}

func cleanupSiblingArtifacts(sidecarRoot, relPosix, keptSuffix string, familySuffixes []string, durable bool) error {
	if len(familySuffixes) <= 1 {
		return nil
	}
	root, err := openSidecarRoot(sidecarRoot, false, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = root.Close() }()

	removed := false
	var syncTargetDir string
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
		if err := root.Remove(relOther); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		removed = true
		syncTargetDir = filepath.Join(sidecarRoot, filepath.Dir(relOther))
	}
	if removed && durable {
		if err := syncDir(syncTargetDir); err != nil {
			return fmt.Errorf("fsync target directory after stale artifact cleanup: %w", err)
		}
	}
	return nil
}

// DeletePhotoArtifact removes disposable per-photo artifact files matching key
// strictly under <sidecarRoot>. Source photo folders and colocated files are
// never modified. Reports whether any file was removed.
func (s *Store) DeletePhotoArtifact(sidecarRoot, relPosix, key string) (bool, error) {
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
// under <sidecarRoot> (and read-only colocated fallbacks under <folderRoot>
// when not overridden by a canonical sidecar file).
func (s *Store) ListPhotoArtifacts(folderRoot, sidecarRoot, relPosix string) ([]PhotoArtifactMeta, error) {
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
			f, info, err := safefile.OpenRegularInOSRoot(root, relEntry, limit)
			if err != nil {
				continue
			}
			sum, vErr := validateArtifactFile(f, info, suffix, limit)
			_ = f.Close()
			if vErr != nil {
				continue
			}
			target := filepath.Join(rootDir, relEntry)
			meta := buildArtifactMeta(spec, suffix, target, info, sum, colocated)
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
	lk.mu.Lock()
	defer lk.mu.Unlock()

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
