package models

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	defaultMaxModelBytes = 16 * 1024 * 1024 * 1024 // 16 GiB safety cap
	modelMetaFilename    = ".model.json"
)

var sha256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ModelSource describes a pinned download source and expected SHA-256 digest.
type ModelSource struct {
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
	Filename string `json:"filename,omitempty"`
}

// Manifest maps model IDs to pinned download sources for offline/operator installs.
type Manifest struct {
	Models map[string]ModelSource `json:"models"`
}

// InstalledModel describes one verified model present in the local models directory.
// It intentionally omits absolute host paths so it is safe to return via APIs.
type InstalledModel struct {
	ID          string  `json:"id"`
	Task        Task    `json:"task"`
	Backend     Backend `json:"backend"`
	Filename    string  `json:"filename"`
	SHA256      string  `json:"sha256,omitempty"`
	Bytes       int64   `json:"bytes"`
	InstalledAt string  `json:"installedAt,omitempty"`
}

// InstallProgress reports streaming download progress.
type InstallProgress struct {
	ModelID         string `json:"modelId"`
	BytesDownloaded int64  `json:"bytesDownloaded"`
	TotalBytes      int64  `json:"totalBytes,omitempty"`
}

// InstallOptions configures a single model installation.
type InstallOptions struct {
	ModelsDir      string
	HTTPClient     *http.Client
	SourceOverride *ModelSource
	MaxBytes       int64
	OnProgress     func(InstallProgress)
}

// ResolveModelsDir returns configured if non-empty, otherwise <dataDir>/models.
func ResolveModelsDir(dataDir, configured string) string {
	if c := strings.TrimSpace(configured); c != "" {
		return c
	}
	return filepath.Join(dataDir, "models")
}

// LoadManifestFile reads and validates an operator-supplied pinned model manifest.
func LoadManifestFile(path string) (Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("parse model manifest: %w", err)
	}
	for id, src := range m.Models {
		if !IsValidID(id) {
			return Manifest{}, fmt.Errorf("%w: %q", ErrInvalidModelID, id)
		}
		if strings.TrimSpace(src.URL) == "" {
			return Manifest{}, fmt.Errorf("manifest model %q missing url", id)
		}
		digest := strings.ToLower(strings.TrimSpace(src.SHA256))
		if !sha256HexPattern.MatchString(digest) {
			return Manifest{}, fmt.Errorf("manifest model %q has invalid sha256", id)
		}
		src.SHA256 = digest
		if src.Filename != "" && !isSafeFilename(src.Filename) {
			return Manifest{}, fmt.Errorf("%w: %q", ErrInvalidFilename, src.Filename)
		}
		m.Models[id] = src
	}
	return m, nil
}

func isSafeFilename(name string) bool {
	if name == "" || name == "." || name == ".." || name == modelMetaFilename {
		return false
	}
	if strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return false
	}
	return !strings.ContainsRune(name, 0)
}

func modelDirPath(modelsDir string, task Task, id string) (string, error) {
	if strings.TrimSpace(modelsDir) == "" {
		return "", errors.New("models directory is required")
	}
	if !IsValidTask(string(task)) {
		return "", fmt.Errorf("unsupported model task %q", task)
	}
	if !IsValidID(id) {
		return "", ErrInvalidModelID
	}
	absBase, err := filepath.Abs(modelsDir)
	if err != nil {
		return "", err
	}
	cleanBase := filepath.Clean(absBase)
	target := filepath.Clean(filepath.Join(cleanBase, string(task), id))
	rel, err := filepath.Rel(cleanBase, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", ErrPathTraversal
	}
	// Refuse symlink escapes along <modelsDir>/<task>/<id>.
	for _, p := range []string{cleanBase, filepath.Join(cleanBase, string(task)), target} {
		if info, lErr := os.Lstat(p); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", ErrPathTraversal
		}
	}
	return target, nil
}

// Install atomically downloads and SHA-256 verifies a model into
// <modelsDir>/<task>/<modelId>/.
func Install(ctx context.Context, spec ModelSpec, opts InstallOptions) (InstalledModel, error) {
	if !IsValidTask(string(spec.Task)) {
		return InstalledModel{}, fmt.Errorf("unsupported model task %q", spec.Task)
	}
	if !IsValidID(spec.ID) {
		return InstalledModel{}, ErrInvalidModelID
	}
	srcURL := strings.TrimSpace(spec.SourceURL)
	wantSHA := strings.ToLower(strings.TrimSpace(spec.SHA256))
	filename := strings.TrimSpace(spec.Filename)
	if opts.SourceOverride != nil {
		srcURL = strings.TrimSpace(opts.SourceOverride.URL)
		wantSHA = strings.ToLower(strings.TrimSpace(opts.SourceOverride.SHA256))
		if f := strings.TrimSpace(opts.SourceOverride.Filename); f != "" {
			filename = f
		}
	}
	if filename == "" {
		filename = "model.onnx"
	}
	if !isSafeFilename(filename) {
		return InstalledModel{}, ErrInvalidFilename
	}
	if !isPinnedSource(srcURL, wantSHA) {
		return InstalledModel{}, fmt.Errorf("%w: %s", ErrDownloadNotConfigured, spec.ID)
	}

	targetDir, err := modelDirPath(opts.ModelsDir, spec.Task, spec.ID)
	if err != nil {
		return InstalledModel{}, err
	}
	absBase, err := filepath.Abs(opts.ModelsDir)
	if err != nil {
		return InstalledModel{}, err
	}
	tmpRoot := filepath.Join(filepath.Clean(absBase), ".tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		return InstalledModel{}, err
	}
	if info, lErr := os.Lstat(tmpRoot); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return InstalledModel{}, ErrPathTraversal
	}

	stageDir := filepath.Join(tmpRoot, spec.ID+"-"+randomHex(6))
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return InstalledModel{}, err
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxModelBytes
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srcURL, nil)
	if err != nil {
		return InstalledModel{}, fmt.Errorf("build download request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return InstalledModel{}, fmt.Errorf("download model %s: %w", spec.ID, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return InstalledModel{}, fmt.Errorf("download model %s: HTTP %d", spec.ID, resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return InstalledModel{}, fmt.Errorf("model %s exceeds maximum allowed size (%d bytes)", spec.ID, maxBytes)
	}

	stagedFile := filepath.Join(stageDir, filename)
	f, err := os.OpenFile(stagedFile, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return InstalledModel{}, err
	}

	h := sha256.New()
	var written int64
	buf := make([]byte, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return InstalledModel{}, err
		}
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxBytes {
				_ = f.Close()
				return InstalledModel{}, fmt.Errorf("model %s exceeds maximum allowed size (%d bytes)", spec.ID, maxBytes)
			}
			if _, wErr := f.Write(buf[:n]); wErr != nil {
				_ = f.Close()
				return InstalledModel{}, wErr
			}
			_, _ = h.Write(buf[:n])
			if opts.OnProgress != nil {
				opts.OnProgress(InstallProgress{
					ModelID:         spec.ID,
					BytesDownloaded: written,
					TotalBytes:      max(resp.ContentLength, 0),
				})
			}
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			_ = f.Close()
			return InstalledModel{}, rErr
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return InstalledModel{}, err
	}
	if err := f.Close(); err != nil {
		return InstalledModel{}, err
	}

	gotSHA := hex.EncodeToString(h.Sum(nil))
	if gotSHA != wantSHA {
		return InstalledModel{}, fmt.Errorf("%w: got %s, want %s", ErrChecksumMismatch, gotSHA, wantSHA)
	}

	meta := InstalledModel{
		ID:          spec.ID,
		Task:        spec.Task,
		Backend:     BackendLocal,
		Filename:    filename,
		SHA256:      gotSHA,
		Bytes:       written,
		InstalledAt: time.Now().UTC().Format(time.RFC3339),
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return InstalledModel{}, err
	}
	metaBytes = append(metaBytes, '\n')
	if err := os.WriteFile(filepath.Join(stageDir, modelMetaFilename), metaBytes, 0o600); err != nil {
		return InstalledModel{}, err
	}

	taskDir := filepath.Dir(targetDir)
	if err := os.MkdirAll(taskDir, 0o700); err != nil {
		return InstalledModel{}, err
	}
	if info, lErr := os.Lstat(taskDir); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return InstalledModel{}, ErrPathTraversal
	}

	// Atomically swap into place using a backup dir so an existing verified
	// install is preserved if the rename fails.
	backupDir := ""
	if _, statErr := os.Lstat(targetDir); statErr == nil {
		backupDir = filepath.Join(tmpRoot, spec.ID+"-bak-"+randomHex(6))
		if err := os.Rename(targetDir, backupDir); err != nil {
			return InstalledModel{}, err
		}
	}
	if err := os.Rename(stageDir, targetDir); err != nil {
		if backupDir != "" {
			_ = os.Rename(backupDir, targetDir)
		}
		return InstalledModel{}, err
	}
	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}
	return meta, nil
}

// Remove safely deletes an installed model directory under modelsDir.
func Remove(modelsDir string, spec ModelSpec) (bool, error) {
	targetDir, err := modelDirPath(modelsDir, spec.Task, spec.ID)
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(targetDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, ErrPathTraversal
	}
	if err := os.RemoveAll(targetDir); err != nil {
		return false, err
	}
	return true, nil
}

// ListInstalled inspects <modelsDir>/<task>/<modelId>/ and returns all verified
// installed models in deterministic order.
func ListInstalled(modelsDir string) []InstalledModel {
	if strings.TrimSpace(modelsDir) == "" {
		return nil
	}
	var out []InstalledModel
	for _, task := range ValidTasks {
		taskDir := filepath.Join(modelsDir, string(task))
		info, err := os.Lstat(taskDir)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		entries, err := os.ReadDir(taskDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || !IsValidID(e.Name()) {
				continue
			}
			dir := filepath.Join(taskDir, e.Name())
			dInfo, err := os.Lstat(dir)
			if err != nil || dInfo.Mode()&os.ModeSymlink != 0 || !dInfo.IsDir() {
				continue
			}
			metaPath := filepath.Join(dir, modelMetaFilename)
			raw, err := os.ReadFile(metaPath)
			if err != nil {
				continue
			}
			var m InstalledModel
			if err := json.Unmarshal(raw, &m); err != nil {
				continue
			}
			if m.ID != e.Name() || m.Task != task || !isSafeFilename(m.Filename) {
				continue
			}
			weightInfo, err := os.Lstat(filepath.Join(dir, m.Filename))
			if err != nil || weightInfo.Mode()&os.ModeSymlink != 0 || !weightInfo.Mode().IsRegular() {
				continue
			}
			m.Bytes = weightInfo.Size()
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Task != out[j].Task {
			return out[i].Task < out[j].Task
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
