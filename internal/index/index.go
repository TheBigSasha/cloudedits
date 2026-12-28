// Package index maintains the strictly rebuildable SQLite WAL index and
// read-only folder scanner + change watcher for cloudedits.
// Deleting index.db and restarting reconstructs 100% of library state losslessly
// from source files and .hdrtoys/**/*.edits sidecars.
package index

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	// Register pure-Go SQLite database/sql driver.
	_ "modernc.org/sqlite"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/formats"
	"github.com/thebigsasha/cloudedits/internal/hlc"
	"github.com/thebigsasha/cloudedits/internal/runstate"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
	"github.com/thebigsasha/cloudedits/internal/thumb"
)

// Asset represents one indexed photo or RAW file.
type Asset struct {
	ID              string         `json:"id"`
	FolderID        string         `json:"folderId"`
	RelPath         string         `json:"relPath"`
	Name            string         `json:"name"`
	Kind            string         `json:"kind"`
	MIME            string         `json:"mimeType"`
	SizeBytes       int64          `json:"sizeBytes"`
	MTimeMs         int64          `json:"mtimeMs"`
	ContentHash     string         `json:"contentHash,omitempty"`
	SourceRevision  string         `json:"sourceRevision"`
	Width           int            `json:"width"`
	Height          int            `json:"height"`
	Orientation     int            `json:"orientation,omitempty"`
	HasGainMap      bool           `json:"hasGainMap"`
	CapturedAt      string         `json:"capturedAt"`
	ImportedAt      string         `json:"importedAt"`
	EditedAt        string         `json:"editedAt,omitempty"`
	Rating          int            `json:"rating"`
	Flag            *string        `json:"flag"`
	ColorLabel      *string        `json:"colorLabel"`
	Keywords        []string       `json:"keywords"`
	EditedByHdrToys bool           `json:"editedByHdrToys"`
	ThumbnailURL    string         `json:"thumbnailUrl,omitempty"`
	RawURL          string         `json:"rawUrl,omitempty"`
	RecipeURL       string         `json:"recipeUrl,omitempty"`
	EXIF            map[string]any `json:"exif,omitempty"`
	EXIFJSON        string         `json:"-"`
	EXIFSummary     *EXIFSummary   `json:"-"`
	// ThumbnailVersion changes whenever the bytes a thumbnail request returns
	// change (the source file or the edited preview was replaced). The API
	// puts it in thumbnailUrl so a cached thumbnail is never shown stale.
	ThumbnailVersion string `json:"-"`
	FolderRoot       string `json:"-"`
	SidecarRoot      string `json:"-"`
	AbsPath          string `json:"-"`
}

// GridAsset is the compact projection returned for fields=grid range queries.
type GridAsset struct {
	ID              string       `json:"id"`
	FolderID        string       `json:"folderId"`
	Name            string       `json:"name"`
	Kind            string       `json:"kind"`
	MIME            string       `json:"mimeType"`
	SourceRevision  string       `json:"sourceRevision"`
	Width           int          `json:"width"`
	Height          int          `json:"height"`
	HasGainMap      bool         `json:"hasGainMap"`
	CapturedAt      string       `json:"capturedAt"`
	Rating          int          `json:"rating"`
	Flag            *string      `json:"flag"`
	ColorLabel      *string      `json:"colorLabel"`
	Keywords        []string     `json:"keywords,omitempty"`
	EditedByHdrToys bool         `json:"editedByHdrToys"`
	ThumbnailURL    string       `json:"thumbnailUrl,omitempty"`
	EXIF            *EXIFSummary `json:"exif,omitempty"`
}

// ToGrid converts an Asset to its compact grid representation with compact indexed EXIF.
func (a Asset) ToGrid() GridAsset {
	return GridAsset{
		ID:              a.ID,
		FolderID:        a.FolderID,
		Name:            a.Name,
		Kind:            a.Kind,
		MIME:            a.MIME,
		SourceRevision:  a.SourceRevision,
		Width:           a.Width,
		Height:          a.Height,
		HasGainMap:      a.HasGainMap,
		CapturedAt:      a.CapturedAt,
		Rating:          a.Rating,
		Flag:            a.Flag,
		ColorLabel:      a.ColorLabel,
		Keywords:        a.Keywords,
		EditedByHdrToys: a.EditedByHdrToys,
		ThumbnailURL:    a.ThumbnailURL,
		EXIF:            a.EXIFSummary,
	}
}

// Filter specifies filtering and sorting parameters for asset queries.
type Filter struct {
	Query          string
	Rating         *int
	RatingGte      *int
	RatingUnrated  bool
	Flag           string
	Label          string
	Keywords       []string
	Kind           string // comma-separated OR list: raw | image | photo | <extension>
	Folder         string
	Camera         string
	Lens           string
	FocalLength    *float64
	FocalMin       *float64
	FocalMax       *float64
	FNumber        *float64
	FNumberMin     *float64
	FNumberMax     *float64
	ISO            *int
	ISOMin         *int
	ISOMax         *int
	ShutterSpeed   string
	ShutterMin     *float64
	ShutterMax     *float64
	CapturedAfter  string
	CapturedBefore string
	Sort           string // captured | imported | edited | name | rating | camera | lens | focalLength | aperture | iso | shutterSpeed
	Dir            string // asc | desc (overrides a Sort suffix)
	// OmitFullEXIF skips per-row exif_json unmarshaling when only indexed
	// EXIFSummary columns are needed (fields=grid and thin cursor listings).
	OmitFullEXIF bool
}

// OpReceipt reports the durable outcome of one op in POST /ops.
type OpReceipt struct {
	Device         string `json:"device"`
	HLC            string `json:"hlc"`
	Status         string `json:"status"` // "applied" | "duplicate" | "stale" | "rejected"
	OriginalStatus string `json:"originalStatus,omitempty"`
	// Reason says why an op was rejected: ReasonAssetNotFound or ReasonInvalidOp.
	Reason string `json:"reason,omitempty"`
}

// Rejection reasons carried by an OpReceipt whose Status is "rejected".
const (
	// ReasonAssetNotFound: the op's assetKey (and file hint) resolve to no
	// indexed asset, or to more than one. A retry can succeed after a rescan.
	ReasonAssetNotFound = "asset-not-found"
	// ReasonInvalidOp: the op is malformed (missing device/field/assetKey,
	// malformed HLC, or a value its field cannot hold). A retry cannot succeed.
	ReasonInvalidOp = "invalid-op"
	// ReasonClockSkew: the op's HLC is further ahead of this server's clock
	// than hlc.MaxDrift. The op can never be ordered fairly against other
	// devices' edits; the device that issued it has a wrong clock.
	ReasonClockSkew = "clock-skew"
)

// ChangeOp is one journal entry returned by GET /changes: an applied op, or
// (Outcome "observed") a change the server noticed outside the op stream.
type ChangeOp struct {
	Seq      int64           `json:"seq"`
	Device   string          `json:"device"`
	HLC      string          `json:"hlc"`
	AssetKey string          `json:"assetKey"`
	AssetID  string          `json:"assetId"`
	Field    string          `json:"field"`
	Value    any             `json:"value"`
	Outcome  string          `json:"outcome"`
	Op       json.RawMessage `json:"op,omitempty"`
}

// ChangesFeed is returned by GET /changes?since=<cursor>.
type ChangesFeed struct {
	Ops        []ChangeOp `json:"ops"`
	Assets     []Asset    `json:"assets"`
	NextCursor string     `json:"nextCursor"`
	// SnapshotRequired tells a client its cursor is not a position in the
	// retained journal (the rebuildable index was re-created since the cursor
	// was issued, or the entries after it were already removed), so it must
	// re-run its initial sync and resume from NextCursor.
	SnapshotRequired bool `json:"snapshotRequired,omitempty"`
}

// ScanObserver receives live scan progress without holding index write locks.
type ScanObserver struct {
	OnStart    func()
	OnTotal    func(total int)
	OnProgress func(indexed int)
	OnFinish   func(indexed int, err error)
}

// Index owns the SQLite WAL database, configured folders, and sidecar store.
type Index struct {
	dbPath     string
	db         *sql.DB
	sidecars   *sidecar.Store
	sidecarDir string

	writeMu    sync.Mutex
	appliedGen map[string]uint64
	// journalFloor mirrors journal_meta.floor; guarded by writeMu.
	journalFloor int64
	clock        *hlc.Clock

	assetMuGuard sync.Mutex
	assetMus     map[string]*sync.Mutex

	mu             sync.RWMutex
	folders        map[string]config.FolderConfig
	journalEpoch   string
	scanObs        ScanObserver
	foldersChanged chan struct{}

	bgCtx        context.Context
	bgCancel     context.CancelFunc
	bgWG         sync.WaitGroup
	backfillDone chan struct{}
}

// MakeAssetID constructs the opaque URL-safe asset ID for a (folderID, relPosix) pair.
func MakeAssetID(folderID, relPosix string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(folderID + "/" + relPosix))
}

func sqliteDSN(dbPath string, readOnly bool) (string, error) {
	return sqliteDSNForOS(runtime.GOOS, dbPath, readOnly)
}

func sqliteDSNForOS(goos, dbPath string, readOnly bool) (string, error) {
	if dbPath == "" || strings.HasPrefix(dbPath, ":") || strings.HasPrefix(dbPath, "file:") {
		return dbPath, nil
	}
	abs := dbPath
	if goos != "windows" {
		var err error
		abs, err = filepath.Abs(dbPath)
		if err != nil {
			return "", err
		}
	} else if !filepath.IsAbs(abs) && len(abs) >= 2 && abs[1] != ':' && !strings.HasPrefix(abs, `\\`) {
		var err error
		abs, err = filepath.Abs(dbPath)
		if err != nil {
			return "", err
		}
	}
	var slash string
	if goos == "windows" {
		slash = strings.ReplaceAll(abs, `\`, "/")
	} else {
		slash = filepath.ToSlash(abs)
	}

	var u url.URL
	u.Scheme = "file"
	if strings.HasPrefix(slash, "//") {
		trimmed := strings.TrimPrefix(slash, "//")
		host, rest, _ := strings.Cut(trimmed, "/")
		u.Host = host
		u.Path = "/" + rest
	} else {
		if !strings.HasPrefix(slash, "/") {
			slash = "/" + slash
		}
		u.Path = slash
	}

	q := url.Values{}
	if readOnly {
		q.Set("mode", "ro")
		q.Add("_pragma", "busy_timeout(2000)")
		q.Add("_pragma", "query_only(ON)")
	} else {
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "foreign_keys(ON)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Open initializes or opens the rebuildable SQLite WAL index at dbPath.
func Open(dbPath, customSidecarDir string, folders []config.FolderConfig, sidecars *sidecar.Store) (*Index, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create index dir: %w", err)
	}
	dsn, err := sqliteDSN(dbPath, false)
	if err != nil {
		return nil, fmt.Errorf("build sqlite dsn: %w", err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)

	if err := initSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	if sidecars == nil {
		sidecars = sidecar.NewStore()
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	idx := &Index{
		dbPath:         dbPath,
		db:             db,
		sidecars:       sidecars,
		sidecarDir:     customSidecarDir,
		appliedGen:     map[string]uint64{},
		clock:          hlc.NewClock(observedDevice, nil),
		assetMus:       map[string]*sync.Mutex{},
		folders:        map[string]config.FolderConfig{},
		foldersChanged: make(chan struct{}, 1),
		bgCtx:          bgCtx,
		bgCancel:       bgCancel,
		backfillDone:   make(chan struct{}),
	}
	if err := idx.loadJournalMeta(context.Background()); err != nil {
		bgCancel()
		_ = db.Close()
		return nil, err
	}
	if err := idx.SetFolders(context.Background(), folders); err != nil {
		bgCancel()
		_ = db.Close()
		return nil, err
	}
	if needBackfill, err := idx.hasPendingEXIFBackfill(context.Background()); err == nil && needBackfill {
		idx.bgWG.Add(1)
		go func() {
			defer idx.bgWG.Done()
			defer close(idx.backfillDone)
			_, _ = idx.BackfillEXIF(idx.bgCtx)
		}()
	} else {
		close(idx.backfillDone)
	}
	return idx, nil
}

// ReadCount returns the asset count in dbPath without taking write locks,
// creating schemas, or mutating the folders table. Returns 0 when the index
// file does not exist yet or is empty.
func ReadCount(ctx context.Context, dbPath string) (int, error) {
	info, err := os.Stat(dbPath)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if info.Size() == 0 {
		return 0, nil
	}

	queryCount := func(dsn string) (int, error) {
		db, oerr := sql.Open("sqlite", dsn)
		if oerr != nil {
			return 0, oerr
		}
		defer func() { _ = db.Close() }()
		db.SetMaxOpenConns(1)
		var total int
		qerr := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM assets`).Scan(&total)
		return total, qerr
	}

	roDSN, err := sqliteDSN(dbPath, true)
	if err != nil {
		return 0, err
	}
	total, qerr := queryCount(roDSN)
	if qerr == nil {
		return total, nil
	}
	msg := strings.ToLower(qerr.Error())
	if strings.Contains(msg, "no such table") {
		return 0, nil
	}
	// If the database left an unrecovered WAL after a crash and no live serve
	// process owns the directory, fall back to a read-write open once.
	if (strings.Contains(msg, "readonly") || strings.Contains(msg, "unable to open")) && !runstate.Held(filepath.Dir(dbPath)) {
		rwDSN, rerr := sqliteDSN(dbPath, false)
		if rerr == nil {
			if total2, qerr2 := queryCount(rwDSN); qerr2 == nil {
				return total2, nil
			} else if strings.Contains(strings.ToLower(qerr2.Error()), "no such table") {
				return 0, nil
			}
		}
	}
	return 0, qerr
}

// SetScanObserver registers callbacks for scan start, incremental batch
// commits, and scan completion.
func (idx *Index) SetScanObserver(obs ScanObserver) {
	idx.mu.Lock()
	idx.scanObs = obs
	idx.mu.Unlock()
}

func (idx *Index) scanObserver() ScanObserver {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.scanObs
}

func (idx *Index) notifyFoldersChanged() {
	if idx == nil || idx.foldersChanged == nil {
		return
	}
	select {
	case idx.foldersChanged <- struct{}{}:
	default:
	}
}

// Close stops any background EXIF backfill and closes the underlying SQLite connection.
func (idx *Index) Close() error {
	if idx == nil {
		return nil
	}
	if idx.bgCancel != nil {
		idx.bgCancel()
	}
	idx.bgWG.Wait()
	if idx.db == nil {
		return nil
	}
	return idx.db.Close()
}

// Sidecars returns the associated atomic sidecar store.
func (idx *Index) Sidecars() *sidecar.Store {
	return idx.sidecars
}

// SidecarDir returns the optional external sidecar directory (empty means default inside-folder .hdrtoys/).
func (idx *Index) SidecarDir() string {
	return idx.sidecarDir
}

// SidecarRootFor returns the resolved writable sidecar root for folderID.
func (idx *Index) SidecarRootFor(folderID string) (string, error) {
	idx.mu.RLock()
	fc, ok := idx.folders[folderID]
	idx.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("unknown folder %q", folderID)
	}
	return sidecar.SidecarRoot(fc.Path, fc.ID, idx.sidecarDir), nil
}

// Folders returns a sorted snapshot of configured folders.
func (idx *Index) Folders() []config.FolderConfig {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	out := make([]config.FolderConfig, 0, len(idx.folders))
	for _, f := range idx.folders {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// SetFolders updates the active folder registry in memory and SQLite, pruning
// indexed rows for folders that are no longer configured.
func (idx *Index) SetFolders(ctx context.Context, folders []config.FolderConfig) error {
	pruned, err := idx.setFoldersTx(ctx, folders)
	if err != nil {
		return err
	}
	idx.notifyFoldersChanged()
	if pruned > 0 {
		if obs := idx.scanObserver(); obs.OnProgress != nil {
			if cnt, cerr := idx.Count(ctx, Filter{}); cerr == nil {
				obs.OnProgress(cnt)
			}
		}
	}
	return nil
}

func (idx *Index) setFoldersTx(ctx context.Context, folders []config.FolderConfig) (int64, error) {
	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM folders`); err != nil {
		return 0, err
	}
	next := make(map[string]config.FolderConfig, len(folders))
	keepArgs := make([]any, 0, len(folders))
	for _, f := range folders {
		abs, err := filepath.Abs(f.Path)
		if err != nil {
			return 0, err
		}
		f.Path = abs
		sRoot := sidecar.SidecarRoot(f.Path, f.ID, idx.sidecarDir)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO folders(folder_id, root_path, label, sidecar_dir) VALUES(?, ?, ?, ?)`,
			f.ID, f.Path, f.Label, sRoot,
		); err != nil {
			return 0, err
		}
		next[f.ID] = f
		keepArgs = append(keepArgs, f.ID)
	}

	var pruned int64
	if len(keepArgs) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM asset_keywords`); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM asset_feed_state`); err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM assets`)
		if err != nil {
			return 0, err
		}
		pruned, _ = res.RowsAffected()
	} else {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(keepArgs)), ",")
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM asset_keywords WHERE asset_id IN (SELECT id FROM assets WHERE folder_id NOT IN (`+ph+`))`,
			keepArgs...,
		); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM asset_feed_state WHERE asset_id IN (SELECT id FROM assets WHERE folder_id NOT IN (`+ph+`))`,
			keepArgs...,
		); err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM assets WHERE folder_id NOT IN (`+ph+`)`, keepArgs...)
		if err != nil {
			return 0, err
		}
		pruned, _ = res.RowsAffected()
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	idx.mu.Lock()
	idx.folders = next
	idx.mu.Unlock()
	return pruned, nil
}

func initSchema(db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS folders (
	folder_id TEXT PRIMARY KEY,
	root_path TEXT NOT NULL,
	label TEXT NOT NULL,
	sidecar_dir TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS assets (
	id TEXT PRIMARY KEY,
	folder_id TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	name TEXT NOT NULL,
	kind TEXT NOT NULL,
	mime_type TEXT NOT NULL,
	size_bytes INTEGER NOT NULL,
	mtime_ns INTEGER NOT NULL,
	content_hash TEXT NOT NULL DEFAULT '',
	source_revision TEXT NOT NULL,
	width INTEGER NOT NULL DEFAULT 0,
	height INTEGER NOT NULL DEFAULT 0,
	orientation INTEGER NOT NULL DEFAULT 1,
	has_gain_map INTEGER NOT NULL DEFAULT 0,
	captured_at TEXT NOT NULL,
	imported_at TEXT NOT NULL,
	edited_at TEXT NOT NULL DEFAULT '',
	rating INTEGER NOT NULL DEFAULT 0,
	flag TEXT NOT NULL DEFAULT '',
	color_label TEXT NOT NULL DEFAULT '',
	edited_by_hdrtoys INTEGER NOT NULL DEFAULT 0,
	exif_json TEXT NOT NULL DEFAULT '{}',
	camera_make TEXT NOT NULL DEFAULT '',
	camera_model TEXT NOT NULL DEFAULT '',
	camera_label TEXT NOT NULL DEFAULT '',
	lens_model TEXT NOT NULL DEFAULT '',
	focal_length_mm REAL,
	focal_length_35mm INTEGER,
	f_number REAL,
	iso INTEGER,
	exposure_time_sec REAL,
	shutter_speed TEXT NOT NULL DEFAULT '',
	exposure_bias REAL,
	exif_version INTEGER NOT NULL DEFAULT 0,
	sidecar_mtime_ns INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS asset_keywords (
	asset_id TEXT NOT NULL,
	keyword TEXT NOT NULL,
	PRIMARY KEY(asset_id, keyword),
	FOREIGN KEY(asset_id) REFERENCES assets(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS ops_log (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	device TEXT NOT NULL,
	hlc TEXT NOT NULL,
	asset_id TEXT NOT NULL,
	field TEXT NOT NULL,
	payload_hash TEXT NOT NULL,
	outcome TEXT NOT NULL,
	op_json TEXT NOT NULL,
	UNIQUE(device, hlc)
);

CREATE TABLE IF NOT EXISTS journal_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS asset_feed_state (
	asset_id TEXT PRIMARY KEY,
	sidecar_digest TEXT NOT NULL DEFAULT '',
	thumb_stamp INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_assets_captured ON assets(captured_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_assets_rating ON assets(rating, captured_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_assets_flag ON assets(flag, captured_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_assets_label ON assets(color_label, captured_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_assets_edited ON assets(edited_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_assets_folder_rel ON assets(folder_id, rel_path);
CREATE INDEX IF NOT EXISTS idx_assets_imported ON assets(imported_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_assets_name ON assets(LOWER(name), id);
CREATE INDEX IF NOT EXISTS idx_assets_rating_desc ON assets(rating DESC, captured_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_keywords_kw ON asset_keywords(keyword, asset_id);
`
	if _, err := db.Exec(ddl); err != nil {
		return err
	}
	if err := migrateEXIFSchema(db); err != nil {
		return err
	}
	if err := migrateExportsSchema(db); err != nil {
		return err
	}
	return migrateInferenceSchema(db)
}

func buildWhere(f Filter) (clause string, args []any) {
	var conds []string
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + strings.ToLower(q) + "%"
		conds = append(conds, `(LOWER(a.name) LIKE ? OR LOWER(a.rel_path) LIKE ? OR EXISTS (SELECT 1 FROM asset_keywords ak WHERE ak.asset_id = a.id AND LOWER(ak.keyword) LIKE ?))`)
		args = append(args, like, like, like)
	}
	if f.RatingUnrated {
		conds = append(conds, `a.rating = 0`)
	} else if f.Rating != nil {
		conds = append(conds, `a.rating = ?`)
		args = append(args, *f.Rating)
	}
	if f.RatingGte != nil {
		conds = append(conds, `a.rating >= ?`)
		args = append(args, *f.RatingGte)
	}
	if c, a, ok := enumCond("a.flag", f.Flag); ok {
		conds = append(conds, c)
		args = append(args, a...)
	}
	if c, a, ok := enumCond("a.color_label", f.Label); ok {
		conds = append(conds, c)
		args = append(args, a...)
	}
	for _, kw := range f.Keywords {
		kw = strings.TrimSpace(kw)
		if kw == "" {
			continue
		}
		conds = append(conds, `EXISTS (SELECT 1 FROM asset_keywords ak WHERE ak.asset_id = a.id AND LOWER(ak.keyword) = LOWER(?))`)
		args = append(args, kw)
	}
	if c, a, ok := kindCond(f.Kind); ok {
		conds = append(conds, c)
		args = append(args, a...)
	}
	if fl := strings.TrimSpace(f.Folder); fl != "" {
		conds = append(conds, `(a.folder_id = ? OR EXISTS (SELECT 1 FROM folders fo WHERE fo.folder_id = a.folder_id AND fo.label = ?))`)
		args = append(args, fl, fl)
	}
	if cam := strings.TrimSpace(f.Camera); cam != "" {
		conds = append(conds, `(a.camera_label = ? OR LOWER(a.camera_label) = LOWER(?) OR LOWER(a.camera_model) = LOWER(?))`)
		args = append(args, cam, cam, cam)
	}
	if lens := strings.TrimSpace(f.Lens); lens != "" {
		conds = append(conds, `(a.lens_model = ? OR LOWER(a.lens_model) = LOWER(?))`)
		args = append(args, lens, lens)
	}
	if f.FocalLength != nil && isFinitePos(*f.FocalLength) {
		v := *f.FocalLength
		conds = append(conds, `a.focal_length_mm BETWEEN ? AND ?`)
		args = append(args, v-0.5, v+0.5)
	}
	if f.FocalMin != nil && isFinitePos(*f.FocalMin) {
		conds = append(conds, `a.focal_length_mm >= ?`)
		args = append(args, *f.FocalMin)
	}
	if f.FocalMax != nil && isFinitePos(*f.FocalMax) {
		conds = append(conds, `a.focal_length_mm <= ?`)
		args = append(args, *f.FocalMax)
	}
	if f.FNumber != nil && isFinitePos(*f.FNumber) {
		v := *f.FNumber
		conds = append(conds, `a.f_number BETWEEN ? AND ?`)
		args = append(args, v-0.05, v+0.05)
	}
	if f.FNumberMin != nil && isFinitePos(*f.FNumberMin) {
		conds = append(conds, `a.f_number >= ?`)
		args = append(args, *f.FNumberMin)
	}
	if f.FNumberMax != nil && isFinitePos(*f.FNumberMax) {
		conds = append(conds, `a.f_number <= ?`)
		args = append(args, *f.FNumberMax)
	}
	if f.ISO != nil && *f.ISO > 0 {
		conds = append(conds, `a.iso = ?`)
		args = append(args, *f.ISO)
	}
	if f.ISOMin != nil && *f.ISOMin > 0 {
		conds = append(conds, `a.iso >= ?`)
		args = append(args, *f.ISOMin)
	}
	if f.ISOMax != nil && *f.ISOMax > 0 {
		conds = append(conds, `a.iso <= ?`)
		args = append(args, *f.ISOMax)
	}
	if sh := strings.TrimSpace(f.ShutterSpeed); sh != "" {
		if sec, ok := ParseShutterSeconds(sh); ok {
			tol := sec*0.02 + 1e-7
			conds = append(conds, `a.exposure_time_sec BETWEEN ? AND ?`)
			args = append(args, sec-tol, sec+tol)
		} else {
			conds = append(conds, `LOWER(a.shutter_speed) = LOWER(?)`)
			args = append(args, sh)
		}
	}
	if f.ShutterMin != nil && isFinitePos(*f.ShutterMin) {
		conds = append(conds, `a.exposure_time_sec >= ?`)
		args = append(args, *f.ShutterMin)
	}
	if f.ShutterMax != nil && isFinitePos(*f.ShutterMax) {
		conds = append(conds, `a.exposure_time_sec <= ?`)
		args = append(args, *f.ShutterMax)
	}
	if after := strings.TrimSpace(f.CapturedAfter); after != "" {
		conds = append(conds, `a.captured_at >= ?`)
		args = append(args, after)
	}
	if before := strings.TrimSpace(f.CapturedBefore); before != "" {
		conds = append(conds, `a.captured_at <= ?`)
		args = append(args, before)
	}

	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// enumCond builds the predicate for a single-valued verdict column (flag or
// color label): "none" matches unset, "any" matches every set value, anything
// else is an exact match.
func enumCond(column, value string) (cond string, args []any, ok bool) {
	switch v := strings.TrimSpace(value); v {
	case "":
		return "", nil, false
	case "none":
		return column + ` = ''`, nil, true
	case "any":
		return column + ` != ''`, nil, true
	default:
		return column + ` = ?`, []any{v}, true
	}
}

// kindExtAliases maps a kind token to the file extensions it covers when the
// token names a format family rather than a single extension.
var kindExtAliases = map[string][]string{
	"jpeg": {".jpg", ".jpeg"},
	"jpg":  {".jpg", ".jpeg"},
	"tiff": {".tif", ".tiff"},
	"tif":  {".tif", ".tiff"},
	"heif": {".heic", ".heif", ".hif"},
}

// kindCond builds the predicate for the kind filter. The value is a
// comma-separated list (the repeatable query parameter joined by the API
// layer) matched with logical OR. "raw" matches RAW assets, "image" and "photo"
// match every non-RAW asset, "ultrahdr" matches gain-mapped HDR images, and any
// other token is a file extension or extension family.
func kindCond(value string) (cond string, args []any, ok bool) {
	var ors []string
	for _, k := range strings.Split(strings.ToLower(value), ",") {
		k = strings.TrimPrefix(strings.TrimSpace(k), ".")
		switch k {
		case "":
			continue
		case "raw":
			ors = append(ors, `a.kind = 'raw'`)
		case "image", "photo":
			ors = append(ors, `a.kind != 'raw'`)
		case "ultrahdr":
			ors = append(ors, `(a.kind = 'ultrahdr' OR a.has_gain_map = 1)`)
		default:
			exts, alias := kindExtAliases[k]
			if !alias {
				exts = []string{"." + k}
			}
			for _, ext := range exts {
				ors = append(ors, `LOWER(a.name) LIKE ? ESCAPE '\'`)
				args = append(args, "%"+escapeLike(ext))
			}
		}
	}
	if len(ors) == 0 {
		return "", nil, false
	}
	return "(" + strings.Join(ors, " OR ") + ")", args, true
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// sortSpec resolves the sort field and direction. Besides the explicit
// sort=<field>&dir=<asc|desc> pair it accepts the "<field>_<asc|desc>" token
// form; an explicit dir always wins over the token suffix.
func sortSpec(f Filter) (field, dir string) {
	field = strings.ToLower(strings.TrimSpace(f.Sort))
	dir = "DESC"
	if base, ok := strings.CutSuffix(field, "_asc"); ok {
		field, dir = base, "ASC"
	} else if base, ok := strings.CutSuffix(field, "_desc"); ok {
		field = base
	}
	switch strings.ToLower(strings.TrimSpace(f.Dir)) {
	case "asc":
		dir = "ASC"
	case "desc":
		dir = "DESC"
	}
	return field, dir
}

func buildOrderBy(f Filter) string {
	field, dir := sortSpec(f)
	switch field {
	case "imported":
		return fmt.Sprintf(" ORDER BY a.imported_at %s, a.id ASC", dir)
	case "edited":
		return fmt.Sprintf(" ORDER BY a.edited_at %s, a.id ASC", dir)
	case "name":
		// The id tiebreak runs in the same direction as the name so either
		// direction is a plain walk of idx_assets_name.
		return fmt.Sprintf(" ORDER BY LOWER(a.name) %s, a.id %s", dir, dir)
	case "rating":
		return fmt.Sprintf(" ORDER BY a.rating %s, a.captured_at DESC, a.id ASC", dir)
	case "camera":
		if dir == "ASC" {
			return " ORDER BY (a.camera_label = '') ASC, LOWER(a.camera_label) ASC, a.id ASC"
		}
		return " ORDER BY LOWER(a.camera_label) DESC, a.id ASC"
	case "lens":
		if dir == "ASC" {
			return " ORDER BY (a.lens_model = '') ASC, LOWER(a.lens_model) ASC, a.id ASC"
		}
		return " ORDER BY LOWER(a.lens_model) DESC, a.id ASC"
	case "focallength", "focal_length", "focal":
		if dir == "ASC" {
			return " ORDER BY (a.focal_length_mm IS NULL) ASC, a.focal_length_mm ASC, a.id ASC"
		}
		return " ORDER BY a.focal_length_mm DESC, a.id ASC"
	case "aperture", "fnumber", "f_number":
		if dir == "ASC" {
			return " ORDER BY (a.f_number IS NULL) ASC, a.f_number ASC, a.id ASC"
		}
		return " ORDER BY a.f_number DESC, a.id ASC"
	case "iso":
		if dir == "ASC" {
			return " ORDER BY (a.iso IS NULL) ASC, a.iso ASC, a.id ASC"
		}
		return " ORDER BY a.iso DESC, a.id ASC"
	case "shutterspeed", "shutter_speed", "shutter":
		if dir == "ASC" {
			return " ORDER BY (a.exposure_time_sec IS NULL) ASC, a.exposure_time_sec ASC, a.id ASC"
		}
		return " ORDER BY a.exposure_time_sec DESC, a.id ASC"
	default:
		return fmt.Sprintf(" ORDER BY a.captured_at %s, a.id ASC", dir)
	}
}

// assetColumns is the one column list every asset SELECT uses; scanAssets
// reads rows in exactly this order.
const assetColumns = `a.id, a.folder_id, a.rel_path, a.name, a.kind, a.mime_type, a.size_bytes,
	a.mtime_ns, a.content_hash, a.source_revision, a.width, a.height, a.orientation,
	a.has_gain_map, a.captured_at, a.imported_at, a.edited_at, a.rating, a.flag,
	a.color_label, a.edited_by_hdrtoys, a.exif_json,
	a.camera_make, a.camera_model, a.camera_label, a.lens_model,
	a.focal_length_mm, a.focal_length_35mm, a.f_number, a.iso,
	a.exposure_time_sec, a.shutter_speed, a.exposure_bias`

// Count returns the number of assets matching f.
func (idx *Index) Count(ctx context.Context, f Filter) (int, error) {
	where, args := buildWhere(f)
	var total int
	err := idx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM assets a`+where, args...).Scan(&total)
	return total, err
}

// Range returns a slice of assets at [offset, offset+limit) matching f, along with total count.
func (idx *Index) Range(ctx context.Context, f Filter, offset, limit int) ([]Asset, int, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	total, err := idx.Count(ctx, f)
	if err != nil {
		return nil, 0, err
	}
	where, args := buildWhere(f)
	order := buildOrderBy(f)
	q := `SELECT ` + assetColumns + ` FROM assets a` + where + order + ` LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := idx.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	assets, err := idx.scanAssets(ctx, rows, !f.OmitFullEXIF)
	if err != nil {
		return nil, 0, err
	}
	return assets, total, nil
}

// ListCursor implements opaque cursor pagination over Range (limit <= 200).
func (idx *Index) ListCursor(ctx context.Context, f Filter, cursor string, limit int) (items []Asset, nextCursor string, total int, err error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}
	offset := 0
	if cursor != "" {
		raw, decErr := base64.RawURLEncoding.DecodeString(cursor)
		if decErr == nil {
			if n, pErr := strconv.Atoi(string(raw)); pErr == nil && n >= 0 {
				offset = n
			}
		}
	}
	items, total, err = idx.Range(ctx, f, offset, limit)
	if err != nil {
		return nil, "", 0, err
	}
	if offset+len(items) < total {
		nextCursor = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset + len(items))))
	}
	return items, nextCursor, total, nil
}

// GetAsset fetches one asset by its opaque ID.
func (idx *Index) GetAsset(ctx context.Context, id string) (*Asset, error) {
	rows, err := idx.db.QueryContext(ctx, `SELECT `+assetColumns+` FROM assets a WHERE a.id = ? LIMIT 1`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	list, err := idx.scanAssets(ctx, rows, true)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, os.ErrNotExist
	}
	return &list[0], nil
}

// assetsByIDs loads the given assets in one query, ordered by ID. IDs that no
// longer exist in the index are skipped.
func (idx *Index) assetsByIDs(ctx context.Context, ids []string) ([]Asset, error) {
	if len(ids) == 0 {
		return []Asset{}, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := idx.db.QueryContext(ctx,
		`SELECT `+assetColumns+` FROM assets a WHERE a.id IN (`+placeholders+`) ORDER BY a.id ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return idx.scanAssets(ctx, rows, true)
}

// ResolveAsset locates an asset by opaque ID, content_hash, or relative path / filename hint.
func (idx *Index) ResolveAsset(ctx context.Context, assetKey, fileHint string) (*Asset, error) {
	if assetKey != "" {
		if a, err := idx.GetAsset(ctx, assetKey); err == nil {
			return a, nil
		}
		var id string
		err := idx.db.QueryRowContext(ctx, `SELECT id FROM assets WHERE content_hash = ? LIMIT 1`, assetKey).Scan(&id)
		if err == nil && id != "" {
			return idx.GetAsset(ctx, id)
		}
		if id, ok := idx.uniqueAssetByPathOrName(ctx, assetKey); ok {
			return idx.GetAsset(ctx, id)
		}
	}
	if fileHint != "" {
		if id, ok := idx.uniqueAssetByPathOrName(ctx, fileHint); ok {
			return idx.GetAsset(ctx, id)
		}
	}
	return nil, os.ErrNotExist
}

// uniqueAssetByPathOrName rebinds a relative path or bare filename to an asset
// only when exactly one asset carries it. Filenames repeat across folders
// (camera counters wrap), and applying an edit to whichever match the database
// returns first would put it on a photo the op never named.
func (idx *Index) uniqueAssetByPathOrName(ctx context.Context, key string) (string, bool) {
	for _, column := range []string{"rel_path", "name"} {
		rows, err := idx.db.QueryContext(ctx, `SELECT id FROM assets WHERE `+column+` = ? LIMIT 2`, key)
		if err != nil {
			return "", false
		}
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		_ = rows.Close()
		switch len(ids) {
		case 0:
			continue
		case 1:
			return ids[0], true
		default:
			return "", false
		}
	}
	return "", false
}

func (idx *Index) scanAssets(ctx context.Context, rows *sql.Rows, includeFullEXIF bool) ([]Asset, error) {
	var out []Asset
	for rows.Next() {
		var (
			a        Asset
			mtimeNs  int64
			gainMap  int
			edited   int
			flagStr  string
			labelStr string
			ex       indexedEXIF
		)
		if err := rows.Scan(
			&a.ID, &a.FolderID, &a.RelPath, &a.Name, &a.Kind, &a.MIME, &a.SizeBytes,
			&mtimeNs, &a.ContentHash, &a.SourceRevision, &a.Width, &a.Height, &a.Orientation,
			&gainMap, &a.CapturedAt, &a.ImportedAt, &a.EditedAt, &a.Rating, &flagStr,
			&labelStr, &edited, &a.EXIFJSON,
			&ex.CameraMake, &ex.CameraModel, &ex.CameraLabel, &ex.LensModel,
			&ex.FocalLengthMM, &ex.FocalLength35MM, &ex.FNumber, &ex.ISO,
			&ex.ExposureTimeSec, &ex.ShutterSpeed, &ex.ExposureBias,
		); err != nil {
			return nil, err
		}
		a.MTimeMs = mtimeNs / int64(time.Millisecond)
		a.HasGainMap = gainMap != 0
		a.EditedByHdrToys = edited != 0
		if flagStr != "" {
			v := flagStr
			a.Flag = &v
		}
		if labelStr != "" {
			v := labelStr
			a.ColorLabel = &v
		}
		a.Keywords = []string{}
		a.EXIFSummary = ex.toSummary()
		if includeFullEXIF {
			a.EXIF = buildFullEXIF(a)
		}
		idx.attachPaths(&a)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(out) == 0 {
		return []Asset{}, nil
	}

	// Batch load keywords for all returned assets.
	idSet := make([]string, len(out))
	byID := make(map[string]int, len(out))
	placeholders := make([]string, len(out))
	args := make([]any, len(out))
	for i, a := range out {
		idSet[i] = a.ID
		byID[a.ID] = i
		placeholders[i] = "?"
		args[i] = a.ID
	}
	kRows, err := idx.db.QueryContext(ctx,
		`SELECT asset_id, keyword FROM asset_keywords WHERE asset_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY keyword ASC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = kRows.Close() }()
	for kRows.Next() {
		var aid, kw string
		if err := kRows.Scan(&aid, &kw); err != nil {
			return nil, err
		}
		if pos, ok := byID[aid]; ok {
			out[pos].Keywords = append(out[pos].Keywords, kw)
		}
	}
	if err := kRows.Err(); err != nil {
		return nil, err
	}

	// Batch load the accounted edited-preview stamp of each returned asset.
	for i := range out {
		out[i].ThumbnailVersion = thumbnailVersion(out[i].SourceRevision, 0)
	}
	tRows, err := idx.db.QueryContext(ctx,
		`SELECT asset_id, thumb_stamp FROM asset_feed_state WHERE thumb_stamp != 0 AND asset_id IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tRows.Close() }()
	for tRows.Next() {
		var (
			aid   string
			stamp int64
		)
		if err := tRows.Scan(&aid, &stamp); err != nil {
			return nil, err
		}
		if pos, ok := byID[aid]; ok {
			out[pos].ThumbnailVersion = thumbnailVersion(out[pos].SourceRevision, stamp)
		}
	}
	return out, tRows.Err()
}

// thumbnailVersion names the bytes a thumbnail request currently returns for
// a source revision and edited-preview stamp.
func thumbnailVersion(sourceRevision string, thumbStamp int64) string {
	if thumbStamp == 0 {
		return sourceRevision
	}
	return sourceRevision + "-" + strconv.FormatUint(uint64(thumbStamp), 36)
}

func (idx *Index) attachPaths(a *Asset) {
	idx.mu.RLock()
	fc, ok := idx.folders[a.FolderID]
	idx.mu.RUnlock()
	if !ok {
		return
	}
	a.FolderRoot = fc.Path
	a.SidecarRoot = sidecar.SidecarRoot(fc.Path, fc.ID, idx.sidecarDir)
	if abs, err := sidecar.SafeJoinRel(fc.Path, a.RelPath); err == nil {
		a.AbsPath = abs
	}
}

// ApplyOpsBatch validates and commits a batch of HLC-stamped TruthOps with
// strict (device, hlc) idempotency, atomic per-asset .hdrtoys/<rel>.edits
// writes (without holding the global SQLite write lock across disk I/O), and
// coalesced single-transaction SQLite WAL projection updates.
func (idx *Index) ApplyOpsBatch(ctx context.Context, ops []sidecar.TruthOp) ([]OpReceipt, error) {
	if len(ops) == 0 {
		return []OpReceipt{}, nil
	}
	type opKey struct {
		device string
		hlc    string
	}
	type opPlan struct {
		op          sidecar.TruthOp
		asset       *Asset
		assetID     string
		outcome     string
		origStatus  string
		reason      string
		isDuplicate bool
		isImport    bool
	}
	type assetGroup struct {
		asset     *Asset
		opIndices []int
		sc        *sidecar.Sidecar
		changed   bool
		gen       uint64
		// preDigest is the edit state found on disk before this batch's ops
		// were applied; postDigest the state the batch left there.
		preDigest, postDigest string
	}

	plans := make([]opPlan, len(ops))
	groups := make(map[string]*assetGroup)
	resolvedCache := make(map[string]*Asset)
	batchSeen := make(map[opKey]int, len(ops))

	// 2. Read-only duplicate pre-check & asset resolution (no global writeMu held).
	for i, op := range ops {
		plans[i].op = op
		// A malformed op is rejected on its own receipt; it never fails the
		// ops around it and is never journaled.
		if !opWellFormed(op) {
			plans[i].outcome, plans[i].reason = "rejected", ReasonInvalidOp
			continue
		}
		if stamp, err := hlc.Parse(op.HLC); err == nil && hlc.BeyondDrift(stamp, time.Now()) {
			plans[i].outcome, plans[i].reason = "rejected", ReasonClockSkew
			continue
		}
		key := opKey{device: op.Device, hlc: op.HLC}
		if prevIdx, seen := batchSeen[key]; seen {
			plans[i].isDuplicate = true
			plans[i].origStatus = plans[prevIdx].outcome
			continue
		}

		var existingOutcome string
		err := idx.db.QueryRowContext(ctx,
			`SELECT outcome FROM ops_log WHERE device = ? AND hlc = ?`,
			op.Device, op.HLC,
		).Scan(&existingOutcome)
		if err == nil {
			plans[i].isDuplicate = true
			plans[i].origStatus = existingOutcome
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}

		batchSeen[key] = i

		if op.Field == "import" {
			plans[i].isImport = true
			plans[i].assetID = "@library"
			plans[i].outcome = "applied"
			continue
		}

		cacheKey := op.AssetKey + "\x00" + op.File
		asset, ok := resolvedCache[cacheKey]
		if !ok {
			asset, err = idx.ResolveAsset(ctx, op.AssetKey, op.File)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("resolve asset %q: %w", op.AssetKey, err)
			}
			resolvedCache[cacheKey] = asset
		}
		if asset == nil {
			plans[i].outcome, plans[i].reason = "rejected", ReasonAssetNotFound
			continue
		}
		plans[i].asset = asset
		plans[i].assetID = asset.ID

		g, exists := groups[asset.ID]
		if !exists {
			g = &assetGroup{asset: asset}
			groups[asset.ID] = g
		}
		g.opIndices = append(g.opIndices, i)
	}

	// 3. Apply per-asset sidecar updates in deterministic asset-ID order WITHOUT
	// holding idx.writeMu, so unrelated assets execute disk I/O in parallel and
	// multiple ops targeting the same asset coalesce into one atomic write.
	sortedAssetIDs := make([]string, 0, len(groups))
	for aid := range groups {
		sortedAssetIDs = append(sortedAssetIDs, aid)
	}
	sort.Strings(sortedAssetIDs)

	// Each touched asset stays locked from before its sidecar is rewritten
	// until the journal rows below are committed (see assetLock). Taking the
	// locks in sorted order keeps two overlapping batches from deadlocking.
	for _, aid := range sortedAssetIDs {
		mu := idx.assetLock(aid)
		mu.Lock()
		defer mu.Unlock()
	}

	applyGroup := func(aid string) error {
		g := groups[aid]
		sizeCopy := g.asset.SizeBytes
		sc, changed, gen, err := idx.sidecars.UpdateWithGen(
			g.asset.FolderRoot,
			g.asset.SidecarRoot,
			g.asset.RelPath,
			&sizeCopy,
			g.asset.ContentHash,
			func(cur *sidecar.Sidecar) (bool, error) {
				g.preDigest = sidecar.EditDigest(cur)
				anyChanged := false
				for _, idxPos := range g.opIndices {
					opChanged, applyErr := sidecar.ApplyOp(cur, plans[idxPos].op)
					if applyErr != nil {
						// ApplyOp validates before it mutates, so the sidecar
						// is untouched and the rest of the group proceeds.
						plans[idxPos].outcome, plans[idxPos].reason = "rejected", ReasonInvalidOp
						continue
					}
					switch {
					case opChanged:
						plans[idxPos].outcome = "applied"
						anyChanged = true
					case sidecar.HoldsOp(cur, plans[idxPos].op):
						// A replay whose journal row is gone (the journal is
						// bounded): the op is what is on disk, so it is
						// applied, not a loser of last-writer-wins.
						plans[idxPos].outcome = "applied"
					default:
						plans[idxPos].outcome = "stale"
					}
				}
				return anyChanged, nil
			},
		)
		if err != nil {
			return fmt.Errorf("update sidecar for %s: %w", aid, err)
		}
		g.sc = sc
		g.changed = changed
		g.gen = gen
		g.postDigest = g.preDigest
		if changed {
			g.postDigest = sidecar.EditDigest(sc)
		}
		return nil
	}

	if len(sortedAssetIDs) == 1 {
		if err := applyGroup(sortedAssetIDs[0]); err != nil {
			return nil, err
		}
	} else if len(sortedAssetIDs) > 1 {
		// Distinct assets hold distinct per-asset mutexes, so executing their
		// atomic writes concurrently overlaps filesystem fsync barriers cleanly.
		var (
			wg       sync.WaitGroup
			errMu    sync.Mutex
			firstErr error
		)
		for _, aid := range sortedAssetIDs {
			wg.Add(1)
			go func(assetID string) {
				defer wg.Done()
				if err := applyGroup(assetID); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
				}
			}(aid)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	// Fill in originalStatus for any intra-batch duplicates now that first outcomes are known.
	for i := range plans {
		if plans[i].isDuplicate && plans[i].origStatus == "" {
			if firstIdx, ok := batchSeen[opKey{device: plans[i].op.Device, hlc: plans[i].op.HLC}]; ok {
				plans[i].origStatus = plans[firstIdx].outcome
			}
		}
	}

	// 4. Commit all SQLite projection updates + ops_log rows in ONE short WAL transaction.
	receipts := make([]OpReceipt, len(ops))

	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var headSeq int64
	pendingGen := make(map[string]uint64, len(sortedAssetIDs))
	for _, aid := range sortedAssetIDs {
		g := groups[aid]
		if g.sc == nil {
			continue
		}
		// The sidecar is read and merged before the ops are applied. If what
		// was on disk is not what the journal last accounted for, another
		// program edited the folder and this write absorbed its edit: say so
		// ahead of the batch's own ops, or no client would ever hear of it.
		st, err := readFeedStateTx(ctx, tx, aid)
		if err != nil {
			return nil, err
		}
		absorbed := st.have && st.digest != g.preDigest
		if absorbed {
			seq, err := journalObservedTx(ctx, tx, aid, FieldSidecar, idx.observedHLC(sidecar.LatestHLC(g.sc)))
			if err != nil {
				return nil, err
			}
			headSeq = max(headSeq, seq)
		}
		if !st.have || st.digest != g.postDigest {
			thumb := st.thumb
			if !st.have {
				thumb = sidecar.EditThumbnailStamp(g.asset.SidecarRoot, g.asset.RelPath)
			}
			if err := writeFeedStateTx(ctx, tx, aid, g.postDigest, thumb); err != nil {
				return nil, err
			}
		}
		// Only apply SQLite projection if this sidecar generation is newer than
		// the last committed generation for this asset.
		if g.changed && g.gen > idx.appliedGen[aid] {
			if err := syncAssetFromSidecarTx(ctx, tx, aid, g.sc); err != nil {
				return nil, err
			}
			pendingGen[aid] = g.gen
		} else if absorbed {
			if err := syncAssetFromSidecarTx(ctx, tx, aid, g.sc); err != nil {
				return nil, err
			}
		}
	}

	for i := range plans {
		p := &plans[i]
		if p.isDuplicate {
			receipts[i] = OpReceipt{
				Device:         p.op.Device,
				HLC:            p.op.HLC,
				Status:         "duplicate",
				OriginalStatus: p.origStatus,
			}
			continue
		}

		if p.outcome == "rejected" {
			receipts[i] = OpReceipt{Device: p.op.Device, HLC: p.op.HLC, Status: "rejected", Reason: p.reason}
			continue
		}

		// Re-check ops_log inside the transaction to handle concurrent identical (device, hlc).
		var existingOutcome string
		err := tx.QueryRowContext(ctx,
			`SELECT outcome FROM ops_log WHERE device = ? AND hlc = ?`,
			p.op.Device, p.op.HLC,
		).Scan(&existingOutcome)
		if err == nil {
			receipts[i] = OpReceipt{
				Device:         p.op.Device,
				HLC:            p.op.HLC,
				Status:         "duplicate",
				OriginalStatus: existingOutcome,
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}

		seq, err := recordOpLogTx(ctx, tx, p.op, p.assetID, p.outcome)
		if err != nil {
			return nil, err
		}
		headSeq = max(headSeq, seq)
		receipts[i] = OpReceipt{
			Device: p.op.Device,
			HLC:    p.op.HLC,
			Status: p.outcome,
		}
	}

	floor := idx.journalFloor
	if headSeq > 0 {
		if floor, err = idx.pruneJournalTx(ctx, tx, headSeq); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	idx.journalFloor = floor
	for aid, gen := range pendingGen {
		if gen > idx.appliedGen[aid] {
			idx.appliedGen[aid] = gen
		}
	}

	return receipts, nil
}

// LastOpHLC returns the HLC of the most recently journaled op from device, or
// "" when that device has journaled none.
func (idx *Index) LastOpHLC(ctx context.Context, device string) (string, error) {
	var last string
	err := idx.db.QueryRowContext(ctx,
		`SELECT hlc FROM ops_log WHERE device = ? ORDER BY seq DESC LIMIT 1`, device,
	).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return last, err
}

// opWellFormed reports whether an op carries everything needed to identify and
// route it.
func opWellFormed(op sidecar.TruthOp) bool {
	if strings.TrimSpace(op.Device) == "" || strings.TrimSpace(op.Field) == "" {
		return false
	}
	if _, err := hlc.Parse(op.HLC); err != nil {
		return false
	}
	return op.Field == "import" || strings.TrimSpace(op.AssetKey) != "" || strings.TrimSpace(op.File) != ""
}

// recordOpLogTx journals one op and returns its seq.
func recordOpLogTx(ctx context.Context, tx *sql.Tx, op sidecar.TruthOp, assetID, outcome string) (int64, error) {
	raw, err := json.Marshal(op)
	if err != nil {
		return 0, err
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:8])
	res, err := tx.ExecContext(ctx,
		`INSERT INTO ops_log(device, hlc, asset_id, field, payload_hash, outcome, op_json) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		op.Device, op.HLC, assetID, op.Field, hash, outcome, string(raw),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func syncAssetFromSidecarTx(ctx context.Context, tx *sql.Tx, assetID string, sc *sidecar.Sidecar) error {
	rating, flag, label, keywords, edited := sidecar.ExtractVerdicts(sc)
	editedAt := editedAtOf(sc)

	if _, err := tx.ExecContext(ctx, `
		UPDATE assets
		SET rating = ?, flag = ?, color_label = ?, edited_by_hdrtoys = ?,
		    edited_at = CASE WHEN ? != '' THEN ? ELSE edited_at END
		WHERE id = ?`,
		rating, flag, label, boolInt(edited), editedAt, editedAt, assetID,
	); err != nil {
		return err
	}
	return replaceKeywordsTx(ctx, tx, assetID, keywords)
}

// ChangesSince returns the journal entries after sinceCursor (applied ops and
// observed changes, oldest first) with the current state of the assets they
// touch.
//
//   - "" starts at the oldest retained entry.
//   - HeadCursor returns no entries and the head as NextCursor: the starting
//     point of a client that has just listed the assets.
//   - A cursor that is not a position in the retained journal (another
//     journal's cursor, one ahead of the head, or one whose following entries
//     were removed) returns SnapshotRequired with the head as NextCursor.
func (idx *Index) ChangesSince(ctx context.Context, sinceCursor string, limit int) (*ChangesFeed, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	empty := func(head int64, snapshotRequired bool) *ChangesFeed {
		return &ChangesFeed{
			Ops:              []ChangeOp{},
			Assets:           []Asset{},
			NextCursor:       idx.formatCursor(head),
			SnapshotRequired: snapshotRequired,
		}
	}

	floor, head, err := idx.journalBounds(ctx)
	if err != nil {
		return nil, err
	}
	var sinceSeq int64
	switch cursor := strings.TrimSpace(sinceCursor); cursor {
	case "":
		sinceSeq = floor
	case HeadCursor:
		return empty(head, false), nil
	default:
		seq, ok := idx.parseCursor(cursor)
		if !ok || seq < floor || seq > head {
			return empty(head, true), nil
		}
		sinceSeq = seq
	}

	rows, err := idx.db.QueryContext(ctx, `
		SELECT seq, device, hlc, asset_id, field, outcome, op_json
		FROM ops_log
		WHERE seq > ? AND outcome IN (?, ?)
		ORDER BY seq ASC
		LIMIT ?`, sinceSeq, outcomeApplied, OutcomeObserved, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	ops := []ChangeOp{}
	assetIDs := map[string]bool{}
	lastSeq := sinceSeq
	for rows.Next() {
		var (
			c      ChangeOp
			opText string
		)
		if err := rows.Scan(&c.Seq, &c.Device, &c.HLC, &c.AssetID, &c.Field, &c.Outcome, &opText); err != nil {
			return nil, err
		}
		c.Op = json.RawMessage(opText)
		c.AssetKey = c.AssetID
		var parsed sidecar.TruthOp
		if err := json.Unmarshal([]byte(opText), &parsed); err == nil {
			if parsed.AssetKey != "" {
				c.AssetKey = parsed.AssetKey
			}
			c.Value = parsed.Value
			if c.Outcome == OutcomeObserved {
				// The row's own device and hlc columns only key it.
				c.Device, c.HLC = parsed.Device, parsed.HLC
			}
		}
		ops = append(ops, c)
		if c.AssetID != "" && c.AssetID != "@library" {
			assetIDs[c.AssetID] = true
		}
		lastSeq = c.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Entries can be removed while a page is read. If that reached past the
	// cursor the page may have a hole, so the client must take a snapshot.
	floorNow, headNow, err := idx.journalBounds(ctx)
	if err != nil {
		return nil, err
	}
	if sinceSeq < floorNow {
		return empty(headNow, true), nil
	}
	// A page that is not full has read to the end: every later entry is one
	// the feed does not carry (an op that lost last-writer-wins), so the
	// cursor moves to the head instead of stopping before them forever.
	if len(ops) < limit {
		lastSeq = max(lastSeq, head)
	}

	ids := make([]string, 0, len(assetIDs))
	for aid := range assetIDs {
		ids = append(ids, aid)
	}
	assets, err := idx.assetsByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("load changed assets: %w", err)
	}

	return &ChangesFeed{
		Ops:        ops,
		Assets:     assets,
		NextCursor: idx.formatCursor(lastSeq),
	}, nil
}

func buildFullEXIF(a Asset) map[string]any {
	m := map[string]any{}
	if a.EXIFJSON != "" && a.EXIFJSON != "{}" {
		_ = json.Unmarshal([]byte(a.EXIFJSON), &m)
	}
	if _, ok := m["orientation"]; !ok {
		m["orientation"] = a.Orientation
	}
	if _, ok := m["width"]; !ok {
		m["width"] = a.Width
	}
	if _, ok := m["height"]; !ok {
		m["height"] = a.Height
	}
	if _, ok := m["lens"]; !ok {
		m["lens"] = nil
	}
	if _, ok := m["aperture"]; !ok {
		m["aperture"] = nil
	}
	if _, ok := m["shutterSpeed"]; !ok {
		if sh, ok2 := m["shutter"].(string); ok2 && sh != "" {
			m["shutterSpeed"] = sh
		} else {
			m["shutterSpeed"] = nil
		}
	}
	if _, ok := m["focalLength"]; !ok {
		m["focalLength"] = nil
	}
	if _, ok := m["whiteBalance"]; !ok {
		m["whiteBalance"] = nil
	}
	return m
}

// WALSizeBytes returns the current SQLite WAL file size in bytes (0 if absent).
func (idx *Index) WALSizeBytes() int64 {
	if idx == nil || idx.dbPath == "" {
		return 0
	}
	info, err := os.Stat(idx.dbPath + "-wal")
	if err != nil {
		return 0
	}
	return info.Size()
}

// ResetIndex clears indexed rows and ops_log and rescans configured folders.
// Source files are never modified.
func (idx *Index) ResetIndex(ctx context.Context) error {
	idx.writeMu.Lock()
	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		idx.writeMu.Unlock()
		return err
	}
	_, err1 := tx.ExecContext(ctx, `DELETE FROM asset_keywords`)
	_, err2 := tx.ExecContext(ctx, `DELETE FROM assets`)
	_, err3 := tx.ExecContext(ctx, `DELETE FROM ops_log`)
	_, err4 := tx.ExecContext(ctx, `DELETE FROM asset_feed_state`)
	// Every cursor issued so far names a journal that no longer exists.
	epoch := randomToken()
	_, err5 := tx.ExecContext(ctx, `UPDATE journal_meta SET value = ? WHERE key = ?`, epoch, metaJournalEpoch)
	_, err6 := tx.ExecContext(ctx, `UPDATE journal_meta SET value = '0' WHERE key = ?`, metaJournalFloor)
	if err := errors.Join(err1, err2, err3, err4, err5, err6); err != nil {
		_ = tx.Rollback()
		idx.writeMu.Unlock()
		return err
	}
	if err := tx.Commit(); err != nil {
		idx.writeMu.Unlock()
		return err
	}
	clear(idx.appliedGen)
	idx.mu.Lock()
	idx.journalEpoch = epoch
	idx.mu.Unlock()
	idx.journalFloor = 0
	idx.writeMu.Unlock()

	return idx.ScanAll(ctx)
}

// SourceRevisionOf computes the source revision of an opened file, matching
// the exact revision computed during folder scanning.
func SourceRevisionOf(f *os.File, info fs.FileInfo) (string, error) {
	prefix := make([]byte, thumb.SourcePrefixBytes)
	n, err := f.ReadAt(prefix, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return computeSourceRevisionFromPrefix(info.Size(), info.ModTime().UTC().UnixNano(), prefix[:n]), nil
}

// SourceContentHashOf computes the lowercase hex SHA-256 digest of the entire
// source file f via ReadAt without disturbing f's read offset. Used to
// distinguish mtime-only changes (touch/copy/sync) from genuine source
// replacements so user-painted masks and valid artifacts survive date changes.
func SourceContentHashOf(f *os.File, size int64) (string, error) {
	if f == nil {
		return "", errors.New("nil source file")
	}
	if size < 0 {
		info, err := f.Stat()
		if err != nil {
			return "", err
		}
		size = info.Size()
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, size)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func computeSourceRevisionFromPrefix(size, mtimeNs int64, prefix []byte) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d:%d:", size, mtimeNs)
	if len(prefix) > 0 {
		h.Write(prefix)
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

func isSupported(name string) bool {
	return formats.IsSupportedFile(name)
}
