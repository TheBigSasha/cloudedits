package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/runstate"
	"github.com/thebigsasha/cloudedits/internal/service"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
	"github.com/thebigsasha/cloudedits/internal/tsnetnode"
)

func writeTinyJPEG(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.SetRGBA(0, 0, color.RGBA{200, 120, 40, 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

type blockingServiceManager struct {
	unblock chan struct{}
	exited  chan struct{}
}

func (b *blockingServiceManager) DefaultName() string { return "cloudedits-test" }
func (b *blockingServiceManager) Install(context.Context, service.Spec) (service.Status, error) {
	return service.Status{}, nil
}
func (b *blockingServiceManager) Uninstall(context.Context, string) (service.Status, error) {
	return service.Status{}, nil
}
func (b *blockingServiceManager) Status(context.Context, string) (service.Status, error) {
	defer close(b.exited)
	<-b.unblock
	return service.Status{}, nil
}

func doctorCheckByName(checks []doctorCheck, name string) (doctorCheck, bool) {
	for _, c := range checks {
		if c.Name == name {
			return c, true
		}
	}
	return doctorCheck{}, false
}

func setupEnrolledServingDataDir(t *testing.T, photos string) (string, *runstate.Lock) {
	t.Helper()
	dataDir := t.TempDir()
	cfg := config.Default(dataDir)
	if photos != "" {
		if _, err := cfg.AddFolder(photos, "Photos"); err != nil {
			t.Fatal(err)
		}
	}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	state := tsnetnode.StateDir(dataDir)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "tailscaled.state"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recordNodeIdentity(dataDir, "library.example.ts.net", "100.64.0.9"); err != nil {
		t.Fatal(err)
	}
	lock, err := runstate.Acquire(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	now := time.Now().UTC()
	if err := runstate.WriteStatus(dataDir, runstate.Status{
		PID:           os.Getpid(),
		State:         runstate.StateServing,
		Mode:          "tsnet",
		URL:           "https://library.example.ts.net",
		FQDN:          "library.example.ts.net",
		StartedAt:     now,
		LoadedFolders: folderPaths(cfg.Folders),
		MagicDNS:      &runstate.Check{OK: true, Detail: "resolves", CheckedAt: now},
		HTTPS:         &runstate.Check{OK: true, Detail: "valid", CheckedAt: now},
	}); err != nil {
		t.Fatal(err)
	}
	return dataDir, lock
}

func TestDoctorBoundedTimeoutsPreventHangs(t *testing.T) {
	isolateDefaultDataDir(t)
	useServices(t, &fakeServices{})

	origTimeout := doctorCheckTimeout
	origReadDir := doctorReadDir
	origProbe := doctorProbeWritable
	origReadIdx := doctorReadIndexCount
	origSvc := newServiceManager
	t.Cleanup(func() {
		doctorCheckTimeout = origTimeout
		doctorReadDir = origReadDir
		doctorProbeWritable = origProbe
		doctorReadIndexCount = origReadIdx
		newServiceManager = origSvc
	})
	doctorCheckTimeout = 40 * time.Millisecond

	photos := t.TempDir()
	dataDir, _ := setupEnrolledServingDataDir(t, photos)
	cfg, err := config.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	folderCheckName := "folder:" + cfg.Folders[0].ID

	t.Run("ReadDir timeout", func(t *testing.T) {
		unblock := make(chan struct{})
		exited := make(chan struct{})
		t.Cleanup(func() {
			close(unblock)
			<-exited
		})
		doctorReadDir = func(string) ([]os.DirEntry, error) {
			defer close(exited)
			<-unblock
			return nil, nil
		}
		doctorProbeWritable = origProbe
		doctorReadIndexCount = origReadIdx
		newServiceManager = func() (service.Manager, error) { return &fakeServices{}, nil }

		start := time.Now()
		checks := runDoctor(context.Background(), dataDir, "")
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("runDoctor took %s on hung ReadDir", elapsed)
		}
		c, ok := doctorCheckByName(checks, folderCheckName)
		if !ok || c.Status != "fail" || !strings.Contains(c.Detail, "timed out") || c.exit != exitStorage {
			t.Fatalf("folder check = %+v (ok=%v)", c, ok)
		}
	})

	t.Run("probeWritable timeout", func(t *testing.T) {
		unblock := make(chan struct{})
		exited := make(chan struct{})
		t.Cleanup(func() {
			close(unblock)
			<-exited
		})
		doctorReadDir = origReadDir
		doctorProbeWritable = func(string) error {
			defer close(exited)
			<-unblock
			return nil
		}
		doctorReadIndexCount = origReadIdx
		newServiceManager = func() (service.Manager, error) { return &fakeServices{}, nil }

		start := time.Now()
		checks := runDoctor(context.Background(), dataDir, "")
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("runDoctor took %s on hung probeWritable", elapsed)
		}
		c, ok := doctorCheckByName(checks, folderCheckName)
		if !ok || c.Status != "fail" || !strings.Contains(c.Detail, "timed out") || c.exit != exitStorage {
			t.Fatalf("folder check = %+v (ok=%v)", c, ok)
		}
	})

	t.Run("ReadCount timeout", func(t *testing.T) {
		unblock := make(chan struct{})
		exited := make(chan struct{})
		t.Cleanup(func() {
			close(unblock)
			<-exited
		})
		doctorReadDir = origReadDir
		doctorProbeWritable = origProbe
		doctorReadIndexCount = func(context.Context, string) (int, error) {
			defer close(exited)
			<-unblock
			return 0, nil
		}
		newServiceManager = func() (service.Manager, error) { return &fakeServices{}, nil }

		start := time.Now()
		checks := runDoctor(context.Background(), dataDir, "")
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("runDoctor took %s on hung ReadCount", elapsed)
		}
		c, ok := doctorCheckByName(checks, "index")
		if !ok || c.Status != "fail" || !strings.Contains(c.Detail, "timed out") || c.exit != exitStorage {
			t.Fatalf("index check = %+v (ok=%v)", c, ok)
		}
	})

	t.Run("serviceStatus timeout", func(t *testing.T) {
		unblock := make(chan struct{})
		exited := make(chan struct{})
		t.Cleanup(func() {
			close(unblock)
			<-exited
		})
		doctorReadDir = origReadDir
		doctorProbeWritable = origProbe
		doctorReadIndexCount = origReadIdx
		newServiceManager = func() (service.Manager, error) {
			return &blockingServiceManager{unblock: unblock, exited: exited}, nil
		}

		start := time.Now()
		checks := runDoctor(context.Background(), dataDir, "")
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("runDoctor took %s on hung serviceStatus", elapsed)
		}
		c, ok := doctorCheckByName(checks, "service")
		if !ok || c.Status != "warn" || !strings.Contains(c.Detail, "timed out") || c.Fix == "" {
			t.Fatalf("service check = %+v (ok=%v)", c, ok)
		}
	})
}

func TestDoctorSurfacesScanStateLastScanErrorAndLoadedFoldersMismatch(t *testing.T) {
	isolateDefaultDataDir(t)
	useServices(t, &fakeServices{})

	photosA := t.TempDir()
	photosB := t.TempDir()
	dataDir, lock := setupEnrolledServingDataDir(t, photosA)
	now := time.Now().UTC()

	// 1. Scanning in progress with matching folders reports ok + scanning detail.
	if err := runstate.WriteStatus(dataDir, runstate.Status{
		PID:           os.Getpid(),
		State:         runstate.StateServing,
		Mode:          "tsnet",
		URL:           "https://library.example.ts.net",
		FQDN:          "library.example.ts.net",
		StartedAt:     now,
		IndexedAssets: 12,
		Scanning:      true,
		LoadedFolders: []string{photosA},
		MagicDNS:      &runstate.Check{OK: true, Detail: "resolves", CheckedAt: now},
		HTTPS:         &runstate.Check{OK: true, Detail: "valid", CheckedAt: now},
	}); err != nil {
		t.Fatal(err)
	}
	checks := runDoctor(context.Background(), dataDir, "")
	if srv, ok := doctorCheckByName(checks, "server"); !ok || srv.Status != "ok" || !strings.Contains(srv.Detail, "scanning") {
		t.Fatalf("server check while scanning = %+v", srv)
	}
	if scan, ok := doctorCheckByName(checks, "scan"); !ok || scan.Status != "ok" || !strings.Contains(scan.Detail, "in progress") {
		t.Fatalf("scan check while scanning = %+v", scan)
	}
	if sf, ok := doctorCheckByName(checks, "server_folders"); !ok || sf.Status != "ok" {
		t.Fatalf("server_folders while matched = %+v", sf)
	}

	// 2. LastScanError + 0-folder mismatch fails clearly with actionable fixes.
	if err := runstate.WriteStatus(dataDir, runstate.Status{
		PID:           os.Getpid(),
		State:         runstate.StateServing,
		Mode:          "tsnet",
		URL:           "https://library.example.ts.net",
		FQDN:          "library.example.ts.net",
		StartedAt:     now,
		LastScanError: `folder "photos" unavailable: share offline`,
		LoadedFolders: []string{},
		MagicDNS:      &runstate.Check{OK: true, Detail: "resolves", CheckedAt: now},
		HTTPS:         &runstate.Check{OK: true, Detail: "valid", CheckedAt: now},
	}); err != nil {
		t.Fatal(err)
	}
	checks = runDoctor(context.Background(), dataDir, "")
	if scan, ok := doctorCheckByName(checks, "scan"); !ok || scan.Status != "fail" || scan.exit != exitStorage || !strings.Contains(scan.Detail, "share offline") || scan.Fix == "" {
		t.Fatalf("scan check on error = %+v", scan)
	}
	if sf, ok := doctorCheckByName(checks, "server_folders"); !ok || sf.Status != "fail" || sf.exit != exitActionRequired || sf.Fix == "" {
		t.Fatalf("server_folders on missing folder = %+v", sf)
	}

	// 3. Extra folder loaded on server (not in config.json) reports warn.
	if err := runstate.WriteStatus(dataDir, runstate.Status{
		PID:           os.Getpid(),
		State:         runstate.StateServing,
		Mode:          "tsnet",
		URL:           "https://library.example.ts.net",
		FQDN:          "library.example.ts.net",
		StartedAt:     now,
		LoadedFolders: []string{photosA, photosB},
		MagicDNS:      &runstate.Check{OK: true, Detail: "resolves", CheckedAt: now},
		HTTPS:         &runstate.Check{OK: true, Detail: "valid", CheckedAt: now},
	}); err != nil {
		t.Fatal(err)
	}
	checks = runDoctor(context.Background(), dataDir, "")
	if sf, ok := doctorCheckByName(checks, "server_folders"); !ok || sf.Status != "warn" || !strings.Contains(sf.Detail, "extra") || sf.Fix == "" {
		t.Fatalf("server_folders on extra folder = %+v", sf)
	}

	// 4. Stopped server with LastScanError surfaces warn.
	_ = lock.Release()
	if err := runstate.WriteStatus(dataDir, runstate.Status{
		PID:           os.Getpid(),
		State:         runstate.StateStopped,
		StartedAt:     now,
		LastScanError: "disk disconnected",
	}); err != nil {
		t.Fatal(err)
	}
	checks = runDoctor(context.Background(), dataDir, "")
	if scan, ok := doctorCheckByName(checks, "scan"); !ok || scan.Status != "warn" || !strings.Contains(scan.Detail, "disk disconnected") {
		t.Fatalf("stopped server scan check = %+v", scan)
	}
}

func TestGUIStateServerAndIndexedCountReadOnly(t *testing.T) {
	isolateDefaultDataDir(t)
	useServices(t, &fakeServices{})

	photos := t.TempDir()
	writeTinyJPEG(t, filepath.Join(photos, "ONE.JPG"))
	writeTinyJPEG(t, filepath.Join(photos, "TWO.JPG"))
	dataDir, lock := setupEnrolledServingDataDir(t, photos)

	// Open WAL index and scan 2 photos, then verify guiState.IndexedCount reads
	// via index.ReadCount without contending with index.Open.
	idx, err := index.Open(filepath.Join(dataDir, "index.db"), "", []config.FolderConfig{{ID: "photos", Path: photos}}, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}

	g := &guiState{dataDir: dataDir}
	if got := g.IndexedCount(); got != 2 {
		t.Fatalf("IndexedCount = %d, want 2", got)
	}

	now := time.Now().UTC()
	if err := runstate.WriteStatus(dataDir, runstate.Status{
		PID:           os.Getpid(),
		State:         runstate.StateServing,
		Mode:          "tsnet",
		URL:           "https://library.example.ts.net",
		StartedAt:     now,
		IndexedAssets: 2,
		Scanning:      true,
		LastScanError: "partial error",
		LoadedFolders: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	srv := g.Server(context.Background())
	if !srv.Running || !srv.Scanning || srv.LastScanError != "partial error" || srv.LoadedFolders == nil || len(srv.LoadedFolders) != 0 || !srv.FolderMismatch {
		t.Fatalf("guiState.Server mismatch = %+v", srv)
	}

	// Matching folders clear FolderMismatch.
	if err := runstate.WriteStatus(dataDir, runstate.Status{
		PID:           os.Getpid(),
		State:         runstate.StateServing,
		Mode:          "tsnet",
		URL:           "https://library.example.ts.net",
		StartedAt:     now,
		IndexedAssets: 2,
		LoadedFolders: []string{photos},
	}); err != nil {
		t.Fatal(err)
	}
	srv = g.Server(context.Background())
	if srv.FolderMismatch || len(srv.LoadedFolders) != 1 || srv.LoadedFolders[0] != photos {
		t.Fatalf("guiState.Server matched = %+v", srv)
	}

	// Dead server cannot report Scanning=true.
	_ = lock.Release()
	if err := runstate.WriteStatus(dataDir, runstate.Status{
		PID:           os.Getpid(),
		State:         runstate.StateServing,
		Scanning:      true,
		LastScanError: "previous error",
	}); err != nil {
		t.Fatal(err)
	}
	srv = g.Server(context.Background())
	if srv.Running || srv.Scanning || srv.LastScanError != "previous error" {
		t.Fatalf("guiState.Server after lock release = %+v", srv)
	}
}

func TestConfigReloadLoopUpdatesIndexWatchAndStatusLive(t *testing.T) {
	origInterval := configReloadInterval
	configReloadInterval = 25 * time.Millisecond
	t.Cleanup(func() { configReloadInterval = origInterval })

	dataDir := t.TempDir()
	extraDir := t.TempDir()
	folderA := t.TempDir()
	writeTinyJPEG(t, filepath.Join(extraDir, "EXTRA.JPG"))
	writeTinyJPEG(t, filepath.Join(folderA, "A1.JPG"))
	writeTinyJPEG(t, filepath.Join(folderA, "A2.JPG"))

	cliExtra := []config.FolderConfig{{ID: "extra", Path: extraDir, Label: "Extra"}}
	idx, err := index.Open(filepath.Join(dataDir, "index.db"), "", cliExtra, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	status := newStatusReporter(dataDir)
	status.update(func(st *runstate.Status) {
		st.State = runstate.StateServing
		st.LoadedFolders = folderPaths(idx.Folders())
	})
	bindStatusScanObserver(idx, status)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	reloadDone := make(chan struct{})
	go func() {
		defer close(reloadDone)
		configReloadLoop(ctx, dataDir, cliExtra, idx, nil, status, t.Logf)
	}()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serveUntilDone(ctx, ln, http.NewServeMux(), idx, true, t.Logf)
	}()
	t.Cleanup(func() {
		cancel()
		<-reloadDone
		<-serveDone
	})

	// Wait for initial 1-asset scan of extraDir to settle.
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, ok := runstate.ReadStatus(dataDir)
		if ok && !st.Scanning && st.IndexedAssets == 1 && slices.Equal(st.LoadedFolders, []string{extraDir}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("initial status did not settle: %+v", st)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Add folderA to config.json while serving: reload loop + Watch + ScanObserver
	// must load folderA, preserve cliExtra, and update IndexedAssets to 3.
	cfg, err := config.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.AddFolder(folderA, "A"); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(8 * time.Second)
	for {
		st, ok := runstate.ReadStatus(dataDir)
		if ok && !st.Scanning && st.IndexedAssets == 3 && len(st.LoadedFolders) == 2 {
			break
		}
		if time.Now().After(deadline) {
			st, _ := runstate.ReadStatus(dataDir)
			t.Fatalf("live folder add did not index 3 assets: status=%+v idxFolders=%+v", st, idx.Folders())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Non-folder config.json update keeps both folders.
	if err := recordNodeIdentity(dataDir, "library.example.ts.net", "100.64.0.9"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if got := idx.Folders(); len(got) != 2 {
		t.Fatalf("non-folder config update changed folders: %+v", got)
	}

	// Remove folderA from config.json: pruned back to 1 asset in extraDir.
	cfg, err = config.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RemoveFolder(folderA) {
		t.Fatal("RemoveFolder returned false")
	}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(8 * time.Second)
	for {
		st, ok := runstate.ReadStatus(dataDir)
		if ok && !st.Scanning && st.IndexedAssets == 1 && slices.Equal(st.LoadedFolders, []string{extraDir}) {
			break
		}
		if time.Now().After(deadline) {
			st, _ := runstate.ReadStatus(dataDir)
			t.Fatalf("live folder remove did not prune back to 1 asset: status=%+v idxFolders=%+v", st, idx.Folders())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
