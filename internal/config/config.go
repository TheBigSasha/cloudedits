// Package config manages persistent cloudedits configuration, platform data
// directory defaults, and Docker Compose bundle generation.
package config

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/thebigsasha/cloudedits/internal/auth"
)

// FolderConfig defines one configured photo root folder.
type FolderConfig struct {
	ID    string `json:"id"`
	Path  string `json:"path"`
	Label string `json:"label"`
}

// Config is persisted in <dataDir>/config.json.
type Config struct {
	LibraryID   string `json:"libraryId"`
	LibraryName string `json:"libraryName"`
	Hostname    string `json:"hostname"`
	DataDir     string `json:"dataDir"`
	SidecarDir  string `json:"sidecarDir,omitempty"`
	AuthMode    string `json:"authMode"` // "tailnet" | "token" | "loopback"
	BearerToken string `json:"bearerToken,omitempty"`
	// AuthProvider selects the library access provider ("none", "pin", or
	// the reserved "oidc"). Empty derives it from PinHash; see docs/AUTH.md.
	AuthProvider string `json:"authProvider,omitempty"`
	// PinHash stores a salted PBKDF2-HMAC-SHA256 digest of an optional 4-6
	// digit library PIN required on POST /auth/session before clients can open
	// the library. Never stores the plaintext PIN.
	PinHash string `json:"pinHash,omitempty"`
	// OIDC is the reserved OpenID Connect provider configuration.
	OIDC       *auth.OIDCConfig `json:"oidc,omitempty"`
	ListenAddr string           `json:"listenAddr,omitempty"`
	// PublicURL and TailscaleIP are the tailnet address of the enrolled node,
	// recorded when it last came up so commands that do not start the node
	// (qr, status, the setup wizard) can show where the library is reachable.
	PublicURL   string `json:"publicUrl,omitempty"`
	TailscaleIP string `json:"tailscaleIp,omitempty"`
	// OwnerUserID pins the Tailscale UserID authorized as the library owner.
	// Recorded automatically when enrolling a user-owned node (never a tagged
	// node), or supplied explicitly via --owner-user-id / CLOUDEDITS_OWNER_USER_ID.
	OwnerUserID int64          `json:"ownerUserId,omitempty"`
	OwnerLogin  string         `json:"ownerLogin,omitempty"`
	Folders     []FolderConfig `json:"folders"`
	// AllowedOrigins lists extra browser origins allowed to call the API.
	AllowedOrigins []string `json:"allowedOrigins,omitempty"`
	// ImportDir is the optional destination for tethered and remote uploads
	// (POST /imports). It is the only place the server creates media files;
	// it never overwrites, renames, or removes existing ones. Empty disables
	// uploads with an actionable error. SetImportDir also shares it as a
	// library folder so imported photos are indexed.
	ImportDir string `json:"importDir,omitempty"`
	// ExportDir is the optional destination for server-side batch exports.
	// Empty means <sidecar root of the first folder>/exports, i.e.
	// <folder>/.hdrtoys/exports by default.
	ExportDir string `json:"exportDir,omitempty"`
	// ExportCommand is the external renderer argv for server-side batch
	// export (see docs/EXPORT_RUNNER.md). Empty disables server export.
	ExportCommand []string `json:"exportCommand,omitempty"`
	// InferenceCommand is the external CLI runner argv for cloud depth and
	// denoise inference jobs (see docs/INFERENCE_RUNNER.md). Empty disables
	// dedicated inference unless ExportCommand advertises inference in --probe.
	InferenceCommand []string `json:"inferenceCommand,omitempty"`
	// CombineCommand is the external CLI runner argv for server-side
	// multi-image combine and stitch jobs. Empty disables dedicated combine
	// unless ExportCommand advertises combine in --probe.
	CombineCommand []string `json:"combineCommand,omitempty"`
	// Models stores optional local AI model directory and per-task selections
	// (depth, denoise) using an extensible tasks/backend shape.
	Models *ModelsConfig `json:"models,omitempty"`
	// AutoUpdate controls whether `cloudedits serve` automatically checks for
	// and applies signed/verified GitHub Releases in the background while
	// preserving all local state. Nil defaults to true.
	AutoUpdate *bool `json:"autoUpdate,omitempty"`
}

// TaskModelConfig defines the selected model and backend for one inference task.
type TaskModelConfig struct {
	Model   string `json:"model,omitempty"`
	Backend string `json:"backend,omitempty"`
}

// ModelsConfig configures optional local model storage and per-task defaults.
type ModelsConfig struct {
	ModelsDir string                     `json:"modelsDir,omitempty"`
	Tasks     map[string]TaskModelConfig `json:"tasks,omitempty"`
}

// EffectiveModelsDir returns the configured models directory or <dataDir>/models.
func (c *Config) EffectiveModelsDir() string {
	if c != nil && c.Models != nil && strings.TrimSpace(c.Models.ModelsDir) != "" {
		return strings.TrimSpace(c.Models.ModelsDir)
	}
	dataDir := ""
	if c != nil {
		dataDir = c.DataDir
	}
	return filepath.Join(dataDir, "models")
}

// ModelSelection returns the stored model selection for task, if any.
func (c *Config) ModelSelection(task string) TaskModelConfig {
	if c == nil || c.Models == nil || c.Models.Tasks == nil {
		return TaskModelConfig{}
	}
	return c.Models.Tasks[task]
}

// SetModelSelection stores the selected model and backend for task.
func (c *Config) SetModelSelection(task, model, backend string) {
	if c.Models == nil {
		c.Models = &ModelsConfig{}
	}
	if c.Models.Tasks == nil {
		c.Models.Tasks = map[string]TaskModelConfig{}
	}
	c.Models.Tasks[task] = TaskModelConfig{
		Model:   strings.TrimSpace(model),
		Backend: strings.TrimSpace(backend),
	}
}

// CloneModels returns a deep copy of c.Models, or nil when unset.
func (c *Config) CloneModels() *ModelsConfig {
	if c == nil || c.Models == nil {
		return nil
	}
	cp := &ModelsConfig{ModelsDir: c.Models.ModelsDir}
	if len(c.Models.Tasks) > 0 {
		cp.Tasks = make(map[string]TaskModelConfig, len(c.Models.Tasks))
		for k, v := range c.Models.Tasks {
			cp.Tasks[k] = v
		}
	}
	return cp
}

// AutoUpdateEnabled reports whether background auto-updates are enabled.
// A nil AutoUpdate field defaults to true so existing configs opt in cleanly.
func (c *Config) AutoUpdateEnabled() bool {
	if c == nil || c.AutoUpdate == nil {
		return true
	}
	return *c.AutoUpdate
}

// SetAutoUpdate explicitly enables or disables background auto-updates.
func (c *Config) SetAutoUpdate(enabled bool) {
	v := enabled
	c.AutoUpdate = &v
}

// SetImportDir validates dir, records it as the import destination, and adds
// it as a library folder unless an existing folder already contains it. An
// empty dir clears the setting.
func (c *Config) SetImportDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		c.ImportDir = ""
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", abs)
	}
	if _, _, ok := c.FolderContaining(abs); !ok {
		if _, err := c.AddFolder(abs, ""); err != nil {
			return err
		}
	}
	c.ImportDir = abs
	return nil
}

// SetExportDir validates and records the batch export destination. An empty
// dir restores the default (<folder>/.hdrtoys/exports).
func (c *Config) SetExportDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		c.ExportDir = ""
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if info, err := os.Stat(abs); err == nil && !info.IsDir() {
		return fmt.Errorf("%s is not a directory", abs)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	c.ExportDir = abs
	return nil
}

// FolderContaining returns the configured folder that holds path (the
// deepest one when folders nest) and path relative to it in POSIX form.
func (c *Config) FolderContaining(path string) (FolderConfig, string, bool) {
	return FolderContaining(c.Folders, path)
}

// FolderContaining returns the folder of folders that holds path (the deepest
// one when folders nest) and path relative to it in POSIX form ("" when path
// is the folder itself).
func FolderContaining(folders []FolderConfig, path string) (FolderConfig, string, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return FolderConfig{}, "", false
	}
	var (
		best    FolderConfig
		bestRel string
		found   bool
	)
	for _, f := range folders {
		fp := filepath.Clean(f.Path)
		var rel string
		if SameFolderPath(fp, abs) {
			rel = ""
		} else {
			r, err := filepath.Rel(fp, abs)
			if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
				continue
			}
			rel = filepath.ToSlash(r)
		}
		if !found || len(fp) > len(filepath.Clean(best.Path)) {
			best, bestRel, found = f, rel, true
		}
	}
	return best, bestRel, found
}

// DefaultDataDir returns the OS-standard directory outside photo folders where
// the rebuildable SQLite index, thumbnail cache, and tsnet state are stored.
func DefaultDataDir() string {
	if env := strings.TrimSpace(os.Getenv("CLOUDEDITS_DATA_DIR")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "cloudedits")
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "cloudedits")
	case "windows":
		if appData := os.Getenv("LOCALAPPDATA"); appData != "" {
			return filepath.Join(appData, "cloudedits")
		}
		return filepath.Join(home, "AppData", "Local", "cloudedits")
	default:
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
			return filepath.Join(xdg, "cloudedits")
		}
		return filepath.Join(home, ".local", "share", "cloudedits")
	}
}

// Default returns a populated default configuration.
func Default(dataDir string) *Config {
	if dataDir == "" {
		dataDir = DefaultDataDir()
	}
	hostname := strings.TrimSpace(os.Getenv("CLOUDEDITS_HOSTNAME"))
	if hostname == "" {
		hostname = "library"
	}
	var ownerUserID int64
	if rawOwner := strings.TrimSpace(os.Getenv("CLOUDEDITS_OWNER_USER_ID")); rawOwner != "" {
		if parsed, err := strconv.ParseInt(rawOwner, 10, 64); err == nil && parsed > 0 {
			ownerUserID = parsed
		}
	}
	return &Config{
		LibraryID:   "lib-" + randomHex(6),
		LibraryName: "Cloud Library",
		Hostname:    hostname,
		DataDir:     dataDir,
		SidecarDir:  strings.TrimSpace(os.Getenv("CLOUDEDITS_SIDECAR_DIR")),
		AuthMode:    "tailnet",
		ListenAddr:  "127.0.0.1:8787",
		OwnerUserID: ownerUserID,
		Folders:     []FolderConfig{},
	}
}

// ConfigPath returns the config.json file path under dataDir.
func ConfigPath(dataDir string) string {
	return filepath.Join(dataDir, "config.json")
}

// Load reads config.json from dataDir, or returns Default if it does not exist.
func Load(dataDir string) (*Config, error) {
	if dataDir == "" {
		dataDir = DefaultDataDir()
	}
	path := ConfigPath(dataDir)
	var (
		raw []byte
		err error
	)
	for attempt := 0; attempt < 5; attempt++ {
		raw, err = os.ReadFile(path)
		if err == nil || !isWindowsSharingError(err) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if errors.Is(err, os.ErrNotExist) {
		return Default(dataDir), nil
	}
	if err != nil {
		return nil, err
	}
	cfg := Default(dataDir)
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config.json: %w", err)
	}
	cfg.DataDir = dataDir
	if cfg.LibraryID == "" {
		cfg.LibraryID = "lib-" + randomHex(6)
	}
	if cfg.Hostname == "" {
		cfg.Hostname = "library"
	}
	if cfg.LibraryName == "" {
		cfg.LibraryName = "Cloud Library"
	}
	if cfg.AuthMode == "" {
		cfg.AuthMode = "tailnet"
	}
	return cfg, nil
}

// Save atomically persists cfg to <cfg.DataDir>/config.json.
func Save(cfg *Config) error {
	if cfg == nil {
		return errors.New("nil config")
	}
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir()
	}
	// The data directory holds the index (file names, ratings, keywords),
	// the thumbnail cache and credentials: keep it private to this user.
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := filepath.Join(cfg.DataDir, ".config."+randomHex(6)+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	target := ConfigPath(cfg.DataDir)
	for attempt := 0; attempt < 5; attempt++ {
		err = os.Rename(tmp, target)
		if err == nil || !isWindowsSharingError(err) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func isWindowsSharingError(err error) bool {
	if runtime.GOOS != "windows" || err == nil {
		return false
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		// ERROR_ACCESS_DENIED (5), ERROR_SHARING_VIOLATION (32), ERROR_LOCK_VIOLATION (33)
		return errno == 5 || errno == 32 || errno == 33
	}
	return false
}

// SameFolderPath compares two folder paths using host case rules.
func SameFolderPath(a, b string) bool {
	return sameFolderPathForOS(runtime.GOOS, a, b)
}

func sameFolderPathForOS(goos, a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if goos == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// AddFolder adds a photo folder cleanly (deduplicated by absolute path).
func (c *Config) AddFolder(folderPath, label string) (FolderConfig, error) {
	abs, err := filepath.Abs(folderPath)
	if err != nil {
		return FolderConfig{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return FolderConfig{}, err
	}
	if !info.IsDir() {
		return FolderConfig{}, fmt.Errorf("%s is not a directory", abs)
	}
	for _, existing := range c.Folders {
		if SameFolderPath(existing.Path, abs) {
			return existing, nil
		}
	}
	if strings.TrimSpace(label) == "" {
		label = filepath.Base(abs)
	}
	id := ""
	for n := len(c.Folders); ; n++ {
		cand := MakeFolderID(label, n)
		collision := false
		for _, existing := range c.Folders {
			if existing.ID == cand {
				collision = true
				break
			}
		}
		if !collision {
			id = cand
			break
		}
	}
	fc := FolderConfig{
		ID:    id,
		Path:  abs,
		Label: label,
	}
	c.Folders = append(c.Folders, fc)
	return fc, nil
}

// RemoveFolder removes a folder by path, ID, or label.
func (c *Config) RemoveFolder(target string) bool {
	abs, _ := filepath.Abs(target)
	kept := make([]FolderConfig, 0, len(c.Folders))
	removed := false
	for _, f := range c.Folders {
		if SameFolderPath(f.Path, target) || SameFolderPath(f.Path, abs) || f.ID == target || f.Label == target {
			removed = true
			continue
		}
		kept = append(kept, f)
	}
	c.Folders = kept
	return removed
}

// MakeFolderID produces a deterministic URL-safe folder identifier.
func MakeFolderID(label string, idx int) string {
	var b strings.Builder
	for _, r := range strings.ToLower(label) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == ' ':
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "folder"
	}
	if idx == 0 {
		return slug
	}
	return fmt.Sprintf("%s-%d", slug, idx+1)
}

// WriteDockerBundle creates docker-compose.yml and .env.example in outDir.
func WriteDockerBundle(outDir, folderPath, hostname string) (composePath, envPath string, err error) {
	if hostname == "" {
		hostname = "library"
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", "", err
	}
	compose := fmt.Sprintf(`services:
  cloudedits:
    image: ghcr.io/thebigsasha/cloudedits:latest
    restart: unless-stopped
    user: "${PUID:-10001}:${PGID:-10001}"
    environment:
      CLOUDEDITS_HOSTNAME: %s
      TS_AUTHKEY: ${TS_AUTHKEY}
      # Uncomment if /library/photos is mounted read-only (:ro) or not writable by PUID:PGID:
      # CLOUDEDITS_SIDECAR_DIR: /data/sidecars
      # Required if TS_AUTHKEY creates a tagged Tailscale node (tagged nodes fail closed):
      # CLOUDEDITS_OWNER_USER_ID: ${CLOUDEDITS_OWNER_USER_ID}
    volumes:
      - %s:/library/photos
      - cloudedits_data:/data
    command: ["serve", "--tsnet", "--folder", "/library/photos"]

volumes:
  cloudedits_data:
`, hostname, folderPath)

	envExample := `# Generate a one-time Tailscale auth key at:
# https://login.tailscale.com/admin/settings/keys
TS_AUTHKEY=tskey-auth-replace-me

# Match the UID/GID that owns your host photo folder so .hdrtoys/ sidecars
# are writable without changing host permissions (run 'id -u' and 'id -g').
# Leave at 10001 if using CLOUDEDITS_SIDECAR_DIR=/data/sidecars with a :ro mount.
PUID=10001
PGID=10001

# If TS_AUTHKEY carries an ACL tag, pin the Tailscale numeric UserID of the
# library owner (tagged nodes fail closed unless an owner UserID or bearer token is set).
# CLOUDEDITS_OWNER_USER_ID=
`
	composePath = filepath.Join(outDir, "docker-compose.yml")
	envPath = filepath.Join(outDir, ".env.example")
	if err := os.WriteFile(composePath, []byte(compose), 0o644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(envPath, []byte(envExample), 0o644); err != nil {
		return "", "", err
	}
	return composePath, envPath, nil
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// AuthSpec returns the configured access provider spec.
func (c *Config) AuthSpec() auth.ProviderSpec {
	return auth.ProviderSpec{Mode: auth.Mode(c.AuthProvider), PinHash: c.PinHash, OIDC: c.OIDC}
}

// SameAuth reports whether c and other select the same access provider with
// the same settings.
func (c *Config) SameAuth(other *Config) bool {
	a, _ := json.Marshal([]any{c.AuthSpec().EffectiveMode(), strings.TrimSpace(c.PinHash), c.OIDC})
	b, _ := json.Marshal([]any{other.AuthSpec().EffectiveMode(), strings.TrimSpace(other.PinHash), other.OIDC})
	return bytes.Equal(a, b)
}

// AuthFingerprint is a digest of the access settings. Credentials issued under
// one fingerprint are not honoured under another.
func (c *Config) AuthFingerprint() string {
	b, _ := json.Marshal([]any{c.AuthSpec().EffectiveMode(), strings.TrimSpace(c.PinHash), c.OIDC})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// SetPIN validates and stores a library PIN (as a salted hash) and selects
// the pin provider. An empty pin clears it and returns to the default
// provider. It is the one place the CLI and the setup wizard change the PIN.
func (c *Config) SetPIN(pin string) error {
	pin = strings.TrimSpace(pin)
	if pin == "" {
		c.PinHash, c.AuthProvider = "", ""
		return nil
	}
	hash, err := auth.HashPIN(pin)
	if err != nil {
		return err
	}
	c.PinHash, c.AuthProvider = hash, ""
	return nil
}

// PINEnabled reports whether a library PIN is configured.
func (c *Config) PINEnabled() bool { return strings.TrimSpace(c.PinHash) != "" }
