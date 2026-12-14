package api

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thebigsasha/cloudedits/internal/index"
)

const (
	maxExportBatch       = 1000
	exportProbeTimeout   = 10 * time.Second
	exportCancelGrace    = 5 * time.Second
	exportStderrCapBytes = 4096
	maxExportJobsKept    = 100
	fieldExportFeed      = "export"

	exportStatusQueued    = "queued"
	exportStatusRunning   = "running"
	exportStatusCompleted = "completed"
	exportStatusFailed    = "failed"
	exportStatusCancelled = "cancelled"

	exportItemQueued  = "queued"
	exportItemRunning = "running"
	exportItemDone    = "done"
	exportItemFailed  = "failed"
)

type exportProbeResult struct {
	Available bool     `json:"available"`
	Adapter   string   `json:"adapter,omitempty"`
	Backend   string   `json:"backend,omitempty"`
	Formats   []string `json:"formats"`
}

type exportProbeState struct {
	probed bool
	ok     bool
	errMsg string
	cmd    []string
	result exportProbeResult
}

type exportThroughput struct {
	BytesPerSec float64 `json:"bytesPerSec"`
	ItemsPerSec float64 `json:"itemsPerSec"`
}

type exportItemStatus struct {
	Index      int    `json:"index"`
	ID         string `json:"id"`
	VariantID  string `json:"variantId,omitempty"`
	Status     string `json:"status"`
	OutputName string `json:"outputName,omitempty"`
	Bytes      int64  `json:"bytes,omitempty"`
	Error      string `json:"error,omitempty"`
}

type exportJobStatus struct {
	JobID        string             `json:"jobId"`
	Status       string             `json:"status"`
	Total        int                `json:"total"`
	Completed    int                `json:"completed"`
	Failed       int                `json:"failed"`
	BytesWritten int64              `json:"bytesWritten"`
	Throughput   exportThroughput   `json:"throughput"`
	CreatedAt    string             `json:"createdAt"`
	StartedAt    string             `json:"startedAt,omitempty"`
	FinishedAt   string             `json:"finishedAt,omitempty"`
	ExportDir    string             `json:"exportDir"`
	Error        string             `json:"error,omitempty"`
	Items        []exportItemStatus `json:"items,omitempty"`
}

type exportEvent struct {
	name string
	data []byte
}

type exportJob struct {
	mu           sync.Mutex
	id           string
	status       string
	total        int
	completed    int
	failed       int
	bytesWritten int64
	createdAt    time.Time
	startedAt    time.Time
	finishedAt   time.Time
	exportDir    string
	manifestPath string
	recipesDir   string
	errMsg       string
	items        []exportItemStatus
	cancelled    bool
	cmd          *exec.Cmd
	subs         map[chan exportEvent]struct{}
}

func (j *exportJob) terminal() bool {
	return j.status == exportStatusCompleted || j.status == exportStatusFailed || j.status == exportStatusCancelled
}

func (j *exportJob) snapshotLocked(includeItems bool) exportJobStatus {
	st := exportJobStatus{
		JobID:        j.id,
		Status:       j.status,
		Total:        j.total,
		Completed:    j.completed,
		Failed:       j.failed,
		BytesWritten: j.bytesWritten,
		CreatedAt:    j.createdAt.UTC().Format(time.RFC3339Nano),
		ExportDir:    j.exportDir,
		Error:        j.errMsg,
	}
	if !j.startedAt.IsZero() {
		st.StartedAt = j.startedAt.UTC().Format(time.RFC3339Nano)
		end := time.Now()
		if !j.finishedAt.IsZero() {
			end = j.finishedAt
		}
		elapsed := end.Sub(j.startedAt).Seconds()
		if elapsed > 0 {
			st.Throughput = exportThroughput{
				BytesPerSec: float64(j.bytesWritten) / elapsed,
				ItemsPerSec: float64(j.completed) / elapsed,
			}
		}
	}
	if !j.finishedAt.IsZero() {
		st.FinishedAt = j.finishedAt.UTC().Format(time.RFC3339Nano)
	}
	if includeItems {
		st.Items = make([]exportItemStatus, len(j.items))
		copy(st.Items, j.items)
	}
	return st
}

func (j *exportJob) broadcastLocked(eventName string, includeItems bool) {
	raw, err := json.Marshal(j.snapshotLocked(includeItems))
	if err != nil {
		return
	}
	ev := exportEvent{name: eventName, data: raw}
	for ch := range j.subs {
		select {
		case ch <- ev:
		default:
			// Drop stale progress frame for slow subscriber so the runner
			// never stalls; done events replace any buffered progress frame.
			if eventName == "done" {
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- ev:
				default:
				}
			}
		}
	}
}

type exportManager struct {
	mu       sync.Mutex
	probe    exportProbeState
	jobs     map[string]*exportJob
	order    []string
	runSlots chan struct{}
}

func newExportManager() *exportManager {
	return &exportManager{
		jobs:     map[string]*exportJob{},
		runSlots: make(chan struct{}, 1),
	}
}

func (m *exportManager) reprobe(cmd []string) {
	m.mu.Lock()
	m.probe = exportProbeState{cmd: append([]string(nil), cmd...)}
	m.mu.Unlock()
}

func (m *exportManager) getProbe(cmd []string) exportProbeState {
	m.mu.Lock()
	if m.probe.probed && equalArgv(m.probe.cmd, cmd) {
		st := m.probe
		m.mu.Unlock()
		return st
	}
	m.mu.Unlock()

	st := runExportProbe(cmd)

	m.mu.Lock()
	if !m.probe.probed || equalArgv(m.probe.cmd, cmd) {
		m.probe = st
	}
	m.mu.Unlock()
	return st
}

func runExportProbe(cmd []string) exportProbeState {
	st := exportProbeState{probed: true, cmd: append([]string(nil), cmd...)}
	if len(cmd) == 0 || strings.TrimSpace(cmd[0]) == "" {
		st.errMsg = "export command not configured"
		return st
	}
	ctx, cancel := context.WithTimeout(context.Background(), exportProbeTimeout)
	defer cancel()

	args := append(append([]string(nil), cmd[1:]...), "--probe")
	c := exec.CommandContext(ctx, cmd[0], args...)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			st.errMsg = fmt.Sprintf("probe failed: %v (%s)", err, detail)
		} else {
			st.errMsg = fmt.Sprintf("probe failed: %v", err)
		}
		return st
	}
	var res exportProbeResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); err != nil {
		st.errMsg = fmt.Sprintf("probe returned invalid JSON: %v", err)
		return st
	}
	formats := make([]string, 0, len(res.Formats))
	seen := map[string]bool{}
	for _, f := range res.Formats {
		f = strings.ToLower(strings.TrimSpace(f))
		if f != "" && !seen[f] {
			seen[f] = true
			formats = append(formats, f)
		}
	}
	if len(formats) == 0 {
		st.errMsg = "probe returned no supported output formats"
		return st
	}
	res.Formats = formats
	st.ok = true
	st.result = res
	return st
}

func (m *exportManager) addJob(j *exportJob) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs[j.id] = j
	m.order = append(m.order, j.id)
	// Evict oldest terminal jobs if over cap.
	for len(m.order) > maxExportJobsKept {
		evicted := false
		for i, id := range m.order {
			old := m.jobs[id]
			if old == nil {
				m.order = append(m.order[:i], m.order[i+1:]...)
				evicted = true
				break
			}
			old.mu.Lock()
			term := old.terminal() && len(old.subs) == 0
			old.mu.Unlock()
			if term {
				delete(m.jobs, id)
				m.order = append(m.order[:i], m.order[i+1:]...)
				evicted = true
				break
			}
		}
		if !evicted {
			break
		}
	}
}

func (m *exportManager) getJob(id string) *exportJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jobs[id]
}

func (m *exportManager) listJobs() []exportJobStatus {
	m.mu.Lock()
	jobs := make([]*exportJob, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		if j := m.jobs[m.order[i]]; j != nil {
			jobs = append(jobs, j)
		}
	}
	m.mu.Unlock()

	out := make([]exportJobStatus, 0, len(jobs))
	for _, j := range jobs {
		j.mu.Lock()
		out = append(out, j.snapshotLocked(true))
		j.mu.Unlock()
	}
	return out
}

func (m *exportManager) activeCount() int {
	m.mu.Lock()
	jobs := make([]*exportJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		jobs = append(jobs, j)
	}
	m.mu.Unlock()

	active := 0
	for _, j := range jobs {
		j.mu.Lock()
		if !j.terminal() {
			active++
		}
		j.mu.Unlock()
	}
	return active
}

// ActiveExportCount reports the number of queued or running server-side batch
// export jobs.
func (s *Server) ActiveExportCount() int {
	if s.exports == nil {
		return 0
	}
	return s.exports.activeCount()
}

// IsIdleForUpdate reports whether no batch exports or media streams are
// currently active, so an automatic update can safely apply and restart.
func (s *Server) IsIdleForUpdate() bool {
	return s.ActiveExportCount() == 0 && s.activeStreams.Load() == 0
}

func (s *Server) resolveExportBaseDir() string {
	if custom := strings.TrimSpace(s.storageOpts().ExportDir); custom != "" {
		return filepath.Clean(custom)
	}
	folders := s.idx.Folders()
	if len(folders) == 0 {
		return ""
	}
	root, err := s.idx.SidecarRootFor(folders[0].ID)
	if err != nil {
		return ""
	}
	return filepath.Join(root, "exports")
}

func (s *Server) serverExportCaps() map[string]any {
	cmd := s.storageOpts().ExportCommand
	exportDir := s.resolveExportBaseDir()
	gpu := map[string]any{"available": false}
	out := map[string]any{
		"enabled":   false,
		"runner":    "external-cli",
		"gpu":       gpu,
		"formats":   []string{},
		"exportDir": exportDir,
	}
	if len(cmd) == 0 || strings.TrimSpace(cmd[0]) == "" {
		out["reason"] = "export-cli-unconfigured"
		return out
	}
	st := s.exports.getProbe(cmd)
	if !st.ok {
		out["reason"] = "probe-failed"
		if st.errMsg != "" {
			out["message"] = st.errMsg
		}
		return out
	}
	gpu["available"] = st.result.Available
	if st.result.Adapter != "" {
		gpu["adapter"] = st.result.Adapter
	}
	if st.result.Backend != "" {
		gpu["backend"] = st.result.Backend
	}
	out["enabled"] = true
	out["formats"] = st.result.Formats
	return out
}

// ---------------------------------------------------------------------------
// Manifest + naming

type exportAssetReq struct {
	ID        string `json:"id"`
	VariantID string `json:"variantId,omitempty"`
}

type exportOptionsReq struct {
	Format           string `json:"format"`
	Quality          int    `json:"quality,omitempty"`
	MaxEdge          int    `json:"maxEdge,omitempty"`
	HDR              string `json:"hdr,omitempty"`
	FilenameTemplate string `json:"filenameTemplate,omitempty"`
}

type exportManifestAsset struct {
	Index      int    `json:"index"`
	ID         string `json:"id"`
	InputPath  string `json:"inputPath"`
	RecipePath string `json:"recipePath,omitempty"`
	VariantID  string `json:"variantId,omitempty"`
	OutputName string `json:"outputName"`
}

type exportManifestOptions struct {
	Format  string `json:"format"`
	Quality int    `json:"quality,omitempty"`
	MaxEdge int    `json:"maxEdge,omitempty"`
	HDR     string `json:"hdr,omitempty"`
}

type exportManifest struct {
	Version   int                   `json:"version"`
	JobID     string                `json:"jobId"`
	ExportDir string                `json:"exportDir"`
	Assets    []exportManifestAsset `json:"assets"`
	Options   exportManifestOptions `json:"options"`
}

func formatExtension(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "jpeg", "jpg":
		return ".jpg"
	case "png":
		return ".png"
	case "webp":
		return ".webp"
	case "avif":
		return ".avif"
	case "jxl":
		return ".jxl"
	case "tiff", "tif":
		return ".tif"
	case "exr":
		return ".exr"
	default:
		clean := sanitizeFilenameToken(format)
		if clean == "" {
			return ".bin"
		}
		return "." + clean
	}
}

func sanitizeFilenameToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.', r == ' ':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	res := strings.TrimSpace(b.String())
	res = strings.Trim(res, ".")
	return res
}

func buildExportOutputName(template, sourceName, variantID, assetID string, idx int, ext string, used map[string]bool) string {
	if strings.TrimSpace(template) == "" {
		template = "{stem}{variant}"
	}
	stem, _ := splitExt(filepath.Base(sourceName))
	stem = sanitizeFilenameToken(stem)
	if stem == "" {
		stem = fmt.Sprintf("item-%d", idx+1)
	}
	variantPart := ""
	if variantID != "" {
		vClean := sanitizeFilenameToken(variantID)
		if vClean != "" {
			variantPart = "-" + vClean
		}
	}
	base := template
	base = strings.ReplaceAll(base, "{stem}", stem)
	base = strings.ReplaceAll(base, "{variant}", variantPart)
	base = strings.ReplaceAll(base, "{index}", strconv.Itoa(idx+1))
	base = strings.ReplaceAll(base, "{id}", sanitizeFilenameToken(assetID))
	base = sanitizeFilenameToken(base)
	if base == "" {
		base = fmt.Sprintf("item-%d", idx+1)
	}
	if len(base) > 180 {
		base = base[:180]
	}
	for n := 0; ; n++ {
		suffix := ""
		if n > 0 {
			suffix = "-" + strconv.Itoa(n)
		}
		cand := base + suffix + ext
		key := strings.ToLower(cand)
		if !used[key] {
			used[key] = true
			return cand
		}
	}
}

// ---------------------------------------------------------------------------
// Runner

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (tb *tailBuffer) Write(p []byte) (int, error) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	tb.buf = append(tb.buf, p...)
	if len(tb.buf) > tb.max {
		tb.buf = append([]byte(nil), tb.buf[len(tb.buf)-tb.max:]...)
	}
	return len(p), nil
}

func (tb *tailBuffer) String() string {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return strings.TrimSpace(string(tb.buf))
}

func (s *Server) runExportJob(job *exportJob, cmdArgv []string) {
	// Acquire the single runner slot while still watching for cancellation.
	s.exports.runSlots <- struct{}{}
	defer func() { <-s.exports.runSlots }()

	job.mu.Lock()
	if job.cancelled {
		job.status = exportStatusCancelled
		job.finishedAt = time.Now()
		for i := range job.items {
			if job.items[i].Status == exportItemQueued || job.items[i].Status == exportItemRunning {
				job.items[i].Status = exportItemFailed
				job.items[i].Error = "cancelled"
				job.failed++
			}
		}
		job.broadcastLocked("done", true)
		job.mu.Unlock()
		s.cleanupExportJobMeta(job)
		s.recordExportEvent(job.id, exportStatusCancelled)
		return
	}
	job.status = exportStatusRunning
	job.startedAt = time.Now()
	for i := range job.items {
		job.items[i].Status = exportItemRunning
	}
	args := append(append([]string(nil), cmdArgv[1:]...), "--job", job.manifestPath)
	c := exec.Command(cmdArgv[0], args...)
	stderrTail := &tailBuffer{max: exportStderrCapBytes}
	c.Stderr = stderrTail
	stdoutPipe, err := c.StdoutPipe()
	if err != nil {
		job.finishErrorLocked("pipe runner stdout: " + err.Error())
		job.mu.Unlock()
		s.cleanupExportJobMeta(job)
		s.recordExportEvent(job.id, exportStatusFailed)
		return
	}
	if err := c.Start(); err != nil {
		job.finishErrorLocked("start export runner: " + err.Error())
		job.mu.Unlock()
		s.cleanupExportJobMeta(job)
		s.recordExportEvent(job.id, exportStatusFailed)
		return
	}
	job.cmd = c
	job.broadcastLocked("progress", false)
	job.mu.Unlock()

	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev struct {
			Event string `json:"event"`
			Index *int   `json:"index"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		switch ev.Event {
		case "item_done":
			if ev.Index == nil {
				continue
			}
			i := *ev.Index
			job.mu.Lock()
			if i >= 0 && i < len(job.items) && job.items[i].Status != exportItemDone && job.items[i].Status != exportItemFailed {
				outPath := filepath.Join(job.exportDir, job.items[i].OutputName)
				info, statErr := os.Stat(outPath)
				if statErr != nil || !info.Mode().IsRegular() {
					job.items[i].Status = exportItemFailed
					job.items[i].Error = "runner reported item_done but output file is missing"
					job.failed++
				} else {
					job.items[i].Status = exportItemDone
					job.items[i].Bytes = info.Size()
					job.completed++
					job.bytesWritten += info.Size()
				}
				job.broadcastLocked("progress", false)
			}
			job.mu.Unlock()
		case "item_failed":
			if ev.Index == nil {
				continue
			}
			i := *ev.Index
			job.mu.Lock()
			if i >= 0 && i < len(job.items) && job.items[i].Status != exportItemDone && job.items[i].Status != exportItemFailed {
				job.items[i].Status = exportItemFailed
				msg := strings.TrimSpace(ev.Error)
				if msg == "" {
					msg = "export item failed"
				}
				job.items[i].Error = msg
				job.failed++
				job.broadcastLocked("progress", false)
			}
			job.mu.Unlock()
		case "progress":
			job.mu.Lock()
			job.broadcastLocked("progress", false)
			job.mu.Unlock()
		}
	}

	waitErr := c.Wait()
	stderrMsg := stderrTail.String()

	job.mu.Lock()
	job.cmd = nil
	job.finishedAt = time.Now()
	fallbackErr := "runner exited without completing item"
	if waitErr != nil {
		fallbackErr = "export runner failed: " + waitErr.Error()
		if stderrMsg != "" {
			fallbackErr += ": " + stderrMsg
		}
	}
	if job.cancelled {
		fallbackErr = "cancelled"
	}
	for i := range job.items {
		if job.items[i].Status != exportItemDone && job.items[i].Status != exportItemFailed {
			job.items[i].Status = exportItemFailed
			job.items[i].Error = fallbackErr
			job.failed++
		}
	}
	switch {
	case job.cancelled:
		job.status = exportStatusCancelled
	case waitErr != nil:
		job.status = exportStatusFailed
		job.errMsg = fallbackErr
	case job.completed == 0 && job.failed > 0:
		job.status = exportStatusFailed
		if stderrMsg != "" {
			job.errMsg = stderrMsg
		} else {
			job.errMsg = "all export items failed"
		}
	default:
		job.status = exportStatusCompleted
	}
	finalStatus := job.status
	job.broadcastLocked("done", true)
	job.mu.Unlock()

	s.cleanupExportJobMeta(job)
	s.recordExportEvent(job.id, finalStatus)
}

func (j *exportJob) finishErrorLocked(msg string) {
	j.status = exportStatusFailed
	j.errMsg = msg
	j.finishedAt = time.Now()
	for i := range j.items {
		if j.items[i].Status != exportItemDone && j.items[i].Status != exportItemFailed {
			j.items[i].Status = exportItemFailed
			j.items[i].Error = msg
			j.failed++
		}
	}
	j.broadcastLocked("done", true)
}

func (s *Server) cleanupExportJobMeta(job *exportJob) {
	if job.manifestPath != "" {
		_ = os.Remove(job.manifestPath)
	}
	if job.recipesDir != "" {
		_ = os.RemoveAll(job.recipesDir)
	}
}

func (s *Server) recordExportEvent(jobID, status string) {
	_ = s.idx.NoteLibraryEvent(context.Background(), fieldExportFeed, map[string]any{
		"kind":   "export",
		"jobId":  jobID,
		"status": status,
	})
}

func (j *exportJob) cancel() {
	j.mu.Lock()
	if j.terminal() {
		j.mu.Unlock()
		return
	}
	j.cancelled = true
	c := j.cmd
	j.mu.Unlock()

	if c != nil && c.Process != nil {
		p := c.Process
		_ = terminateProcess(p)
		go func() {
			timer := time.NewTimer(exportCancelGrace)
			defer timer.Stop()
			<-timer.C
			j.mu.Lock()
			stillRunning := j.cmd == c && !j.terminal()
			j.mu.Unlock()
			if stillRunning {
				_ = p.Kill()
			}
		}()
	}
}

// ---------------------------------------------------------------------------
// Handlers

func (s *Server) handleCreateExportBatch(w http.ResponseWriter, r *http.Request) {
	cmd := s.storageOpts().ExportCommand
	if len(cmd) == 0 || strings.TrimSpace(cmd[0]) == "" {
		writeAPIError(w, http.StatusConflict, "export-cli-unconfigured", "Server-side batch export is not configured on this server.")
		return
	}
	probe := s.exports.getProbe(cmd)
	if !probe.ok {
		writeAPIError(w, http.StatusConflict, "probe-failed", "Export runner probe failed: "+probe.errMsg)
		return
	}

	var req struct {
		Assets  []exportAssetReq `json:"assets"`
		Options exportOptionsReq `json:"options"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOpsBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid export batch payload")
		return
	}
	if len(req.Assets) == 0 || len(req.Assets) > maxExportBatch {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("assets must hold 1 to %d entries", maxExportBatch))
		return
	}

	format := strings.ToLower(strings.TrimSpace(req.Options.Format))
	if format == "" {
		format = probe.result.Formats[0]
		for _, f := range probe.result.Formats {
			if f == "jpeg" {
				format = "jpeg"
				break
			}
		}
	}
	formatAllowed := false
	for _, f := range probe.result.Formats {
		if f == format {
			formatAllowed = true
			break
		}
	}
	if !formatAllowed {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported export format %q (supported: %s)", format, strings.Join(probe.result.Formats, ", ")))
		return
	}
	if req.Options.Quality < 0 || req.Options.Quality > 100 {
		writeError(w, http.StatusBadRequest, "quality must be between 1 and 100")
		return
	}
	if req.Options.MaxEdge < 0 {
		writeError(w, http.StatusBadRequest, "maxEdge must be positive")
		return
	}
	hdrMode := strings.ToLower(strings.TrimSpace(req.Options.HDR))
	if hdrMode != "" && hdrMode != "gainmap" && hdrMode != "sdr" {
		writeError(w, http.StatusBadRequest, `hdr must be "gainmap" or "sdr"`)
		return
	}

	baseDir := s.resolveExportBaseDir()
	if baseDir == "" {
		writeAPIError(w, http.StatusServiceUnavailable, "export-dir-unavailable", "no export destination directory is available")
		return
	}

	ctx := r.Context()
	type resolvedItem struct {
		asset     *index.Asset
		variantID string
		recipe    any
	}
	resolved := make([]resolvedItem, 0, len(req.Assets))
	for i, ar := range req.Assets {
		id := strings.TrimSpace(ar.ID)
		if id == "" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("assets[%d].id is required", i))
			return
		}
		a, err := s.idx.GetAsset(ctx, id)
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("asset %q not found", id))
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		var recipe any
		variantID := strings.TrimSpace(ar.VariantID)
		if scRes, err := s.idx.Sidecars().Read(a.FolderRoot, a.SidecarRoot, a.RelPath); err == nil && scRes.Sidecar != nil {
			if variantID != "" {
				found := false
				for _, vr := range scRes.Sidecar.Variants {
					if vr.ID == variantID && !vr.Tombstone {
						recipe = vr.Recipe
						found = true
						break
					}
				}
				if !found {
					writeError(w, http.StatusNotFound, fmt.Sprintf("variant %q not found on asset %q", variantID, id))
					return
				}
			} else if scRes.Sidecar.Recipe != nil {
				recipe = scRes.Sidecar.Recipe.V
			}
		} else if variantID != "" {
			writeError(w, http.StatusNotFound, fmt.Sprintf("variant %q not found on asset %q", variantID, id))
			return
		}
		resolved = append(resolved, resolvedItem{asset: a, variantID: variantID, recipe: recipe})
	}

	jobID := randomToken("exp_", 12)
	jobDir := filepath.Join(baseDir, jobID)
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, "create export directory: "+err.Error())
		return
	}
	recipesDir := filepath.Join(jobDir, ".recipes")

	ext := formatExtension(format)
	usedNames := map[string]bool{}
	manifestAssets := make([]exportManifestAsset, 0, len(resolved))
	itemStatuses := make([]exportItemStatus, 0, len(resolved))
	for i, ri := range resolved {
		outName := buildExportOutputName(req.Options.FilenameTemplate, ri.asset.Name, ri.variantID, ri.asset.ID, i, ext, usedNames)
		var recipePath string
		if ri.recipe != nil {
			if err := os.MkdirAll(recipesDir, 0o755); err != nil {
				_ = os.RemoveAll(jobDir)
				writeError(w, http.StatusInternalServerError, "prepare recipe directory: "+err.Error())
				return
			}
			raw, err := json.MarshalIndent(ri.recipe, "", "  ")
			if err != nil {
				_ = os.RemoveAll(jobDir)
				writeError(w, http.StatusInternalServerError, "encode recipe: "+err.Error())
				return
			}
			recipePath = filepath.Join(recipesDir, fmt.Sprintf("item-%d.json", i))
			if err := os.WriteFile(recipePath, raw, 0o600); err != nil {
				_ = os.RemoveAll(jobDir)
				writeError(w, http.StatusInternalServerError, "write recipe: "+err.Error())
				return
			}
		}
		manifestAssets = append(manifestAssets, exportManifestAsset{
			Index:      i,
			ID:         ri.asset.ID,
			InputPath:  ri.asset.AbsPath,
			RecipePath: recipePath,
			VariantID:  ri.variantID,
			OutputName: outName,
		})
		itemStatuses = append(itemStatuses, exportItemStatus{
			Index:      i,
			ID:         ri.asset.ID,
			VariantID:  ri.variantID,
			Status:     exportItemQueued,
			OutputName: outName,
		})
	}

	manifest := exportManifest{
		Version:   1,
		JobID:     jobID,
		ExportDir: jobDir,
		Assets:    manifestAssets,
		Options: exportManifestOptions{
			Format:  format,
			Quality: req.Options.Quality,
			MaxEdge: req.Options.MaxEdge,
			HDR:     hdrMode,
		},
	}
	manifestRaw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		_ = os.RemoveAll(jobDir)
		writeError(w, http.StatusInternalServerError, "encode manifest: "+err.Error())
		return
	}
	manifestPath := filepath.Join(jobDir, ".manifest.json")
	if err := os.WriteFile(manifestPath, manifestRaw, 0o600); err != nil {
		_ = os.RemoveAll(jobDir)
		writeError(w, http.StatusInternalServerError, "write manifest: "+err.Error())
		return
	}

	job := &exportJob{
		id:           jobID,
		status:       exportStatusQueued,
		total:        len(itemStatuses),
		createdAt:    time.Now(),
		exportDir:    jobDir,
		manifestPath: manifestPath,
		recipesDir:   recipesDir,
		items:        itemStatuses,
		subs:         map[chan exportEvent]struct{}{},
	}
	s.exports.addJob(job)
	go s.runExportJob(job, append([]string(nil), cmd...))

	writeJSON(w, http.StatusAccepted, map[string]any{
		"jobId":  job.id,
		"status": exportStatusQueued,
		"total":  job.total,
	})
}

func (s *Server) handleListExports(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"jobs": s.exports.listJobs()})
}

func (s *Server) handleGetExport(w http.ResponseWriter, r *http.Request) {
	job := s.exports.getJob(r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "export job not found")
		return
	}
	job.mu.Lock()
	snap := job.snapshotLocked(true)
	job.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleDeleteExport(w http.ResponseWriter, r *http.Request) {
	job := s.exports.getJob(r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "export job not found")
		return
	}
	job.cancel()
	job.mu.Lock()
	snap := job.snapshotLocked(true)
	if job.cancelled && !job.terminal() {
		snap.Status = exportStatusCancelled
	}
	job.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleExportEvents(w http.ResponseWriter, r *http.Request) {
	job := s.exports.getJob(r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "export job not found")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := make(chan exportEvent, 16)
	job.mu.Lock()
	if job.terminal() {
		raw, _ := json.Marshal(job.snapshotLocked(true))
		job.mu.Unlock()
		_, _ = fmt.Fprintf(w, "event: done\ndata: %s\n\n", raw)
		flusher.Flush()
		return
	}
	initRaw, _ := json.Marshal(job.snapshotLocked(false))
	job.subs[ch] = struct{}{}
	job.mu.Unlock()

	defer func() {
		job.mu.Lock()
		delete(job.subs, ch)
		job.mu.Unlock()
	}()

	_, _ = fmt.Fprintf(w, "event: progress\ndata: %s\n\n", initRaw)
	flusher.Flush()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, ev.data)
			flusher.Flush()
			if ev.name == "done" {
				return
			}
		}
	}
}

func (s *Server) handleGetExportItemFile(w http.ResponseWriter, r *http.Request) {
	job := s.exports.getJob(r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "export job not found")
		return
	}
	idxVal, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || idxVal < 0 {
		writeError(w, http.StatusBadRequest, "invalid item index")
		return
	}
	job.mu.Lock()
	if idxVal >= len(job.items) {
		job.mu.Unlock()
		writeError(w, http.StatusNotFound, "export item not found")
		return
	}
	item := job.items[idxVal]
	exportDir := job.exportDir
	job.mu.Unlock()

	if item.Status != exportItemDone || item.OutputName == "" {
		writeError(w, http.StatusNotFound, "export item output is not ready")
		return
	}
	if filepath.Base(item.OutputName) != item.OutputName {
		writeError(w, http.StatusInternalServerError, "invalid output name")
		return
	}
	absPath := filepath.Join(exportDir, item.OutputName)
	f, err := os.Open(absPath)
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "export output file missing")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "export output file unavailable")
		return
	}
	ct := mime.TypeByExtension(filepath.Ext(item.OutputName))
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": item.OutputName}))
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

func (s *Server) handleGetExportArchive(w http.ResponseWriter, r *http.Request) {
	job := s.exports.getJob(r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "export job not found")
		return
	}
	job.mu.Lock()
	exportDir := job.exportDir
	var files []string
	for _, item := range job.items {
		if item.Status == exportItemDone && item.OutputName != "" && filepath.Base(item.OutputName) == item.OutputName {
			files = append(files, item.OutputName)
		}
	}
	job.mu.Unlock()

	sort.Strings(files)
	if len(files) == 0 {
		writeAPIError(w, http.StatusNotFound, "no-export-outputs", "no completed export outputs are available")
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": job.id + ".zip"}))
	w.WriteHeader(http.StatusOK)

	zw := zip.NewWriter(w)
	for _, name := range files {
		absPath := filepath.Join(exportDir, name)
		f, err := os.Open(absPath)
		if err != nil {
			continue
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			continue
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			_ = f.Close()
			continue
		}
		hdr.Name = name
		hdr.Method = zip.Store
		ew, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = f.Close()
			break
		}
		_, copyErr := io.Copy(ew, f)
		_ = f.Close()
		if copyErr != nil {
			break
		}
	}
	_ = zw.Close()
}
