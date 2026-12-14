package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ExportItemRecord is one persisted item inside a server-side batch export job.
type ExportItemRecord struct {
	JobID      string
	Index      int
	AssetID    string
	VariantID  string
	Status     string
	OutputName string
	Bytes      int64
	Megapixels float64
	Error      string
	CreatedAt  string
}

// ExportJobRecord is one durably persisted server-side batch export job.
type ExportJobRecord struct {
	JobID             string
	Status            string
	Total             int
	Completed         int
	Failed            int
	BytesWritten      int64
	MegapixelsWritten float64
	BytesPerSec       float64
	ImagesPerSec      float64
	MegapixelsPerSec  float64
	OptionsJSON       string
	ExportDir         string
	Error             string
	CreatedAt         string
	StartedAt         string
	FinishedAt        string
	Items             []ExportItemRecord
}

const exportsSchemaDDL = `
CREATE TABLE IF NOT EXISTS export_jobs (
	job_id TEXT PRIMARY KEY,
	status TEXT NOT NULL,
	total INTEGER NOT NULL DEFAULT 0,
	completed INTEGER NOT NULL DEFAULT 0,
	failed INTEGER NOT NULL DEFAULT 0,
	bytes_written INTEGER NOT NULL DEFAULT 0,
	megapixels_written REAL NOT NULL DEFAULT 0,
	bytes_per_sec REAL NOT NULL DEFAULT 0,
	images_per_sec REAL NOT NULL DEFAULT 0,
	megapixels_per_sec REAL NOT NULL DEFAULT 0,
	options_json TEXT NOT NULL DEFAULT '{}',
	export_dir TEXT NOT NULL DEFAULT '',
	error_msg TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	started_at TEXT NOT NULL DEFAULT '',
	finished_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS export_job_items (
	job_id TEXT NOT NULL,
	item_index INTEGER NOT NULL,
	asset_id TEXT NOT NULL,
	variant_id TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	output_name TEXT NOT NULL DEFAULT '',
	bytes INTEGER NOT NULL DEFAULT 0,
	megapixels REAL NOT NULL DEFAULT 0,
	error_msg TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	PRIMARY KEY (job_id, item_index),
	FOREIGN KEY (job_id) REFERENCES export_jobs(job_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_export_jobs_created ON export_jobs(created_at DESC, job_id DESC);
CREATE INDEX IF NOT EXISTS idx_export_items_asset_created ON export_job_items(asset_id, created_at DESC, job_id DESC);
`

func migrateExportsSchema(db *sql.DB) error {
	if _, err := db.Exec(exportsSchemaDDL); err != nil {
		return fmt.Errorf("init export history schema: %w", err)
	}
	return nil
}

// SaveExportJob durably upserts a server-side export job and all of its items
// in a single SQLite WAL transaction.
func (idx *Index) SaveExportJob(ctx context.Context, rec ExportJobRecord) error {
	if strings.TrimSpace(rec.JobID) == "" {
		return fmt.Errorf("export job id is required")
	}
	optsJSON := rec.OptionsJSON
	if strings.TrimSpace(optsJSON) == "" {
		optsJSON = "{}"
	}

	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO export_jobs(
			job_id, status, total, completed, failed, bytes_written,
			megapixels_written, bytes_per_sec, images_per_sec, megapixels_per_sec,
			options_json, export_dir, error_msg, created_at, started_at, finished_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET
			status = excluded.status,
			total = excluded.total,
			completed = excluded.completed,
			failed = excluded.failed,
			bytes_written = excluded.bytes_written,
			megapixels_written = excluded.megapixels_written,
			bytes_per_sec = excluded.bytes_per_sec,
			images_per_sec = excluded.images_per_sec,
			megapixels_per_sec = excluded.megapixels_per_sec,
			options_json = excluded.options_json,
			export_dir = excluded.export_dir,
			error_msg = excluded.error_msg,
			started_at = excluded.started_at,
			finished_at = excluded.finished_at`,
		rec.JobID, rec.Status, rec.Total, rec.Completed, rec.Failed, rec.BytesWritten,
		rec.MegapixelsWritten, rec.BytesPerSec, rec.ImagesPerSec, rec.MegapixelsPerSec,
		optsJSON, rec.ExportDir, rec.Error, rec.CreatedAt, rec.StartedAt, rec.FinishedAt,
	); err != nil {
		return fmt.Errorf("upsert export job %s: %w", rec.JobID, err)
	}

	if len(rec.Items) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO export_job_items(
				job_id, item_index, asset_id, variant_id, status, output_name,
				bytes, megapixels, error_msg, created_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(job_id, item_index) DO UPDATE SET
				asset_id = excluded.asset_id,
				variant_id = excluded.variant_id,
				status = excluded.status,
				output_name = excluded.output_name,
				bytes = excluded.bytes,
				megapixels = excluded.megapixels,
				error_msg = excluded.error_msg`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, it := range rec.Items {
			created := it.CreatedAt
			if created == "" {
				created = rec.CreatedAt
			}
			if _, err := stmt.ExecContext(ctx,
				rec.JobID, it.Index, it.AssetID, it.VariantID, it.Status, it.OutputName,
				it.Bytes, it.Megapixels, it.Error, created,
			); err != nil {
				return fmt.Errorf("upsert export item %s[%d]: %w", rec.JobID, it.Index, err)
			}
		}
	}
	return tx.Commit()
}

const exportJobColumns = `job_id, status, total, completed, failed, bytes_written,
	megapixels_written, bytes_per_sec, images_per_sec, megapixels_per_sec,
	options_json, export_dir, error_msg, created_at, started_at, finished_at`

func scanExportJobRow(scanner interface{ Scan(...any) error }) (ExportJobRecord, error) {
	var r ExportJobRecord
	err := scanner.Scan(
		&r.JobID, &r.Status, &r.Total, &r.Completed, &r.Failed, &r.BytesWritten,
		&r.MegapixelsWritten, &r.BytesPerSec, &r.ImagesPerSec, &r.MegapixelsPerSec,
		&r.OptionsJSON, &r.ExportDir, &r.Error, &r.CreatedAt, &r.StartedAt, &r.FinishedAt,
	)
	return r, err
}

// GetExportJob fetches one persisted export job and its items by jobID.
func (idx *Index) GetExportJob(ctx context.Context, jobID string) (*ExportJobRecord, error) {
	row := idx.db.QueryRowContext(ctx, `SELECT `+exportJobColumns+` FROM export_jobs WHERE job_id = ?`, jobID)
	rec, err := scanExportJobRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	jobs := []ExportJobRecord{rec}
	if err := idx.attachExportItems(ctx, jobs); err != nil {
		return nil, err
	}
	return &jobs[0], nil
}

// ListExportJobs returns persisted export jobs ordered newest-first. When
// assetID is non-empty, only jobs containing an item for assetID are returned
// (backed by idx_export_items_asset_created).
func (idx *Index) ListExportJobs(ctx context.Context, assetID string, limit int) ([]ExportJobRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	assetID = strings.TrimSpace(assetID)
	var jobs []ExportJobRecord

	if assetID == "" {
		rows, err := idx.db.QueryContext(ctx,
			`SELECT `+exportJobColumns+` FROM export_jobs ORDER BY created_at DESC, job_id DESC LIMIT ?`,
			limit)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			rec, err := scanExportJobRow(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			jobs = append(jobs, rec)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		// Walk idx_export_items_asset_created in reverse chronological order and deduplicate job IDs in Go.
		idRows, err := idx.db.QueryContext(ctx,
			`SELECT job_id FROM export_job_items WHERE asset_id = ? ORDER BY created_at DESC, job_id DESC LIMIT ?`,
			assetID, limit*4)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]bool, limit)
		var ids []string
		for idRows.Next() {
			var jid string
			if err := idRows.Scan(&jid); err != nil {
				_ = idRows.Close()
				return nil, err
			}
			if !seen[jid] {
				seen[jid] = true
				ids = append(ids, jid)
				if len(ids) >= limit {
					break
				}
			}
		}
		if err := idRows.Close(); err != nil {
			return nil, err
		}
		if err := idRows.Err(); err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return []ExportJobRecord{}, nil
		}

		placeholders := make([]string, len(ids))
		args := make([]any, len(ids))
		for i, id := range ids {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := idx.db.QueryContext(ctx,
			`SELECT `+exportJobColumns+` FROM export_jobs WHERE job_id IN (`+strings.Join(placeholders, ",")+`)`,
			args...)
		if err != nil {
			return nil, err
		}
		byID := make(map[string]ExportJobRecord, len(ids))
		for rows.Next() {
			rec, err := scanExportJobRow(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			byID[rec.JobID] = rec
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		jobs = make([]ExportJobRecord, 0, len(ids))
		for _, id := range ids {
			if rec, ok := byID[id]; ok {
				jobs = append(jobs, rec)
			}
		}
	}

	if len(jobs) == 0 {
		return []ExportJobRecord{}, nil
	}
	if err := idx.attachExportItems(ctx, jobs); err != nil {
		return nil, err
	}
	return jobs, nil
}

func (idx *Index) attachExportItems(ctx context.Context, jobs []ExportJobRecord) error {
	byID := make(map[string]int, len(jobs))
	placeholders := make([]string, len(jobs))
	args := make([]any, len(jobs))
	for i := range jobs {
		byID[jobs[i].JobID] = i
		jobs[i].Items = []ExportItemRecord{}
		placeholders[i] = "?"
		args[i] = jobs[i].JobID
	}
	rows, err := idx.db.QueryContext(ctx, `
		SELECT job_id, item_index, asset_id, variant_id, status, output_name, bytes, megapixels, error_msg, created_at
		FROM export_job_items
		WHERE job_id IN (`+strings.Join(placeholders, ",")+`)
		ORDER BY job_id ASC, item_index ASC`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var it ExportItemRecord
		if err := rows.Scan(
			&it.JobID, &it.Index, &it.AssetID, &it.VariantID, &it.Status,
			&it.OutputName, &it.Bytes, &it.Megapixels, &it.Error, &it.CreatedAt,
		); err != nil {
			return err
		}
		if pos, ok := byID[it.JobID]; ok {
			jobs[pos].Items = append(jobs[pos].Items, it)
		}
	}
	return rows.Err()
}
