package updater

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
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
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// DefaultAPIBaseURL is the default GitHub REST API origin.
	DefaultAPIBaseURL = "https://api.github.com"
	// DefaultRepo is the upstream public repository for cloudedits releases.
	DefaultRepo = "TheBigSasha/cloudedits"
	// EnvNoAutoUpdate disables automatic updates when set to "1" or "true".
	EnvNoAutoUpdate = "CLOUDEDITS_NO_AUTO_UPDATE"

	maxChecksumsBytes = 1 << 20   // 1 MiB
	maxAssetBytes     = 256 << 20 // 256 MiB
)

// Release models the subset of a GitHub Release response used by the updater.
type Release struct {
	TagName string         `json:"tag_name"`
	HTMLURL string         `json:"html_url"`
	Draft   bool           `json:"draft"`
	Assets  []ReleaseAsset `json:"assets"`
}

// ReleaseAsset describes one downloadable artifact on a GitHub Release.
type ReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

// CheckOptions configures one update check.
type CheckOptions struct {
	// TargetVersion requests a specific tag (e.g. "v0.1.12") instead of /latest.
	TargetVersion string
	// Force bypasses dev/env/container skip guards and allows same/older targets.
	Force bool
	// IfNoneMatch supplies a cached ETag from a previous Check.
	IfNoneMatch string
}

// CheckResult summarizes an update check.
type CheckResult struct {
	CurrentVersion  string `json:"currentVersion"`
	LatestVersion   string `json:"latestVersion,omitempty"`
	UpdateAvailable bool   `json:"updateAvailable"`
	Skipped         bool   `json:"skipped,omitempty"`
	SkipReason      string `json:"skipReason,omitempty"`
	ReleaseURL      string `json:"releaseUrl,omitempty"`
	AssetName       string `json:"assetName,omitempty"`
	AssetURL        string `json:"assetUrl,omitempty"`
	ChecksumsURL    string `json:"checksumsUrl,omitempty"`
	ETag            string `json:"etag,omitempty"`
	NotModified     bool   `json:"notModified,omitempty"`
}

// ApplyOptions configures Apply.
type ApplyOptions struct {
	Check *CheckResult
	Force bool
}

// ApplyResult summarizes a completed update.
type ApplyResult struct {
	PreviousVersion string `json:"previousVersion"`
	NewVersion      string `json:"newVersion"`
	AssetName       string `json:"assetName"`
	SHA256          string `json:"sha256"`
	ConfigBackup    string `json:"configBackup,omitempty"`
	TargetPath      string `json:"targetPath"`
	Applied         bool   `json:"applied"`
	ServiceRestart  bool   `json:"serviceRestarted"`
}

// Updater checks GitHub Releases and applies verified updates in-place while
// preserving all local state in DataDir.
type Updater struct {
	HTTPClient     *http.Client
	APIBaseURL     string
	Repo           string
	CurrentVersion string
	GOOS           string
	GOARCH         string
	ExecutablePath string
	DataDir        string

	// Test/platform hooks (all have safe production defaults when nil).
	CheckDockerEnv func() bool
	Getenv         func(string) string
	SmokeTest      func(ctx context.Context, binPath, expectedVersion string) error
	CodesignVerify func(ctx context.Context, candidateApp, currentApp string) error
	MountDMG       func(ctx context.Context, dmgPath, mountPoint string) error
	UnmountDMG     func(ctx context.Context, mountPoint string) error
	ServiceRestart func(ctx context.Context) error
}

func (u *Updater) client() *http.Client {
	if u.HTTPClient != nil {
		return u.HTTPClient
	}
	return &http.Client{Timeout: 2 * time.Minute}
}

func (u *Updater) apiBase() string {
	b := strings.TrimRight(strings.TrimSpace(u.APIBaseURL), "/")
	if b == "" {
		return DefaultAPIBaseURL
	}
	return b
}

func (u *Updater) repo() string {
	r := strings.Trim(strings.TrimSpace(u.Repo), "/")
	if r == "" {
		return DefaultRepo
	}
	return r
}

func (u *Updater) goos() string {
	if u.GOOS != "" {
		return u.GOOS
	}
	return runtime.GOOS
}

func (u *Updater) goarch() string {
	if u.GOARCH != "" {
		return u.GOARCH
	}
	return runtime.GOARCH
}

func (u *Updater) getenv(key string) string {
	if u.Getenv != nil {
		return u.Getenv(key)
	}
	return os.Getenv(key)
}

func (u *Updater) isContainer() bool {
	if u.CheckDockerEnv != nil {
		return u.CheckDockerEnv()
	}
	_, err := os.Stat("/.dockerenv")
	return err == nil
}

func (u *Updater) executablePath() (string, error) {
	if strings.TrimSpace(u.ExecutablePath) != "" {
		return filepath.Abs(u.ExecutablePath)
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Abs(exe)
}

// ShouldSkipAutoUpdate returns (true, reason) when automatic updates should
// not apply unless force is set.
func (u *Updater) ShouldSkipAutoUpdate(force bool) (bool, string) {
	if force {
		return false, ""
	}
	v := strings.TrimSpace(u.CurrentVersion)
	if v == "" || strings.EqualFold(v, "dev") {
		return true, "development build (version=dev)"
	}
	envVal := strings.TrimSpace(u.getenv(EnvNoAutoUpdate))
	if envVal == "1" || strings.EqualFold(envVal, "true") || strings.EqualFold(envVal, "yes") {
		return true, EnvNoAutoUpdate + " is set"
	}
	if u.isContainer() {
		return true, "running inside container (/.dockerenv present)"
	}
	return false, ""
}

// DetectAppBundle checks whether execPath resides inside a macOS `.app` bundle
// (e.g. `/Applications/cloudedits.app/Contents/MacOS/cloudedits`).
func DetectAppBundle(execPath string) (string, bool) {
	clean := filepath.Clean(execPath)
	parts := strings.Split(filepath.ToSlash(clean), "/")
	for i := len(parts) - 1; i >= 2; i-- {
		if parts[i-1] == "MacOS" && parts[i-2] == "Contents" && i >= 3 && strings.HasSuffix(strings.ToLower(parts[i-3]), ".app") {
			bundleSlash := strings.Join(parts[:i-2], "/")
			if strings.HasPrefix(filepath.ToSlash(clean), "/") && !strings.HasPrefix(bundleSlash, "/") {
				bundleSlash = "/" + bundleSlash
			}
			return filepath.FromSlash(bundleSlash), true
		}
	}
	return "", false
}

// SelectAssetName chooses the release artifact filename for the target platform.
func SelectAssetName(goos, goarch string, isAppBundle bool) string {
	if goos == "darwin" && isAppBundle {
		return "cloudedits-macos-universal.dmg"
	}
	if goos == "windows" {
		return fmt.Sprintf("cloudedits_windows_%s.zip", goarch)
	}
	return fmt.Sprintf("cloudedits_%s_%s.tar.gz", goos, goarch)
}

// Check queries GitHub Releases for the latest (or TargetVersion) release and
// resolves matching asset + checksums URLs.
func (u *Updater) Check(ctx context.Context, opts CheckOptions) (*CheckResult, error) {
	res := &CheckResult{CurrentVersion: u.CurrentVersion}
	if skip, reason := u.ShouldSkipAutoUpdate(opts.Force); skip && opts.TargetVersion == "" {
		res.Skipped = true
		res.SkipReason = reason
		return res, nil
	}

	endpoint := u.apiBase() + "/repos/" + u.repo() + "/releases/latest"
	if tv := strings.TrimSpace(opts.TargetVersion); tv != "" {
		if !strings.HasPrefix(tv, "v") {
			tv = "v" + tv
		}
		endpoint = u.apiBase() + "/repos/" + u.repo() + "/releases/tags/" + tv
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "cloudedits/"+u.CurrentVersion)
	if etag := strings.TrimSpace(opts.IfNoneMatch); etag != "" && opts.TargetVersion == "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := u.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("check release: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		res.NotModified = true
		res.ETag = opts.IfNoneMatch
		return res, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("release check returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var rel Release
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxChecksumsBytes)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("decode release response: %w", err)
	}
	if rel.TagName == "" {
		return nil, errors.New("release response missing tag_name")
	}

	res.LatestVersion = rel.TagName
	res.ReleaseURL = rel.HTMLURL
	res.ETag = resp.Header.Get("ETag")

	exePath, _ := u.executablePath()
	_, isApp := DetectAppBundle(exePath)
	assetName := SelectAssetName(u.goos(), u.goarch(), isApp)
	res.AssetName = assetName

	for _, a := range rel.Assets {
		switch a.Name {
		case assetName:
			res.AssetURL = a.BrowserDownloadURL
		case "checksums.txt":
			res.ChecksumsURL = a.BrowserDownloadURL
		}
	}

	if opts.TargetVersion != "" || opts.Force {
		res.UpdateAvailable = rel.TagName != u.CurrentVersion || opts.Force
	} else {
		res.UpdateAvailable = IsNewer(rel.TagName, u.CurrentVersion)
	}
	return res, nil
}

// ParseChecksum finds the 64-hex SHA-256 digest for filename in checksums.txt.
func ParseChecksum(checksumsText, filename string) (string, error) {
	want := filepath.Base(filename)
	for _, line := range strings.Split(checksumsText, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		digest := strings.ToLower(fields[0])
		name := strings.TrimPrefix(fields[1], "*")
		if filepath.Base(name) != want {
			continue
		}
		if len(digest) != 64 {
			return "", fmt.Errorf("invalid sha256 length for %s", want)
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return "", fmt.Errorf("invalid sha256 hex for %s: %w", want, err)
		}
		return digest, nil
	}
	return "", fmt.Errorf("checksum for %s not found in checksums.txt", want)
}

// BackupConfig copies <dataDir>/config.json to
// <dataDir>/config.json.pre-update.<version>.bak with mode 0600 without ever
// modifying or deleting any existing file in dataDir. Returns "" when no
// config.json exists yet.
func BackupConfig(dataDir, currentVersion string) (string, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", nil
	}
	src := filepath.Join(dataDir, "config.json")
	raw, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read config.json for pre-update backup: %w", err)
	}
	ver := sanitizeVersionTag(currentVersion)
	dst := filepath.Join(dataDir, "config.json.pre-update."+ver+".bak")
	tmp := dst + "." + randomHex(4) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return "", fmt.Errorf("write pre-update config backup: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("commit pre-update config backup: %w", err)
	}
	_ = os.Chmod(dst, 0o600)
	return dst, nil
}

func sanitizeVersionTag(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "unknown"
	}
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// Apply downloads, SHA-256 verifies, stages, smoke-tests, and atomically swaps
// the updated binary or macOS `.app` bundle, rolling back automatically on any
// failure and strictly preserving all local state in DataDir.
func (u *Updater) Apply(ctx context.Context, opts ApplyOptions) (*ApplyResult, error) {
	if skip, reason := u.ShouldSkipAutoUpdate(opts.Force); skip {
		return nil, fmt.Errorf("auto-update skipped: %s", reason)
	}
	chk := opts.Check
	if chk == nil {
		var err error
		chk, err = u.Check(ctx, CheckOptions{Force: opts.Force})
		if err != nil {
			return nil, err
		}
	}
	if !chk.UpdateAvailable && !opts.Force {
		return &ApplyResult{
			PreviousVersion: u.CurrentVersion,
			NewVersion:      chk.LatestVersion,
			Applied:         false,
		}, nil
	}
	if chk.AssetURL == "" || chk.AssetName == "" {
		return nil, fmt.Errorf("release %s does not include asset %s", chk.LatestVersion, chk.AssetName)
	}
	if chk.ChecksumsURL == "" {
		return nil, fmt.Errorf("release %s is missing checksums.txt; refusing unverified update", chk.LatestVersion)
	}

	exePath, err := u.executablePath()
	if err != nil {
		return nil, fmt.Errorf("resolve executable path: %w", err)
	}

	// Step 1: Create 0600 pre-update backup snapshot of config.json (read-only on all other DataDir state).
	backupPath, err := BackupConfig(u.DataDir, u.CurrentVersion)
	if err != nil {
		return nil, err
	}

	// Step 2: Download checksums.txt and target asset into isolated temp workspace.
	tmpDir, err := os.MkdirTemp("", "cloudedits-update-*")
	if err != nil {
		return nil, fmt.Errorf("create update staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	checksumsText, err := u.downloadText(ctx, chk.ChecksumsURL, maxChecksumsBytes)
	if err != nil {
		return nil, fmt.Errorf("download checksums.txt: %w", err)
	}
	expectedSHA, err := ParseChecksum(checksumsText, chk.AssetName)
	if err != nil {
		return nil, err
	}

	assetPath := filepath.Join(tmpDir, filepath.Base(chk.AssetName))
	actualSHA, err := u.downloadFileVerified(ctx, chk.AssetURL, assetPath, expectedSHA)
	if err != nil {
		return nil, err
	}

	// Step 3: Stage, verify, atomically swap, smoke-test (rollback on any failure).
	targetPath := exePath
	if appPath, isApp := DetectAppBundle(exePath); u.goos() == "darwin" && isApp {
		targetPath = appPath
		if err := u.applyMacOSApp(ctx, assetPath, appPath, chk.LatestVersion, tmpDir); err != nil {
			return nil, err
		}
	} else {
		if err := u.applyStandaloneBinary(ctx, assetPath, exePath, chk.LatestVersion, tmpDir); err != nil {
			return nil, err
		}
	}

	restarted := false
	if u.ServiceRestart != nil {
		if err := u.ServiceRestart(ctx); err != nil {
			return nil, fmt.Errorf("update applied to %s, but restarting service failed: %w", chk.LatestVersion, err)
		}
		restarted = true
	}

	return &ApplyResult{
		PreviousVersion: u.CurrentVersion,
		NewVersion:      chk.LatestVersion,
		AssetName:       chk.AssetName,
		SHA256:          actualSHA,
		ConfigBackup:    backupPath,
		TargetPath:      targetPath,
		Applied:         true,
		ServiceRestart:  restarted,
	}, nil
}

func (u *Updater) downloadText(ctx context.Context, rawURL string, limit int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "cloudedits/"+u.CurrentVersion)
	resp, err := u.client().Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d downloading %s", resp.StatusCode, rawURL)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (u *Updater) downloadFileVerified(ctx context.Context, rawURL, dstPath, expectedSHA string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "cloudedits/"+u.CurrentVersion)
	resp, err := u.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("download asset: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d downloading asset", resp.StatusCode)
	}

	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxAssetBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("write asset: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(dstPath)
		return "", closeErr
	}
	if n > maxAssetBytes {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("asset exceeds maximum size of %d bytes", maxAssetBytes)
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expectedSHA {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("sha256 mismatch for %s: got %s want %s", filepath.Base(dstPath), actual, expectedSHA)
	}
	return actual, nil
}

func (u *Updater) runSmokeTest(ctx context.Context, binPath, expectedVersion string) error {
	if u.SmokeTest != nil {
		return u.SmokeTest(ctx, binPath, expectedVersion)
	}
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, binPath, "version", "--json")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("smoke test failed (%s version --json): %w (%s)", binPath, err, strings.TrimSpace(string(out)))
	}
	var parsed struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return fmt.Errorf("smoke test returned invalid JSON: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if expectedVersion != "" && parsed.Version != expectedVersion {
		return fmt.Errorf("smoke test version mismatch: got %q want %q", parsed.Version, expectedVersion)
	}
	return nil
}

func (u *Updater) applyMacOSApp(ctx context.Context, dmgPath, currentApp, expectedVersion, tmpDir string) error {
	mountPoint := filepath.Join(tmpDir, "mnt")
	if err := os.MkdirAll(mountPoint, 0o700); err != nil {
		return err
	}
	var attachedDev string
	mountFn := u.MountDMG
	if mountFn == nil {
		mountFn = func(c context.Context, dmg, mnt string) error {
			var lastOut []byte
			var lastErr error
			for attempt := 1; attempt <= 5; attempt++ {
				detachDevicesForImage(dmg)
				out, err := exec.CommandContext(c, "hdiutil", "attach", "-nobrowse", "-readonly", "-noverify", "-noautoopen", "-mountpoint", mnt, dmg).CombinedOutput()
				if err == nil {
					for _, line := range strings.Split(string(out), "\n") {
						fields := strings.Fields(line)
						if len(fields) > 0 && strings.HasPrefix(fields[0], "/dev/disk") {
							attachedDev = fields[0]
							break
						}
					}
					return nil
				}
				lastOut, lastErr = out, err
				detachDevicesForImage(dmg)
				if !strings.Contains(string(out), "Resource temporarily unavailable") || attempt == 5 {
					break
				}
				select {
				case <-c.Done():
					return c.Err()
				case <-time.After(time.Duration(attempt) * time.Second):
				}
			}
			return fmt.Errorf("hdiutil attach failed: %w (%s)", lastErr, strings.TrimSpace(string(lastOut)))
		}
	}
	unmountFn := u.UnmountDMG
	if unmountFn == nil {
		unmountFn = func(_ context.Context, mnt string) error {
			target := mnt
			if attachedDev != "" {
				target = attachedDev
			}
			err := exec.Command("hdiutil", "detach", target, "-force").Run()
			detachDevicesForImage(dmgPath)
			return err
		}
	}
	if err := mountFn(ctx, dmgPath, mountPoint); err != nil {
		return err
	}
	defer func() { _ = unmountFn(context.Background(), mountPoint) }()

	mountedApp := filepath.Join(mountPoint, "cloudedits.app")
	if info, err := os.Stat(mountedApp); err != nil || !info.IsDir() {
		return fmt.Errorf("DMG does not contain cloudedits.app")
	}

	verifyFn := u.CodesignVerify
	if verifyFn == nil {
		verifyFn = VerifyMacOSAppSignature
	}
	if err := verifyFn(ctx, mountedApp, currentApp); err != nil {
		return err
	}

	parentDir := filepath.Dir(currentApp)
	suffix := randomHex(6)
	stagedApp := filepath.Join(parentDir, ".cloudedits.app.new."+suffix)
	prevApp := filepath.Join(parentDir, ".cloudedits.app.prev."+suffix)
	defer func() { _ = os.RemoveAll(stagedApp) }()

	if err := copyDirTree(mountedApp, stagedApp); err != nil {
		return fmt.Errorf("stage updated app bundle: %w", err)
	}

	stagedBin := filepath.Join(stagedApp, "Contents", "MacOS", "cloudedits")
	if err := u.runSmokeTest(ctx, stagedBin, expectedVersion); err != nil {
		return fmt.Errorf("staged app smoke test failed: %w", err)
	}

	// Atomic swap with .prev backup and full rollback on failure.
	if err := os.Rename(currentApp, prevApp); err != nil {
		return fmt.Errorf("backup current app bundle: %w", err)
	}
	if err := os.Rename(stagedApp, currentApp); err != nil {
		_ = os.Rename(prevApp, currentApp)
		return fmt.Errorf("swap updated app bundle into place: %w", err)
	}

	liveBin := filepath.Join(currentApp, "Contents", "MacOS", "cloudedits")
	if err := u.runSmokeTest(ctx, liveBin, expectedVersion); err != nil {
		failedApp := filepath.Join(parentDir, ".cloudedits.app.failed."+suffix)
		_ = os.Rename(currentApp, failedApp)
		_ = os.Rename(prevApp, currentApp)
		_ = os.RemoveAll(failedApp)
		return fmt.Errorf("post-swap app smoke test failed (rolled back): %w", err)
	}
	_ = os.RemoveAll(prevApp)
	return nil
}

func (u *Updater) applyStandaloneBinary(ctx context.Context, archivePath, exePath, expectedVersion, tmpDir string) error {
	binName := "cloudedits"
	if u.goos() == "windows" {
		binName = "cloudedits.exe"
	}
	extracted := filepath.Join(tmpDir, binName)
	var err error
	switch {
	case strings.HasSuffix(strings.ToLower(archivePath), ".zip"):
		err = extractBinaryFromZip(archivePath, binName, extracted)
	case strings.HasSuffix(strings.ToLower(archivePath), ".tar.gz"):
		err = extractBinaryFromTarGz(archivePath, binName, extracted)
	default:
		return fmt.Errorf("unsupported archive format %q", filepath.Base(archivePath))
	}
	if err != nil {
		return err
	}

	parentDir := filepath.Dir(exePath)
	suffix := randomHex(6)
	stagedPath := filepath.Join(parentDir, ".cloudedits.new."+suffix)
	oldPath := filepath.Join(parentDir, ".cloudedits.old."+suffix)
	if u.goos() == "windows" {
		stagedPath += ".exe"
		oldPath += ".exe"
	}
	if err := copyFile(extracted, stagedPath, 0o755); err != nil {
		return fmt.Errorf("stage updated binary next to executable: %w", err)
	}
	defer func() { _ = os.Remove(stagedPath) }()

	if err := u.runSmokeTest(ctx, stagedPath, expectedVersion); err != nil {
		return fmt.Errorf("staged binary smoke test failed: %w", err)
	}

	// Atomic swap with .old backup and rollback on failure.
	if err := os.Rename(exePath, oldPath); err != nil {
		return fmt.Errorf("backup current executable: %w", err)
	}
	if err := os.Rename(stagedPath, exePath); err != nil {
		_ = os.Rename(oldPath, exePath)
		return fmt.Errorf("swap updated executable into place: %w", err)
	}

	if err := u.runSmokeTest(ctx, exePath, expectedVersion); err != nil {
		failedPath := filepath.Join(parentDir, ".cloudedits.failed."+suffix)
		_ = os.Rename(exePath, failedPath)
		_ = os.Rename(oldPath, exePath)
		_ = os.Remove(failedPath)
		return fmt.Errorf("post-swap smoke test failed (rolled back): %w", err)
	}
	_ = os.Remove(oldPath)
	return nil
}

func extractBinaryFromTarGz(archivePath, wantBase, dstPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip archive: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(hdr.Name) != wantBase {
			continue
		}
		return writeStreamFile(dstPath, io.LimitReader(tr, maxAssetBytes), 0o755)
	}
	return fmt.Errorf("archive %s does not contain %s", filepath.Base(archivePath), wantBase)
}

func extractBinaryFromZip(archivePath, wantBase, dstPath string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open zip archive: %w", err)
	}
	defer func() { _ = zr.Close() }()
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		if filepath.Base(zf.Name) != wantBase {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		writeErr := writeStreamFile(dstPath, io.LimitReader(rc, maxAssetBytes), 0o755)
		_ = rc.Close()
		return writeErr
	}
	return fmt.Errorf("zip %s does not contain %s", filepath.Base(archivePath), wantBase)
}

func writeStreamFile(dstPath string, r io.Reader, perm os.FileMode) error {
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		_ = out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	return out.Close()
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	return writeStreamFile(dst, in, perm)
}

func copyDirTree(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		}
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		return copyFile(p, target, info.Mode().Perm())
	})
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func detachDevicesForImage(dmgPath string) {
	if strings.TrimSpace(dmgPath) == "" {
		return
	}
	out, err := exec.Command("hdiutil", "info").Output()
	if err != nil {
		return
	}
	matched := false
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "image-path") {
			matched = strings.Contains(line, dmgPath)
			continue
		}
		if matched {
			fields := strings.Fields(line)
			if len(fields) > 0 && strings.HasPrefix(fields[0], "/dev/disk") {
				_ = exec.Command("hdiutil", "detach", fields[0], "-force").Run()
				matched = false
			}
		}
	}
}
