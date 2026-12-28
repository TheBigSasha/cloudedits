package models

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecommendDefaults(t *testing.T) {
	cases := []struct {
		name        string
		hw          HardwareInfo
		wantTier    Tier
		wantDepth   string
		wantDenoise string
	}{
		{
			name:        "unknown 0 GB",
			hw:          HardwareInfo{VRAMMB: 0, Backend: "unknown"},
			wantTier:    TierCompact,
			wantDepth:   "depth-anything-v2-small",
			wantDenoise: "drunet-gat-small",
		},
		{
			name:        "discrete 4 GB",
			hw:          HardwareInfo{VRAMMB: 4096, Backend: "cuda"},
			wantTier:    TierCompact,
			wantDepth:   "depth-anything-v2-small",
			wantDenoise: "drunet-gat-small",
		},
		{
			name:        "discrete 8 GB",
			hw:          HardwareInfo{VRAMMB: 8192, Backend: "cuda"},
			wantTier:    TierStandard,
			wantDepth:   "depth-anything-v2-base",
			wantDenoise: "drunet-gat-base",
		},
		{
			name:        "discrete 16 GB",
			hw:          HardwareInfo{VRAMMB: 16384, Backend: "cuda"},
			wantTier:    TierLarge,
			wantDepth:   "depth-anything-v2-large",
			wantDenoise: "drunet-gat-large",
		},
		{
			name:        "apple silicon 16 GB unified",
			hw:          HardwareInfo{OS: "darwin", Arch: "arm64", UnifiedMemory: true, SystemRAMMB: 16384, VRAMMB: 12288, Backend: "metal"},
			wantTier:    TierStandard,
			wantDepth:   "depth-anything-v2-base",
			wantDenoise: "drunet-gat-base",
		},
		{
			name:        "apple silicon 32 GB unified",
			hw:          HardwareInfo{OS: "darwin", Arch: "arm64", UnifiedMemory: true, SystemRAMMB: 32768, VRAMMB: 24576, Backend: "metal"},
			wantTier:    TierLarge,
			wantDepth:   "depth-anything-v2-large",
			wantDenoise: "drunet-gat-large",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := RecommendDefaults(tc.hw)
			if rec.Tier != tc.wantTier {
				t.Fatalf("tier = %q, want %q (%s)", rec.Tier, tc.wantTier, rec.Reason)
			}
			if rec.Tasks[TaskDepth] != tc.wantDepth || rec.Tasks[TaskDenoise] != tc.wantDenoise {
				t.Fatalf("tasks = %+v, want depth=%q denoise=%q", rec.Tasks, tc.wantDepth, tc.wantDenoise)
			}
		})
	}
}

func TestDetectHardwareWithHooks(t *testing.T) {
	// Apple Silicon unified memory: 32 GB RAM -> 24 GB effective Metal budget.
	apple := DetectHardwareWithHooks(context.Background(), HardwareHooks{
		GOOS:   "darwin",
		GOARCH: "arm64",
		RunCommand: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "sysctl" && len(args) == 2 && args[1] == "hw.memsize" {
				return []byte("34359738368\n"), nil
			}
			if name == "sysctl" && len(args) == 2 && args[1] == "machdep.cpu.brand_string" {
				return []byte("Apple M3 Max\n"), nil
			}
			return nil, errors.New("not found")
		},
	})
	if !apple.UnifiedMemory || apple.Backend != "metal" || apple.SystemRAMMB != 32768 || apple.EffectiveVRAMMB != 24576 || apple.GPUName != "Apple M3 Max" {
		t.Fatalf("unexpected apple hardware: %+v", apple)
	}

	// NVIDIA discrete GPU (picks highest VRAM line).
	nvidia := DetectHardwareWithHooks(context.Background(), HardwareHooks{
		GOOS:   "linux",
		GOARCH: "amd64",
		RunCommand: func(_ context.Context, name string, _ ...string) ([]byte, error) {
			if name == "nvidia-smi" {
				return []byte("GTX 1060, 6144\nRTX 4090, 24564\n"), nil
			}
			return nil, errors.New("missing")
		},
	})
	if nvidia.Backend != "cuda" || nvidia.GPUName != "RTX 4090" || nvidia.VRAMMB != 24564 {
		t.Fatalf("unexpected nvidia hardware: %+v", nvidia)
	}

	// Linux AMD sysfs VRAM.
	amd := DetectHardwareWithHooks(context.Background(), HardwareHooks{
		GOOS:   "linux",
		GOARCH: "amd64",
		RunCommand: func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("no nvidia-smi")
		},
		Glob: func(string) ([]string, error) {
			return []string{"/sys/class/drm/card0/device/mem_info_vram_total"}, nil
		},
		ReadFile: func(string) ([]byte, error) {
			return []byte("17179869184\n"), nil // 16 GiB
		},
	})
	if amd.Backend != "rocm" || amd.VRAMMB != 16384 {
		t.Fatalf("unexpected amd hardware: %+v", amd)
	}

	// Unknown / error fallback -> VRAMMB 0.
	unknown := DetectHardwareWithHooks(context.Background(), HardwareHooks{
		GOOS:   "linux",
		GOARCH: "amd64",
		RunCommand: func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("boom")
		},
		Glob: func(string) ([]string, error) { return nil, nil },
	})
	if unknown.Backend != "unknown" || unknown.VRAMMB != 0 {
		t.Fatalf("unexpected unknown hardware: %+v", unknown)
	}
}

func TestCatalogIntegrityAndUnpinnedDefaults(t *testing.T) {
	cat := Catalog()
	if len(cat) != 6 {
		t.Fatalf("expected 6 catalog models (3 depth + 3 denoise), got %d", len(cat))
	}
	for _, s := range cat {
		if !IsValidTask(string(s.Task)) {
			t.Fatalf("unexpected task %q", s.Task)
		}
		if s.Backend != BackendLocal {
			t.Fatalf("unexpected backend %q", s.Backend)
		}
		if s.SourceURL != "" || s.SHA256 != "" || s.DownloadPinned {
			t.Fatalf("model %s should be honestly unpinned until verified upstream URLs/hashes are added: %+v", s.ID, s)
		}
	}
}

func TestInstallVerifyRejectTraversalAndRemove(t *testing.T) {
	modelsDir := t.TempDir()
	spec, ok := Lookup("depth-anything-v2-small")
	if !ok {
		t.Fatal("missing depth-anything-v2-small")
	}

	// 1. Unpinned install fails honestly.
	if _, err := Install(context.Background(), spec, InstallOptions{ModelsDir: modelsDir}); !errors.Is(err, ErrDownloadNotConfigured) {
		t.Fatalf("unpinned install err = %v, want ErrDownloadNotConfigured", err)
	}

	payload := []byte("verified-depth-model-bytes")
	sum := sha256.Sum256(payload)
	goodSHA := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(300 * time.Millisecond)
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	// 2. Valid pinned install succeeds atomically and appears in ListInstalled.
	var progressCalls int
	meta, err := Install(context.Background(), spec, InstallOptions{
		ModelsDir: modelsDir,
		SourceOverride: &ModelSource{
			URL:    srv.URL + "/model.onnx",
			SHA256: goodSHA,
		},
		OnProgress: func(InstallProgress) { progressCalls++ },
	})
	if err != nil {
		t.Fatalf("valid install failed: %v", err)
	}
	if meta.SHA256 != goodSHA || meta.Bytes != int64(len(payload)) || progressCalls == 0 {
		t.Fatalf("unexpected install meta=%+v progressCalls=%d", meta, progressCalls)
	}
	installed := ListInstalled(modelsDir)
	if len(installed) != 1 || installed[0].ID != spec.ID {
		t.Fatalf("ListInstalled = %+v", installed)
	}

	// 3. SHA-256 mismatch is rejected and leaves existing install intact.
	badSHA := strings.Repeat("0", 64)
	if _, err := Install(context.Background(), spec, InstallOptions{
		ModelsDir: modelsDir,
		SourceOverride: &ModelSource{
			URL:    srv.URL + "/model.onnx",
			SHA256: badSHA,
		},
	}); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("checksum mismatch err = %v, want ErrChecksumMismatch", err)
	}
	gotBytes, err := os.ReadFile(filepath.Join(modelsDir, "depth", spec.ID, spec.Filename))
	if err != nil || string(gotBytes) != string(payload) {
		t.Fatalf("existing verified model corrupted after mismatch: err=%v bytes=%q", err, string(gotBytes))
	}

	// 4. Context cancellation aborts cleanly.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	otherSpec, _ := Lookup("drunet-gat-small")
	if _, err := Install(ctx, otherSpec, InstallOptions{
		ModelsDir: modelsDir,
		SourceOverride: &ModelSource{
			URL:    srv.URL + "/slow",
			SHA256: goodSHA,
		},
	}); err == nil {
		t.Fatal("expected cancellation error")
	}

	// 5. Path traversal and symlink escapes are rejected.
	badSpec := spec
	badSpec.ID = "../evil"
	if _, err := Remove(modelsDir, badSpec); !errors.Is(err, ErrInvalidModelID) {
		t.Fatalf("traversal remove err = %v, want ErrInvalidModelID", err)
	}
	if _, err := Install(context.Background(), spec, InstallOptions{
		ModelsDir: modelsDir,
		SourceOverride: &ModelSource{
			URL:      srv.URL + "/model.onnx",
			SHA256:   goodSHA,
			Filename: "../escape.onnx",
		},
	}); !errors.Is(err, ErrInvalidFilename) {
		t.Fatalf("traversal filename err = %v, want ErrInvalidFilename", err)
	}

	symlinkBase := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(symlinkBase, "depth"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(symlinkBase, "depth", spec.ID)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := Remove(symlinkBase, spec); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("symlink remove err = %v, want ErrPathTraversal", err)
	}

	// 6. Remove cleanly deletes the installed model.
	removed, err := Remove(modelsDir, spec)
	if err != nil || !removed {
		t.Fatalf("Remove: removed=%v err=%v", removed, err)
	}
	if len(ListInstalled(modelsDir)) != 0 {
		t.Fatalf("expected 0 installed models after remove")
	}
}

func TestLoadManifestFile(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.json")
	sha := strings.Repeat("a", 64)
	if err := os.WriteFile(valid, []byte(`{"models":{"depth-anything-v2-small":{"url":"https://example.invalid/m.onnx","sha256":"`+sha+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := LoadManifestFile(valid)
	if err != nil || m.Models["depth-anything-v2-small"].SHA256 != sha {
		t.Fatalf("LoadManifestFile valid: m=%+v err=%v", m, err)
	}

	invalid := filepath.Join(dir, "invalid.json")
	if err := os.WriteFile(invalid, []byte(`{"models":{"depth-anything-v2-small":{"url":"https://example.invalid/m.onnx","sha256":"not-a-sha"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifestFile(invalid); err == nil {
		t.Fatal("expected invalid sha256 manifest error")
	}
}
