package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSemverParseAndCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"v0.1.12", "v0.1.11", true},
		{"0.2.0", "v0.1.99", true},
		{"v1.0.0", "v1.0.0-rc.1", true},
		{"v1.0.0-rc.2", "v1.0.0-rc.1", true},
		{"v0.1.11", "v0.1.11", false},
		{"v0.1.10", "v0.1.11", false},
		{"v0.1.12", "dev", false},
		{"invalid", "v0.1.11", false},
	}
	for _, tc := range cases {
		if got := IsNewer(tc.a, tc.b); got != tc.want {
			t.Errorf("IsNewer(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestDetectAppBundleAndAssetSelection(t *testing.T) {
	app, ok := DetectAppBundle("/Applications/cloudedits.app/Contents/MacOS/cloudedits")
	if !ok || app != "/Applications/cloudedits.app" {
		t.Fatalf("DetectAppBundle(.app) = (%q, %v)", app, ok)
	}
	if _, ok := DetectAppBundle("/usr/local/bin/cloudedits"); ok {
		t.Fatal("plain CLI path must not be detected as .app bundle")
	}

	if got := SelectAssetName("darwin", "arm64", true); got != "cloudedits-macos-universal.dmg" {
		t.Fatalf("darwin app asset = %q", got)
	}
	if got := SelectAssetName("darwin", "arm64", false); got != "cloudedits_darwin_arm64.tar.gz" {
		t.Fatalf("darwin cli asset = %q", got)
	}
	if got := SelectAssetName("linux", "amd64", false); got != "cloudedits_linux_amd64.tar.gz" {
		t.Fatalf("linux asset = %q", got)
	}
	if got := SelectAssetName("windows", "amd64", false); got != "cloudedits_windows_amd64.zip" {
		t.Fatalf("windows asset = %q", got)
	}
}

func TestSkipGuards(t *testing.T) {
	u := &Updater{CurrentVersion: "dev", CheckDockerEnv: func() bool { return false }, Getenv: func(string) string { return "" }}
	if skip, _ := u.ShouldSkipAutoUpdate(false); !skip {
		t.Fatal("expected skip for version=dev")
	}
	if skip, _ := u.ShouldSkipAutoUpdate(true); skip {
		t.Fatal("expected force=true to bypass dev skip")
	}

	u.CurrentVersion = "v0.1.11"
	u.Getenv = func(k string) string {
		if k == EnvNoAutoUpdate {
			return "1"
		}
		return ""
	}
	if skip, _ := u.ShouldSkipAutoUpdate(false); !skip {
		t.Fatal("expected skip when CLOUDEDITS_NO_AUTO_UPDATE=1")
	}

	u.Getenv = func(string) string { return "" }
	u.CheckDockerEnv = func() bool { return true }
	if skip, _ := u.ShouldSkipAutoUpdate(false); !skip {
		t.Fatal("expected skip when /.dockerenv present")
	}
}

func TestParseTeamIdentifierAndChecksum(t *testing.T) {
	out := "Executable=/Applications/cloudedits.app/Contents/MacOS/cloudedits\nTeamIdentifier=9ABC123XYZ\nFormat=app bundle"
	if got := ParseTeamIdentifier(out); got != "9ABC123XYZ" {
		t.Fatalf("ParseTeamIdentifier = %q, want 9ABC123XYZ", got)
	}
	if got := ParseTeamIdentifier("TeamIdentifier=not set\n"); got != "" {
		t.Fatalf("ad-hoc TeamIdentifier = %q, want empty", got)
	}

	digest := strings.Repeat("a", 64)
	txt := digest + "  cloudedits_linux_amd64.tar.gz\n" + strings.Repeat("b", 64) + " *cloudedits-macos-universal.dmg\n"
	got, err := ParseChecksum(txt, "cloudedits-macos-universal.dmg")
	if err != nil || got != strings.Repeat("b", 64) {
		t.Fatalf("ParseChecksum = (%q, %v)", got, err)
	}
	if _, err := ParseChecksum(txt, "missing.tar.gz"); err == nil {
		t.Fatal("expected error for missing checksum")
	}
}

func makeTarGzWithBinary(t *testing.T, name string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeZipWithBinary(t *testing.T, name string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func makeFakeBinaryScript(t *testing.T, ver string, fail bool) []byte {
	t.Helper()
	if runtime.GOOS == "windows" {
		return []byte("FAKE-WINDOWS-BIN-" + ver)
	}
	if fail {
		return []byte("#!/bin/sh\necho broken >&2\nexit 1\n")
	}
	return []byte("#!/bin/sh\necho '{\"version\":\"" + ver + "\"}'\n")
}

func newMockReleaseTransport(t *testing.T, tag, assetName string, assetBytes []byte, checksumOverride string) (*http.Client, string) {
	t.Helper()
	checksum := sha256Hex(assetBytes)
	if checksumOverride != "" {
		checksum = checksumOverride
	}
	etag := `"rel-` + tag + `"`
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/TheBigSasha/cloudedits/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Release{
			TagName: tag,
			HTMLURL: "https://github.com/TheBigSasha/cloudedits/releases/tag/" + tag,
			Assets: []ReleaseAsset{
				{Name: assetName, BrowserDownloadURL: "http://mock.local/dl/" + assetName, Size: int64(len(assetBytes))},
				{Name: "checksums.txt", BrowserDownloadURL: "http://mock.local/dl/checksums.txt"},
			},
		})
	})
	mux.HandleFunc("/dl/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(checksum + "  " + assetName + "\n"))
	})
	mux.HandleFunc("/dl/"+assetName, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(assetBytes)
	})
	client := &http.Client{Transport: handlerRoundTripper{h: mux}}
	return client, "http://mock.local"
}

type handlerRoundTripper struct{ h http.Handler }

func (rt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func TestCheckETagAndSHA256VerificationAndRollback(t *testing.T) {
	tmp := t.TempDir()
	exePath := filepath.Join(tmp, "cloudedits")
	origBytes := makeFakeBinaryScript(t, "v0.1.11", false)
	if err := os.WriteFile(exePath, origBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	assetName := SelectAssetName("linux", "amd64", false)
	goodArchive := makeTarGzWithBinary(t, "cloudedits", makeFakeBinaryScript(t, "v0.1.12", false))

	// 1. ETag / If-None-Match 304 caching.
	client, base := newMockReleaseTransport(t, "v0.1.12", assetName, goodArchive, "")
	u := &Updater{
		HTTPClient:     client,
		APIBaseURL:     base,
		CurrentVersion: "v0.1.11",
		GOOS:           "linux",
		GOARCH:         "amd64",
		ExecutablePath: exePath,
		CheckDockerEnv: func() bool { return false },
		Getenv:         func(string) string { return "" },
		SmokeTest:      func(_ context.Context, _ string, _ string) error { return nil },
	}
	chk1, err := u.Check(context.Background(), CheckOptions{})
	if err != nil || !chk1.UpdateAvailable || chk1.ETag == "" {
		t.Fatalf("Check #1 = (%+v, %v)", chk1, err)
	}
	chk2, err := u.Check(context.Background(), CheckOptions{IfNoneMatch: chk1.ETag})
	if err != nil || !chk2.NotModified {
		t.Fatalf("Check #2 (304) = (%+v, %v)", chk2, err)
	}

	// 2. SHA-256 mismatch refuses update and leaves executable untouched.
	badClient, badBase := newMockReleaseTransport(t, "v0.1.12", assetName, goodArchive, strings.Repeat("0", 64))
	uBad := *u
	uBad.HTTPClient, uBad.APIBaseURL = badClient, badBase
	if _, err := uBad.Apply(context.Background(), ApplyOptions{}); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
	afterBad, _ := os.ReadFile(exePath)
	if !bytes.Equal(afterBad, origBytes) {
		t.Fatal("executable modified after sha256 mismatch")
	}

	// 3. Post-swap smoke test failure triggers automatic rollback to original binary.
	smokeCalls := 0
	uRollback := *u
	uRollback.SmokeTest = func(_ context.Context, _ string, _ string) error {
		smokeCalls++
		if smokeCalls == 2 {
			return errors.New("simulated post-swap crash")
		}
		return nil
	}
	if _, err := uRollback.Apply(context.Background(), ApplyOptions{}); err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("expected rollback error, got %v", err)
	}
	afterRollback, _ := os.ReadFile(exePath)
	if !bytes.Equal(afterRollback, origBytes) {
		t.Fatal("rollback did not restore original binary bytes")
	}

	// 4. Zip extraction path (Windows asset).
	winExe := filepath.Join(tmp, "cloudedits.exe")
	if err := os.WriteFile(winExe, []byte("old-win"), 0o755); err != nil {
		t.Fatal(err)
	}
	winAsset := SelectAssetName("windows", "amd64", false)
	winZip := makeZipWithBinary(t, "cloudedits.exe", []byte("new-win-v0.1.12"))
	winClient, winBase := newMockReleaseTransport(t, "v0.1.12", winAsset, winZip, "")
	uWin := &Updater{
		HTTPClient:     winClient,
		APIBaseURL:     winBase,
		CurrentVersion: "v0.1.11",
		GOOS:           "windows",
		GOARCH:         "amd64",
		ExecutablePath: winExe,
		CheckDockerEnv: func() bool { return false },
		Getenv:         func(string) string { return "" },
		SmokeTest:      func(_ context.Context, _ string, _ string) error { return nil },
	}
	res, err := uWin.Apply(context.Background(), ApplyOptions{})
	if err != nil || !res.Applied {
		t.Fatalf("windows zip apply = (%+v, %v)", res, err)
	}
	gotWin, _ := os.ReadFile(winExe)
	if string(gotWin) != "new-win-v0.1.12" {
		t.Fatalf("windows exe content = %q", gotWin)
	}
}

func TestMacOSAppBundleSwapCodesignAndRollback(t *testing.T) {
	tmp := t.TempDir()
	appPath := filepath.Join(tmp, "cloudedits.app")
	origBin := filepath.Join(appPath, "Contents", "MacOS", "cloudedits")
	if err := os.MkdirAll(filepath.Dir(origBin), 0o755); err != nil {
		t.Fatal(err)
	}
	origPayload := makeFakeBinaryScript(t, "v0.1.11", false)
	if err := os.WriteFile(origBin, origPayload, 0o755); err != nil {
		t.Fatal(err)
	}

	dmgBytes := []byte("MOCK-DMG-CONTENT-V0.1.12")
	client, base := newMockReleaseTransport(t, "v0.1.12", "cloudedits-macos-universal.dmg", dmgBytes, "")

	unmounted := false
	mockMount := func(_ context.Context, _ string, mountPoint string) error {
		bin := filepath.Join(mountPoint, "cloudedits.app", "Contents", "MacOS", "cloudedits")
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			return err
		}
		return os.WriteFile(bin, makeFakeBinaryScript(t, "v0.1.12", false), 0o755)
	}
	mockUnmount := func(_ context.Context, _ string) error {
		unmounted = true
		return nil
	}

	// 1. Codesign rejection aborts before swapping and unmounts DMG cleanly.
	uReject := &Updater{
		HTTPClient:     client,
		APIBaseURL:     base,
		CurrentVersion: "v0.1.11",
		GOOS:           "darwin",
		GOARCH:         "arm64",
		ExecutablePath: origBin,
		CheckDockerEnv: func() bool { return false },
		Getenv:         func(string) string { return "" },
		MountDMG:       mockMount,
		UnmountDMG:     mockUnmount,
		CodesignVerify: func(_ context.Context, _, _ string) error {
			return errors.New("codesign TeamIdentifier mismatch")
		},
		SmokeTest: func(_ context.Context, _, _ string) error { return nil },
	}
	if _, err := uReject.Apply(context.Background(), ApplyOptions{}); err == nil || !strings.Contains(err.Error(), "TeamIdentifier") {
		t.Fatalf("expected codesign rejection, got %v", err)
	}
	if !unmounted {
		t.Fatal("DMG was not unmounted on codesign failure")
	}
	if got, _ := os.ReadFile(origBin); !bytes.Equal(got, origPayload) {
		t.Fatal("app bundle modified on codesign rejection")
	}

	// 2. Valid signature succeeds and replaces app bundle cleanly.
	unmounted = false
	uOK := *uReject
	uOK.CodesignVerify = func(_ context.Context, _, _ string) error { return nil }
	res, err := uOK.Apply(context.Background(), ApplyOptions{})
	if err != nil || !res.Applied || res.TargetPath != appPath {
		t.Fatalf("macOS app update = (%+v, %v)", res, err)
	}
	if !unmounted {
		t.Fatal("DMG was not unmounted after update")
	}
	if got, _ := os.ReadFile(origBin); !bytes.Contains(got, []byte("v0.1.12")) {
		t.Fatalf("updated app binary mismatch: %q", got)
	}
}
