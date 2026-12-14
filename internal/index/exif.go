package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/thebigsasha/cloudedits/internal/sidecar"
	"github.com/thebigsasha/cloudedits/internal/thumb"
)

// currentEXIFVersion tracks the indexed EXIF column schema revision. Rows from
// older index.db files carry exif_version = 0 and are automatically backfilled
// via header-only probing without decoding pixels.
const currentEXIFVersion = 1

// EXIFSummary is the compact, indexed EXIF summary carried on GridAsset rows.
type EXIFSummary struct {
	Make          string   `json:"make,omitempty"`
	Model         string   `json:"model,omitempty"`
	Camera        string   `json:"camera,omitempty"`
	LensModel     string   `json:"lensModel,omitempty"`
	FocalLength   *float64 `json:"focalLength,omitempty"`
	FocalLength35 *int     `json:"focalLength35,omitempty"`
	FNumber       *float64 `json:"fNumber,omitempty"`
	ISO           *int     `json:"iso,omitempty"`
	ExposureTime  *float64 `json:"exposureTime,omitempty"`
	ShutterSpeed  string   `json:"shutterSpeed,omitempty"`
	ExposureBias  *float64 `json:"exposureBias,omitempty"`
}

// IsEmpty reports whether s carries no EXIF values.
func (s *EXIFSummary) IsEmpty() bool {
	if s == nil {
		return true
	}
	return s.Make == "" && s.Model == "" && s.Camera == "" && s.LensModel == "" &&
		s.FocalLength == nil && s.FocalLength35 == nil && s.FNumber == nil &&
		s.ISO == nil && s.ExposureTime == nil && s.ShutterSpeed == "" && s.ExposureBias == nil
}

// EXIFFacets holds distinct indexed EXIF values across the library (or filtered slice).
type EXIFFacets struct {
	Cameras       []string  `json:"cameras"`
	Lenses        []string  `json:"lenses"`
	FocalLengths  []float64 `json:"focalLengths"`
	FNumbers      []float64 `json:"fNumbers"`
	ISOs          []int     `json:"isos"`
	ShutterSpeeds []string  `json:"shutterSpeeds"`
	Total         int       `json:"total"`
}

// indexedEXIF mirrors the 11 indexed EXIF columns on the assets table.
type indexedEXIF struct {
	CameraMake      string
	CameraModel     string
	CameraLabel     string
	LensModel       string
	FocalLengthMM   sql.NullFloat64
	FocalLength35MM sql.NullInt64
	FNumber         sql.NullFloat64
	ISO             sql.NullInt64
	ExposureTimeSec sql.NullFloat64
	ShutterSpeed    string
	ExposureBias    sql.NullFloat64
}

func (e indexedEXIF) toSummary() *EXIFSummary {
	s := &EXIFSummary{
		Make:         e.CameraMake,
		Model:        e.CameraModel,
		Camera:       e.CameraLabel,
		LensModel:    e.LensModel,
		ShutterSpeed: e.ShutterSpeed,
	}
	if e.FocalLengthMM.Valid {
		v := e.FocalLengthMM.Float64
		s.FocalLength = &v
	}
	if e.FocalLength35MM.Valid {
		v := int(e.FocalLength35MM.Int64)
		s.FocalLength35 = &v
	}
	if e.FNumber.Valid {
		v := e.FNumber.Float64
		s.FNumber = &v
	}
	if e.ISO.Valid {
		v := int(e.ISO.Int64)
		s.ISO = &v
	}
	if e.ExposureTimeSec.Valid {
		v := e.ExposureTimeSec.Float64
		s.ExposureTime = &v
	}
	if e.ExposureBias.Valid {
		v := e.ExposureBias.Float64
		s.ExposureBias = &v
	}
	if s.IsEmpty() {
		return nil
	}
	return s
}

func formatCameraLabel(makeStr, modelStr string) string {
	makeStr = strings.TrimSpace(makeStr)
	modelStr = strings.TrimSpace(modelStr)
	if makeStr == "" {
		return modelStr
	}
	if modelStr == "" {
		return makeStr
	}
	if strings.HasPrefix(strings.ToLower(modelStr), strings.ToLower(makeStr)) {
		return modelStr
	}
	return makeStr + " " + modelStr
}

// ParseShutterSeconds parses a shutter speed label ("1/500", "1/500s", "0.5s",
// "2s", "0.002") into a positive exposure duration in seconds.
func ParseShutterSeconds(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(strings.TrimSuffix(s, "s"), "S")
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if numStr, denStr, ok := strings.Cut(s, "/"); ok {
		num, err1 := strconv.ParseFloat(strings.TrimSpace(numStr), 64)
		den, err2 := strconv.ParseFloat(strings.TrimSpace(denStr), 64)
		if err1 != nil || err2 != nil || !isFinitePos(num) || !isFinitePos(den) {
			return 0, false
		}
		v := num / den
		if !isFinitePos(v) {
			return 0, false
		}
		return v, true
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || !isFinitePos(v) {
		return 0, false
	}
	return v, true
}

func formatShutterSeconds(sec float64) string {
	if !isFinitePos(sec) {
		return ""
	}
	if sec < 0.5 {
		denom := max(int64(1), int64(math.Round(1.0/sec)))
		return fmt.Sprintf("1/%d", denom)
	}
	if sec < 10 {
		rounded := math.Round(sec*10) / 10
		if rounded == math.Trunc(rounded) {
			return fmt.Sprintf("%ds", int64(rounded))
		}
		return fmt.Sprintf("%.1fs", rounded)
	}
	return fmt.Sprintf("%ds", int64(math.Round(sec)))
}

func isFinitePos(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func mapString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func mapFloat(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			if isFinite(n) {
				return n, true
			}
		case float32:
			f := float64(n)
			if isFinite(f) {
				return f, true
			}
		case int:
			return float64(n), true
		case int64:
			return float64(n), true
		case uint32:
			return float64(n), true
		case json.Number:
			if f, err := n.Float64(); err == nil && isFinite(f) {
				return f, true
			}
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil && isFinite(f) {
				return f, true
			}
		}
	}
	return 0, false
}

func extractIndexedEXIF(fields map[string]any) indexedEXIF {
	var out indexedEXIF
	if len(fields) == 0 {
		return out
	}
	out.CameraMake = mapString(fields, "make", "cameraMake", "camera_make")
	out.CameraModel = mapString(fields, "model", "cameraModel", "camera_model")
	out.CameraLabel = formatCameraLabel(out.CameraMake, out.CameraModel)
	if out.CameraLabel == "" {
		out.CameraLabel = mapString(fields, "camera", "cameraLabel", "camera_label")
	}
	out.LensModel = mapString(fields, "lens", "lensModel", "lens_model")

	if v, ok := mapFloat(fields, "focalLength", "focal_length"); ok && v > 0 {
		out.FocalLengthMM = sql.NullFloat64{Float64: math.Round(v*100) / 100, Valid: true}
	}
	if v, ok := mapFloat(fields, "focalLength35mm", "focalLength35", "focal_length_35"); ok && v > 0 {
		out.FocalLength35MM = sql.NullInt64{Int64: int64(math.Round(v)), Valid: true}
	}
	if v, ok := mapFloat(fields, "aperture", "fNumber", "f_number"); ok && v > 0 {
		out.FNumber = sql.NullFloat64{Float64: math.Round(v*100) / 100, Valid: true}
	}
	if v, ok := mapFloat(fields, "iso", "ISO"); ok && v > 0 {
		out.ISO = sql.NullInt64{Int64: int64(math.Round(v)), Valid: true}
	}

	shutter := mapString(fields, "shutter", "shutterSpeed", "shutter_speed")
	if v, ok := mapFloat(fields, "exposureTime", "exposure_time"); ok && v > 0 {
		out.ExposureTimeSec = sql.NullFloat64{Float64: math.Round(v*1e6) / 1e6, Valid: true}
		if shutter == "" {
			shutter = formatShutterSeconds(v)
		}
	} else if shutter != "" {
		if sec, ok := ParseShutterSeconds(shutter); ok {
			out.ExposureTimeSec = sql.NullFloat64{Float64: math.Round(sec*1e6) / 1e6, Valid: true}
		}
	}
	out.ShutterSpeed = shutter

	if v, ok := mapFloat(fields, "exposureBias", "exposure_bias", "exposureComp", "exposure_comp"); ok {
		out.ExposureBias = sql.NullFloat64{Float64: math.Round(v*100) / 100, Valid: true}
	}
	return out
}

func extractIndexedEXIFFromJSON(raw string) indexedEXIF {
	if raw == "" || raw == "{}" {
		return indexedEXIF{}
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return indexedEXIF{}
	}
	return extractIndexedEXIF(fields)
}

var exifColumnMigrations = []struct {
	name string
	ddl  string
}{
	{"camera_make", `ALTER TABLE assets ADD COLUMN camera_make TEXT NOT NULL DEFAULT ''`},
	{"camera_model", `ALTER TABLE assets ADD COLUMN camera_model TEXT NOT NULL DEFAULT ''`},
	{"camera_label", `ALTER TABLE assets ADD COLUMN camera_label TEXT NOT NULL DEFAULT ''`},
	{"lens_model", `ALTER TABLE assets ADD COLUMN lens_model TEXT NOT NULL DEFAULT ''`},
	{"focal_length_mm", `ALTER TABLE assets ADD COLUMN focal_length_mm REAL`},
	{"focal_length_35mm", `ALTER TABLE assets ADD COLUMN focal_length_35mm INTEGER`},
	{"f_number", `ALTER TABLE assets ADD COLUMN f_number REAL`},
	{"iso", `ALTER TABLE assets ADD COLUMN iso INTEGER`},
	{"exposure_time_sec", `ALTER TABLE assets ADD COLUMN exposure_time_sec REAL`},
	{"shutter_speed", `ALTER TABLE assets ADD COLUMN shutter_speed TEXT NOT NULL DEFAULT ''`},
	{"exposure_bias", `ALTER TABLE assets ADD COLUMN exposure_bias REAL`},
	{"exif_version", `ALTER TABLE assets ADD COLUMN exif_version INTEGER NOT NULL DEFAULT 0`},
}

const exifIndexesDDL = `
CREATE INDEX IF NOT EXISTS idx_assets_camera_asc ON assets((camera_label = ''), LOWER(camera_label) ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_camera_desc ON assets(LOWER(camera_label) DESC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_camera_facet ON assets(camera_label) WHERE camera_label != '';
CREATE INDEX IF NOT EXISTS idx_assets_lens_asc ON assets((lens_model = ''), LOWER(lens_model) ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_lens_desc ON assets(LOWER(lens_model) DESC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_lens_facet ON assets(lens_model) WHERE lens_model != '';
CREATE INDEX IF NOT EXISTS idx_assets_focal_asc ON assets((focal_length_mm IS NULL), focal_length_mm ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_focal_desc ON assets(focal_length_mm DESC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_aperture_asc ON assets((f_number IS NULL), f_number ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_aperture_desc ON assets(f_number DESC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_iso_asc ON assets((iso IS NULL), iso ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_iso_desc ON assets(iso DESC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_shutter_asc ON assets((exposure_time_sec IS NULL), exposure_time_sec ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_shutter_desc ON assets(exposure_time_sec DESC, id ASC);
CREATE INDEX IF NOT EXISTS idx_assets_shutter_facet ON assets(exposure_time_sec, shutter_speed) WHERE exposure_time_sec IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_assets_exif_version ON assets(exif_version) WHERE exif_version < 1;
`

// migrateEXIFSchema applies the online EXIF column migration for existing
// index.db databases, hydrates any rows that already carry exif_json without
// touching disk, and creates the covering/composite EXIF indexes.
func migrateEXIFSchema(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(assets)`)
	if err != nil {
		return fmt.Errorf("inspect assets schema: %w", err)
	}
	cols := map[string]bool{}
	for rows.Next() {
		var (
			cid        int
			name, ctyp string
			notnull    int
			dflt       sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctyp, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan assets schema: %w", err)
		}
		cols[name] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	addedAny := false
	for _, m := range exifColumnMigrations {
		if cols[m.name] {
			continue
		}
		if _, err := db.Exec(m.ddl); err != nil {
			return fmt.Errorf("migrate assets.%s: %w", m.name, err)
		}
		addedAny = true
	}

	if _, err := db.Exec(exifIndexesDDL); err != nil {
		return fmt.Errorf("create exif indexes: %w", err)
	}

	// Fast online hydration for rows upgraded from v0.1.12 that already have
	// parsed exif_json in SQLite (zero photo disk I/O). Rows with empty '{}'
	// exif_json stay at exif_version = 0 so background BackfillEXIF probes their
	// headers on disk.
	if addedAny {
		if err := hydrateIndexedEXIFFromJSON(db); err != nil {
			return err
		}
	}
	return nil
}

func hydrateIndexedEXIFFromJSON(db *sql.DB) error {
	rows, err := db.Query(`SELECT id, exif_json FROM assets WHERE exif_version < ? AND exif_json != '' AND exif_json != '{}'`, currentEXIFVersion)
	if err != nil {
		return fmt.Errorf("query legacy exif_json: %w", err)
	}
	type legacyRow struct {
		id   string
		exif indexedEXIF
	}
	var batch []legacyRow
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		ex := extractIndexedEXIFFromJSON(raw)
		if ex.toSummary() != nil {
			batch = append(batch, legacyRow{id: id, exif: ex})
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`
		UPDATE assets SET
			camera_make = ?, camera_model = ?, camera_label = ?, lens_model = ?,
			focal_length_mm = ?, focal_length_35mm = ?, f_number = ?, iso = ?,
			exposure_time_sec = ?, shutter_speed = ?, exposure_bias = ?,
			exif_version = ?
		WHERE id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, r := range batch {
		ex := r.exif
		if _, err := stmt.Exec(
			ex.CameraMake, ex.CameraModel, ex.CameraLabel, ex.LensModel,
			ex.FocalLengthMM, ex.FocalLength35MM, ex.FNumber, ex.ISO,
			ex.ExposureTimeSec, ex.ShutterSpeed, ex.ExposureBias,
			currentEXIFVersion, r.id,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// hasPendingEXIFBackfill reports whether any indexed row lacks current EXIF columns.
func (idx *Index) hasPendingEXIFBackfill(ctx context.Context) (bool, error) {
	var exists int
	err := idx.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM assets WHERE exif_version < ? LIMIT 1)`, currentEXIFVersion).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists != 0, nil
}

// WaitEXIFBackfill blocks until the automatic startup EXIF backfill finishes or
// ctx expires.
func (idx *Index) WaitEXIFBackfill(ctx context.Context) error {
	if idx == nil || idx.backfillDone == nil {
		return nil
	}
	select {
	case <-idx.backfillDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type exifBackfillUpdate struct {
	id          string
	capturedAt  string
	orientation int
	exifJSON    string
	exif        indexedEXIF
}

// BackfillEXIF incrementally populates the indexed EXIF columns for existing
// assets upgraded from an older index.db (exif_version < currentEXIFVersion)
// using header-only reads (zero pixel decoding). It runs in small batches so
// concurrent reads and POST /ops writes are never starved.
func (idx *Index) BackfillEXIF(ctx context.Context) (int, error) {
	type pendingAsset struct {
		id          string
		folderID    string
		relPath     string
		capturedAt  string
		orientation int
		exifJSON    string
	}

	updatedTotal := 0
	for {
		if ctx.Err() != nil {
			return updatedTotal, ctx.Err()
		}
		rows, err := idx.db.QueryContext(ctx, `
			SELECT id, folder_id, rel_path, captured_at, orientation, exif_json
			FROM assets
			WHERE exif_version < ?
			ORDER BY id ASC
			LIMIT ?`, currentEXIFVersion, scanBatchSize)
		if err != nil {
			return updatedTotal, err
		}
		var pending []pendingAsset
		for rows.Next() {
			var p pendingAsset
			if err := rows.Scan(&p.id, &p.folderID, &p.relPath, &p.capturedAt, &p.orientation, &p.exifJSON); err != nil {
				_ = rows.Close()
				return updatedTotal, err
			}
			pending = append(pending, p)
		}
		if err := rows.Close(); err != nil {
			return updatedTotal, err
		}
		if err := rows.Err(); err != nil {
			return updatedTotal, err
		}
		if len(pending) == 0 {
			return updatedTotal, nil
		}

		updates := make([]exifBackfillUpdate, 0, len(pending))
		for _, p := range pending {
			if ctx.Err() != nil {
				return updatedTotal, ctx.Err()
			}
			u := exifBackfillUpdate{
				id:          p.id,
				capturedAt:  p.capturedAt,
				orientation: p.orientation,
				exifJSON:    p.exifJSON,
			}
			folderRoot, ok := idx.FolderByID(p.folderID)
			if ok {
				if abs, err := sidecar.SafeJoinRel(folderRoot, p.relPath); err == nil {
					if _, serr := os.Stat(abs); serr == nil {
						meta := thumb.ProbeEXIF(abs)
						if meta.Orientation >= 1 && meta.Orientation <= 8 {
							u.orientation = meta.Orientation
						}
						if meta.CapturedAt != "" {
							u.capturedAt = meta.CapturedAt
						}
						if len(meta.Fields) > 0 {
							if b, merr := json.Marshal(meta.Fields); merr == nil {
								u.exifJSON = string(b)
							}
							u.exif = extractIndexedEXIF(meta.Fields)
						} else {
							u.exif = extractIndexedEXIFFromJSON(p.exifJSON)
						}
					} else {
						u.exif = extractIndexedEXIFFromJSON(p.exifJSON)
					}
				} else {
					u.exif = extractIndexedEXIFFromJSON(p.exifJSON)
				}
			} else {
				u.exif = extractIndexedEXIFFromJSON(p.exifJSON)
			}
			updates = append(updates, u)
		}

		if err := idx.commitEXIFBackfillBatch(ctx, updates); err != nil {
			return updatedTotal, err
		}
		updatedTotal += len(updates)
	}
}

func (idx *Index) commitEXIFBackfillBatch(ctx context.Context, updates []exifBackfillUpdate) error {
	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		UPDATE assets SET
			captured_at = ?,
			orientation = ?,
			exif_json = ?,
			camera_make = ?,
			camera_model = ?,
			camera_label = ?,
			lens_model = ?,
			focal_length_mm = ?,
			focal_length_35mm = ?,
			f_number = ?,
			iso = ?,
			exposure_time_sec = ?,
			shutter_speed = ?,
			exposure_bias = ?,
			exif_version = ?
		WHERE id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, u := range updates {
		ex := u.exif
		if _, err := stmt.ExecContext(ctx,
			u.capturedAt, u.orientation, u.exifJSON,
			ex.CameraMake, ex.CameraModel, ex.CameraLabel, ex.LensModel,
			ex.FocalLengthMM, ex.FocalLength35MM, ex.FNumber, ex.ISO,
			ex.ExposureTimeSec, ex.ShutterSpeed, ex.ExposureBias,
			currentEXIFVersion, u.id,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Facets returns the distinct indexed EXIF facet values matching f (or across
// the entire library when f is empty, using covering EXIF indexes).
func (idx *Index) Facets(ctx context.Context, f Filter) (*EXIFFacets, error) {
	where, args := buildWhere(f)
	and := func(cond string) string {
		if where == "" {
			return " WHERE " + cond
		}
		return where + " AND " + cond
	}

	out := &EXIFFacets{
		Cameras:       []string{},
		Lenses:        []string{},
		FocalLengths:  []float64{},
		FNumbers:      []float64{},
		ISOs:          []int{},
		ShutterSpeeds: []string{},
	}

	if err := idx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM assets a`+where, args...).Scan(&out.Total); err != nil {
		return nil, err
	}

	// Cameras (uses idx_assets_camera_facet when unfiltered).
	rows, err := idx.db.QueryContext(ctx,
		`SELECT DISTINCT a.camera_label FROM assets a`+and(`a.camera_label != ''`)+` ORDER BY a.camera_label ASC`,
		args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out.Cameras = append(out.Cameras, s)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Lenses (uses idx_assets_lens_facet when unfiltered).
	rows, err = idx.db.QueryContext(ctx,
		`SELECT DISTINCT a.lens_model FROM assets a`+and(`a.lens_model != ''`)+` ORDER BY a.lens_model ASC`,
		args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out.Lenses = append(out.Lenses, s)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Focal lengths (uses idx_assets_focal_desc when unfiltered).
	rows, err = idx.db.QueryContext(ctx,
		`SELECT DISTINCT a.focal_length_mm FROM assets a`+and(`a.focal_length_mm IS NOT NULL`)+` ORDER BY a.focal_length_mm ASC`,
		args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var v float64
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out.FocalLengths = append(out.FocalLengths, v)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Apertures / f-numbers (uses idx_assets_aperture_desc when unfiltered).
	rows, err = idx.db.QueryContext(ctx,
		`SELECT DISTINCT a.f_number FROM assets a`+and(`a.f_number IS NOT NULL`)+` ORDER BY a.f_number ASC`,
		args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var v float64
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out.FNumbers = append(out.FNumbers, v)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// ISOs (uses idx_assets_iso_desc when unfiltered).
	rows, err = idx.db.QueryContext(ctx,
		`SELECT DISTINCT a.iso FROM assets a`+and(`a.iso IS NOT NULL`)+` ORDER BY a.iso ASC`,
		args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out.ISOs = append(out.ISOs, v)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Shutter speeds ordered fastest-to-slowest (uses idx_assets_shutter_facet when unfiltered).
	rows, err = idx.db.QueryContext(ctx,
		`SELECT a.shutter_speed FROM assets a`+and(`a.exposure_time_sec IS NOT NULL AND a.shutter_speed != ''`)+` GROUP BY a.shutter_speed ORDER BY MIN(a.exposure_time_sec) ASC`,
		args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out.ShutterSpeeds = append(out.ShutterSpeeds, s)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, rows.Err()
}
