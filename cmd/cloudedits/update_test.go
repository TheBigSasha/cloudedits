package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/api"
	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/runstate"
	"github.com/thebigsasha/cloudedits/internal/service"
	"github.com/thebigsasha/cloudedits/internal/setupui"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
	"github.com/thebigsasha/cloudedits/internal/updater"
)

func TestCmdUpdateSkipsDevBuildByDefault(t *testing.T) {
	origVer := version
	version = "dev"
	defer func() { version = origVer }()

	code := cmdUpdate([]string{"--data-dir", t.TempDir(), "--check", "--json"})
	if code != exitOK {
		t.Fatalf("cmdUpdate --check on dev = %d, want 0", code)
	}
}

func TestAutoUpdateLoopRespectsConfigAndUpdatesStatusAndCaps(t *testing.T) {
	dataDir := t.TempDir()
	photosDir := filepath.Join(t.TempDir(), "photos")
	if err := os.MkdirAll(photosDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dataDir)
	if _, err := cfg.AddFolder(photosDir, "Photos"); err != nil {
		t.Fatal(err)
	}
	cfg.SetAutoUpdate(false)
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	idx, err := index.Open(filepath.Join(dataDir, "index.db"), "", cfg.Folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	apiSrv, err := api.New(api.Options{Index: idx})
	if err != nil {
		t.Fatal(err)
	}
	status := newStatusReporter(dataDir)

	origDelay, origInterval, origFactory := autoUpdateInitialDelay, autoUpdateInterval, autoUpdateFactory
	autoUpdateInitialDelay = 10 * time.Millisecond
	autoUpdateInterval = 20 * time.Millisecond
	autoUpdateFactory = func(dir, _ string) *updater.Updater {
		return &updater.Updater{
			CurrentVersion: "v0.1.11",
			DataDir:        dir,
			CheckDockerEnv: func() bool { return false },
			Getenv:         func(string) string { return "" },
		}
	}
	defer func() {
		autoUpdateInitialDelay, autoUpdateInterval, autoUpdateFactory = origDelay, origInterval, origFactory
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runAutoUpdateLoop(ctx, dataDir, apiSrv, status, nil)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := runstate.ReadStatus(dataDir); ok && st.Update != nil && st.Update.State == "skipped" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	<-done

	st, ok := runstate.ReadStatus(dataDir)
	if !ok || st.Update == nil || st.Update.State != "skipped" || st.Update.AutoUpdate {
		t.Fatalf("unexpected runstate.Update: %+v", st.Update)
	}

	// Verify /capabilities surfaces caps.autoUpdate.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/capabilities", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	apiSrv.ServeHTTP(rec, req)
	var capsDoc struct {
		Caps struct {
			AutoUpdate struct {
				Enabled bool   `json:"enabled"`
				State   string `json:"state"`
			} `json:"autoUpdate"`
		} `json:"caps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &capsDoc); err != nil {
		t.Fatal(err)
	}
	if capsDoc.Caps.AutoUpdate.State != "skipped" || capsDoc.Caps.AutoUpdate.Enabled {
		t.Fatalf("unexpected caps.autoUpdate: %+v", capsDoc.Caps.AutoUpdate)
	}
}

func TestServiceUnitMatchesTargetPreventsCrossDataDirHijack(t *testing.T) {
	dir := t.TempDir()
	primaryData := filepath.Join(dir, "primary-data")
	otherData := filepath.Join(dir, "other-data")
	primaryExe := "/Applications/cloudedits.app/Contents/MacOS/cloudedits"
	otherExe := "/tmp/other/cloudedits.app/Contents/MacOS/cloudedits"

	plist := filepath.Join(dir, "toys.hdr.cloudedits.plist")
	content := "<plist><array><string>" + primaryExe + "</string><string>--data-dir</string><string>" + primaryData + "</string></array></plist>"
	if err := os.WriteFile(plist, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	if !serviceUnitMatchesTarget(plist, primaryData, primaryExe) {
		t.Fatal("expected exact matching dataDir + executable to match")
	}
	if serviceUnitMatchesTarget(plist, otherData, primaryExe) {
		t.Fatal("different dataDir must NOT match installed service unit")
	}
	if serviceUnitMatchesTarget(plist, primaryData, otherExe) {
		t.Fatal("different executable must NOT match installed service unit")
	}
}

type updateService struct {
	service.Manager
	unit      string
	restarted string
}

func (s *updateService) DefaultName() string { return "update-test" }
func (s *updateService) Status(_ context.Context, name string) (service.Status, error) {
	return service.Status{Name: name, UnitPath: s.unit, Installed: true, Loaded: true}, nil
}
func (s *updateService) Restart(_ context.Context, name string) error {
	s.restarted = name
	return nil
}

func TestUpdaterRestartsMatchingJobWithoutReinstall(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	m := &updateService{unit: filepath.Join(dir, "unit")}
	if err := os.WriteFile(m.unit, []byte(exe+" serve --data-dir "+dir), 0600); err != nil {
		t.Fatal(err)
	}
	old := newServiceManager
	newServiceManager = func() (service.Manager, error) { return m, nil }
	t.Cleanup(func() { newServiceManager = old })
	if newUpdater(filepath.Join(dir, "other"), "").ServiceRestart != nil {
		t.Fatal("would restart unrelated service")
	}
	u := newUpdater(dir, "")
	if u.ServiceRestart == nil {
		t.Fatal("missing restart callback")
	}
	if err := u.ServiceRestart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.restarted != m.DefaultName() {
		t.Fatalf("restarted %q", m.restarted)
	}
}

func TestSetupTracksBackgroundUpdateAcrossChecks(t *testing.T) {
	useServices(t, &fakeServices{})
	oldVersion, oldFactory := version, autoUpdateFactory
	t.Cleanup(func() { version, autoUpdateFactory = oldVersion, oldFactory })
	version = "v0.1.15"
	g := &guiState{dataDir: t.TempDir()}
	releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/"+updater.DefaultRepo+"/releases/latest" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"tag_name":"v0.1.16"}`))
	}))
	defer releases.Close()
	autoUpdateFactory = func(dir, _ string) *updater.Updater {
		return &updater.Updater{
			DataDir: dir, CurrentVersion: version, APIBaseURL: releases.URL,
			CheckDockerEnv: func() bool { return false }, Getenv: func(string) string { return "" },
		}
	}
	ctx := context.Background()
	if st, err := g.CheckUpdate(ctx); err != nil || !st.UpdateAvailable {
		t.Fatalf("before update: %+v %v", st, err)
	}
	lock, err := runstate.Acquire(g.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	for _, state := range []runstate.State{runstate.StateStarting, runstate.StateServing} {
		live := runstate.Status{PID: os.Getpid(), Version: "v0.1.16", State: state}
		if err := runstate.WriteStatus(g.dataDir, live); err != nil {
			t.Fatal(err)
		}
		if st := g.UpdateStatus(ctx); st.CurrentVersion != "v0.1.16" || st.UpdateAvailable {
			t.Fatalf("stale notification: %+v", st)
		}
		if g.Version() != version || g.Server(ctx).Version != live.Version {
			t.Fatal("Setup and server versions must stay distinct")
		}
		for _, action := range []func(context.Context) (setupui.UpdateState, error){g.CheckUpdate, g.ApplyUpdate} {
			st, err := action(ctx)
			if err != nil || st.CurrentVersion != "v0.1.16" || st.UpdateAvailable || st.Detail != "Up to date." {
				t.Fatalf("after update: %+v %v", st, err)
			}
		}
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if st := g.UpdateStatus(ctx); st.CurrentVersion != version {
		t.Fatalf("used stopped server: %+v", st)
	}
}
