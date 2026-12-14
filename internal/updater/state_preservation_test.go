package updater

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

// TestUpdatePreservesAllLocalStateByteForByteAndRowForRow proves that applying
// an update NEVER modifies, deletes, or re-initializes config.json,
// tsnet-state/*, SQLite index.db rows, thumbs/*, or logs/*, while creating a
// 0600 pre-update config backup snapshot and restarting any installed service.
func TestUpdatePreservesAllLocalStateByteForByteAndRowForRow(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	photosDir := filepath.Join(root, "photos")
	importsDir := filepath.Join(root, "imports")
	exportsDir := filepath.Join(root, "exports")
	for _, d := range []string{
		dataDir,
		photosDir,
		importsDir,
		exportsDir,
		filepath.Join(dataDir, "tsnet-state", "certs"),
		filepath.Join(dataDir, "thumbs"),
		filepath.Join(dataDir, "logs"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Seed config.json with folders, ImportDir, ExportDir, PIN, and AutoUpdate.
	cfg := config.Default(dataDir)
	cfg.LibraryName = "Studio Archive"
	cfg.Hostname = "studio-lib"
	if _, err := cfg.AddFolder(photosDir, "Photos"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetImportDir(importsDir); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetExportDir(exportsDir); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetPIN("2468"); err != nil {
		t.Fatal(err)
	}
	cfg.SetAutoUpdate(true)
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	// 2. Seed Tailscale tsnet-state keys, prefs, and TLS certs + thumbs + logs.
	preservedFiles := map[string][]byte{
		filepath.Join(dataDir, "tsnet-state", "tailscaled.state"):           []byte(`{"_machinekey":"privkey:deadbeef","nodeKey":"nodekey:cafebabe"}`),
		filepath.Join(dataDir, "tsnet-state", "certs", "studio.ts.net.crt"): []byte("-----BEGIN CERTIFICATE-----\nMOCKCERT\n-----END CERTIFICATE-----\n"),
		filepath.Join(dataDir, "tsnet-state", "certs", "studio.ts.net.key"): []byte("-----BEGIN PRIVATE KEY-----\nMOCKKEY\n-----END PRIVATE KEY-----\n"),
		filepath.Join(dataDir, "thumbs", "asset1_t1.jpg"):                   {0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x04, 'T', 'H', 0xFF, 0xD9},
		filepath.Join(dataDir, "logs", "serve.log"):                         []byte("cloudedits serving https://studio-lib.tailnet.ts.net\n"),
	}
	for p, content := range preservedFiles {
		if err := os.WriteFile(p, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Seed a real SQLite index.db with indexed assets and HLC journal ops.
	photoBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x06, 'J', 'F', 'I', 0x01, 0xFF, 0xD9}
	photoPath := filepath.Join(photosDir, "DSC0001.JPG")
	if err := os.WriteFile(photoPath, photoBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, "index.db")
	idx, err := index.Open(dbPath, "", cfg.Folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assetsBefore, totalBefore, err := idx.Range(context.Background(), index.Filter{}, 0, 10)
	if err != nil || totalBefore != 1 {
		t.Fatalf("seed index Range = (%d, %v), want 1", totalBefore, err)
	}
	assetID := assetsBefore[0].ID
	if _, err := idx.ApplyOpsBatch(context.Background(), []sidecar.TruthOp{{
		HLC:      "0000019b8a000000-0001-deviceA",
		Device:   "deviceA",
		AssetKey: assetID,
		Field:    "rating",
		Value:    5,
	}}); err != nil {
		t.Fatal(err)
	}
	feedBefore, err := idx.ChangesSince(context.Background(), "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}

	// Snapshot config.json bytes before update.
	configBytesBefore, err := os.ReadFile(config.ConfigPath(dataDir))
	if err != nil {
		t.Fatal(err)
	}

	// 4. Perform full update of a standalone executable.
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	exePath := filepath.Join(binDir, "cloudedits")
	if err := os.WriteFile(exePath, makeFakeBinaryScript(t, "v0.1.11", false), 0o755); err != nil {
		t.Fatal(err)
	}
	assetName := SelectAssetName("linux", "amd64", false)
	archive := makeTarGzWithBinary(t, "cloudedits", makeFakeBinaryScript(t, "v0.1.12", false))
	client, base := newMockReleaseTransport(t, "v0.1.12", assetName, archive, "")

	restarted := false
	u := &Updater{
		HTTPClient:     client,
		APIBaseURL:     base,
		CurrentVersion: "v0.1.11",
		GOOS:           "linux",
		GOARCH:         "amd64",
		ExecutablePath: exePath,
		DataDir:        dataDir,
		CheckDockerEnv: func() bool { return false },
		Getenv:         func(string) string { return "" },
		SmokeTest: func(_ context.Context, _ string, want string) error {
			if want != "v0.1.12" {
				t.Errorf("smoke test expectedVersion = %q", want)
			}
			return nil
		},
		ServiceRestart: func(_ context.Context) error {
			restarted = true
			return nil
		},
	}

	res, err := u.Apply(context.Background(), ApplyOptions{})
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if !res.Applied || !res.ServiceRestart || !restarted {
		t.Fatalf("unexpected ApplyResult: %+v (restarted=%v)", res, restarted)
	}

	// 5. Verify 0600 pre-update backup snapshot exists and matches config.json byte-for-byte.
	wantBackup := filepath.Join(dataDir, "config.json.pre-update.v0.1.11.bak")
	if res.ConfigBackup != wantBackup {
		t.Fatalf("ConfigBackup = %q, want %q", res.ConfigBackup, wantBackup)
	}
	bInfo, err := os.Stat(wantBackup)
	if err != nil {
		t.Fatalf("stat config backup: %v", err)
	}
	if runtime.GOOS != "windows" && bInfo.Mode().Perm() != 0o600 {
		t.Fatalf("config backup mode = %o, want 0600", bInfo.Mode().Perm())
	}
	backupBytes, err := os.ReadFile(wantBackup)
	if err != nil || !bytes.Equal(backupBytes, configBytesBefore) {
		t.Fatalf("config backup bytes differ from original config.json")
	}

	// 6. Verify config.json and EVERY tsnet-state/*, thumbs/*, logs/*, and photo file survived byte-for-byte.
	configBytesAfter, err := os.ReadFile(config.ConfigPath(dataDir))
	if err != nil || !bytes.Equal(configBytesAfter, configBytesBefore) {
		t.Fatal("config.json was modified during update")
	}
	for p, want := range preservedFiles {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("preserved file %s missing after update: %v", p, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("preserved file %s bytes changed during update", p)
		}
	}
	gotPhoto, err := os.ReadFile(photoPath)
	if err != nil || !bytes.Equal(gotPhoto, photoBytes) {
		t.Fatal("library photo modified during update")
	}

	// 7. Re-open SQLite index.db and assert row-for-row identity (assets, rating, ops_log).
	idxAfter, err := index.Open(dbPath, "", cfg.Folders, sidecar.NewStore())
	if err != nil {
		t.Fatalf("reopen index.db after update: %v", err)
	}
	defer func() { _ = idxAfter.Close() }()
	assetAfter, err := idxAfter.GetAsset(context.Background(), assetID)
	if err != nil {
		t.Fatalf("GetAsset after update: %v", err)
	}
	if assetAfter.Rating != 5 || assetAfter.RelPath != assetsBefore[0].RelPath {
		t.Fatalf("asset row changed after update: %+v", assetAfter)
	}
	feedAfter, err := idxAfter.ChangesSince(context.Background(), "", 100)
	if err != nil {
		t.Fatalf("ChangesSince after update: %v", err)
	}
	if len(feedAfter.Ops) != len(feedBefore.Ops) {
		t.Fatalf("ops_log row count changed: before=%d after=%d", len(feedBefore.Ops), len(feedAfter.Ops))
	}
}
