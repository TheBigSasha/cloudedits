package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

// FieldImport is the change-feed field of an entry that announces a file the
// server itself added to the library (an upload through POST /imports).
const FieldImport = "import"

// LibraryAssetKey is the asset key of change-feed entries that describe the
// library rather than one asset (export jobs, user presets).
const LibraryAssetKey = "@library"

// IndexFile indexes one file of folder folderID right away, without walking
// the folder, journals it as an import so change-feed readers learn of it,
// and returns the indexed asset. The file must be a supported media file.
func (idx *Index) IndexFile(ctx context.Context, folderID, relPosix string) (*Asset, error) {
	idx.mu.RLock()
	fc, ok := idx.folders[folderID]
	idx.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("folder %q is not loaded", folderID)
	}
	if !isSupported(relPosix) {
		return nil, fmt.Errorf("%s is not a supported media file", relPosix)
	}
	absPath, err := sidecar.SafeJoinRel(fc.Path, relPosix)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	sidecarRoot := sidecar.SidecarRoot(fc.Path, fc.ID, idx.sidecarDir)
	assetID := MakeAssetID(fc.ID, relPosix)
	known, err := idx.knownStamp(ctx, assetID)
	if err != nil {
		return nil, err
	}
	stamp := fileStamp{
		sizeBytes:      info.Size(),
		mtimeNs:        info.ModTime().UTC().UnixNano(),
		sidecarMtimeNs: sidecar.ChangeStamp(fc.Path, sidecarRoot, relPosix),
		thumbStamp:     sidecar.EditThumbnailStamp(sidecarRoot, relPosix),
		exifVersion:    currentEXIFVersion,
	}
	row := idx.buildRow(fc, sidecarRoot, assetID, absPath, relPosix, stamp, info)
	row.known, row.prev = known != nil, derefStamp(known)
	rows := []assetRow{row}
	for attempt := 0; ; attempt++ {
		skipped, _, err := idx.upsertRows(ctx, fc, sidecarRoot, rows)
		if err != nil {
			return nil, err
		}
		if len(skipped) == 0 {
			break
		}
		if attempt >= scanBusyRetries {
			return nil, fmt.Errorf("index %s: asset busy", relPosix)
		}
		rows = skipped
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(scanBusyRetryDelay):
		}
	}
	if err := idx.noteObserved(ctx, assetID, FieldImport); err != nil {
		return nil, err
	}
	return idx.GetAsset(ctx, assetID)
}

func derefStamp(s *fileStamp) fileStamp {
	if s == nil {
		return fileStamp{}
	}
	return *s
}

// knownStamp loads the indexed stamp of one asset, or nil when it is new.
func (idx *Index) knownStamp(ctx context.Context, assetID string) (*fileStamp, error) {
	var st fileStamp
	err := idx.db.QueryRowContext(ctx, `
		SELECT a.size_bytes, a.mtime_ns, a.sidecar_mtime_ns, COALESCE(s.thumb_stamp, 0), a.exif_version
		FROM assets a LEFT JOIN asset_feed_state s ON s.asset_id = a.id
		WHERE a.id = ?`, assetID).Scan(&st.sizeBytes, &st.mtimeNs, &st.sidecarMtimeNs, &st.thumbStamp, &st.exifVersion)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &st, nil
}

// NoteLibraryEvent journals a library-level change (field names the kind,
// e.g. "export" or "preset") so change-feed readers learn of it. value is
// carried as the entry's op value.
func (idx *Index) NoteLibraryEvent(ctx context.Context, field string, value any) error {
	if field == "" {
		return errors.New("library event needs a field")
	}
	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()
	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	seq, err := journalObservedValueTx(ctx, tx, LibraryAssetKey, field, idx.clock.Tick(), value)
	if err != nil {
		return err
	}
	floor, err := idx.pruneJournalTx(ctx, tx, seq)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	idx.journalFloor = floor
	return nil
}

// noteObserved journals an observed entry for one asset.
func (idx *Index) noteObserved(ctx context.Context, assetID, field string) error {
	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()
	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	seq, err := journalObservedTx(ctx, tx, assetID, field, idx.clock.Tick())
	if err != nil {
		return err
	}
	floor, err := idx.pruneJournalTx(ctx, tx, seq)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	idx.journalFloor = floor
	return nil
}

// FolderByID returns a loaded folder.
func (idx *Index) FolderByID(id string) (path string, ok bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	fc, ok := idx.folders[id]
	if !ok {
		return "", false
	}
	return filepath.Clean(fc.Path), true
}
