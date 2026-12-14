package index

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

func TestExportHistoryPersistsAcrossReopenAndIsIndexBacked(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	photoDir := t.TempDir()
	folders := []config.FolderConfig{{ID: "p", Path: photoDir, Label: "P"}}

	idx, err := Open(dbPath, "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}

	j1 := ExportJobRecord{
		JobID:             "exp_1",
		Status:            "completed",
		Total:             2,
		Completed:         2,
		BytesWritten:      4096,
		MegapixelsWritten: 48.0,
		BytesPerSec:       8192,
		ImagesPerSec:      4.0,
		MegapixelsPerSec:  96.0,
		OptionsJSON:       `{"format":"jpeg","quality":92,"hdr":"gainmap"}`,
		ExportDir:         "/tmp/exports/exp_1",
		CreatedAt:         "2026-01-01T10:00:00Z",
		StartedAt:         "2026-01-01T10:00:00Z",
		FinishedAt:        "2026-01-01T10:00:01Z",
		Items: []ExportItemRecord{
			{Index: 0, AssetID: "asset_a", Status: "done", OutputName: "a.jpg", Bytes: 2048, Megapixels: 24.0},
			{Index: 1, AssetID: "asset_b", Status: "done", OutputName: "b.jpg", Bytes: 2048, Megapixels: 24.0},
		},
	}
	j2 := ExportJobRecord{
		JobID:             "exp_2",
		Status:            "completed",
		Total:             1,
		Completed:         1,
		BytesWritten:      1024,
		MegapixelsWritten: 12.0,
		ImagesPerSec:      2.0,
		MegapixelsPerSec:  24.0,
		OptionsJSON:       `{"format":"png"}`,
		ExportDir:         "/tmp/exports/exp_2",
		CreatedAt:         "2026-01-02T10:00:00Z",
		StartedAt:         "2026-01-02T10:00:00Z",
		FinishedAt:        "2026-01-02T10:00:01Z",
		Items: []ExportItemRecord{
			{Index: 0, AssetID: "asset_a", VariantID: "v1", Status: "done", OutputName: "a-v1.png", Bytes: 1024, Megapixels: 12.0},
		},
	}
	if err := idx.SaveExportJob(ctx, j1); err != nil {
		t.Fatal(err)
	}
	if err := idx.SaveExportJob(ctx, j2); err != nil {
		t.Fatal(err)
	}

	// Verify EXPLAIN QUERY PLAN for both list and per-asset filter uses our indexes without temp B-trees.
	for _, tc := range []struct {
		name string
		q    string
		args []any
		idx  string
	}{
		{"all exports", `SELECT ` + exportJobColumns + ` FROM export_jobs ORDER BY created_at DESC, job_id DESC LIMIT 100`, nil, "idx_export_jobs_created"},
		{"by assetId", `SELECT job_id FROM export_job_items WHERE asset_id = ? ORDER BY created_at DESC, job_id DESC LIMIT 100`, []any{"asset_a"}, "idx_export_items_asset_created"},
	} {
		rows, err := idx.db.Query(`EXPLAIN QUERY PLAN `+tc.q, tc.args...)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var parts []string
		for rows.Next() {
			var id, parent, nu int
			var detail string
			_ = rows.Scan(&id, &parent, &nu, &detail)
			parts = append(parts, detail)
		}
		_ = rows.Close()
		plan := strings.Join(parts, " | ")
		if !strings.Contains(plan, tc.idx) {
			t.Errorf("%s did not use %s: %s", tc.name, tc.idx, plan)
		}
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s used TEMP B-TREE: %s", tc.name, plan)
		}
	}

	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-open fresh Index instance and verify full persistence across restart.
	idx2, err := Open(dbPath, "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx2.Close() }()

	all, err := idx2.ListExportJobs(ctx, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].JobID != "exp_2" || all[1].JobID != "exp_1" {
		t.Fatalf("ListExportJobs all = %+v", all)
	}
	if all[1].ImagesPerSec != 4.0 || all[1].MegapixelsPerSec != 96.0 || len(all[1].Items) != 2 {
		t.Fatalf("exp_1 restored fields mismatch: %+v", all[1])
	}

	forA, err := idx2.ListExportJobs(ctx, "asset_a", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(forA) != 2 || forA[0].JobID != "exp_2" || forA[1].JobID != "exp_1" {
		t.Fatalf("ListExportJobs(asset_a) = %+v", forA)
	}

	forB, err := idx2.ListExportJobs(ctx, "asset_b", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(forB) != 1 || forB[0].JobID != "exp_1" {
		t.Fatalf("ListExportJobs(asset_b) = %+v", forB)
	}
}
