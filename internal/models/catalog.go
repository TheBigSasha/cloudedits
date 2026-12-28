package models

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Task identifies a supported local inference task.
// The config seam keeps tasks and backends extensible for future providers
// without shipping unused stubs.
type Task string

const (
	// TaskDepth generates per-photo depth maps.
	TaskDepth Task = "depth"
	// TaskDenoise performs full-resolution neural denoising.
	TaskDenoise Task = "denoise"
)

// Backend identifies how a model task executes.
type Backend string

const (
	// BackendLocal runs models managed locally under <dataDir>/models/.
	BackendLocal Backend = "local"
)

// ValidTasks lists supported inference tasks in display order.
var ValidTasks = []Task{TaskDepth, TaskDenoise}

var modelIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ModelSpec defines a catalog entry for an optional local model.
// SourceURL and SHA256 are left empty when upstream weights are not yet pinned;
// installations require a pinned URL and SHA-256 digest (either in the catalog
// or supplied explicitly via a local manifest) and never skip verification.
type ModelSpec struct {
	ID             string  `json:"id"`
	Task           Task    `json:"task"`
	Tier           Tier    `json:"tier"`
	Name           string  `json:"name"`
	Format         string  `json:"format"`
	ApproxSizeMB   int     `json:"approxSizeMb"`
	MinVRAMMB      int     `json:"minVramMb"`
	Backend        Backend `json:"backend"`
	Filename       string  `json:"filename"`
	SourceURL      string  `json:"-"`
	SHA256         string  `json:"sha256,omitempty"`
	DownloadPinned bool    `json:"downloadPinned"`
	Description    string  `json:"description,omitempty"`
}

// builtinCatalog lists the supported Depth and Denoise model tiers.
// Upstream weight URLs and SHA-256 checksums are intentionally unpinned here
// until verified release mirrors are published.
var builtinCatalog = []ModelSpec{
	{
		ID:           "depth-anything-v2-small",
		Task:         TaskDepth,
		Tier:         TierCompact,
		Name:         "Depth Anything V2 Small",
		Format:       "onnx",
		ApproxSizeMB: 100,
		MinVRAMMB:    0,
		Backend:      BackendLocal,
		Filename:     "model.onnx",
		Description:  "Fastest depth estimation for low-VRAM or CPU hosts.",
	},
	{
		ID:           "depth-anything-v2-base",
		Task:         TaskDepth,
		Tier:         TierStandard,
		Name:         "Depth Anything V2 Base",
		Format:       "onnx",
		ApproxSizeMB: 390,
		MinVRAMMB:    6 * 1024,
		Backend:      BackendLocal,
		Filename:     "model.onnx",
		Description:  "Balanced quality and memory for 6+ GB VRAM or 16 GB unified RAM.",
	},
	{
		ID:           "depth-anything-v2-large",
		Task:         TaskDepth,
		Tier:         TierLarge,
		Name:         "Depth Anything V2 Large",
		Format:       "onnx",
		ApproxSizeMB: 1340,
		MinVRAMMB:    12 * 1024,
		Backend:      BackendLocal,
		Filename:     "model.onnx",
		Description:  "Highest-detail depth estimation for 12+ GB VRAM or 24+ GB unified RAM.",
	},
	{
		ID:           "drunet-gat-small",
		Task:         TaskDenoise,
		Tier:         TierCompact,
		Name:         "DRUNet GAT Small",
		Format:       "onnx",
		ApproxSizeMB: 65,
		MinVRAMMB:    0,
		Backend:      BackendLocal,
		Filename:     "model.onnx",
		Description:  "Lightweight full-resolution denoise for low-VRAM or CPU hosts.",
	},
	{
		ID:           "drunet-gat-base",
		Task:         TaskDenoise,
		Tier:         TierStandard,
		Name:         "DRUNet GAT Base",
		Format:       "onnx",
		ApproxSizeMB: 130,
		MinVRAMMB:    6 * 1024,
		Backend:      BackendLocal,
		Filename:     "model.onnx",
		Description:  "Balanced full-resolution denoise for 6+ GB VRAM or 16 GB unified RAM.",
	},
	{
		ID:           "drunet-gat-large",
		Task:         TaskDenoise,
		Tier:         TierLarge,
		Name:         "DRUNet GAT Large",
		Format:       "onnx",
		ApproxSizeMB: 260,
		MinVRAMMB:    12 * 1024,
		Backend:      BackendLocal,
		Filename:     "model.onnx",
		Description:  "Maximum-detail full-resolution denoise for 12+ GB VRAM or 24+ GB unified RAM.",
	},
}

// Catalog returns a copy of the built-in Depth and Denoise model catalog.
func Catalog() []ModelSpec {
	out := make([]ModelSpec, len(builtinCatalog))
	for i, s := range builtinCatalog {
		s.DownloadPinned = isPinnedSource(s.SourceURL, s.SHA256)
		out[i] = s
	}
	return out
}

// Lookup finds a model spec by exact ID.
func Lookup(id string) (ModelSpec, bool) {
	id = strings.TrimSpace(id)
	for _, s := range builtinCatalog {
		if s.ID == id {
			s.DownloadPinned = isPinnedSource(s.SourceURL, s.SHA256)
			return s, true
		}
	}
	return ModelSpec{}, false
}

// ModelsForTask returns all catalog entries for task.
func ModelsForTask(task Task) []ModelSpec {
	var out []ModelSpec
	for _, s := range builtinCatalog {
		if s.Task == task {
			s.DownloadPinned = isPinnedSource(s.SourceURL, s.SHA256)
			out = append(out, s)
		}
	}
	return out
}

// ModelsForTier returns the default model ID for each supported task at tier.
func ModelsForTier(tier Tier) map[Task]string {
	out := make(map[Task]string, len(ValidTasks))
	for _, s := range builtinCatalog {
		if s.Tier == tier {
			out[s.Task] = s.ID
		}
	}
	return out
}

// IsValidTask reports whether task is a supported inference task.
func IsValidTask(task string) bool {
	switch Task(strings.TrimSpace(task)) {
	case TaskDepth, TaskDenoise:
		return true
	default:
		return false
	}
}

// IsValidID reports whether id is a safe single-segment model identifier.
func IsValidID(id string) bool {
	if !modelIDPattern.MatchString(id) {
		return false
	}
	return !strings.Contains(id, "..")
}

// ValidateSelection checks that task is supported and modelID belongs to task.
func ValidateSelection(task, modelID string) (ModelSpec, error) {
	t := strings.TrimSpace(task)
	if !IsValidTask(t) {
		return ModelSpec{}, fmt.Errorf("unsupported model task %q", t)
	}
	id := strings.TrimSpace(modelID)
	if !IsValidID(id) {
		return ModelSpec{}, ErrInvalidModelID
	}
	spec, ok := Lookup(id)
	if !ok {
		return ModelSpec{}, fmt.Errorf("unknown model %q", id)
	}
	if spec.Task != Task(t) {
		return ModelSpec{}, fmt.Errorf("model %q is for task %q, not %q", id, spec.Task, t)
	}
	return spec, nil
}

// NormalizeBackend validates or defaults a backend name.
func NormalizeBackend(raw string) (Backend, error) {
	b := strings.ToLower(strings.TrimSpace(raw))
	if b == "" || b == string(BackendLocal) {
		return BackendLocal, nil
	}
	return "", fmt.Errorf("unsupported backend %q (supported: local)", b)
}

func isPinnedSource(rawURL, sha string) bool {
	return strings.TrimSpace(rawURL) != "" && sha256HexPattern.MatchString(strings.ToLower(strings.TrimSpace(sha)))
}

// Errors returned by catalog and installer validation.
var (
	ErrInvalidModelID        = errors.New("invalid model id")
	ErrInvalidFilename       = errors.New("invalid model filename")
	ErrPathTraversal         = errors.New("model path escapes models directory")
	ErrDownloadNotConfigured = errors.New("download-not-configured: upstream model URL and SHA-256 checksum are not pinned")
	ErrChecksumMismatch      = errors.New("checksum-mismatch: downloaded file SHA-256 did not match expected digest")
)
