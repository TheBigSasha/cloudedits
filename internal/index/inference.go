package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
)

// InferenceItemRecord is one persisted item inside a cloud inference job
// (depth estimation or neural denoise).
type InferenceItemRecord struct {
	JobID       string
	Index       int
	AssetID     string
	Status      string
	ArtifactKey string
	ContentType string
	Bytes       int64
	ETag        string
	Megapixels  float64
	Error       string
	CreatedAt   string
}

// InferenceJobRecord is one durably persisted cloud inference job.
type InferenceJobRecord struct {
	JobID             string
	Task              string // "depth" | "denoise"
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
	Error             string
	CreatedAt         string
	StartedAt         string
	FinishedAt        string
	Items             []InferenceItemRecord
}

const inferenceSchemaDDL = `
CREATE TABLE IF NOT EXISTS inference_jobs (
	job_id TEXT PRIMARY KEY,
	task TEXT NOT NULL,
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
	error_msg TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	started_at TEXT NOT NULL DEFAULT '',
	finished_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS inference_job_items (
	job_id TEXT NOT NULL,
	item_index INTEGER NOT NULL,
	asset_id TEXT NOT NULL,
	status TEXT NOT NULL,
	artifact_key TEXT NOT NULL DEFAULT '',
	content_type TEXT NOT NULL DEFAULT '',
	bytes INTEGER NOT NULL DEFAULT 0,
	etag TEXT NOT NULL DEFAULT '',
	megapixels REAL NOT NULL DEFAULT 0,
	error_msg TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	PRIMARY KEY (job_id, item_index),
	FOREIGN KEY (job_id) REFERENCES inference_jobs(job_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_inference_jobs_created ON inference_jobs(created_at DESC, job_id DESC);
CREATE INDEX IF NOT EXISTS idx_inference_jobs_task_created ON inference_jobs(task, created_at DESC, job_id DESC);
CREATE INDEX IF NOT EXISTS idx_inference_items_asset_created ON inference_job_items(asset_id, created_at DESC, job_id DESC);
`

func migrateInferenceSchema(db *sql.DB) error {
	if _, err := db.Exec(inferenceSchemaDDL); err != nil {
		return fmt.Errorf("init inference history schema: %w", err)
	}
	return nil
}

// SaveInferenceJob durably upserts a cloud inference job and its items in a
// single SQLite WAL transaction.
func (idx *Index) SaveInferenceJob(ctx context.Context, rec InferenceJobRecord) error {
	if strings.TrimSpace(rec.JobID) == "" {
		return fmt.Errorf("inference job id is required")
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
		INSERT INTO inference_jobs(
			job_id, task, status, total, completed, failed, bytes_written,
			megapixels_written, bytes_per_sec, images_per_sec, megapixels_per_sec,
			options_json, error_msg, created_at, started_at, finished_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET
			task = excluded.task,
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
			error_msg = excluded.error_msg,
			started_at = excluded.started_at,
			finished_at = excluded.finished_at`,
		rec.JobID, rec.Task, rec.Status, rec.Total, rec.Completed, rec.Failed, rec.BytesWritten,
		rec.MegapixelsWritten, rec.BytesPerSec, rec.ImagesPerSec, rec.MegapixelsPerSec,
		optsJSON, rec.Error, rec.CreatedAt, rec.StartedAt, rec.FinishedAt,
	); err != nil {
		return fmt.Errorf("upsert inference job %s: %w", rec.JobID, err)
	}

	if len(rec.Items) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO inference_job_items(
				job_id, item_index, asset_id, status, artifact_key, content_type,
				bytes, etag, megapixels, error_msg, created_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(job_id, item_index) DO UPDATE SET
				asset_id = excluded.asset_id,
				status = excluded.status,
				artifact_key = excluded.artifact_key,
				content_type = excluded.content_type,
				bytes = excluded.bytes,
				etag = excluded.etag,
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
				rec.JobID, it.Index, it.AssetID, it.Status, it.ArtifactKey, it.ContentType,
				it.Bytes, it.ETag, it.Megapixels, it.Error, created,
			); err != nil {
				return fmt.Errorf("upsert inference item %s[%d]: %w", rec.JobID, it.Index, err)
			}
		}
	}
	return tx.Commit()
}

const inferenceJobColumns = `job_id, task, status, total, completed, failed, bytes_written,
	megapixels_written, bytes_per_sec, images_per_sec, megapixels_per_sec,
	options_json, error_msg, created_at, started_at, finished_at`

func scanInferenceJobRow(scanner interface{ Scan(...any) error }) (InferenceJobRecord, error) {
	var r InferenceJobRecord
	err := scanner.Scan(
		&r.JobID, &r.Task, &r.Status, &r.Total, &r.Completed, &r.Failed, &r.BytesWritten,
		&r.MegapixelsWritten, &r.BytesPerSec, &r.ImagesPerSec, &r.MegapixelsPerSec,
		&r.OptionsJSON, &r.Error, &r.CreatedAt, &r.StartedAt, &r.FinishedAt,
	)
	return r, err
}

// GetInferenceJob fetches one persisted inference job and its items by jobID.
func (idx *Index) GetInferenceJob(ctx context.Context, jobID string) (*InferenceJobRecord, error) {
	row := idx.db.QueryRowContext(ctx, `SELECT `+inferenceJobColumns+` FROM inference_jobs WHERE job_id = ?`, jobID)
	rec, err := scanInferenceJobRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	jobs := []InferenceJobRecord{rec}
	if err := idx.attachInferenceItems(ctx, jobs); err != nil {
		return nil, err
	}
	return &jobs[0], nil
}

// ListInferenceJobs returns persisted inference jobs ordered newest-first,
// optionally filtered by task ("depth" | "denoise") and/or assetID.
func (idx *Index) ListInferenceJobs(ctx context.Context, task, assetID string, limit int) ([]InferenceJobRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	task = strings.TrimSpace(task)
	assetID = strings.TrimSpace(assetID)
	var jobs []InferenceJobRecord

	if assetID == "" {
		var (
			rows *sql.Rows
			err  error
		)
		if task != "" {
			rows, err = idx.db.QueryContext(ctx,
				`SELECT `+inferenceJobColumns+` FROM inference_jobs WHERE task = ? ORDER BY created_at DESC, job_id DESC LIMIT ?`,
				task, limit)
		} else {
			rows, err = idx.db.QueryContext(ctx,
				`SELECT `+inferenceJobColumns+` FROM inference_jobs ORDER BY created_at DESC, job_id DESC LIMIT ?`,
				limit)
		}
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			rec, err := scanInferenceJobRow(rows)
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
		idRows, err := idx.db.QueryContext(ctx,
			`SELECT job_id FROM inference_job_items WHERE asset_id = ? ORDER BY created_at DESC, job_id DESC LIMIT ?`,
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
				if len(ids) >= limit*2 {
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
			return []InferenceJobRecord{}, nil
		}

		placeholders := make([]string, len(ids))
		args := make([]any, len(ids))
		for i, id := range ids {
			placeholders[i] = "?"
			args[i] = id
		}
		query := `SELECT ` + inferenceJobColumns + ` FROM inference_jobs WHERE job_id IN (` + strings.Join(placeholders, ",") + `)`
		if task != "" {
			query += ` AND task = ?`
			args = append(args, task)
		}
		rows, err := idx.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		byID := make(map[string]InferenceJobRecord, len(ids))
		for rows.Next() {
			rec, err := scanInferenceJobRow(rows)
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
		jobs = make([]InferenceJobRecord, 0, len(ids))
		for _, id := range ids {
			if rec, ok := byID[id]; ok {
				jobs = append(jobs, rec)
				if len(jobs) >= limit {
					break
				}
			}
		}
	}

	if len(jobs) == 0 {
		return []InferenceJobRecord{}, nil
	}
	if err := idx.attachInferenceItems(ctx, jobs); err != nil {
		return nil, err
	}
	return jobs, nil
}

func (idx *Index) attachInferenceItems(ctx context.Context, jobs []InferenceJobRecord) error {
	byID := make(map[string]int, len(jobs))
	placeholders := make([]string, len(jobs))
	args := make([]any, len(jobs))
	for i := range jobs {
		byID[jobs[i].JobID] = i
		jobs[i].Items = []InferenceItemRecord{}
		placeholders[i] = "?"
		args[i] = jobs[i].JobID
	}
	rows, err := idx.db.QueryContext(ctx, `
		SELECT job_id, item_index, asset_id, status, artifact_key, content_type, bytes, etag, megapixels, error_msg, created_at
		FROM inference_job_items
		WHERE job_id IN (`+strings.Join(placeholders, ",")+`)
		ORDER BY job_id ASC, item_index ASC`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var it InferenceItemRecord
		if err := rows.Scan(
			&it.JobID, &it.Index, &it.AssetID, &it.Status, &it.ArtifactKey, &it.ContentType,
			&it.Bytes, &it.ETag, &it.Megapixels, &it.Error, &it.CreatedAt,
		); err != nil {
			return err
		}
		if pos, ok := byID[it.JobID]; ok {
			jobs[pos].Items = append(jobs[pos].Items, it)
		}
	}
	return rows.Err()
}
