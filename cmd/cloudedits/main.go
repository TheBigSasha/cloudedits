// Command cloudedits is the single-binary remote photo library server for
// hdr.toys, supporting Desktop Setup GUI, Headless CLI, and Docker/NAS modes.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/thebigsasha/cloudedits/internal/api"
	"github.com/thebigsasha/cloudedits/internal/auth"
	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/handoff"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/qr"
	"github.com/thebigsasha/cloudedits/internal/runstate"
	"github.com/thebigsasha/cloudedits/internal/service"
	"github.com/thebigsasha/cloudedits/internal/setupui"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
	"github.com/thebigsasha/cloudedits/internal/thumb"
	"github.com/thebigsasha/cloudedits/internal/tsnetnode"
	"golang.org/x/term"
)

const (
	exitOK             = 0
	exitUsage          = 2
	exitActionRequired = 3
	exitStorage        = 4
)

var version = "dev"

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	if strings.TrimSpace(v) != "" {
		*s = append(*s, v)
	}
	return nil
}

var (
	isLaunchedFromDesktop = launchedDirectlyFromDesktop
	runGUIFromDesktop     = func() int {
		releaseOwnConsole()
		return cmdGUI(nil)
	}
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		if isLaunchedFromDesktop() {
			return runGUIFromDesktop()
		}
		printUsage()
		return exitUsage
	}
	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "setup":
		return cmdSetup(rest)
	case "serve":
		return cmdServe(rest)
	case "status":
		return cmdStatus(rest)
	case "doctor":
		return cmdDoctor(rest)
	case "folders":
		return cmdFolders(rest)
	case "models":
		return cmdModels(rest)
	case "pin":
		return cmdPIN(rest)
	case "qr":
		return cmdQR(rest)
	case "docker-init":
		return cmdDockerInit(rest)
	case "service":
		return cmdService(rest)
	case "update":
		return cmdUpdate(rest)
	case "gui":
		return cmdGUI(rest)
	case "version", "--version", "-v":
		return cmdVersion(rest)
	case "help", "--help", "-h":
		printUsage()
		return exitOK
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		printUsage()
		return exitUsage
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `cloudedits — single-binary remote photo library server for hdr.toys

Usage:
  cloudedits <command> [flags]

Commands:
  setup        Configure photo folders, join the tailnet, optionally --install-service (--json)
  serve        Run the Remote Library HTTP API v1 server (--listen or --tsnet)
  service      Keep serve running at login: install | uninstall | status (--json)
  update       Check for or install signed/verified releases preserving all state (--check, --version, --force, --json)
  status       Show library config, folders, and index summary (--json)
  doctor       Check folders, sidecars, index, tailnet, server, MagicDNS, HTTPS (exit 0/3/4, --json)
  folders      Manage configured photo folders: list | add <dir> | remove <dir|id>
  models       Optional depth/denoise AI models: list | recommend | install [--preset auto|compact|standard|large] | remove <id>
  pin          Set, clear, or check the optional 4-6 digit library PIN: set (reads stdin) | clear | status
  qr           Print terminal UTF-8 QR code for library or asset (--asset <id>)
  docker-init  Generate docker-compose.yml and .env.example for NAS/Docker
  gui          Launch loopback browser setup wizard (--no-browser supported)
  version      Print version (--json supported)`)
}

type versionInfo struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
}

func cmdVersion(args []string) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	info := versionInfo{
		Version: version,
		OS:      runtime.GOOS,
		Arch:    runtime.GOARCH,
	}
	emitOutput(*jsonOut, info, fmt.Sprintf("cloudedits %s", version))
	return exitOK
}

func cmdPIN(args []string) int {
	fs := flag.NewFlagSet("pin", flag.ContinueOnError)
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "config/index directory")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	// Accept flags before or after the subcommand ("pin set --json").
	var action string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	rest := fs.Args()
	if action == "" && len(rest) > 0 {
		action, rest = rest[0], rest[1:]
	}
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		action = "status"
	}
	const usage = "usage: cloudedits pin [--data-dir DIR] [set | clear | status] (set reads the PIN from stdin)"
	// Go's flag package stops at the first positional argument, so a flag written after one
	// (`pin clear extra --data-dir DIR`) is left in rest, unparsed, and the command would run
	// against the default data directory. Refuse before touching any config.
	for _, a := range rest {
		if strings.HasPrefix(a, "-") {
			return failOut(*jsonOut, exitUsage, "flags go before the action ("+a+" was not applied): "+usage, nil)
		}
	}
	if action != "set" && len(rest) > 0 {
		return failOut(*jsonOut, exitUsage, usage, nil)
	}
	cfg, err := config.Load(*dataDir)
	if err != nil {
		return failOut(*jsonOut, exitStorage, "load config failed", err)
	}
	switch action {
	case "status":
		msg := "Library PIN is not set."
		if cfg.PINEnabled() {
			msg = "Library PIN is enabled."
		}
		emitOutput(*jsonOut, map[string]any{"ok": true, "pinEnabled": cfg.PINEnabled()}, msg)
		return exitOK
	case "set":
		if len(rest) > 0 {
			// A PIN on the command line is visible to every local user in
			// the process list and lands in shell history.
			return failOut(*jsonOut, exitUsage, "pass the PIN on stdin, not as an argument: "+usage, nil)
		}
		pin, err := readPIN(os.Stdin, os.Stderr)
		if err != nil {
			return failOut(*jsonOut, exitUsage, "read PIN", err)
		}
		if err := cfg.SetPIN(pin); err != nil {
			return failOut(*jsonOut, exitUsage, "invalid PIN", err)
		}
		if !cfg.PINEnabled() {
			return failOut(*jsonOut, exitUsage, "no PIN on stdin", nil)
		}
	case "clear", "remove", "off":
		_ = cfg.SetPIN("")
	default:
		return failOut(*jsonOut, exitUsage, usage, nil)
	}
	if err := config.Save(cfg); err != nil {
		return failOut(*jsonOut, exitStorage, "save config failed", err)
	}
	msg := "Library PIN cleared. A running server applies this within seconds."
	if cfg.PINEnabled() {
		msg = "Library PIN set. A running server applies it within seconds and signs out open sessions."
	}
	emitOutput(*jsonOut, map[string]any{"ok": true, "pinEnabled": cfg.PINEnabled()}, msg)
	return exitOK
}

// readPIN reads one PIN from in: without echo when in is a terminal (asking
// twice), otherwise the first line.
func readPIN(in *os.File, prompt io.Writer) (string, error) {
	if fd := int(in.Fd()); term.IsTerminal(fd) {
		read := func(label string) (string, error) {
			_, _ = fmt.Fprint(prompt, label)
			b, err := term.ReadPassword(fd)
			_, _ = fmt.Fprintln(prompt)
			return strings.TrimSpace(string(b)), err
		}
		first, err := read("Library PIN (4-6 digits): ")
		if err != nil {
			return "", err
		}
		second, err := read("Repeat PIN: ")
		if err != nil {
			return "", err
		}
		if first != second {
			return "", errors.New("the PINs do not match")
		}
		return first, nil
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func cmdSetup(args []string) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	var folders stringSliceFlag
	fs.Var(&folders, "folder", "photo folder path (repeatable)")
	hostname := fs.String("hostname", "", "Tailscale node hostname (default: keep the configured one, initially \"library\")")
	name := fs.String("name", "", "Library display name")
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "rebuildable index/cache/state directory")
	sidecarDir := fs.String("sidecar-dir", "", "optional external sidecar directory for :ro mounts")
	importDir := fs.String("import-dir", "", "optional destination folder for tethered and remote photo uploads")
	exportDir := fs.String("export-dir", "", "optional destination folder for server-side batch exports (default: <folder>/.hdrtoys/exports)")
	var exportCmd stringSliceFlag
	fs.Var(&exportCmd, "export-command", "external export runner command argument (repeatable, or JSON string array)")
	var inferenceCmd stringSliceFlag
	fs.Var(&inferenceCmd, "inference-command", "external depth/denoise inference runner command argument (repeatable, or JSON string array)")
	var combineCmd stringSliceFlag
	fs.Var(&combineCmd, "combine-command", "external multi-image combine/stitch runner command argument (repeatable, or JSON string array)")
	authKeyStdin := fs.Bool("tailscale-auth-key-stdin", false, "read one-time Tailscale auth key from stdin")
	ownerUserID := fs.Int64("owner-user-id", 0, "pin the Tailscale numeric UserID authorized as owner (required for tagged auth keys; also CLOUDEDITS_OWNER_USER_ID)")
	installSvc := fs.Bool("install-service", false, "install and start a per-user service (launchd, systemd --user or a Task Scheduler logon task) that runs serve with this config")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	cfg, err := config.Load(*dataDir)
	if err != nil {
		return failOut(*jsonOut, exitStorage, "load config failed", err)
	}
	if strings.TrimSpace(*hostname) != "" {
		cfg.Hostname = strings.TrimSpace(*hostname)
	}
	if strings.TrimSpace(*name) != "" {
		cfg.LibraryName = strings.TrimSpace(*name)
	}
	if strings.TrimSpace(*sidecarDir) != "" {
		cfg.SidecarDir = strings.TrimSpace(*sidecarDir)
	}
	if *ownerUserID < 0 {
		return failOut(*jsonOut, exitUsage, "--owner-user-id must be a positive Tailscale UserID", nil)
	}
	if *ownerUserID > 0 {
		cfg.OwnerUserID = *ownerUserID
	}
	for _, f := range folders {
		if _, err := cfg.AddFolder(f, ""); err != nil {
			return failOut(*jsonOut, exitStorage, "invalid folder "+f, err)
		}
	}
	if strings.TrimSpace(*importDir) != "" {
		if err := cfg.SetImportDir(*importDir); err != nil {
			return failOut(*jsonOut, exitStorage, "invalid import-dir "+*importDir, err)
		}
	}
	if strings.TrimSpace(*exportDir) != "" {
		if err := cfg.SetExportDir(*exportDir); err != nil {
			return failOut(*jsonOut, exitStorage, "invalid export-dir "+*exportDir, err)
		}
	}
	if len(exportCmd) > 0 {
		parsed, err := parseExportCommand(exportCmd)
		if err != nil {
			return failOut(*jsonOut, exitUsage, "invalid export-command", err)
		}
		cfg.ExportCommand = parsed
	}
	if len(inferenceCmd) > 0 {
		parsed, err := parseExportCommand(inferenceCmd)
		if err != nil {
			return failOut(*jsonOut, exitUsage, "invalid inference-command", err)
		}
		cfg.InferenceCommand = parsed
	}
	if len(combineCmd) > 0 {
		parsed, err := parseExportCommand(combineCmd)
		if err != nil {
			return failOut(*jsonOut, exitUsage, "invalid combine-command", err)
		}
		cfg.CombineCommand = parsed
	}
	if err := config.Save(cfg); err != nil {
		return failOut(*jsonOut, exitStorage, "save config failed", err)
	}

	var authKey string
	if *authKeyStdin {
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		authKey = strings.TrimSpace(line)
		if authKey == "" {
			return failOut(*jsonOut, exitUsage, "no auth key on stdin", nil)
		}
	} else if envKey := strings.TrimSpace(os.Getenv("TS_AUTHKEY")); envKey != "" {
		authKey = envKey
	}

	res := map[string]any{
		"ok":          true,
		"libraryId":   cfg.LibraryID,
		"libraryName": cfg.LibraryName,
		"hostname":    cfg.Hostname,
		"dataDir":     cfg.DataDir,
		"sidecarDir":  cfg.SidecarDir,
		"importDir":   cfg.ImportDir,
		"exportDir":   cfg.ExportDir,
		"folders":     cfg.Folders,
		"pinEnabled":  cfg.PINEnabled(),
	}
	if len(cfg.ExportCommand) > 0 {
		res["exportCommand"] = cfg.ExportCommand
	}
	if len(cfg.InferenceCommand) > 0 {
		res["inferenceCommand"] = cfg.InferenceCommand
	}
	if len(cfg.CombineCommand) > 0 {
		res["combineCommand"] = cfg.CombineCommand
	}
	code := exitOK
	var human []string
	human = append(human, fmt.Sprintf("Configured %d folder(s) in %s (hostname=%s)", len(cfg.Folders), cfg.DataDir, cfg.Hostname))

	if authKey != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		enrolled, err := enrollNode(ctx, cfg, authKey)
		cancel()
		if err != nil {
			return failOut(*jsonOut, exitActionRequired, "Tailscale registration failed", err)
		}
		res["fqdn"], res["tailscaleIp"] = enrolled.FQDN, enrolled.TailscaleIP
		if enrolled.OwnerUserID > 0 {
			res["ownerUserId"] = enrolled.OwnerUserID
		}
		if enrolled.FQDN != "" {
			res["url"] = "https://" + enrolled.FQDN
			human = append(human, "Joined the tailnet as https://"+enrolled.FQDN)
		}
		if enrolled.Tagged && enrolled.OwnerUserID == 0 {
			res["warning"] = "enrolled as a tagged Tailscale node with no owner UserID; tailnet peer auth fails closed until --owner-user-id (or CLOUDEDITS_OWNER_USER_ID / --require-token) is configured"
			human = append(human, "WARNING: tagged Tailscale node has no owner UserID; tailnet peer auth fails closed until --owner-user-id (or --require-token) is set")
		}
		if !enrolled.HTTPSEnabled {
			res["ok"] = false
			res["actionRequired"] = actionEnableHTTPS
			code = exitActionRequired
			human = append(human, "ACTION REQUIRED: "+actionEnableHTTPS)
		}
	}
	res["enrolled"] = libraryEnrolled(cfg.DataDir)
	res["serveCommand"] = append([]string{"cloudedits"}, serveArgs(cfg.DataDir, runtime.GOOS)...)

	res["serviceInstalled"] = false
	if *installSvc {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		st, spec, err := installService(ctx, "", cfg.DataDir)
		if err != nil {
			cancel()
			res["ok"] = false
			res["serviceError"] = err.Error()
			emitOutput(*jsonOut, res, strings.Join(append(human,
				"ERROR: could not install the service: "+err.Error(),
				"Run the server yourself with: "+strings.Join(res["serveCommand"].([]string), " ")), "\n"))
			return exitActionRequired
		}
		live := waitForServer(ctx, cfg.DataDir, 30*time.Second)
		cancel()
		res["serviceInstalled"] = st.Installed
		res["service"] = st
		res["serviceArgs"] = spec.Args
		res["server"] = live
		human = append(human, fmt.Sprintf("Installed %s service %s (%s)", st.Manager, st.Name, st.UnitPath))
		switch {
		case live.Running && live.State == runstate.StateServing:
			human = append(human, "Serving "+live.URL)
		case live.Error != "":
			human = append(human, "The server reported: "+live.Error)
			if code == exitOK {
				code = exitActionRequired
				res["ok"] = false
			}
		default:
			human = append(human, "The service is starting; check it with: cloudedits doctor")
		}
	} else {
		human = append(human, "Start the server with: "+strings.Join(res["serveCommand"].([]string), " "),
			"or keep it running with: cloudedits service install")
	}
	res["guidance"] = map[string]any{
		"tailscaleExplainer": "Tailscale creates a private, encrypted network between your own devices — your photos stream directly from this computer to your phone without going through a cloud server.",
		"tailscaleVideoUrl":  "https://www.youtube.com/watch?v=TvB6HBcyKU4",
		"tailscaleDocsUrl":   "https://tailscale.com/kb/1017/install",
		"authKeysUrl":        "https://login.tailscale.com/admin/settings/keys",
		"dnsAndHttpsUrl":     "https://login.tailscale.com/admin/dns",
		"dnsAndHttpsWhy":     "Enabling MagicDNS and HTTPS Certificates gives your library a clean https://<name>.<tailnet>.ts.net URL with automatic trusted TLS required by mobile browsers.",
		"clientReminder":     "Connect this host and every phone/tablet/computer you edit from to the same Tailscale account.",
		"clientApps": map[string]string{
			"ios":     "https://apps.apple.com/app/tailscale/id1470499037",
			"android": "https://play.google.com/store/apps/details?id=com.tailscale.ipn",
			"desktop": "https://tailscale.com/download",
		},
	}
	human = append(human,
		"New to Tailscale? Video: https://www.youtube.com/watch?v=TvB6HBcyKU4 | Docs: https://tailscale.com/kb/1017/install",
		"Tailscale client apps (sign in with the same account on your phone & computers):",
		"  iOS:     https://apps.apple.com/app/tailscale/id1470499037",
		"  Android: https://play.google.com/store/apps/details?id=com.tailscale.ipn",
		"  Desktop: https://tailscale.com/download",
	)
	emitOutput(*jsonOut, res, strings.Join(human, "\n"))
	return code
}

func cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var folders stringSliceFlag
	fs.Var(&folders, "folder", "photo folder path (repeatable; overrides or supplements config)")
	listen := fs.String("listen", "", "HTTP listen address (default 127.0.0.1:8787 when --tsnet is false)")
	useTsnet := fs.Bool("tsnet", false, "serve HTTPS :443 over embedded tailscale.com/tsnet")
	hostname := fs.String("hostname", "", "Tailscale hostname override")
	name := fs.String("name", "", "library name override")
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "rebuildable index/cache/state directory")
	sidecarDir := fs.String("sidecar-dir", "", "optional external sidecar directory (keeps source folders strictly read-only)")
	importDir := fs.String("import-dir", strings.TrimSpace(os.Getenv("CLOUDEDITS_IMPORT_DIR")), "optional destination folder for tethered and remote photo uploads")
	exportDir := fs.String("export-dir", strings.TrimSpace(os.Getenv("CLOUDEDITS_EXPORT_DIR")), "optional destination folder for server-side batch exports (default: <folder>/.hdrtoys/exports)")
	var exportCmd stringSliceFlag
	fs.Var(&exportCmd, "export-command", "external export runner command argument (repeatable, or JSON string array; also CLOUDEDITS_EXPORT_COMMAND)")
	var inferenceCmd stringSliceFlag
	fs.Var(&inferenceCmd, "inference-command", "external depth/denoise inference runner command argument (repeatable, or JSON string array; also CLOUDEDITS_INFERENCE_COMMAND)")
	var combineCmd stringSliceFlag
	fs.Var(&combineCmd, "combine-command", "external multi-image combine/stitch runner command argument (repeatable, or JSON string array; also CLOUDEDITS_COMBINE_COMMAND)")
	scratchName := fs.String("scratch-name", "", "optional scratch library label advertised in /capabilities")
	requireToken := fs.Bool("require-token", false, "require Authorization: Bearer token on authenticated endpoints")
	token := fs.String("token", strings.TrimSpace(os.Getenv("CLOUDEDITS_TOKEN")), "static bearer token (prefer the CLOUDEDITS_TOKEN environment variable: flags are visible to other local users)")
	publicURL := fs.String("public-url", "", "override public base URL for redirects and handoff links")
	noWatch := fs.Bool("no-watch", false, "do not follow folder changes after the initial scan")
	var allowOrigins stringSliceFlag
	fs.Var(&allowOrigins, "allow-origin", "additional browser origin allowed to call the API, e.g. https://preview.example or https://*.example.com (repeatable; the hdr.toys editor and this server's own URL are always allowed)")
	allowDevNetwork := fs.Bool("allow-dev-apis-on-network", false, "permit a dev_apis test build to listen beyond loopback")
	ownerUserID := fs.Int64("owner-user-id", 0, "pin the Tailscale numeric UserID authorized as owner (required for tagged nodes; also CLOUDEDITS_OWNER_USER_ID)")
	logFile := fs.String("log-file", "", "append server output to this file instead of the terminal")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *ownerUserID < 0 {
		fmt.Fprintln(os.Stderr, "ERROR: --owner-user-id must be a positive Tailscale UserID")
		return exitUsage
	}
	if *logFile != "" {
		f, err := openLogFile(*logFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "open log file: %v\n", err)
			return exitStorage
		}
		defer func() { _ = f.Close() }()
		os.Stdout, os.Stderr = f, f
		releaseOwnConsole()
	}

	// Enforce a 192 MiB soft memory limit by default so thumbnail bursts stay
	// well under the 256 MiB Peak RSS SLO (and safe in 512 MiB Docker limits)
	// unless the operator explicitly overrides GOMEMLIMIT.
	if strings.TrimSpace(os.Getenv("GOMEMLIMIT")) == "" {
		debug.SetMemoryLimit(192 << 20)
	}

	cfg, err := config.Load(*dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		return exitStorage
	}
	if strings.TrimSpace(*hostname) != "" {
		cfg.Hostname = strings.TrimSpace(*hostname)
	}
	if strings.TrimSpace(*name) != "" {
		cfg.LibraryName = strings.TrimSpace(*name)
	}
	if strings.TrimSpace(*sidecarDir) != "" {
		cfg.SidecarDir = strings.TrimSpace(*sidecarDir)
	}
	if *ownerUserID > 0 {
		cfg.OwnerUserID = *ownerUserID
	}
	var cliExtra []config.FolderConfig
	for _, f := range folders {
		before := len(cfg.Folders)
		fc, err := cfg.AddFolder(f, "")
		if err != nil {
			fmt.Fprintf(os.Stderr, "folder %q: %v\n", f, err)
			return exitStorage
		}
		if len(cfg.Folders) > before {
			cliExtra = append(cliExtra, fc)
		}
	}
	cliImportDir := strings.TrimSpace(*importDir)
	if cliImportDir != "" {
		before := len(cfg.Folders)
		if err := cfg.SetImportDir(cliImportDir); err != nil {
			fmt.Fprintf(os.Stderr, "import-dir %q: %v\n", cliImportDir, err)
			return exitStorage
		}
		if len(cfg.Folders) > before {
			cliExtra = append(cliExtra, cfg.Folders[len(cfg.Folders)-1])
		}
	}
	cliExportDir := strings.TrimSpace(*exportDir)
	if cliExportDir != "" {
		if err := cfg.SetExportDir(cliExportDir); err != nil {
			fmt.Fprintf(os.Stderr, "export-dir %q: %v\n", cliExportDir, err)
			return exitStorage
		}
	}
	var cliExportCmd []string
	if len(exportCmd) > 0 {
		parsed, err := parseExportCommand(exportCmd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "export-command: %v\n", err)
			return exitUsage
		}
		cliExportCmd = parsed
		cfg.ExportCommand = parsed
	} else if envCmd := strings.TrimSpace(os.Getenv("CLOUDEDITS_EXPORT_COMMAND")); envCmd != "" {
		parsed, err := parseExportCommand([]string{envCmd})
		if err != nil {
			fmt.Fprintf(os.Stderr, "CLOUDEDITS_EXPORT_COMMAND: %v\n", err)
			return exitUsage
		}
		cliExportCmd = parsed
		cfg.ExportCommand = parsed
	}
	var cliInferenceCmd []string
	if len(inferenceCmd) > 0 {
		parsed, err := parseExportCommand(inferenceCmd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "inference-command: %v\n", err)
			return exitUsage
		}
		cliInferenceCmd = parsed
		cfg.InferenceCommand = parsed
	} else if envCmd := strings.TrimSpace(os.Getenv("CLOUDEDITS_INFERENCE_COMMAND")); envCmd != "" {
		parsed, err := parseExportCommand([]string{envCmd})
		if err != nil {
			fmt.Fprintf(os.Stderr, "CLOUDEDITS_INFERENCE_COMMAND: %v\n", err)
			return exitUsage
		}
		cliInferenceCmd = parsed
		cfg.InferenceCommand = parsed
	}
	var cliCombineCmd []string
	if len(combineCmd) > 0 {
		parsed, err := parseExportCommand(combineCmd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "combine-command: %v\n", err)
			return exitUsage
		}
		cliCombineCmd = parsed
		cfg.CombineCommand = parsed
	} else if envCmd := strings.TrimSpace(os.Getenv("CLOUDEDITS_COMBINE_COMMAND")); envCmd != "" {
		parsed, err := parseExportCommand([]string{envCmd})
		if err != nil {
			fmt.Fprintf(os.Stderr, "CLOUDEDITS_COMBINE_COMMAND: %v\n", err)
			return exitUsage
		}
		cliCombineCmd = parsed
		cfg.CombineCommand = parsed
	}

	// One process per data dir: it owns the tailnet identity and the index.
	lock, err := runstate.Acquire(cfg.DataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return exitActionRequired
	}
	defer func() { _ = lock.Release() }()
	status := newStatusReporter(cfg.DataDir)
	fail := func(code int, format string, args ...any) int {
		msg := fmt.Sprintf(format, args...)
		fmt.Fprintln(os.Stderr, msg)
		status.update(func(st *runstate.Status) {
			st.State, st.Error, st.ExitCode = runstate.StateFailed, strings.TrimPrefix(msg, "ERROR: "), code
		})
		return code
	}

	idxPath := filepath.Join(cfg.DataDir, "index.db")
	idx, err := index.Open(idxPath, cfg.SidecarDir, cfg.Folders, sidecar.NewStore())
	if err != nil {
		return fail(exitStorage, "open index: %v", err)
	}
	defer func() { _ = idx.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bindStatusScanObserver(idx, status)

	staticToken, mustUseToken := resolveTokenAuth(cfg, *token, *requireToken)
	provider, err := auth.NewProvider(cfg.AuthSpec())
	if err != nil {
		return fail(exitUsage, "ERROR: access provider: %v", err)
	}
	identity := auth.PeerIdentity{
		StaticToken:   staticToken,
		RequireToken:  mustUseToken,
		AllowLoopback: !*useTsnet,
	}

	var (
		ln       net.Listener
		localLn  net.Listener
		localURL string
		tsNode   *tsnetnode.Node
		pubURL   = strings.TrimSpace(*publicURL)
	)

	if *useTsnet {
		// Fail before joining the tailnet rather than after.
		if err := checkTestBuildExposure(api.HasTestRoutes(), nil, *allowDevNetwork); err != nil {
			return fail(exitUsage, "ERROR: %v", err)
		}
		localAddr, explicitLocal, err := resolveTsnetLocalListenAddr(*listen, cfg.ListenAddr)
		if err != nil {
			return fail(exitUsage, "ERROR: %v", err)
		}
		node, err := tsnetnode.Start(ctx, tsnetOptions(cfg, strings.TrimSpace(os.Getenv("TS_AUTHKEY"))))
		if errors.Is(err, tsnetnode.ErrHTTPSNotEnabled) {
			if node != nil {
				status.update(func(st *runstate.Status) { st.FQDN, st.TailscaleIP = node.FQDN(), node.TailscaleIP() })
				_ = node.Close()
			}
			return fail(exitActionRequired, "ERROR: %s", actionEnableHTTPS)
		}
		if err != nil {
			return fail(exitActionRequired, "tsnet start failed: %v", err)
		}
		tsNode = node
		defer func() { _ = tsNode.Close() }()
		identity.WhoIs = tsNode.WhoIs
		if recErr := recordNodeIdentity(cfg.DataDir, tsNode.FQDN(), tsNode.TailscaleIP()); recErr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not record node address: %v\n", recErr)
		}
		if recErr := recordNodeOwner(cfg.DataDir, int64(tsNode.OwnerUserID()), tsNode.OwnerLogin()); recErr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not record owner user id: %v\n", recErr)
		}
		if tsNode.OwnerUserID() == 0 && !mustUseToken {
			fmt.Fprintln(os.Stderr, "WARNING: this tsnet node is tagged or has no owner UserID; Tailscale WhoIs auth fails closed until --owner-user-id (or CLOUDEDITS_OWNER_USER_ID / --require-token) is configured")
		}
		if pubURL == "" && tsNode.FQDN() != "" {
			pubURL = "https://" + tsNode.FQDN()
		}
		ln, err = tsNode.ListenTLS()
		if err != nil {
			return fail(exitActionRequired, "tsnet ListenTLS failed: %v", err)
		}
		// Optionally bind the configured loopback HTTP listener alongside tsnet so
		// same-machine clients bypass userspace WireGuard/gVisor TCP entirely.
		if localAddr != "" {
			cand, lerr := net.Listen("tcp", localAddr)
			if lerr != nil {
				if explicitLocal {
					_ = ln.Close()
					return fail(exitStorage, "listen %s: %v", localAddr, lerr)
				}
				fmt.Fprintf(os.Stderr, "warning: could not bind loopback listener %s (continuing with tsnet only): %v\n", localAddr, lerr)
			} else {
				localLn = cand
				defer func() { _ = localLn.Close() }()
				localURL = "http://" + localLn.Addr().String()
				identity.AllowLoopback = true
			}
		}
	} else {
		addr := strings.TrimSpace(*listen)
		if addr == "" {
			addr = cfg.ListenAddr
		}
		if addr == "" {
			addr = "127.0.0.1:8787"
		}
		ln, err = net.Listen("tcp", addr)
		if err != nil {
			return fail(exitStorage, "listen %s: %v", addr, err)
		}
		if pubURL == "" {
			pubURL = "http://" + ln.Addr().String()
		}
	}
	defer func() { _ = ln.Close() }()
	if err := checkTestBuildExposure(api.HasTestRoutes(), ln.Addr(), *allowDevNetwork); err != nil {
		return fail(exitUsage, "ERROR: %v", err)
	}
	if localLn != nil {
		if err := checkTestBuildExposure(api.HasTestRoutes(), localLn.Addr(), *allowDevNetwork); err != nil {
			return fail(exitUsage, "ERROR: %v", err)
		}
	}

	sessions := auth.NewSessionManager(30 * time.Minute)
	sessions.PersistRefreshTo(filepath.Join(cfg.DataDir, "sessions.json"), cfg.AuthFingerprint())
	gate := auth.NewGate(identity, sessions, provider)
	apiSrv, err := api.New(api.Options{
		LibraryID:      cfg.LibraryID,
		LibraryName:    cfg.LibraryName,
		ScratchName:    *scratchName,
		PublicBaseURL:  pubURL,
		AllowedOrigins: append(append([]string{}, cfg.AllowedOrigins...), allowOrigins...),
		Index:          idx,
		Thumbs:         thumb.NewService(filepath.Join(cfg.DataDir, "thumbs"), 0),
		Handoffs:       handoff.NewStore(5 * time.Minute),
		Gate:           gate,
		Storage: api.StorageOptions{
			ImportDir:        cfg.ImportDir,
			ExportDir:        cfg.ExportDir,
			ExportCommand:    cfg.ExportCommand,
			InferenceCommand: cfg.InferenceCommand,
			CombineCommand:   cfg.CombineCommand,
			Models:           cfg.CloneModels(),
			DataDir:          cfg.DataDir,
		},
	})
	if err != nil {
		return fail(exitStorage, "init API server: %v", err)
	}

	logf := func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }
	warnUnwritableSidecars(cfg, logf)
	cnt, _ := idx.Count(ctx, index.Filter{})
	loadedFolders := folderPaths(idx.Folders())
	status.update(func(st *runstate.Status) {
		st.State, st.URL, st.LocalURL, st.ListenAddr, st.IndexedAssets = runstate.StateServing, pubURL, localURL, ln.Addr().String(), cnt
		st.LoadedFolders = loadedFolders
		st.Mode = "listen"
		if tsNode != nil {
			st.Mode, st.FQDN, st.TailscaleIP = "tsnet", tsNode.FQDN(), tsNode.TailscaleIP()
		}
	})
	if tsNode != nil {
		go selfCheckLoop(ctx, tsNode, status, logf)
	}
	reloadCtx, cancelReload := context.WithCancel(ctx)
	var reloadWG sync.WaitGroup
	reloadWG.Add(1)
	applyGate := gateReloader(gate, cfg)
	applyConfig := func(next *config.Config) {
		applyGate(next)
		storage := api.StorageOptions{
			ImportDir:        next.ImportDir,
			ExportDir:        next.ExportDir,
			ExportCommand:    next.ExportCommand,
			InferenceCommand: next.InferenceCommand,
			CombineCommand:   next.CombineCommand,
			Models:           next.CloneModels(),
			DataDir:          next.DataDir,
		}
		if cliImportDir != "" {
			storage.ImportDir = cfg.ImportDir
		}
		if cliExportDir != "" {
			storage.ExportDir = cfg.ExportDir
		}
		if len(cliExportCmd) > 0 {
			storage.ExportCommand = cliExportCmd
		}
		if len(cliInferenceCmd) > 0 {
			storage.InferenceCommand = cliInferenceCmd
		}
		if len(cliCombineCmd) > 0 {
			storage.CombineCommand = cliCombineCmd
		}
		apiSrv.SetStorage(storage)
	}
	go func() {
		defer reloadWG.Done()
		configReloadLoop(reloadCtx, cfg.DataDir, cliExtra, idx, applyConfig, status, logf)
	}()
	reloadWG.Add(1)
	go func() {
		defer reloadWG.Done()
		runAutoUpdateLoop(reloadCtx, cfg.DataDir, apiSrv, status, logf)
	}()
	defer func() {
		cancelReload()
		reloadWG.Wait()
	}()
	listeners := []net.Listener{ln}
	if localLn != nil {
		listeners = append(listeners, localLn)
	}
	if tsNode != nil && tsNode.TailscaleIP() != "" {
		if localURL != "" {
			logf("cloudedits %s serving %s (local %s, Tailscale IP %s, %d assets already indexed, %d folders)", version, pubURL, localURL, tsNode.TailscaleIP(), cnt, len(loadedFolders))
		} else {
			logf("cloudedits %s serving %s (Tailscale IP %s, %d assets already indexed, %d folders)", version, pubURL, tsNode.TailscaleIP(), cnt, len(loadedFolders))
		}
	} else {
		logf("cloudedits %s serving %s (%d assets already indexed, %d folders)", version, pubURL, cnt, len(loadedFolders))
	}
	if err := serveListenersUntilDone(ctx, listeners, apiSrv, idx, !*noWatch, logf); err != nil {
		return fail(exitStorage, "serve error: %v", err)
	}
	status.update(func(st *runstate.Status) { st.State = runstate.StateStopped })
	return exitOK
}

// backgroundIndexer is the part of the index that serve keeps current while
// the HTTP API is already answering.
type backgroundIndexer interface {
	ScanAll(ctx context.Context) error
	// Watch blocks until ctx is cancelled and no scan is running.
	Watch(ctx context.Context) error
}

// shutdownGrace bounds how long in-flight requests may run after a stop signal.
const shutdownGrace = 5 * time.Second

// serveUntilDone serves handler on ln at once and brings the index up to date
// in the background, so the size of the library never delays the first
// response: requests are answered from the persisted index while the rescan
// runs. It returns only after ctx is cancelled (or the listener failed),
// in-flight requests have drained within shutdownGrace, and the background
// scan has stopped. The caller may close the index as soon as it returns.
func serveUntilDone(ctx context.Context, ln net.Listener, handler http.Handler, idx backgroundIndexer, watch bool, logf func(string, ...any)) error {
	return serveListenersUntilDone(ctx, []net.Listener{ln}, handler, idx, watch, logf)
}

func serveListenersUntilDone(ctx context.Context, listeners []net.Listener, handler http.Handler, idx backgroundIndexer, watch bool, logf func(string, ...any)) error {
	servers := make([]*http.Server, len(listeners))
	for i := range listeners {
		servers[i] = newHTTPServer(handler)
	}

	bgCtx, stopBackground := context.WithCancel(ctx)
	indexed := make(chan struct{})
	go func() {
		defer close(indexed)
		start := time.Now()
		if err := idx.ScanAll(bgCtx); err != nil {
			if bgCtx.Err() != nil {
				return
			}
			logf("initial scan warning: %v", err)
		} else {
			logf("initial scan finished in %s", time.Since(start).Round(time.Millisecond))
		}
		if watch {
			if err := idx.Watch(bgCtx); err != nil {
				logf("watcher warning: %v", err)
			}
		}
	}()

	serveErr := make(chan error, len(listeners))
	for i, l := range listeners {
		srv := servers[i]
		ln := l
		go func() { serveErr <- srv.Serve(ln) }()
	}

	shutdownAll := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		var wg sync.WaitGroup
		for _, srv := range servers {
			wg.Add(1)
			go func(s *http.Server) {
				defer wg.Done()
				if shutErr := s.Shutdown(shutCtx); shutErr != nil {
					// Requests still running after the grace period (for example a
					// long original download) are cut off rather than left to race
					// the index close.
					_ = s.Close()
				}
			}(srv)
		}
		wg.Wait()
	}

	var firstErr error
	select {
	case err := <-serveErr:
		firstErr = err
		shutdownAll()
		for i := 1; i < len(listeners); i++ {
			if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) && (firstErr == nil || errors.Is(firstErr, http.ErrServerClosed)) {
				firstErr = err
			}
		}
	case <-ctx.Done():
		shutdownAll()
		for i := 0; i < len(listeners); i++ {
			if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) && (firstErr == nil || errors.Is(firstErr, http.ErrServerClosed)) {
				firstErr = err
			}
		}
	}
	stopBackground()
	<-indexed
	if errors.Is(firstErr, http.ErrServerClosed) {
		return nil
	}
	return firstErr
}

func cmdStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "data directory")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	cfg, err := config.Load(*dataDir)
	if err != nil {
		return failOut(*jsonOut, exitStorage, "load config failed", err)
	}
	indexed := 0
	if cnt, rerr := readIndexCountBounded(context.Background(), cfg.DataDir, doctorCheckTimeout); rerr == nil {
		indexed = cnt
	}
	sidecarMode := "inside (.hdrtoys/)"
	if cfg.SidecarDir != "" {
		sidecarMode = "external (" + cfg.SidecarDir + ")"
	}
	out := map[string]any{
		"version":      version,
		"libraryId":    cfg.LibraryID,
		"libraryName":  cfg.LibraryName,
		"hostname":     cfg.Hostname,
		"dataDir":      cfg.DataDir,
		"sidecarMode":  sidecarMode,
		"sidecarDir":   cfg.SidecarDir,
		"importDir":    cfg.ImportDir,
		"exportDir":    cfg.ExportDir,
		"autoUpdate":   cfg.AutoUpdateEnabled(),
		"folders":      cfg.Folders,
		"indexedCount": indexed,
		"url":          cfg.PublicURL,
		"tailscaleIp":  cfg.TailscaleIP,
	}
	if live := runstate.Observe(cfg.DataDir); live.Update != nil {
		out["update"] = live.Update
	}
	emitOutput(*jsonOut, out, fmt.Sprintf("cloudedits %s | %s | %d folder(s) | %d indexed | sidecars: %s",
		version, cfg.LibraryName, len(cfg.Folders), indexed, sidecarMode))
	return exitOK
}

// doctorCheck is one doctor finding. A failed check carries the exit code
// class it belongs to: exitStorage for local files the library cannot read
// or write, exitActionRequired for a step the user has to take.
type doctorCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Status string `json:"status"` // ok | fail | warn | skip
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
	exit   int
}

func cmdDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "data directory")
	probeURL := fs.String("url", "", "optional running server URL to probe /capabilities")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	checks := runDoctor(context.Background(), *dataDir, strings.TrimRight(strings.TrimSpace(*probeURL), "/"))
	code := exitOK
	for _, c := range checks {
		if c.Status == "fail" && c.exit > code {
			code = c.exit
		}
	}
	var human strings.Builder
	for _, c := range checks {
		fmt.Fprintf(&human, "%-5s %-14s %s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
		if c.Fix != "" && c.Status != "ok" {
			fmt.Fprintf(&human, "      %-14s fix: %s\n", "", c.Fix)
		}
	}
	switch code {
	case exitOK:
		human.WriteString("doctor: all checks passed")
	case exitActionRequired:
		human.WriteString("doctor: action required (exit 3)")
	default:
		human.WriteString("doctor: storage problem (exit 4)")
	}
	emitOutput(*jsonOut, map[string]any{"ok": code == exitOK, "exitCode": code, "checks": checks}, human.String())
	return code
}

var (
	doctorCheckTimeout   = 5 * time.Second
	doctorReadDir        = os.ReadDir
	doctorProbeWritable  = probeWritable
	doctorReadIndexCount = index.ReadCount
)

func callWithTimeout[T any](ctx context.Context, timeout time.Duration, fn func(context.Context) (T, error)) (T, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	subCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type res struct {
		val T
		err error
	}
	ch := make(chan res, 1)
	go func() {
		v, err := fn(subCtx)
		ch <- res{val: v, err: err}
	}()
	select {
	case r := <-ch:
		return r.val, r.err
	case <-subCtx.Done():
		var zero T
		return zero, subCtx.Err()
	}
}

func readIndexCountBounded(ctx context.Context, dataDir string, timeout time.Duration) (int, error) {
	idxPath := filepath.Join(dataDir, "index.db")
	readCount := doctorReadIndexCount
	return callWithTimeout(ctx, timeout, func(cctx context.Context) (int, error) {
		return readCount(cctx, idxPath)
	})
}

func runDoctor(ctx context.Context, dataDir, probeURL string) []doctorCheck {
	var checks []doctorCheck
	add := func(c doctorCheck) {
		c.OK = c.Status == "ok"
		checks = append(checks, c)
	}
	cfg, err := config.Load(dataDir)
	if err != nil {
		add(doctorCheck{Name: "config", Status: "fail", Detail: err.Error(), Fix: "repair or remove " + config.ConfigPath(dataDir), exit: exitStorage})
		return checks
	}
	add(doctorCheck{Name: "config", Status: "ok", Detail: config.ConfigPath(cfg.DataDir)})

	live := runstate.Observe(cfg.DataDir)

	if len(cfg.Folders) == 0 {
		add(doctorCheck{Name: "folders", Status: "fail", Detail: "no photo folders configured", Fix: "cloudedits folders add <dir>", exit: exitActionRequired})
	}
	readDirFn := doctorReadDir
	probeFn := doctorProbeWritable
	for _, f := range cfg.Folders {
		name := "folder:" + f.ID
		folderPath := f.Path
		if _, err := callWithTimeout(ctx, doctorCheckTimeout, func(context.Context) ([]os.DirEntry, error) {
			return readDirFn(folderPath)
		}); err != nil {
			detail := "cannot read " + f.Path + ": " + err.Error()
			fix := ""
			if errors.Is(err, context.DeadlineExceeded) {
				detail = fmt.Sprintf("cannot read %s: timed out after %s", f.Path, doctorCheckTimeout)
				fix = "check that the drive or network share is mounted and awake, then retry"
			} else if runtime.GOOS == "darwin" && errors.Is(err, os.ErrPermission) {
				fix = "macOS privacy settings denied access; allow cloudedits under System Settings > Privacy & Security > Files and Folders or Full Disk Access"
			}
			add(doctorCheck{Name: name, Status: "fail", Detail: detail, Fix: fix, exit: exitStorage})
			continue
		}
		sRoot := sidecar.SidecarRoot(f.Path, f.ID, cfg.SidecarDir)
		probeTarget := filepath.Join(sRoot, ".tmp")
		if _, err := callWithTimeout(ctx, doctorCheckTimeout, func(context.Context) (struct{}, error) {
			return struct{}{}, probeFn(probeTarget)
		}); err != nil {
			detail := "sidecar directory " + sRoot + " is not writable: " + err.Error()
			fix := "give this user write access to " + sRoot + ", or set --sidecar-dir to a writable directory"
			if errors.Is(err, context.DeadlineExceeded) {
				detail = fmt.Sprintf("sidecar directory %s write check timed out after %s", sRoot, doctorCheckTimeout)
				fix = "check that the drive or network share is mounted and responsive, or set --sidecar-dir to a local directory"
			}
			add(doctorCheck{Name: name, Status: "fail", Detail: detail, Fix: fix, exit: exitStorage})
			continue
		}
		add(doctorCheck{Name: name, Status: "ok", Detail: "readable; sidecars writable in " + sRoot})
	}

	cnt, cerr := readIndexCountBounded(ctx, cfg.DataDir, doctorCheckTimeout)
	if cerr != nil {
		detail := cerr.Error()
		if errors.Is(cerr, context.DeadlineExceeded) {
			detail = fmt.Sprintf("index read timed out after %s", doctorCheckTimeout)
		}
		add(doctorCheck{Name: "index", Status: "fail", Detail: detail, Fix: "the index is rebuildable: stop the server and delete " + filepath.Join(cfg.DataDir, "index.db*"), exit: exitStorage})
	} else {
		detail := fmt.Sprintf("%d assets indexed", cnt)
		if live.Running && live.Scanning {
			detail += " (scan in progress)"
		}
		add(doctorCheck{Name: "index", Status: "ok", Detail: detail})
	}

	stateDir := tsnetnode.StateDir(cfg.DataDir)
	enrolled := libraryEnrolled(cfg.DataDir)
	if enrolled {
		add(doctorCheck{Name: "tailscale", Status: "ok", Detail: "node identity in " + stateDir})
	} else {
		add(doctorCheck{Name: "tailscale", Status: "fail", Detail: "this library has not joined a tailnet",
			Fix: "create an auth key at https://login.tailscale.com/admin/settings/keys, then: cloudedits setup --tailscale-auth-key-stdin", exit: exitActionRequired})
	}

	switch {
	case live.Running && live.State == runstate.StateServing:
		detail := fmt.Sprintf("pid %d serving %s since %s", live.PID, live.URL, live.StartedAt.Format(time.RFC3339))
		if live.Scanning {
			detail += " (scanning)"
		}
		add(doctorCheck{Name: "server", Status: "ok", Detail: detail})
	case live.Running:
		add(doctorCheck{Name: "server", Status: "fail", Detail: fmt.Sprintf("pid %d is %s", live.PID, live.State), Fix: "wait a few seconds and run doctor again", exit: exitActionRequired})
	default:
		detail := "no server is running for this data directory"
		if live.Error != "" {
			detail += "; last error: " + live.Error
		}
		add(doctorCheck{Name: "server", Status: "fail", Detail: detail, Fix: "cloudedits service install (or run: cloudedits " + strings.Join(serveArgs(cfg.DataDir, runtime.GOOS), " ") + ")", exit: exitActionRequired})
	}

	switch {
	case live.LastScanError != "" && live.Running:
		add(doctorCheck{
			Name:   "scan",
			Status: "fail",
			Detail: "last scan failed: " + live.LastScanError,
			Fix:    "verify configured folders are mounted and readable, then inspect " + serveLogPath(cfg.DataDir),
			exit:   exitStorage,
		})
	case live.LastScanError != "":
		add(doctorCheck{
			Name:   "scan",
			Status: "warn",
			Detail: "previous server scan error: " + live.LastScanError,
			Fix:    "verify configured folders are mounted and readable before restarting the server",
		})
	case live.Running && live.Scanning:
		add(doctorCheck{Name: "scan", Status: "ok", Detail: fmt.Sprintf("background scan in progress (%d indexed so far)", live.IndexedAssets)})
	case live.Running:
		add(doctorCheck{Name: "scan", Status: "ok", Detail: fmt.Sprintf("idle (%d assets indexed)", live.IndexedAssets)})
	}

	if live.Running && live.State == runstate.StateServing && live.LoadedFolders != nil {
		missing, extra := diffLoadedFolders(live.LoadedFolders, cfg.Folders)
		switch {
		case len(missing) > 0:
			add(doctorCheck{
				Name:   "server_folders",
				Status: "fail",
				Detail: fmt.Sprintf("running server is missing configured folder(s) %v (loaded: %v)", missing, live.LoadedFolders),
				Fix:    "wait a few seconds for live config reload, or restart the service: cloudedits service install",
				exit:   exitActionRequired,
			})
		case len(extra) > 0:
			add(doctorCheck{
				Name:   "server_folders",
				Status: "warn",
				Detail: fmt.Sprintf("running server loaded extra folder(s) %v not in config.json", extra),
				Fix:    "wait for live config reload or restart the service if folders were removed from config.json (ignore if started with --folder)",
			})
		default:
			add(doctorCheck{Name: "server_folders", Status: "ok", Detail: fmt.Sprintf("server loaded %d configured folder(s)", len(live.LoadedFolders))})
		}
	}

	if svcMgr, mgrErr := newServiceManager(); mgrErr == nil {
		if svc, err := callWithTimeout(ctx, doctorCheckTimeout, func(cctx context.Context) (service.Status, error) {
			return svcMgr.Status(cctx, svcMgr.DefaultName())
		}); err == nil {
			if svc.Installed {
				add(doctorCheck{Name: "service", Status: "ok", Detail: fmt.Sprintf("%s %s (%s)", svc.Manager, svc.Name, svc.Detail)})
			} else {
				add(doctorCheck{Name: "service", Status: "warn", Detail: "no " + svc.Manager + " service installed; the library stops when this session ends", Fix: "cloudedits service install"})
			}
		} else {
			detail := "service status check failed: " + err.Error()
			if errors.Is(err, context.DeadlineExceeded) {
				detail = fmt.Sprintf("service status check timed out after %s", doctorCheckTimeout)
			}
			add(doctorCheck{Name: "service", Status: "warn", Detail: detail, Fix: "check service manager responsiveness with: cloudedits service status"})
		}
	} else if !errors.Is(mgrErr, service.ErrUnsupported) {
		add(doctorCheck{Name: "service", Status: "warn", Detail: "service status check failed: " + mgrErr.Error(), Fix: "check service manager responsiveness with: cloudedits service status"})
	}

	serving := live.Running && live.State == runstate.StateServing
	switch {
	case serving && live.Mode == "listen":
		add(probeCapabilities(ctx, "listener", "http://"+live.ListenAddr))
	case serving && live.Mode == "tsnet":
		add(doctorCheck{Name: "listener", Status: "ok", Detail: "HTTPS listener on the tailnet at " + live.FQDN + ":443"})
		add(selfCheck("magicdns", live.MagicDNS, "Enable MagicDNS at https://login.tailscale.com/admin/dns"))
		https := selfCheck("https_cert", live.HTTPS, actionEnableHTTPS)
		if live.CertNotAfter != nil && https.Status == "ok" {
			https.Detail += ", expires " + live.CertNotAfter.Format("2006-01-02")
		}
		add(https)
	case enrolled:
		for _, name := range []string{"listener", "magicdns", "https_cert"} {
			add(doctorCheck{Name: name, Status: "skip", Detail: "the server is not running"})
		}
	}

	if probeURL != "" {
		add(probeCapabilities(ctx, "http_probe", probeURL))
	}
	add(doctorModelsCheck(ctx, cfg))
	return checks
}

func selfCheck(name string, c *runstate.Check, fix string) doctorCheck {
	if c == nil {
		return doctorCheck{Name: name, Status: "skip", Detail: "the server has not finished this check yet"}
	}
	if !c.OK {
		return doctorCheck{Name: name, Status: "fail", Detail: c.Detail, Fix: fix, exit: exitActionRequired}
	}
	return doctorCheck{Name: name, Status: "ok", Detail: c.Detail + " (checked " + c.CheckedAt.Format(time.RFC3339) + ")"}
}

func probeCapabilities(ctx context.Context, name, base string) doctorCheck {
	reqCtx, cancel := context.WithTimeout(ctx, doctorCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/capabilities", nil)
	if err != nil {
		return doctorCheck{Name: name, Status: "fail", Detail: err.Error(), exit: exitActionRequired}
	}
	client := &http.Client{Timeout: doctorCheckTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return doctorCheck{Name: name, Status: "fail", Detail: err.Error(), exit: exitActionRequired}
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return doctorCheck{Name: name, Status: "fail", Detail: fmt.Sprintf("GET %s/capabilities -> %d", base, resp.StatusCode), exit: exitActionRequired}
	}
	return doctorCheck{Name: name, Status: "ok", Detail: fmt.Sprintf("GET %s/capabilities -> 200", base)}
}

// probeWritable creates and removes a file in dir, creating dir if needed.
func probeWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".doctor-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

func cmdService(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: cloudedits service <install|uninstall|status> [--data-dir DIR] [--name NAME] [--json]")
		return exitUsage
	}
	sub := args[0]
	fs := flag.NewFlagSet("service "+sub, flag.ContinueOnError)
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "data directory the service serves")
	name := fs.String("name", "", "service name (default: toys.hdr.cloudedits on macOS, cloudedits elsewhere)")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return exitUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	switch sub {
	case "install":
		cfg, err := config.Load(*dataDir)
		if err != nil {
			return failOut(*jsonOut, exitStorage, "load config failed", err)
		}
		if err := config.Save(cfg); err != nil {
			return failOut(*jsonOut, exitStorage, "save config failed", err)
		}
		st, spec, err := installService(ctx, *name, cfg.DataDir)
		if err != nil {
			return failOut(*jsonOut, exitActionRequired, "install service failed", err)
		}
		live := waitForServer(ctx, cfg.DataDir, 30*time.Second)
		out := map[string]any{"ok": live.Running && live.State == runstate.StateServing, "service": st, "args": spec.Args, "executable": spec.Executable, "server": live}
		msg := fmt.Sprintf("Installed %s service %s (%s)\nruns: %s %s", st.Manager, st.Name, st.UnitPath, spec.Executable, strings.Join(spec.Args, " "))
		if out["ok"] == true {
			emitOutput(*jsonOut, out, msg+"\nserving "+live.URL)
			return exitOK
		}
		reason := "not serving yet; check it with: cloudedits doctor"
		if live.Error != "" {
			reason = "the server reported: " + live.Error
		}
		out["actionRequired"] = reason
		emitOutput(*jsonOut, out, msg+"\n"+reason)
		return exitActionRequired
	case "uninstall":
		st, err := uninstallService(ctx, *name)
		if err != nil {
			return failOut(*jsonOut, exitActionRequired, "uninstall service failed", err)
		}
		emitOutput(*jsonOut, map[string]any{"ok": true, "service": st}, fmt.Sprintf("Removed %s service %s", st.Manager, st.Name))
		return exitOK
	case "status":
		st, err := serviceStatus(ctx, *name)
		if err != nil {
			return failOut(*jsonOut, exitActionRequired, "service status failed", err)
		}
		live := runstate.Observe(*dataDir)
		emitOutput(*jsonOut, map[string]any{"ok": true, "service": st, "server": live},
			fmt.Sprintf("%s %s: installed=%v loaded=%v (%s)\nserver: running=%v state=%s %s", st.Manager, st.Name, st.Installed, st.Loaded, st.Detail, live.Running, live.State, live.URL))
		return exitOK
	default:
		return failOut(*jsonOut, exitUsage, "unknown service subcommand "+sub, nil)
	}
}

func cmdFolders(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: cloudedits folders <list|add|remove> [args]")
		return exitUsage
	}
	sub := args[0]
	fs := flag.NewFlagSet("folders "+sub, flag.ContinueOnError)
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "data directory")
	label := fs.String("label", "", "optional folder label (for add)")
	jsonOut := fs.Bool("json", false, "emit JSON")
	positional, err := parseInterspersed(fs, args[1:])
	if err != nil {
		return exitUsage
	}

	cfg, err := config.Load(*dataDir)
	if err != nil {
		return failOut(*jsonOut, exitStorage, "load config failed", err)
	}

	switch sub {
	case "list":
		emitOutput(*jsonOut, map[string]any{"folders": cfg.Folders}, fmt.Sprintf("%d folder(s) configured", len(cfg.Folders)))
		return exitOK
	case "add":
		if len(positional) < 1 {
			return failOut(*jsonOut, exitUsage, "missing folder path", nil)
		}
		fc, err := cfg.AddFolder(positional[0], *label)
		if err != nil {
			return failOut(*jsonOut, exitStorage, "add folder failed", err)
		}
		if err := config.Save(cfg); err != nil {
			return failOut(*jsonOut, exitStorage, "save config failed", err)
		}
		emitOutput(*jsonOut, map[string]any{"added": fc, "folders": cfg.Folders}, "added folder "+fc.Path)
		return exitOK
	case "remove":
		if len(positional) < 1 {
			return failOut(*jsonOut, exitUsage, "missing folder path or id", nil)
		}
		removed := cfg.RemoveFolder(positional[0])
		if err := config.Save(cfg); err != nil {
			return failOut(*jsonOut, exitStorage, "save config failed", err)
		}
		emitOutput(*jsonOut, map[string]any{"removed": removed, "folders": cfg.Folders}, fmt.Sprintf("removed=%v", removed))
		return exitOK
	default:
		return failOut(*jsonOut, exitUsage, "unknown folders subcommand "+sub, nil)
	}
}

// recordNodeIdentity stores the enrolled node's tailnet address in the config
// on disk. It reloads the stored config rather than saving the caller's
// in-memory copy, so per-invocation overrides (serve --folder, --name, ...)
// are never persisted as a side effect. An empty identity records nothing;
// an address without a MagicDNS name keeps the stored URL.
func recordNodeIdentity(dataDir, fqdn, tailscaleIP string) error {
	if fqdn == "" && tailscaleIP == "" {
		return nil
	}
	stored, err := config.Load(dataDir)
	if err != nil {
		return err
	}
	url := stored.PublicURL
	if fqdn != "" {
		url = "https://" + fqdn
	}
	if stored.PublicURL == url && stored.TailscaleIP == tailscaleIP {
		return nil
	}
	stored.PublicURL, stored.TailscaleIP = url, tailscaleIP
	return config.Save(stored)
}

// recordNodeOwner persists the library owner's Tailscale UserID (and display
// login) on first enrolment without overwriting an explicit ownerUserId or any
// other persisted setting.
func recordNodeOwner(dataDir string, ownerUserID int64, ownerLogin string) error {
	if ownerUserID <= 0 {
		return nil
	}
	stored, err := config.Load(dataDir)
	if err != nil {
		return err
	}
	if stored.OwnerUserID > 0 {
		if stored.OwnerUserID == ownerUserID && ownerLogin != "" && stored.OwnerLogin == "" {
			stored.OwnerLogin = ownerLogin
			return config.Save(stored)
		}
		return nil
	}
	stored.OwnerUserID = ownerUserID
	stored.OwnerLogin = ownerLogin
	return config.Save(stored)
}

// warnUnwritableSidecars checks each configured folder's sidecar directory at
// startup and logs an actionable hint if writes will fail (for example in
// Docker when host folder UID/GID differs from the container user).
func warnUnwritableSidecars(cfg *config.Config, logf func(string, ...any)) {
	for _, f := range cfg.Folders {
		sRoot := sidecar.SidecarRoot(f.Path, f.ID, cfg.SidecarDir)
		if err := checkSidecarRootWritable(sRoot); err != nil {
			logf("WARNING: sidecar directory %s for folder %q is not writable (%v); edits will fail until permissions match this user (in Docker, set PUID/PGID to the photo folder owner) or --sidecar-dir / CLOUDEDITS_SIDECAR_DIR is set to a writable path", sRoot, f.ID, err)
		}
	}
}

// parseInterspersed parses flags that may appear before, between or after
// positional arguments (the standard flag package stops at the first
// positional) and returns the positionals in order.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func cmdQR(args []string) int {
	fs := flag.NewFlagSet("qr", flag.ContinueOnError)
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "data directory")
	baseURL := fs.String("url", "", "server base URL (e.g. https://library.tailnet.ts.net)")
	assetID := fs.String("asset", "", "optional asset ID deep link")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	cfg, _ := config.Load(*dataDir)
	target := strings.TrimRight(strings.TrimSpace(*baseURL), "/")
	if target == "" {
		switch {
		case cfg != nil && cfg.PublicURL != "":
			target = cfg.PublicURL
		case cfg != nil && cfg.ListenAddr != "":
			target = "http://" + cfg.ListenAddr
		default:
			target = "http://127.0.0.1:8787"
		}
	}
	if a := strings.TrimSpace(*assetID); a != "" {
		target = target + "/open?a=" + url.QueryEscape(a)
	}

	term, err := qr.Terminal(target)
	if err != nil {
		return failOut(*jsonOut, exitStorage, "generate QR failed", err)
	}
	if *jsonOut {
		emitOutput(true, map[string]any{"url": target, "terminal": term}, "")
		return exitOK
	}
	fmt.Println(target)
	fmt.Print(term)
	return exitOK
}

func cmdDockerInit(args []string) int {
	fs := flag.NewFlagSet("docker-init", flag.ContinueOnError)
	folder := fs.String("folder", "/volume1/photos", "host photo directory to mount at /library/photos")
	hostname := fs.String("hostname", "library", "Tailscale node hostname")
	outDir := fs.String("out", "./cloudedits-docker", "output directory for docker-compose.yml")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	composePath, envPath, err := config.WriteDockerBundle(*outDir, *folder, *hostname)
	if err != nil {
		return failOut(*jsonOut, exitStorage, "write docker bundle failed", err)
	}
	emitOutput(*jsonOut, map[string]any{
		"ok":          true,
		"composePath": composePath,
		"envPath":     envPath,
	}, fmt.Sprintf("Wrote %s and %s", composePath, envPath))
	return exitOK
}

// guiState backs the setup wizard with the config on disk. It reloads on
// every read so the page follows changes made by other commands while it is
// open (for example `setup` enrolling the node), and a wizard save starts
// from the stored config instead of overwriting it with a stale copy.
type guiState struct {
	mu      sync.Mutex
	dataDir string
	indexed int
	// serviceName is the service the wizard installs ("" = platform default).
	serviceName string
	lastUpdate  *setupui.UpdateState
}

func (g *guiState) GetConfig() *config.Config {
	g.mu.Lock()
	defer g.mu.Unlock()
	cfg, err := config.Load(g.dataDir)
	if err != nil {
		return config.Default(g.dataDir)
	}
	return cfg
}

func (g *guiState) SaveConfig(cfg *config.Config) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return config.Save(cfg)
}

// PublicURL is the library's tailnet URL, or "" until the node is enrolled.
func (g *guiState) PublicURL() string {
	return g.GetConfig().PublicURL
}

func (g *guiState) IndexedCount() int {
	if g.dataDir != "" {
		if cnt, err := readIndexCountBounded(context.Background(), g.dataDir, 2*time.Second); err == nil {
			g.mu.Lock()
			g.indexed = cnt
			g.mu.Unlock()
			return cnt
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.indexed
}

// Server reports the node, service and server state for the wizard.
func (g *guiState) Server(ctx context.Context) setupui.ServerState {
	out := setupui.ServerState{Enrolled: libraryEnrolled(g.dataDir)}
	if svcMgr, mgrErr := newServiceManager(); mgrErr == nil {
		name := g.serviceName
		if name == "" {
			name = svcMgr.DefaultName()
		}
		if st, err := callWithTimeout(ctx, doctorCheckTimeout, func(cctx context.Context) (service.Status, error) {
			return svcMgr.Status(cctx, name)
		}); err == nil {
			out.ServiceInstalled, out.ServiceManager = st.Installed, st.Manager
		}
	}
	live := runstate.Observe(g.dataDir)
	out.Running, out.State, out.Error, out.URL = live.Running, string(live.State), live.Error, live.URL
	out.LastScanError = live.LastScanError
	out.LoadedFolders = live.LoadedFolders
	if live.Running {
		out.Version = live.Version
		out.Scanning = live.Scanning
		out.ScanTotal = live.ScanTotal
		out.ScanProcessed = live.ScanProcessed
	}
	if live.Running && live.State == runstate.StateServing {
		n := live.IndexedAssets
		out.Indexed = &n
		if live.LoadedFolders != nil {
			if cfg, err := config.Load(g.dataDir); err == nil {
				missing, extra := diffLoadedFolders(live.LoadedFolders, cfg.Folders)
				out.FolderMismatch = len(missing) > 0 || len(extra) > 0
			}
		}
	}
	if live.HTTPS != nil {
		out.HTTPS = &setupui.Check{OK: live.HTTPS.OK, Detail: live.HTTPS.Detail}
	}
	if live.MagicDNS != nil {
		out.MagicDNS = &setupui.Check{OK: live.MagicDNS.OK, Detail: live.MagicDNS.Detail}
	}
	return out
}

// Enroll joins the tailnet with authKey and checks HTTPS readiness without
// installing/starting the background service yet (step-by-step onboarding).
func (g *guiState) Enroll(ctx context.Context, authKey string, phase func(setupui.Phase)) (setupui.ConnectResult, error) {
	var res setupui.ConnectResult
	if authKey != "" {
		phase(setupui.PhaseJoining)
		enrolled, err := enrollNode(ctx, g.GetConfig(), authKey)
		if err != nil {
			return res, err
		}
		if !enrolled.HTTPSEnabled {
			res.ActionRequired = actionEnableHTTPS
		}
	}
	return res, nil
}

// Connect joins the tailnet with authKey through the same enrolment path as
// `setup`, then installs and starts the library service.
func (g *guiState) Connect(ctx context.Context, authKey string, phase func(setupui.Phase)) (setupui.ConnectResult, error) {
	var res setupui.ConnectResult
	if authKey != "" {
		phase(setupui.PhaseJoining)
		enrolled, err := enrollNode(ctx, g.GetConfig(), authKey)
		if err != nil {
			return res, err
		}
		if !enrolled.HTTPSEnabled {
			res.ActionRequired = actionEnableHTTPS
		}
	}
	phase(setupui.PhaseStarting)
	if _, _, err := installService(ctx, g.serviceName, g.dataDir); err != nil {
		return res, fmt.Errorf("start the library service: %w", err)
	}
	return res, nil
}

// ConfigChanged restarts an installed service so it serves the saved config.
func (g *guiState) ConfigChanged(ctx context.Context) {
	st, err := serviceStatus(ctx, g.serviceName)
	if err != nil || !st.Installed {
		return
	}
	if _, _, err := installService(ctx, g.serviceName, g.dataDir); err != nil {
		fmt.Fprintf(os.Stderr, "restart service after a config change: %v\n", err)
	}
}

func cmdGUI(args []string) int {
	fs := flag.NewFlagSet("gui", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:0", "loopback listen address for setup wizard")
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "data directory")
	noBrowser := fs.Bool("no-browser", false, "do not automatically open the default browser")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	cfg, err := config.Load(*dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		return exitStorage
	}

	// Reuse an already-running setup wizard for this data directory when using
	// the default ephemeral loopback listener so relaunching Setup focuses the
	// existing UI instead of stacking duplicate processes.
	if *listen == "127.0.0.1:0" {
		if existingURL, ok := probeActiveGUI(context.Background(), cfg.DataDir); ok {
			fmt.Printf("Setup wizard already running at %s\n", existingURL)
			if !*noBrowser {
				if err := openSetupWindow(existingURL); err != nil {
					fmt.Fprintf(os.Stderr, "note: could not open setup window automatically (%v); open %s manually\n", err, existingURL)
				}
			}
			return exitOK
		}
	}

	indexed := 0
	if cnt, rerr := readIndexCountBounded(context.Background(), cfg.DataDir, doctorCheckTimeout); rerr == nil {
		indexed = cnt
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen %s: %v\n", *listen, err)
		return exitStorage
	}
	boundAddr := ln.Addr().String()
	writeGUIAddr(cfg.DataDir, boundAddr)
	defer removeGUIAddrIfMatch(cfg.DataDir, boundAddr)

	state := &guiState{dataDir: cfg.DataDir, indexed: indexed}
	srv := newHTTPServer(setupui.Handler(state))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	setupURL := fmt.Sprintf("http://%s/setup", boundAddr)
	fmt.Printf("Setup wizard listening at %s\n", setupURL)
	if !*noBrowser {
		go func() {
			if err := openSetupWindow(setupURL); err != nil {
				fmt.Fprintf(os.Stderr, "note: could not open browser automatically (%v); open %s manually\n", err, setupURL)
			}
		}()
	}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "gui serve error: %v\n", err)
		return exitStorage
	}
	return exitOK
}

func openBrowserCommand(goos, rawURL string, hasDisplay bool) (string, []string, bool) {
	switch goos {
	case "darwin":
		return "open", []string{rawURL}, true
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", rawURL}, true
	default:
		if !hasDisplay {
			return "", nil, false
		}
		return "xdg-open", []string{rawURL}, true
	}
}

func openBrowser(rawURL string) error {
	hasDisplay := os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
	name, args, ok := openBrowserCommand(runtime.GOOS, rawURL, hasDisplay)
	if !ok {
		return nil
	}
	cmd := exec.Command(name, args...)
	cmd.Env = withoutSecrets(os.Environ())
	configureAppLaunchCmd(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// newHTTPServer returns an http.Server with the connection limits every
// cloudedits listener needs. Header reads are bounded against slow-header
// clients and idle keep-alive connections are reaped, so a peer cannot pin
// file descriptors indefinitely. Body reads and response writes stay
// unbounded in time because originals and renders are legitimately large.
// isLoopbackListenAddr reports whether addr parses to an explicit loopback IP
// literal with a port (e.g. 127.0.0.1:8787 or [::1]:8787). Hostnames such as
// "localhost" are rejected so DNS/hosts entries can never widen bind scope.
func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// resolveTsnetLocalListenAddr returns the optional loopback HTTP listen address
// to bind alongside --tsnet. An explicit --listen flag must be loopback (and
// fails hard on bind error); cfg.ListenAddr is used best-effort when loopback.
func resolveTsnetLocalListenAddr(flagListen, cfgListen string) (addr string, explicit bool, err error) {
	if trimmed := strings.TrimSpace(flagListen); trimmed != "" {
		if !isLoopbackListenAddr(trimmed) {
			return "", true, fmt.Errorf("--listen %q alongside --tsnet must be a loopback IP address (e.g. 127.0.0.1:8787)", trimmed)
		}
		return trimmed, true, nil
	}
	if trimmed := strings.TrimSpace(cfgListen); trimmed != "" && isLoopbackListenAddr(trimmed) {
		return trimmed, false, nil
	}
	return "", false, nil
}

func newHTTPServer(h http.Handler) *http.Server {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	return &http.Server{
		Handler:           h,
		Protocols:         &protocols,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

// resolveTokenAuth merges the token settings from config.json with the
// command line: an explicit flag or environment token wins, and token mode is
// required when either the flag or the persisted authMode asks for it.
func resolveTokenAuth(cfg *config.Config, flagToken string, flagRequire bool) (token string, require bool) {
	token = strings.TrimSpace(flagToken)
	if token == "" {
		token = strings.TrimSpace(cfg.BearerToken)
	}
	return token, flagRequire || strings.EqualFold(strings.TrimSpace(cfg.AuthMode), "token")
}

// checkTestBuildExposure refuses to serve a dev_apis test build beyond loopback
// unless the operator opts in. Such builds carry /__dev/reset, which deletes
// the sidecar directory, and must never be reachable from a network by
// accident (for example a test binary started with --tsnet or 0.0.0.0).
func checkTestBuildExposure(testBuild bool, addr net.Addr, allowNetwork bool) error {
	if !testBuild || allowNetwork {
		return nil
	}
	// Only a plain TCP listener bound to a loopback IP is local; a tailnet
	// listener reports a non-TCP or non-loopback address.
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp.IP.IsLoopback() {
		return nil
	}
	where := "the tailnet"
	if addr != nil {
		where = addr.String()
	}
	return fmt.Errorf("this is a dev_apis test build with destructive /__dev/* endpoints; refusing to listen on %s (not loopback). Use a release build, or pass --allow-dev-apis-on-network", where)
}

// secretEnvVars are credentials cloudedits reads from its environment that a
// helper process such as the desktop browser must not inherit.
var secretEnvVars = []string{"TS_AUTHKEY", "TS_AUTH_KEY", "CLOUDEDITS_TOKEN"}

func withoutSecrets(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if slices.ContainsFunc(secretEnvVars, func(s string) bool { return strings.EqualFold(s, name) }) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func emitOutput(asJSON bool, payload any, human string) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(payload)
		return
	}
	if human != "" {
		fmt.Println(human)
	}
}

func failOut(asJSON bool, code int, msg string, err error) int {
	detail := msg
	if err != nil {
		detail = msg + ": " + err.Error()
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"ok":       false,
			"exitCode": code,
			"error":    detail,
		})
	} else {
		_, _ = io.WriteString(os.Stderr, "ERROR: "+detail+"\n")
	}
	return code
}

// parseExportCommand parses a repeatable --export-command flag (or a single
// JSON string array / whitespace-delimited command line).
func parseExportCommand(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) == 1 {
		s := strings.TrimSpace(raw[0])
		if strings.HasPrefix(s, "[") {
			var argv []string
			if err := json.Unmarshal([]byte(s), &argv); err != nil {
				return nil, fmt.Errorf("parse JSON command array: %w", err)
			}
			if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
				return nil, errors.New("command array must not be empty")
			}
			return argv, nil
		}
		if fields := strings.Fields(s); len(fields) > 0 {
			return fields, nil
		}
		return nil, errors.New("empty command")
	}
	out := append([]string(nil), raw...)
	if strings.TrimSpace(out[0]) == "" {
		return nil, errors.New("empty command executable")
	}
	return out, nil
}
