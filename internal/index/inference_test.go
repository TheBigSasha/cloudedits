package index

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

func TestInferenceJobPersistenceAndFiltering(t *testing.T) {
	root := t.TempDir()
	idx, err := Open(filepath.Join(root, "index.db"), "", []config.FolderConfig{
		{ID: "main", Path: root, Label: "Main"},
	}, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()

	ctx := context.Background()
	j1 := InferenceJobRecord{
		JobID:        "inf_depth_1",
		Task:         "depth",
		Status:       "completed",
		Total:        1,
		Completed:    1,
		BytesWritten: 4096,
		OptionsJSON:  `{"model":"depth-v2","format":"png"}`,
		CreatedAt:    "2026-01-01T00:00:01Z",
		FinishedAt:   "2026-01-01T00:00:02Z",
		Items: []InferenceItemRecord{{
			JobID:       "inf_depth_1",
			Index:       0,
			AssetID:     "asset-a",
			Status:      "done",
			ArtifactKey: "depth.png",
			ContentType: "image/png",
			Bytes:       4096,
			ETag:        `"sha256-abc"`,
		}},
	}
	j2 := InferenceJobRecord{
		JobID:        "inf_denoise_2",
		Task:         "denoise",
		Status:       "completed",
		Total:        1,
		Completed:    1,
		BytesWritten: 16384,
		OptionsJSON:  `{"model":"scunet","format":"exr"}`,
		CreatedAt:    "2026-01-01T00:00:03Z",
		FinishedAt:   "2026-01-01T00:00:05Z",
		Items: []InferenceItemRecord{{
			JobID:       "inf_denoise_2",
			Index:       0,
			AssetID:     "asset-b",
			Status:      "done",
			ArtifactKey: "denoised.exr",
			ContentType: "image/x-exr",
			Bytes:       16384,
			ETag:        `"sha256-def"`,
		}},
	}
	if err := idx.SaveInferenceJob(ctx, j1); err != nil {
		t.Fatal(err)
	}
	if err := idx.SaveInferenceJob(ctx, j2); err != nil {
		t.Fatal(err)
	}

	got, err := idx.GetInferenceJob(ctx, "inf_depth_1")
	if err != nil || got.Task != "depth" || len(got.Items) != 1 || got.Items[0].ArtifactKey != "depth.png" {
		t.Fatalf("GetInferenceJob: err=%v got=%+v", err, got)
	}

	all, err := idx.ListInferenceJobs(ctx, "", "", 10)
	if err != nil || len(all) != 2 || all[0].JobID != "inf_denoise_2" {
		t.Fatalf("ListInferenceJobs(all): err=%v len=%d", err, len(all))
	}

	onlyDepth, err := idx.ListInferenceJobs(ctx, "depth", "", 10)
	if err != nil || len(onlyDepth) != 1 || onlyDepth[0].JobID != "inf_depth_1" {
		t.Fatalf("ListInferenceJobs(depth): err=%v got=%+v", err, onlyDepth)
	}

	onlyAssetB, err := idx.ListInferenceJobs(ctx, "", "asset-b", 10)
	if err != nil || len(onlyAssetB) != 1 || onlyAssetB[0].JobID != "inf_denoise_2" {
		t.Fatalf("ListInferenceJobs(asset-b): err=%v got=%+v", err, onlyAssetB)
	}

	none, err := idx.ListInferenceJobs(ctx, "depth", "asset-b", 10)
	if err != nil || len(none) != 0 {
		t.Fatalf("ListInferenceJobs(depth, asset-b): err=%v len=%d", err, len(none))
	}
}
