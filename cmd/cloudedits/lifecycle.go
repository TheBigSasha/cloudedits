package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/thebigsasha/cloudedits/internal/auth"
	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/runstate"
	"github.com/thebigsasha/cloudedits/internal/service"
	"github.com/thebigsasha/cloudedits/internal/tsnetnode"
	"tailscale.com/tailcfg"
	"tailscale.com/types/logger"
)

// tsnetTestHooks points every tsnet node this binary starts at an in-process
// coordination server. Only tests set it; no flag or environment variable
// does.
var tsnetTestHooks struct {
	ControlURL string
	Logf       logger.Logf
	CertPair   func(ctx context.Context, domain string) (certPEM, keyPEM []byte, err error)
}

func tsnetOptions(cfg *config.Config, authKey string) tsnetnode.Options {
	return tsnetnode.Options{
		Hostname:    cfg.Hostname,
		StateDir:    tsnetnode.StateDir(cfg.DataDir),
		AuthKey:     authKey,
		OwnerUserID: tailcfg.UserID(cfg.OwnerUserID),
		ControlURL:  tsnetTestHooks.ControlURL,
		Logf:        tsnetTestHooks.Logf,
		CertPair:    tsnetTestHooks.CertPair,
	}
}

// enrollResult is what joining the tailnet produced.
type enrollResult struct {
	FQDN        string
	TailscaleIP string
	OwnerUserID int64
	OwnerLogin  string
	Tagged      bool
	// HTTPSEnabled is false when the tailnet has MagicDNS or HTTPS
	// certificates turned off; the node is enrolled either way.
	HTTPSEnabled bool
}

// errServerRunning reports that a server owns the data directory, so its
// tailnet identity cannot be used by a second node at the same time.
var errServerRunning = errors.New("the library server is running from this data directory; stop it first (cloudedits service uninstall, or stop the serve process)")

// enrollNode joins the tailnet with authKey and records the node's address in
// the config. It is the only enrolment path: setup and the setup wizard both
// call it, and serve brings the same node up from its saved state. The key is
// handed to tsnet in memory only. The node is shut down again before
// returning, so whoever serves next owns it alone.
func enrollNode(ctx context.Context, cfg *config.Config, authKey string) (enrollResult, error) {
	lock, err := runstate.Acquire(cfg.DataDir)
	if errors.Is(err, runstate.ErrLocked) {
		return enrollResult{}, errServerRunning
	}
	if err != nil {
		return enrollResult{}, err
	}
	defer func() { _ = lock.Release() }()

	node, err := tsnetnode.Start(ctx, tsnetOptions(cfg, authKey))
	var res enrollResult
	if node != nil {
		res.FQDN, res.TailscaleIP = node.FQDN(), node.TailscaleIP()
		res.OwnerUserID, res.OwnerLogin, res.Tagged = int64(node.OwnerUserID()), node.OwnerLogin(), node.IsTagged()
		_ = node.Close()
	}
	httpsOff := errors.Is(err, tsnetnode.ErrHTTPSNotEnabled)
	if err != nil && !httpsOff {
		return enrollResult{}, redactKey(err, authKey)
	}
	res.HTTPSEnabled = !httpsOff
	if recErr := recordNodeIdentity(cfg.DataDir, res.FQDN, res.TailscaleIP); recErr != nil {
		return res, fmt.Errorf("save node address: %w", recErr)
	}
	if recErr := recordNodeOwner(cfg.DataDir, res.OwnerUserID, res.OwnerLogin); recErr != nil {
		return res, fmt.Errorf("save owner user id: %w", recErr)
	}
	return res, nil
}

// libraryEnrolled reports whether the library has joined a tailnet: the
// node has saved state and an enrolment recorded the address the tailnet
// gave it. A rejected auth key also leaves node state behind (an
// unregistered node key), so the state file alone does not mean enrolled.
func libraryEnrolled(dataDir string) bool {
	if !tsnetnode.Enrolled(tsnetnode.StateDir(dataDir)) {
		return false
	}
	cfg, err := config.Load(dataDir)
	return err == nil && (cfg.TailscaleIP != "" || cfg.PublicURL != "")
}

// redactKey removes the auth key from an error message before it is shown.
func redactKey(err error, key string) error {
	if err == nil || strings.TrimSpace(key) == "" || !strings.Contains(err.Error(), key) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), key, "[auth key]"))
}

// serveArgs is the serve invocation a service runs for this data dir: over
// the tailnet once the node is enrolled, otherwise on the configured
// loopback address. An unenrolled `serve --tsnet` would wait for an
// interactive login nobody can complete, so it is never installed.
func serveArgs(dataDir, goos string) []string {
	args := []string{"serve"}
	if libraryEnrolled(dataDir) {
		args = append(args, "--tsnet")
	}
	args = append(args, "--data-dir", dataDir)
	if goos == "windows" {
		// Task Scheduler does not capture output; the server writes its
		// own log and releases the console window it was started with.
		args = append(args, "--log-file", serveLogPath(dataDir))
	}
	return args
}

func serveLogPath(dataDir string) string { return filepath.Join(dataDir, "logs", "serve.log") }

// newServiceManager is replaced in tests.
var newServiceManager = service.New

// executablePath is replaced in tests.
var executablePath = os.Executable

func serviceSpec(m service.Manager, name, dataDir string) (service.Spec, error) {
	exe, err := executablePath()
	if err != nil {
		return service.Spec{}, err
	}
	exe, err = service.ResolveExecutable(exe, os.Getenv)
	if err != nil {
		return service.Spec{}, err
	}
	if name == "" {
		name = m.DefaultName()
	}
	spec := service.Spec{
		Name:       name,
		Executable: exe,
		Args:       serveArgs(dataDir, runtime.GOOS),
		LogPath:    serveLogPath(dataDir),
		WorkingDir: dataDir,
	}
	if runtime.GOOS == "windows" {
		if u, err := user.Current(); err == nil {
			spec.User = u.Username
		}
	}
	return spec, nil
}

// installService registers (or re-registers) the per-user service that runs
// serve for dataDir and starts it. setup --install-service, the service
// command and the setup wizard all go through here.
func installService(ctx context.Context, name, dataDir string) (service.Status, service.Spec, error) {
	m, err := newServiceManager()
	if err != nil {
		return service.Status{}, service.Spec{}, err
	}
	spec, err := serviceSpec(m, name, dataDir)
	if err != nil {
		return service.Status{}, spec, err
	}
	st, err := m.Install(ctx, spec)
	return st, spec, err
}

func uninstallService(ctx context.Context, name string) (service.Status, error) {
	m, err := newServiceManager()
	if err != nil {
		return service.Status{}, err
	}
	if name == "" {
		name = m.DefaultName()
	}
	return m.Uninstall(ctx, name)
}

func serviceStatus(ctx context.Context, name string) (service.Status, error) {
	m, err := newServiceManager()
	if err != nil {
		return service.Status{}, err
	}
	if name == "" {
		name = m.DefaultName()
	}
	return m.Status(ctx, name)
}

// waitForServer waits until the server for dataDir reports serving, has
// failed, or timeout passes, and returns what it last saw.
func waitForServer(ctx context.Context, dataDir string, timeout time.Duration) runstate.Live {
	deadline := time.Now().Add(timeout)
	for {
		live := runstate.Observe(dataDir)
		if (live.Running && live.State == runstate.StateServing) || time.Now().After(deadline) {
			return live
		}
		select {
		case <-ctx.Done():
			return live
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// actionEnableHTTPS is the admin-console step a tailnet without MagicDNS or
// HTTPS certificates needs before the library can serve.
const actionEnableHTTPS = "Enable MagicDNS and HTTPS Certificates at https://login.tailscale.com/admin/dns"

// statusReporter serializes updates to the status file of the data dir this
// process owns.
type statusReporter struct {
	mu      sync.Mutex
	dataDir string
	st      runstate.Status
}

func newStatusReporter(dataDir string) *statusReporter {
	r := &statusReporter{dataDir: dataDir, st: runstate.Status{
		PID: os.Getpid(), Version: version, State: runstate.StateStarting, StartedAt: time.Now().UTC(),
	}}
	r.update(func(*runstate.Status) {})
	return r
}

func (r *statusReporter) update(fn func(*runstate.Status)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(&r.st)
	if err := runstate.WriteStatus(r.dataDir, r.st); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not write %s: %v\n", runstate.StatusPath(r.dataDir), err)
	}
}

// selfCheckInterval is how often a tailnet server re-runs its reachability
// checks; certificates renew on their own, this only keeps doctor current.
const selfCheckInterval = 6 * time.Hour

// selfCheckLoop records whether the tailnet can resolve this node and whether
// its HTTPS certificate is valid, right after the listener comes up and then
// every selfCheckInterval. The first HTTPS check also obtains the
// certificate, so the first phone to connect does not wait for it.
func selfCheckLoop(ctx context.Context, node *tsnetnode.Node, status *statusReporter, logf func(string, ...any)) {
	for {
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		dnsErr := node.CheckMagicDNS(checkCtx)
		notAfter, httpsErr := node.CheckHTTPS(checkCtx, nil)
		cancel()
		if ctx.Err() != nil {
			return
		}
		now := time.Now().UTC()
		status.update(func(st *runstate.Status) {
			st.MagicDNS = checkResult(dnsErr, "resolves to "+node.TailscaleIP(), now)
			st.HTTPS = checkResult(httpsErr, "certificate valid for "+node.FQDN(), now)
			st.CertNotAfter = nil
			if httpsErr == nil {
				na := notAfter.UTC()
				st.CertNotAfter = &na
			}
		})
		for _, err := range []error{dnsErr, httpsErr} {
			if err != nil {
				logf("self-check: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(selfCheckInterval):
		}
	}
}

func checkResult(err error, okDetail string, at time.Time) *runstate.Check {
	if err != nil {
		return &runstate.Check{OK: false, Detail: err.Error(), CheckedAt: at}
	}
	return &runstate.Check{OK: true, Detail: okDetail, CheckedAt: at}
}

func bindStatusScanObserver(idx *index.Index, status *statusReporter) {
	idx.SetScanObserver(index.ScanObserver{
		OnStart: func() {
			status.update(func(st *runstate.Status) {
				st.Scanning = true
				st.ScanTotal = 0
				st.ScanProcessed = 0
			})
		},
		OnTotal: func(total int) {
			status.update(func(st *runstate.Status) {
				if total >= 0 {
					st.ScanTotal = total
				}
			})
		},
		OnProgress: func(indexed int) {
			status.update(func(st *runstate.Status) {
				if indexed >= 0 {
					st.IndexedAssets = indexed
					st.ScanProcessed = indexed
				}
			})
		},
		OnFinish: func(indexed int, scanErr error) {
			status.update(func(st *runstate.Status) {
				st.Scanning = false
				if indexed >= 0 {
					st.IndexedAssets = indexed
					st.ScanProcessed = indexed
				}
				if scanErr != nil {
					if !errors.Is(scanErr, context.Canceled) {
						st.LastScanError = scanErr.Error()
					}
				} else {
					st.LastScanError = ""
				}
			})
		},
	})
}

var configReloadInterval = 2 * time.Second

type folderReloader interface {
	Folders() []config.FolderConfig
	SetFolders(ctx context.Context, folders []config.FolderConfig) error
	Count(ctx context.Context, f index.Filter) (int, error)
}

func folderPaths(folders []config.FolderConfig) []string {
	out := make([]string, 0, len(folders))
	for _, f := range folders {
		out = append(out, f.Path)
	}
	return out
}

func containsFolderPath(paths []string, target string) bool {
	for _, p := range paths {
		if config.SameFolderPath(p, target) {
			return true
		}
	}
	return false
}

// diffLoadedFolders returns configured folder paths missing from loaded and
// loaded paths absent from configured.
func diffLoadedFolders(loaded []string, configured []config.FolderConfig) (missing, extra []string) {
	cfgPaths := folderPaths(configured)
	for _, p := range cfgPaths {
		if !containsFolderPath(loaded, p) {
			missing = append(missing, p)
		}
	}
	for _, p := range loaded {
		if !containsFolderPath(cfgPaths, p) {
			extra = append(extra, p)
		}
	}
	return missing, extra
}

func mergeCLIExtraFolders(base, cliExtra []config.FolderConfig) []config.FolderConfig {
	merged := make([]config.FolderConfig, 0, len(base)+len(cliExtra))
	merged = append(merged, base...)
	for _, cf := range cliExtra {
		if containsFolderPath(folderPaths(merged), cf.Path) {
			continue
		}
		id := cf.ID
		for n := len(merged); ; n++ {
			collision := false
			for _, existing := range merged {
				if existing.ID == id {
					collision = true
					break
				}
			}
			if !collision {
				break
			}
			id = config.MakeFolderID(cf.Label, n)
		}
		cf.ID = id
		merged = append(merged, cf)
	}
	return merged
}

func foldersEqual(a, b []config.FolderConfig) bool {
	if len(a) != len(b) {
		return false
	}
	ac := slices.Clone(a)
	bc := slices.Clone(b)
	sort.Slice(ac, func(i, j int) bool { return ac[i].ID < ac[j].ID })
	sort.Slice(bc, func(i, j int) bool { return bc[i].ID < bc[j].ID })
	for i := range ac {
		if ac[i].ID != bc[i].ID || ac[i].Label != bc[i].Label || !config.SameFolderPath(ac[i].Path, bc[i].Path) {
			return false
		}
	}
	return true
}

type configSnapshot struct {
	known   bool
	exists  bool
	modTime time.Time
	size    int64
	raw     []byte
}

func readConfigSnapshot(path string) (configSnapshot, error) {
	var (
		info os.FileInfo
		err  error
	)
	for attempt := 0; attempt < 5; attempt++ {
		info, err = os.Stat(path)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if errors.Is(err, os.ErrNotExist) {
		return configSnapshot{known: true, exists: false}, nil
	}
	if err != nil {
		return configSnapshot{}, err
	}
	var raw []byte
	for attempt := 0; attempt < 5; attempt++ {
		raw, err = os.ReadFile(path)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if errors.Is(err, os.ErrNotExist) {
		return configSnapshot{known: true, exists: false}, nil
	}
	if err != nil {
		return configSnapshot{}, err
	}
	return configSnapshot{
		known:   true,
		exists:  true,
		modTime: info.ModTime(),
		size:    info.Size(),
		raw:     raw,
	}, nil
}

func (s configSnapshot) sameAs(other configSnapshot) bool {
	if !s.known || !other.known || s.exists != other.exists {
		return false
	}
	if !s.exists {
		return true
	}
	return s.modTime.Equal(other.modTime) && s.size == other.size && bytes.Equal(s.raw, other.raw)
}

func reloadConfigFoldersOnce(
	ctx context.Context,
	dataDir string,
	cliExtra []config.FolderConfig,
	idx folderReloader,
	applyAuth func(*config.Config),
	status *statusReporter,
	prev *configSnapshot,
	logf func(string, ...any),
) {
	snap, err := readConfigSnapshot(config.ConfigPath(dataDir))
	if err != nil {
		return
	}
	if snap.sameAs(*prev) {
		return
	}
	newCfg, err := config.Load(dataDir)
	if err != nil {
		if logf != nil {
			logf("config reload warning: %v", err)
		}
		return
	}
	if applyAuth != nil {
		applyAuth(newCfg)
	}
	desired := mergeCLIExtraFolders(newCfg.Folders, cliExtra)
	if foldersEqual(desired, idx.Folders()) {
		*prev = snap
		return
	}
	if err := idx.SetFolders(ctx, desired); err != nil {
		if logf != nil && ctx.Err() == nil {
			logf("config reload SetFolders warning: %v", err)
		}
		return
	}
	*prev = snap
	loaded := folderPaths(idx.Folders())
	cnt, cerr := idx.Count(ctx, index.Filter{})
	if status != nil {
		status.update(func(st *runstate.Status) {
			st.LoadedFolders = loaded
			if cerr == nil {
				st.IndexedAssets = cnt
			}
		})
	}
	if logf != nil {
		logf("reloaded configured folders (%d)", len(loaded))
	}
}

// configReloadLoop polls config.json and applies live folder additions or
// removals to the running index and status file, and access provider changes
// (a library PIN set, changed or cleared) to the running Gate.
func configReloadLoop(
	ctx context.Context,
	dataDir string,
	cliExtra []config.FolderConfig,
	idx folderReloader,
	applyAuth func(*config.Config),
	status *statusReporter,
	logf func(string, ...any),
) {
	var prev configSnapshot
	reloadConfigFoldersOnce(ctx, dataDir, cliExtra, idx, applyAuth, status, &prev, logf)
	interval := configReloadInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reloadConfigFoldersOnce(ctx, dataDir, cliExtra, idx, applyAuth, status, &prev, logf)
		}
	}
}

func openLogFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// gateReloader returns the config-reload hook that keeps the running Gate's
// access provider in step with config.json. A change builds the new provider
// and swaps it in, which signs out every open session. A config that names an
// unusable provider leaves the current one in place and says so: it never
// falls back to a weaker provider.
func gateReloader(gate *auth.Gate, initial *config.Config) func(*config.Config) {
	applied := *initial
	return func(next *config.Config) {
		if next.SameAuth(&applied) {
			return
		}
		p, err := auth.NewProvider(next.AuthSpec())
		if err != nil {
			fmt.Fprintf(os.Stderr, "config reload: keeping access provider %q: %v\n", gate.Provider().Mode(), err)
			return
		}
		gate.SetProvider(p)
		applied = *next
		fmt.Fprintf(os.Stderr, "access provider is now %q; open sessions were signed out\n", p.Mode())
	}
}
