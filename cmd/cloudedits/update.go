package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/thebigsasha/cloudedits/internal/api"
	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/runstate"
	"github.com/thebigsasha/cloudedits/internal/setupui"
	"github.com/thebigsasha/cloudedits/internal/updater"
)

var (
	autoUpdateInitialDelay = 2 * time.Minute
	autoUpdateInterval     = 6 * time.Hour
	autoUpdateFactory      = newUpdater
)

// serviceUnitMatchesTarget reports whether an installed service unit actually
// belongs to this dataDir and executable, so updating an isolated or secondary
// installation never hijacks or overwrites a different installed service.
func serviceUnitMatchesTarget(unitPath, dataDir, exePath string) bool {
	if strings.TrimSpace(unitPath) == "" {
		// Task Scheduler has no local unit file path; only restart for default dataDir.
		return config.SameFolderPath(dataDir, config.DefaultDataDir())
	}
	raw, err := os.ReadFile(unitPath)
	if err != nil {
		return false
	}
	content := string(raw)
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return false
	}
	if !strings.Contains(content, absData) {
		return false
	}
	if strings.TrimSpace(exePath) != "" {
		absExe, err := filepath.Abs(exePath)
		if err == nil && !strings.Contains(content, absExe) {
			return false
		}
	}
	return true
}

func newUpdater(dataDir, serviceName string) *updater.Updater {
	u := &updater.Updater{
		APIBaseURL:     strings.TrimSpace(os.Getenv("CLOUDEDITS_UPDATE_API_URL")),
		CurrentVersion: version,
		DataDir:        dataDir,
	}
	manager, err := newServiceManager()
	if err != nil {
		return u
	}
	if serviceName == "" {
		serviceName = manager.DefaultName()
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	st, err := manager.Status(checkCtx, serviceName)
	cancel()
	if err == nil && st.Installed {
		exe, _ := os.Executable()
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
			exe = resolved
		}
		if serviceUnitMatchesTarget(st.UnitPath, dataDir, exe) {
			u.ServiceRestart = func(ctx context.Context) error {
				if restarter, ok := manager.(interface {
					Restart(context.Context, string) error
				}); ok {
					return restarter.Restart(ctx, serviceName)
				}
				_, _, err := installService(ctx, serviceName, dataDir)
				return err
			}
		}
	}
	return u
}

func cmdUpdate(args []string) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	checkOnly := fs.Bool("check", false, "check for an update without installing it")
	targetVersion := fs.String("version", "", "install a specific release tag (e.g. v0.1.12)")
	force := fs.Bool("force", false, "bypass dev/env/container guards and reinstall even if versions match")
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "data directory (preserved across updates; config.json backed up beforehand)")
	serviceName := fs.String("service-name", "", "per-user service name to restart if installed (default: platform default)")
	noRestart := fs.Bool("no-restart", false, "do not restart any installed per-user service after applying the update")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	u := autoUpdateFactory(*dataDir, *serviceName)
	if *noRestart {
		u.ServiceRestart = nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	chk, err := u.Check(ctx, updater.CheckOptions{
		TargetVersion: strings.TrimSpace(*targetVersion),
		Force:         *force,
	})
	if err != nil {
		return failOut(*jsonOut, exitActionRequired, "check for update failed", err)
	}
	if chk.Skipped {
		out := map[string]any{
			"ok":             true,
			"applied":        false,
			"skipped":        true,
			"skipReason":     chk.SkipReason,
			"currentVersion": chk.CurrentVersion,
		}
		emitOutput(*jsonOut, out, fmt.Sprintf("cloudedits %s: update skipped (%s); pass --force to override", chk.CurrentVersion, chk.SkipReason))
		return exitOK
	}
	if *checkOnly || (!chk.UpdateAvailable && !*force) {
		out := map[string]any{
			"ok":              true,
			"applied":         false,
			"currentVersion":  chk.CurrentVersion,
			"latestVersion":   chk.LatestVersion,
			"updateAvailable": chk.UpdateAvailable,
			"releaseUrl":      chk.ReleaseURL,
			"assetName":       chk.AssetName,
		}
		detail, _ := releaseStatus(chk.CurrentVersion, chk.LatestVersion)
		msg := fmt.Sprintf("cloudedits %s. %s", chk.CurrentVersion, detail)
		if chk.UpdateAvailable {
			msg = fmt.Sprintf("update available: %s -> %s (%s)", chk.CurrentVersion, chk.LatestVersion, chk.ReleaseURL)
		}
		emitOutput(*jsonOut, out, msg)
		return exitOK
	}

	res, err := u.Apply(ctx, updater.ApplyOptions{
		Check: chk,
		Force: *force,
	})
	if err != nil {
		return failOut(*jsonOut, exitActionRequired, "apply update failed", err)
	}

	out := map[string]any{
		"ok":               true,
		"applied":          res.Applied,
		"previousVersion":  res.PreviousVersion,
		"newVersion":       res.NewVersion,
		"assetName":        res.AssetName,
		"sha256":           res.SHA256,
		"configBackup":     res.ConfigBackup,
		"targetPath":       res.TargetPath,
		"serviceRestarted": res.ServiceRestart,
	}
	human := fmt.Sprintf("Updated cloudedits %s -> %s (sha256=%s)", res.PreviousVersion, res.NewVersion, res.SHA256)
	if res.ConfigBackup != "" {
		human += "\nConfig backup: " + res.ConfigBackup
	}
	if res.ServiceRestart {
		human += "\nRestarted per-user service."
	}
	emitOutput(*jsonOut, out, human)
	return exitOK
}

func updateStatusCapMap(st *runstate.UpdateStatus) map[string]any {
	if st == nil {
		return nil
	}
	m := map[string]any{
		"enabled":         st.AutoUpdate,
		"currentVersion":  st.CurrentVersion,
		"updateAvailable": st.UpdateAvailable,
		"state":           st.State,
	}
	if st.AvailableVersion != "" {
		m["availableVersion"] = st.AvailableVersion
	}
	if st.Detail != "" {
		m["detail"] = st.Detail
	}
	if st.ReleaseURL != "" {
		m["releaseUrl"] = st.ReleaseURL
	}
	if !st.CheckedAt.IsZero() {
		m["checkedAt"] = st.CheckedAt.UTC().Format(time.RFC3339Nano)
	}
	if st.AppliedVersion != "" {
		m["appliedVersion"] = st.AppliedVersion
	}
	return m
}

func runAutoUpdateLoop(
	ctx context.Context,
	dataDir string,
	apiSrv *api.Server,
	status *statusReporter,
	logf func(string, ...any),
) {
	publish := func(st runstate.UpdateStatus) {
		stCopy := st
		if status != nil {
			status.update(func(rs *runstate.Status) {
				rs.Update = &stCopy
			})
		}
		if apiSrv != nil {
			apiSrv.SetUpdateStatus(updateStatusCapMap(&stCopy))
		}
	}

	initialEnabled := true
	if cfg, err := config.Load(dataDir); err == nil {
		initialEnabled = cfg.AutoUpdateEnabled()
	}
	publish(runstate.UpdateStatus{
		CurrentVersion: version,
		AutoUpdate:     initialEnabled,
		State:          "idle",
	})

	u := autoUpdateFactory(dataDir, "")
	var lastETag string
	var lastCheck *updater.CheckResult

	runOnce := func() {
		cfg, err := config.Load(dataDir)
		enabled := true
		if err == nil {
			enabled = cfg.AutoUpdateEnabled()
		}
		now := time.Now().UTC()
		if !enabled {
			publish(runstate.UpdateStatus{
				CurrentVersion: u.CurrentVersion,
				AutoUpdate:     false,
				State:          "skipped",
				Detail:         "auto-update disabled in config",
				CheckedAt:      now,
			})
			return
		}
		if skip, reason := u.ShouldSkipAutoUpdate(false); skip {
			publish(runstate.UpdateStatus{
				CurrentVersion: u.CurrentVersion,
				AutoUpdate:     true,
				State:          "skipped",
				Detail:         reason,
				CheckedAt:      now,
			})
			return
		}

		publish(runstate.UpdateStatus{
			CurrentVersion: u.CurrentVersion,
			AutoUpdate:     true,
			State:          "checking",
			CheckedAt:      now,
		})

		chkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		chk, err := u.Check(chkCtx, updater.CheckOptions{IfNoneMatch: lastETag})
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if logf != nil {
				logf("auto-update check warning: %v", err)
			}
			publish(runstate.UpdateStatus{
				CurrentVersion: u.CurrentVersion,
				AutoUpdate:     true,
				State:          "error",
				Detail:         err.Error(),
				CheckedAt:      time.Now().UTC(),
			})
			return
		}
		if chk.NotModified && lastCheck != nil {
			chk = lastCheck
		} else {
			if chk.ETag != "" {
				lastETag = chk.ETag
			}
			lastCheck = chk
		}
		if !chk.UpdateAvailable {
			publish(runstate.UpdateStatus{
				CurrentVersion:   u.CurrentVersion,
				AvailableVersion: chk.LatestVersion,
				UpdateAvailable:  false,
				AutoUpdate:       true,
				State:            "idle",
				ReleaseURL:       chk.ReleaseURL,
				CheckedAt:        time.Now().UTC(),
			})
			return
		}

		if apiSrv != nil && !apiSrv.IsIdleForUpdate() {
			publish(runstate.UpdateStatus{
				CurrentVersion:   u.CurrentVersion,
				AvailableVersion: chk.LatestVersion,
				UpdateAvailable:  true,
				AutoUpdate:       true,
				State:            "available",
				Detail:           "update ready; waiting for active exports and streams to finish",
				ReleaseURL:       chk.ReleaseURL,
				CheckedAt:        time.Now().UTC(),
			})
			return
		}

		publish(runstate.UpdateStatus{
			CurrentVersion:   u.CurrentVersion,
			AvailableVersion: chk.LatestVersion,
			UpdateAvailable:  true,
			AutoUpdate:       true,
			State:            "applying",
			Detail:           "downloading and verifying " + chk.LatestVersion,
			ReleaseURL:       chk.ReleaseURL,
			CheckedAt:        time.Now().UTC(),
		})

		applyCtx, applyCancel := context.WithTimeout(ctx, 5*time.Minute)
		res, err := u.Apply(applyCtx, updater.ApplyOptions{Check: chk})
		applyCancel()
		if err != nil {
			if logf != nil {
				logf("auto-update apply warning (%s): %v", chk.LatestVersion, err)
			}
			publish(runstate.UpdateStatus{
				CurrentVersion:   u.CurrentVersion,
				AvailableVersion: chk.LatestVersion,
				UpdateAvailable:  true,
				AutoUpdate:       true,
				State:            "error",
				Detail:           err.Error(),
				ReleaseURL:       chk.ReleaseURL,
				CheckedAt:        time.Now().UTC(),
			})
			return
		}

		if logf != nil {
			logf("auto-update applied %s -> %s (restarted=%v)", res.PreviousVersion, res.NewVersion, res.ServiceRestart)
		}
		publish(runstate.UpdateStatus{
			CurrentVersion:   u.CurrentVersion,
			AvailableVersion: res.NewVersion,
			UpdateAvailable:  false,
			AutoUpdate:       true,
			State:            "applied",
			Detail:           "updated to " + res.NewVersion,
			ReleaseURL:       chk.ReleaseURL,
			CheckedAt:        time.Now().UTC(),
			AppliedVersion:   res.NewVersion,
		})
	}

	delay := autoUpdateInitialDelay
	if delay <= 0 {
		delay = 2 * time.Minute
	}
	initTimer := time.NewTimer(delay)
	defer initTimer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-initTimer.C:
		runOnce()
	}

	interval := autoUpdateInterval
	if interval <= 0 {
		interval = 6 * time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce()
		}
	}
}

// Version returns the running binary version for the setup UI.
func (g *guiState) Version() string { return version }

// Setup can stay open across a background service update. Never offer to
// reinstall a release already running for this library, or to downgrade a
// newer Setup binary. A stopped server's status file is historical.
func updateVersion(live runstate.Live) string {
	if live.Running && (live.State == runstate.StateStarting || live.State == runstate.StateServing) && updater.IsNewer(live.Version, version) {
		return live.Version
	}
	return version
}

func (g *guiState) setupUpdater() *updater.Updater {
	u := autoUpdateFactory(g.dataDir, g.serviceName)
	u.CurrentVersion = updateVersion(runstate.Observe(g.dataDir))
	return u
}

// UpdateStatus returns the latest known update state for the setup UI.
func (g *guiState) UpdateStatus(_ context.Context) setupui.UpdateState {
	cfg := g.GetConfig()
	live := runstate.Observe(g.dataDir)
	current := updateVersion(live)
	g.mu.Lock()
	cached := g.lastUpdate
	g.mu.Unlock()
	if cached != nil && cached.CurrentVersion == current {
		out := *cached
		out.AutoUpdate = cfg.AutoUpdateEnabled()
		return out
	}
	if live.Running && live.Update != nil && live.Version == current && (live.Update.CurrentVersion == "" || live.Update.CurrentVersion == current) {
		out := setupui.UpdateState{
			CurrentVersion:   current,
			AvailableVersion: live.Update.AvailableVersion,
			UpdateAvailable:  live.Update.UpdateAvailable,
			AutoUpdate:       cfg.AutoUpdateEnabled(),
			State:            live.Update.State,
			Detail:           live.Update.Detail,
			ReleaseURL:       live.Update.ReleaseURL,
			AppliedVersion:   live.Update.AppliedVersion,
		}
		if !live.Update.CheckedAt.IsZero() {
			out.CheckedAt = live.Update.CheckedAt.UTC().Format(time.RFC3339Nano)
		}
		return out
	}
	return setupui.UpdateState{
		CurrentVersion: current,
		AutoUpdate:     cfg.AutoUpdateEnabled(),
		State:          "idle",
	}
}

// releaseStatus describes a normal update check even when a manual query bypasses the automatic update policy.
func releaseStatus(current, latest string) (string, bool) {
	installed, errInstalled := updater.ParseSemver(current)
	published, errPublished := updater.ParseSemver(latest)
	if errInstalled != nil || errPublished != nil {
		return "Could not compare the installed version with the latest release.", false
	}
	switch updater.CompareSemver(published, installed) {
	case 1:
		return fmt.Sprintf("Version %s is available.", latest), true
	case -1:
		return fmt.Sprintf("Installed version is newer than the latest release (%s).", latest), false
	default:
		return "Up to date.", false
	}
}

// CheckUpdate checks GitHub Releases for a newer version from the setup UI.
func (g *guiState) CheckUpdate(ctx context.Context) (setupui.UpdateState, error) {
	cfg := g.GetConfig()
	u := g.setupUpdater()
	chk, err := u.Check(ctx, updater.CheckOptions{Force: true})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err != nil {
		st := setupui.UpdateState{
			CurrentVersion: u.CurrentVersion,
			AutoUpdate:     cfg.AutoUpdateEnabled(),
			State:          "error",
			Detail:         err.Error(),
			CheckedAt:      now,
		}
		g.setLastUpdate(st)
		return st, err
	}
	detail, avail := releaseStatus(u.CurrentVersion, chk.LatestVersion)
	st := setupui.UpdateState{
		CurrentVersion:   u.CurrentVersion,
		AvailableVersion: chk.LatestVersion,
		UpdateAvailable:  avail,
		AutoUpdate:       cfg.AutoUpdateEnabled(),
		State:            "idle",
		ReleaseURL:       chk.ReleaseURL,
		CheckedAt:        now,
	}
	if avail {
		st.State = "available"
	}
	st.Detail = detail
	g.setLastUpdate(st)
	return st, nil
}

// ApplyUpdate downloads, verifies, and applies the latest release from the setup UI.
func (g *guiState) ApplyUpdate(ctx context.Context) (setupui.UpdateState, error) {
	cfg := g.GetConfig()
	u := g.setupUpdater()
	chk, err := u.Check(ctx, updater.CheckOptions{})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err != nil {
		st := setupui.UpdateState{
			CurrentVersion: u.CurrentVersion,
			AutoUpdate:     cfg.AutoUpdateEnabled(),
			State:          "error",
			Detail:         err.Error(),
			CheckedAt:      now,
		}
		g.setLastUpdate(st)
		return st, err
	}
	if chk.Skipped {
		st := setupui.UpdateState{
			CurrentVersion: u.CurrentVersion,
			AutoUpdate:     cfg.AutoUpdateEnabled(),
			State:          "skipped",
			Detail:         chk.SkipReason,
			CheckedAt:      now,
		}
		g.setLastUpdate(st)
		return st, nil
	}
	if !chk.UpdateAvailable {
		detail, _ := releaseStatus(u.CurrentVersion, chk.LatestVersion)
		st := setupui.UpdateState{
			CurrentVersion:   u.CurrentVersion,
			AvailableVersion: chk.LatestVersion,
			UpdateAvailable:  false,
			AutoUpdate:       cfg.AutoUpdateEnabled(),
			State:            "idle",
			Detail:           detail,
			ReleaseURL:       chk.ReleaseURL,
			CheckedAt:        now,
		}
		g.setLastUpdate(st)
		return st, nil
	}
	res, err := u.Apply(ctx, updater.ApplyOptions{Check: chk})
	if err != nil {
		st := setupui.UpdateState{
			CurrentVersion:   u.CurrentVersion,
			AvailableVersion: chk.LatestVersion,
			UpdateAvailable:  true,
			AutoUpdate:       cfg.AutoUpdateEnabled(),
			State:            "error",
			Detail:           err.Error(),
			ReleaseURL:       chk.ReleaseURL,
			CheckedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		}
		g.setLastUpdate(st)
		return st, err
	}
	st := setupui.UpdateState{
		CurrentVersion:   u.CurrentVersion,
		AvailableVersion: res.NewVersion,
		UpdateAvailable:  false,
		AutoUpdate:       cfg.AutoUpdateEnabled(),
		State:            "applied",
		Detail:           fmt.Sprintf("Updated to %s.", res.NewVersion),
		ReleaseURL:       chk.ReleaseURL,
		CheckedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		AppliedVersion:   res.NewVersion,
	}
	g.setLastUpdate(st)
	return st, nil
}

func (g *guiState) setLastUpdate(st setupui.UpdateState) {
	g.mu.Lock()
	cp := st
	g.lastUpdate = &cp
	g.mu.Unlock()
}
