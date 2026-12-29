package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/models"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

const (
	maxInferenceBatch       = 200
	maxInferenceJobsKept    = 100
	fieldInferenceFeed      = "inference"
	inferenceTaskDepth      = "depth"
	inferenceTaskDenoise    = "denoise"
	inferenceStagingRelBase = ".tmp/inference"
)

type inferenceGPUInfo struct {
	Available bool   `json:"available"`
	Adapter   string `json:"adapter,omitempty"`
	Backend   string `json:"backend,omitempty"`
}

type inferenceTaskProbe struct {
	Available       bool     `json:"available"`
	Reason          string   `json:"reason,omitempty"`
	Message         string   `json:"message,omitempty"`
	Models          []string `json:"models"`
	DefaultModel    string   `json:"defaultModel,omitempty"`
	OutputFormats   []string `json:"outputFormats"`
	DefaultFormat   string   `json:"defaultFormat,omitempty"`
	SelectedModel   string   `json:"selectedModel,omitempty"`
	Backend         string   `json:"backend,omitempty"`
	InstalledModels []string `json:"installedModels,omitempty"`
}

type inferenceProbeResult struct {
	Available bool                          `json:"available"`
	Reason    string                        `json:"reason,omitempty"`
	Message   string                        `json:"message,omitempty"`
	GPU       *inferenceGPUInfo             `json:"gpu,omitempty"`
	Adapter   string                        `json:"adapter,omitempty"`
	Backend   string                        `json:"backend,omitempty"`
	Tasks     map[string]inferenceTaskProbe `json:"tasks,omitempty"`
	// Optional nested wrapper so a unified CLI can return {"inference": {...}}.
	Inference *inferenceProbeResult `json:"inference,omitempty"`
}

type inferenceProbeState struct {
	probed bool
	ok     bool
	errMsg string
	cmd    []string
	gpu    inferenceGPUInfo
	tasks  map[string]inferenceTaskProbe
	reason string
}

type inferenceOptionsReq struct {
	Model    string   `json:"model,omitempty"`
	Format   string   `json:"format,omitempty"`
	MaxEdge  int      `json:"maxEdge,omitempty"`
	Strength *float64 `json:"strength,omitempty"`
}

type inferenceManifestOptions struct {
	Model    string   `json:"model,omitempty"`
	Format   string   `json:"format"`
	MaxEdge  int      `json:"maxEdge,omitempty"`
	Strength *float64 `json:"strength,omitempty"`
}

type inferenceManifestAsset struct {
	Index          int    `json:"index"`
	ID             string `json:"id"`
	InputPath      string `json:"inputPath"`
	OutputPath     string `json:"outputPath"`
	ArtifactKey    string `json:"artifactKey"`
	SourceRevision string `json:"sourceRevision,omitempty"`
	SourceWidth    int    `json:"sourceWidth,omitempty"`
	SourceHeight   int    `json:"sourceHeight,omitempty"`
}

type inferenceManifest struct {
	Version    int                      `json:"version"`
	JobID      string                   `json:"jobId"`
	Task       string                   `json:"task"`
	StagingDir string                   `json:"stagingDir"`
	Assets     []inferenceManifestAsset `json:"assets"`
	Options    inferenceManifestOptions `json:"options"`
}

type inferenceItemStatus struct {
	Index       int     `json:"index"`
	ID          string  `json:"id"`
	AssetID     string  `json:"assetId,omitempty"`
	Status      string  `json:"status"`
	ArtifactKey string  `json:"artifactKey,omitempty"`
	ArtifactURL string  `json:"artifactUrl,omitempty"`
	ResultURL   string  `json:"resultUrl,omitempty"`
	ContentType string  `json:"contentType,omitempty"`
	Bytes       int64   `json:"bytes,omitempty"`
	ETag        string  `json:"etag,omitempty"`
	Megapixels  float64 `json:"megapixels,omitempty"`
	Error       string  `json:"error,omitempty"`
}

type inferenceItemRuntime struct {
	folderRoot        string
	sidecarRoot       string
	relPath           string
	stagedPath        string
	sourceRevision    string
	sourceContentHash string
	sourceWidth       int
	sourceHeight      int
}

type inferenceJobStatus struct {
	JobID             string                    `json:"jobId"`
	Task              string                    `json:"task"`
	Status            string                    `json:"status"`
	Total             int                       `json:"total"`
	Completed         int                       `json:"completed"`
	Failed            int                       `json:"failed"`
	BytesWritten      int64                     `json:"bytesWritten"`
	MegapixelsWritten float64                   `json:"megapixelsWritten,omitempty"`
	Throughput        exportThroughput          `json:"throughput"`
	Options           *inferenceManifestOptions `json:"options,omitempty"`
	CreatedAt         string                    `json:"createdAt"`
	StartedAt         string                    `json:"startedAt,omitempty"`
	FinishedAt        string                    `json:"finishedAt,omitempty"`
	Error             string                    `json:"error,omitempty"`
	Items             []inferenceItemStatus     `json:"items,omitempty"`
}

type inferenceJob struct {
	mu                 sync.Mutex
	id                 string
	task               string
	status             string
	total              int
	completed          int
	failed             int
	bytesWritten       int64
	megapixelsWritten  float64
	options            inferenceManifestOptions
	persistedTP        exportThroughput
	hasPersistedTP     bool
	createdAt          time.Time
	startedAt          time.Time
	finishedAt         time.Time
	stagingSidecarRoot string
	stagingRel         string
	stagingDir         string
	manifestPath       string
	errMsg             string
	items              []inferenceItemStatus
	runtimeItems       []inferenceItemRuntime
	cancelled          bool
	cmd                *exec.Cmd
	subs               map[chan exportEvent]struct{}
}

func (j *inferenceJob) terminal() bool {
	return j.status == exportStatusCompleted || j.status == exportStatusFailed || j.status == exportStatusCancelled
}

func (j *inferenceJob) snapshotLocked(includeItems bool) inferenceJobStatus {
	st := inferenceJobStatus{
		JobID:             j.id,
		Task:              j.task,
		Status:            j.status,
		Total:             j.total,
		Completed:         j.completed,
		Failed:            j.failed,
		BytesWritten:      j.bytesWritten,
		MegapixelsWritten: j.megapixelsWritten,
		CreatedAt:         j.createdAt.UTC().Format(time.RFC3339Nano),
		Error:             j.errMsg,
	}
	if j.options.Format != "" || j.options.Model != "" || j.options.MaxEdge > 0 || j.options.Strength != nil {
		optCopy := j.options
		if j.options.Strength != nil {
			v := *j.options.Strength
			optCopy.Strength = &v
		}
		st.Options = &optCopy
	}
	if !j.startedAt.IsZero() {
		st.StartedAt = j.startedAt.UTC().Format(time.RFC3339Nano)
		end := time.Now()
		if !j.finishedAt.IsZero() {
			end = j.finishedAt
		}
		elapsed := end.Sub(j.startedAt).Seconds()
		if elapsed > 0 {
			ips := float64(j.completed) / elapsed
			st.Throughput = exportThroughput{
				BytesPerSec:      float64(j.bytesWritten) / elapsed,
				ItemsPerSec:      ips,
				ImagesPerSec:     ips,
				MegapixelsPerSec: j.megapixelsWritten / elapsed,
			}
		} else if j.hasPersistedTP {
			st.Throughput = j.persistedTP
		}
	} else if j.hasPersistedTP {
		st.Throughput = j.persistedTP
	}
	if !j.finishedAt.IsZero() {
		st.FinishedAt = j.finishedAt.UTC().Format(time.RFC3339Nano)
	}
	if includeItems {
		st.Items = make([]inferenceItemStatus, len(j.items))
		copy(st.Items, j.items)
	}
	return st
}

func (s *Server) populateInferenceURLs(r *http.Request, st *inferenceJobStatus) {
	if r == nil || st == nil {
		return
	}
	origin := s.selfOrigin(r)
	for i := range st.Items {
		it := &st.Items[i]
		if it.Status != exportItemDone || it.ArtifactKey == "" {
			continue
		}
		aid := it.AssetID
		if aid == "" {
			aid = it.ID
		}
		it.ArtifactURL = origin + "/assets/" + url.PathEscape(aid) + "/artifacts/" + url.PathEscape(it.ArtifactKey)
		it.ResultURL = origin + "/inference/jobs/" + url.PathEscape(st.JobID) + "/items/" + strconv.Itoa(it.Index) + "/result"
	}
}

func (j *inferenceJob) toRecordLocked() index.InferenceJobRecord {
	snap := j.snapshotLocked(true)
	optJSON := "{}"
	if snap.Options != nil {
		if b, err := json.Marshal(snap.Options); err == nil {
			optJSON = string(b)
		}
	}
	items := make([]index.InferenceItemRecord, len(snap.Items))
	for i, it := range snap.Items {
		aid := it.AssetID
		if aid == "" {
			aid = it.ID
		}
		items[i] = index.InferenceItemRecord{
			JobID:       snap.JobID,
			Index:       it.Index,
			AssetID:     aid,
			Status:      it.Status,
			ArtifactKey: it.ArtifactKey,
			ContentType: it.ContentType,
			Bytes:       it.Bytes,
			ETag:        it.ETag,
			Megapixels:  it.Megapixels,
			Error:       it.Error,
			CreatedAt:   snap.CreatedAt,
		}
	}
	return index.InferenceJobRecord{
		JobID:             snap.JobID,
		Task:              snap.Task,
		Status:            snap.Status,
		Total:             snap.Total,
		Completed:         snap.Completed,
		Failed:            snap.Failed,
		BytesWritten:      snap.BytesWritten,
		MegapixelsWritten: snap.MegapixelsWritten,
		BytesPerSec:       snap.Throughput.BytesPerSec,
		ImagesPerSec:      snap.Throughput.ImagesPerSec,
		MegapixelsPerSec:  snap.Throughput.MegapixelsPerSec,
		OptionsJSON:       optJSON,
		Error:             snap.Error,
		CreatedAt:         snap.CreatedAt,
		StartedAt:         snap.StartedAt,
		FinishedAt:        snap.FinishedAt,
		Items:             items,
	}
}

func (j *inferenceJob) toRecordWithTerminalLocked(status, errMsg string, finishedAt time.Time) index.InferenceJobRecord {
	prevStatus, prevErr, prevFin := j.status, j.errMsg, j.finishedAt
	j.status, j.errMsg, j.finishedAt = status, errMsg, finishedAt
	rec := j.toRecordLocked()
	j.status, j.errMsg, j.finishedAt = prevStatus, prevErr, prevFin
	return rec
}

func inferenceJobFromRecord(rec index.InferenceJobRecord) *inferenceJob {
	var opts inferenceManifestOptions
	if rec.OptionsJSON != "" && rec.OptionsJSON != "{}" {
		_ = json.Unmarshal([]byte(rec.OptionsJSON), &opts)
	}
	items := make([]inferenceItemStatus, len(rec.Items))
	for i, it := range rec.Items {
		items[i] = inferenceItemStatus{
			Index:       it.Index,
			ID:          it.AssetID,
			AssetID:     it.AssetID,
			Status:      it.Status,
			ArtifactKey: it.ArtifactKey,
			ContentType: it.ContentType,
			Bytes:       it.Bytes,
			ETag:        it.ETag,
			Megapixels:  it.Megapixels,
			Error:       it.Error,
		}
	}
	return &inferenceJob{
		id:                rec.JobID,
		task:              rec.Task,
		status:            rec.Status,
		total:             rec.Total,
		completed:         rec.Completed,
		failed:            rec.Failed,
		bytesWritten:      rec.BytesWritten,
		megapixelsWritten: rec.MegapixelsWritten,
		options:           opts,
		persistedTP: exportThroughput{
			BytesPerSec:      rec.BytesPerSec,
			ItemsPerSec:      rec.ImagesPerSec,
			ImagesPerSec:     rec.ImagesPerSec,
			MegapixelsPerSec: rec.MegapixelsPerSec,
		},
		hasPersistedTP: rec.BytesPerSec > 0 || rec.ImagesPerSec > 0 || rec.MegapixelsPerSec > 0,
		createdAt:      parseTimeRFC3339(rec.CreatedAt),
		startedAt:      parseTimeRFC3339(rec.StartedAt),
		finishedAt:     parseTimeRFC3339(rec.FinishedAt),
		errMsg:         rec.Error,
		items:          items,
		subs:           map[chan exportEvent]struct{}{},
	}
}

func (j *inferenceJob) broadcastLocked(eventName string, includeItems bool) {
	raw, err := json.Marshal(j.snapshotLocked(includeItems))
	if err != nil {
		return
	}
	ev := exportEvent{name: eventName, data: raw}
	for ch := range j.subs {
		select {
		case ch <- ev:
		default:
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

func (j *inferenceJob) markRemainingFailedLocked(msg string) {
	for i := range j.items {
		if j.items[i].Status != exportItemDone && j.items[i].Status != exportItemFailed {
			j.items[i].Status = exportItemFailed
			j.items[i].Error = msg
			j.failed++
		}
	}
}

func (j *inferenceJob) cancel() {
	j.mu.Lock()
	if j.terminal() {
		j.mu.Unlock()
		return
	}
	j.cancelled = true
	c := j.cmd
	queuedCleanup := c == nil && j.status == exportStatusQueued
	stagingRoot := j.stagingSidecarRoot
	stagingRel := j.stagingRel
	stagingDir := j.stagingDir
	j.mu.Unlock()

	if queuedCleanup {
		removeInferenceStagingDir(stagingRoot, stagingRel, stagingDir)
	}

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

type inferenceManager struct {
	mu       sync.Mutex
	probe    inferenceProbeState
	jobs     map[string]*inferenceJob
	order    []string
	runSlots chan struct{}
}

func newInferenceManager() *inferenceManager {
	return &inferenceManager{
		jobs:     map[string]*inferenceJob{},
		runSlots: make(chan struct{}, 1),
	}
}

func (m *inferenceManager) reprobe(cmd []string) {
	m.mu.Lock()
	m.probe = inferenceProbeState{cmd: append([]string(nil), cmd...)}
	m.mu.Unlock()
}

func (m *inferenceManager) getProbe(cmd []string) inferenceProbeState {
	m.mu.Lock()
	if m.probe.probed && equalArgv(m.probe.cmd, cmd) {
		st := m.probe
		m.mu.Unlock()
		return st
	}
	m.mu.Unlock()

	st := runInferenceProbe(cmd)

	m.mu.Lock()
	if !m.probe.probed || equalArgv(m.probe.cmd, cmd) {
		m.probe = st
	}
	m.mu.Unlock()
	return st
}

func allowedFormatsForTask(task string) map[string]bool {
	switch task {
	case inferenceTaskDepth:
		return map[string]bool{"png": true, "jpg": true}
	case inferenceTaskDenoise:
		return map[string]bool{"exr": true, "dng": true}
	default:
		return map[string]bool{}
	}
}

func normalizeTaskFormat(raw string) string {
	f := strings.ToLower(strings.TrimSpace(raw))
	f = strings.TrimPrefix(f, ".")
	if f == "jpeg" {
		return "jpg"
	}
	return f
}

func normalizeTaskProbe(task string, in inferenceTaskProbe, fallbackReason string) inferenceTaskProbe {
	allowed := allowedFormatsForTask(task)
	models := make([]string, 0, len(in.Models))
	seenModel := map[string]bool{}
	for _, m := range in.Models {
		m = strings.TrimSpace(m)
		if m != "" && !seenModel[m] {
			seenModel[m] = true
			models = append(models, m)
		}
	}
	fmts := make([]string, 0, len(in.OutputFormats))
	seenFmt := map[string]bool{}
	for _, f := range in.OutputFormats {
		f = normalizeTaskFormat(f)
		if allowed[f] && !seenFmt[f] {
			seenFmt[f] = true
			fmts = append(fmts, f)
		}
	}

	out := inferenceTaskProbe{
		Available:     in.Available,
		Reason:        strings.TrimSpace(in.Reason),
		Message:       strings.TrimSpace(in.Message),
		Models:        models,
		OutputFormats: fmts,
	}
	if out.Available && len(out.OutputFormats) == 0 {
		out.Available = false
		if out.Reason == "" {
			out.Reason = "no-supported-formats"
		}
	}
	if !out.Available {
		if out.Reason == "" {
			out.Reason = fallbackReason
		}
		return out
	}
	defModel := strings.TrimSpace(in.DefaultModel)
	if len(models) > 0 && !seenModel[defModel] {
		defModel = models[0]
		if task == inferenceTaskDepth && seenModel["depth-anything-v2-small"] {
			defModel = "depth-anything-v2-small"
		}
	}
	out.DefaultModel = defModel

	defFmt := normalizeTaskFormat(in.DefaultFormat)
	if defFmt == "" || !seenFmt[defFmt] {
		defFmt = fmts[0]
	}
	out.DefaultFormat = defFmt
	out.Reason = ""
	return out
}

func defaultUnavailableTasks(reason, message string) map[string]inferenceTaskProbe {
	return map[string]inferenceTaskProbe{
		inferenceTaskDepth: {
			Available:     false,
			Reason:        reason,
			Message:       message,
			Models:        []string{},
			OutputFormats: []string{},
		},
		inferenceTaskDenoise: {
			Available:     false,
			Reason:        reason,
			Message:       message,
			Models:        []string{},
			OutputFormats: []string{},
		},
	}
}

func parseInferenceProbe(res inferenceProbeResult, cmd []string) inferenceProbeState {
	if res.Inference != nil {
		res = *res.Inference
	}
	st := inferenceProbeState{
		probed: true,
		ok:     true,
		cmd:    append([]string(nil), cmd...),
		tasks:  map[string]inferenceTaskProbe{},
	}
	if res.GPU != nil {
		st.gpu = *res.GPU
	} else {
		st.gpu = inferenceGPUInfo{
			Available: res.Available,
			Adapter:   res.Adapter,
			Backend:   res.Backend,
		}
	}
	fallbackReason := strings.TrimSpace(res.Reason)
	if fallbackReason == "" {
		fallbackReason = "task-unavailable"
	}
	for _, task := range []string{inferenceTaskDepth, inferenceTaskDenoise} {
		rawTask, exists := res.Tasks[task]
		if !exists {
			st.tasks[task] = inferenceTaskProbe{
				Available:     false,
				Reason:        fallbackReason,
				Message:       strings.TrimSpace(res.Message),
				Models:        []string{},
				OutputFormats: []string{},
			}
			continue
		}
		st.tasks[task] = normalizeTaskProbe(task, rawTask, fallbackReason)
	}
	if !st.tasks[inferenceTaskDepth].Available && !st.tasks[inferenceTaskDenoise].Available {
		st.reason = strings.TrimSpace(res.Reason)
		if st.reason == "" {
			st.reason = "no-tasks-available"
		}
		st.errMsg = strings.TrimSpace(res.Message)
	}
	return st
}

func runInferenceProbe(cmd []string) inferenceProbeState {
	st := inferenceProbeState{
		probed: true,
		cmd:    append([]string(nil), cmd...),
	}
	if len(cmd) == 0 || strings.TrimSpace(cmd[0]) == "" {
		st.reason = "inference-cli-unconfigured"
		st.errMsg = "inference command not configured"
		st.tasks = defaultUnavailableTasks(st.reason, "")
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
		st.reason = "probe-failed"
		st.tasks = defaultUnavailableTasks("probe-failed", st.errMsg)
		return st
	}
	var res inferenceProbeResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); err != nil {
		st.errMsg = fmt.Sprintf("probe returned invalid JSON: %v", err)
		st.reason = "probe-failed"
		st.tasks = defaultUnavailableTasks("probe-failed", st.errMsg)
		return st
	}
	return parseInferenceProbe(res, cmd)
}

func (m *inferenceManager) addJob(j *inferenceJob) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs[j.id] = j
	m.order = append(m.order, j.id)
	for len(m.order) > maxInferenceJobsKept {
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

func (m *inferenceManager) getJob(id string) *inferenceJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jobs[id]
}

func (m *inferenceManager) listJobs(task string) []inferenceJobStatus {
	m.mu.Lock()
	jobs := make([]*inferenceJob, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		if j := m.jobs[m.order[i]]; j != nil {
			if task == "" || j.task == task {
				jobs = append(jobs, j)
			}
		}
	}
	m.mu.Unlock()

	out := make([]inferenceJobStatus, 0, len(jobs))
	for _, j := range jobs {
		j.mu.Lock()
		out = append(out, j.snapshotLocked(true))
		j.mu.Unlock()
	}
	return out
}

func (m *inferenceManager) activeCount() int {
	m.mu.Lock()
	jobs := make([]*inferenceJob, 0, len(m.jobs))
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

// ActiveInferenceCount reports the number of queued or running cloud inference jobs.
func (s *Server) ActiveInferenceCount() int {
	if s.inference == nil {
		return 0
	}
	return s.inference.activeCount()
}

func (s *Server) persistInferenceJob(job *inferenceJob) {
	if s.idx == nil || job == nil {
		return
	}
	job.mu.Lock()
	rec := job.toRecordLocked()
	job.mu.Unlock()
	_ = s.idx.SaveInferenceJob(context.Background(), rec)
}

func removeInferenceStagingDir(sidecarRoot, stagingRel, stagingDir string) {
	if sidecarRoot != "" && stagingRel != "" {
		if root, err := os.OpenRoot(sidecarRoot); err == nil {
			_ = root.RemoveAll(stagingRel)
			_ = root.Close()
			return
		}
	}
	if stagingDir != "" {
		_ = os.RemoveAll(stagingDir)
	}
}

// sweepOrphanedInferenceStaging removes all orphaned staging directories under
// <sidecarRoot>/.tmp/inference/ across every configured folder on startup.
// Because this runs during Server initialization before any inference job can
// be created in this process, every directory present there is an orphan from
// a killed or crashed prior process.
func (s *Server) sweepOrphanedInferenceStaging() {
	if s.idx == nil {
		return
	}
	seenRoots := map[string]struct{}{}
	relBase := filepath.FromSlash(inferenceStagingRelBase)
	for _, f := range s.idx.Folders() {
		sidecarRoot, err := s.idx.SidecarRootFor(f.ID)
		if err != nil || sidecarRoot == "" {
			continue
		}
		if _, dup := seenRoots[sidecarRoot]; dup {
			continue
		}
		seenRoots[sidecarRoot] = struct{}{}

		info, lErr := os.Lstat(sidecarRoot)
		if lErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		root, oErr := os.OpenRoot(sidecarRoot)
		if oErr != nil {
			continue
		}
		d, dErr := root.Open(relBase)
		if dErr == nil {
			entries, rErr := d.ReadDir(-1)
			_ = d.Close()
			if rErr == nil {
				for _, e := range entries {
					_ = root.RemoveAll(filepath.Join(relBase, e.Name()))
				}
			}
		}
		_ = root.Close()
	}
}

func (s *Server) hydrateInferenceJobs() {
	if s.idx == nil || s.inference == nil {
		return
	}
	s.sweepOrphanedInferenceStaging()
	recs, err := s.idx.ListInferenceJobs(context.Background(), "", "", maxInferenceJobsKept)
	if err != nil || len(recs) == 0 {
		return
	}
	for i := len(recs) - 1; i >= 0; i-- {
		job := inferenceJobFromRecord(recs[i])
		if !job.terminal() {
			job.status = exportStatusFailed
			job.errMsg = "server restarted while inference job was running"
			job.finishedAt = time.Now()
			for idx := range job.items {
				if job.items[idx].Status != exportItemDone && job.items[idx].Status != exportItemFailed {
					job.items[idx].Status = exportItemFailed
					job.items[idx].Error = job.errMsg
					job.failed++
				}
			}
			_ = s.idx.SaveInferenceJob(context.Background(), job.toRecordLocked())
		}
		s.inference.addJob(job)
	}
}

func (s *Server) getOrLoadInferenceJob(ctx context.Context, jobID string) *inferenceJob {
	if job := s.inference.getJob(jobID); job != nil {
		return job
	}
	if s.idx == nil {
		return nil
	}
	rec, err := s.idx.GetInferenceJob(ctx, jobID)
	if err != nil || rec == nil {
		return nil
	}
	return inferenceJobFromRecord(*rec)
}

func (s *Server) resolveInferenceProbe(opts StorageOptions) ([]string, inferenceProbeState) {
	if len(opts.InferenceCommand) > 0 && strings.TrimSpace(opts.InferenceCommand[0]) != "" {
		return opts.InferenceCommand, s.inference.getProbe(opts.InferenceCommand)
	}
	// Optional unified runner: if ExportCommand is configured and its --probe
	// explicitly advertised an "inference" capability block, reuse it cleanly.
	if len(opts.ExportCommand) > 0 && strings.TrimSpace(opts.ExportCommand[0]) != "" {
		expProbe := s.exports.getProbe(opts.ExportCommand)
		if expProbe.ok && expProbe.result.Inference != nil {
			return opts.ExportCommand, parseInferenceProbe(*expProbe.result.Inference, opts.ExportCommand)
		}
	}
	return nil, inferenceProbeState{
		probed: true,
		reason: "inference-cli-unconfigured",
		tasks:  defaultUnavailableTasks("inference-cli-unconfigured", ""),
	}
}

func cloneModelsConfig(m *config.ModelsConfig) *config.ModelsConfig {
	if m == nil {
		return nil
	}
	cp := &config.ModelsConfig{ModelsDir: m.ModelsDir}
	if len(m.Tasks) > 0 {
		cp.Tasks = make(map[string]config.TaskModelConfig, len(m.Tasks))
		for k, v := range m.Tasks {
			cp.Tasks[k] = v
		}
	}
	return cp
}

// Apply setup choices to a copy of the runner probe. A configured model
// can become unavailable between restarts, so only use advertised choices.
func configuredTask(task string, tp inferenceTaskProbe, cfg *config.ModelsConfig) inferenceTaskProbe {
	if cfg == nil {
		return tp
	}
	sel := cfg.Tasks[task]
	tp.SelectedModel = strings.TrimSpace(sel.Model)
	tp.Backend = strings.TrimSpace(sel.Backend)
	if tp.Available && slices.Contains(tp.Models, tp.SelectedModel) {
		tp.DefaultModel = tp.SelectedModel
	}
	return tp
}

func (s *Server) inferenceCaps() map[string]any {
	opts := s.storageOpts()
	_, st := s.resolveInferenceProbe(opts)
	gpu := map[string]any{"available": st.gpu.Available}
	if st.gpu.Adapter != "" {
		gpu["adapter"] = st.gpu.Adapter
	}
	if st.gpu.Backend != "" {
		gpu["backend"] = st.gpu.Backend
	}
	depth := st.tasks[inferenceTaskDepth]
	denoise := st.tasks[inferenceTaskDenoise]
	applyLocalModelMeta := func(taskName string, tp *inferenceTaskProbe, installed []models.InstalledModel) {
		*tp = configuredTask(taskName, *tp, opts.Models)
		for _, m := range installed {
			if string(m.Task) == taskName {
				tp.InstalledModels = append(tp.InstalledModels, m.ID)
			}
		}
	}
	var installed []models.InstalledModel
	if opts.DataDir != "" || (opts.Models != nil && strings.TrimSpace(opts.Models.ModelsDir) != "") {
		configured := ""
		if opts.Models != nil {
			configured = opts.Models.ModelsDir
		}
		installed = models.ListInstalled(models.ResolveModelsDir(opts.DataDir, configured))
	}
	applyLocalModelMeta(inferenceTaskDepth, &depth, installed)
	applyLocalModelMeta(inferenceTaskDenoise, &denoise, installed)
	enabled := st.ok && (depth.Available || denoise.Available)

	out := map[string]any{
		"enabled": enabled,
		"runner":  "external-cli",
		"gpu":     gpu,
		"tasks": map[string]any{
			inferenceTaskDepth:   depth,
			inferenceTaskDenoise: denoise,
		},
	}
	if !enabled {
		reason := st.reason
		if reason == "" {
			reason = "inference-cli-unconfigured"
		}
		out["reason"] = reason
		if st.errMsg != "" {
			out["message"] = st.errMsg
		}
	}
	return out
}

func (s *Server) recordInferenceEvent(task, jobID, status string) {
	_ = s.idx.NoteLibraryEvent(context.Background(), fieldInferenceFeed, map[string]any{
		"kind":   "inference",
		"task":   task,
		"jobId":  jobID,
		"status": status,
	})
}

func (s *Server) cleanupInferenceStaging(job *inferenceJob) {
	if job == nil {
		return
	}
	removeInferenceStagingDir(job.stagingSidecarRoot, job.stagingRel, job.stagingDir)
}

func (s *Server) runInferenceJob(job *inferenceJob, cmdArgv []string) {
	defer s.cleanupInferenceStaging(job)
	s.inference.runSlots <- struct{}{}
	defer func() { <-s.inference.runSlots }()

	job.mu.Lock()
	if job.cancelled {
		now := time.Now()
		job.markRemainingFailedLocked("cancelled")
		rec := job.toRecordWithTerminalLocked(exportStatusCancelled, "", now)
		job.mu.Unlock()
		if s.idx != nil {
			_ = s.idx.SaveInferenceJob(context.Background(), rec)
		}
		s.cleanupInferenceStaging(job)
		s.recordInferenceEvent(job.task, job.id, exportStatusCancelled)
		job.mu.Lock()
		job.status = exportStatusCancelled
		job.finishedAt = now
		job.broadcastLocked("done", true)
		job.mu.Unlock()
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
		msg := "pipe inference runner stdout: " + err.Error()
		now := time.Now()
		job.markRemainingFailedLocked(msg)
		rec := job.toRecordWithTerminalLocked(exportStatusFailed, msg, now)
		job.mu.Unlock()
		if s.idx != nil {
			_ = s.idx.SaveInferenceJob(context.Background(), rec)
		}
		s.cleanupInferenceStaging(job)
		s.recordInferenceEvent(job.task, job.id, exportStatusFailed)
		job.mu.Lock()
		job.status = exportStatusFailed
		job.errMsg = msg
		job.finishedAt = now
		job.broadcastLocked("done", true)
		job.mu.Unlock()
		return
	}
	if err := c.Start(); err != nil {
		msg := "start inference runner: " + err.Error()
		now := time.Now()
		job.markRemainingFailedLocked(msg)
		rec := job.toRecordWithTerminalLocked(exportStatusFailed, msg, now)
		job.mu.Unlock()
		if s.idx != nil {
			_ = s.idx.SaveInferenceJob(context.Background(), rec)
		}
		s.cleanupInferenceStaging(job)
		s.recordInferenceEvent(job.task, job.id, exportStatusFailed)
		job.mu.Lock()
		job.status = exportStatusFailed
		job.errMsg = msg
		job.finishedAt = now
		job.broadcastLocked("done", true)
		job.mu.Unlock()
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
			if i < 0 || i >= len(job.items) || i >= len(job.runtimeItems) || job.items[i].Status == exportItemDone || job.items[i].Status == exportItemFailed {
				job.mu.Unlock()
				continue
			}
			rt := job.runtimeItems[i]
			artKey := job.items[i].ArtifactKey
			job.mu.Unlock()

			// Validate source-revision freshness and (for denoise) full-size
			// dimensions before committing the staged output atomically into
			// the asset's canonical sidecar artifact.
			commitOpts := sidecar.PhotoArtifactWriteOptions{
				SourceRevision:    rt.sourceRevision,
				SourceContentHash: rt.sourceContentHash,
				ExpectedWidth:     rt.sourceWidth,
				ExpectedHeight:    rt.sourceHeight,
				RequireFullSize:   job.task == inferenceTaskDenoise,
				Precommit: func() error {
					if rt.sourceRevision == "" || rt.folderRoot == "" {
						return nil
					}
					curRev, _, rErr := liveSourceRevision(&index.Asset{
						FolderRoot: rt.folderRoot,
						RelPath:    rt.relPath,
					})
					if rErr != nil {
						return fmt.Errorf("source file unavailable during inference: %w", rErr)
					}
					if curRev != rt.sourceRevision {
						return errors.New("source file changed during inference")
					}
					return nil
				},
			}
			meta, commitErr := s.idx.Sidecars().CommitPhotoArtifactFileWithOptions(rt.sidecarRoot, rt.relPath, artKey, rt.stagedPath, commitOpts)
			if rt.stagedPath != "" {
				_ = os.Remove(rt.stagedPath)
			}

			job.mu.Lock()
			if job.items[i].Status != exportItemDone && job.items[i].Status != exportItemFailed {
				if commitErr != nil {
					job.items[i].Status = exportItemFailed
					job.items[i].Error = "invalid inference output: " + commitErr.Error()
					job.failed++
				} else {
					job.items[i].Status = exportItemDone
					job.items[i].ArtifactKey = meta.Key
					job.items[i].ContentType = meta.ContentType
					job.items[i].Bytes = meta.Bytes
					job.items[i].ETag = meta.ETag
					job.completed++
					job.bytesWritten += meta.Bytes
					job.megapixelsWritten += job.items[i].Megapixels
				}
				job.broadcastLocked("progress", false)
			}
			job.mu.Unlock()
			s.persistInferenceJob(job)
		case "item_failed":
			if ev.Index == nil {
				continue
			}
			i := *ev.Index
			job.mu.Lock()
			changed := false
			if i >= 0 && i < len(job.items) && job.items[i].Status != exportItemDone && job.items[i].Status != exportItemFailed {
				job.items[i].Status = exportItemFailed
				msg := strings.TrimSpace(ev.Error)
				if msg == "" {
					msg = "inference item failed"
				}
				job.items[i].Error = msg
				job.failed++
				job.broadcastLocked("progress", false)
				changed = true
			}
			job.mu.Unlock()
			if changed {
				s.persistInferenceJob(job)
			}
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
	now := time.Now()
	fallbackErr := "inference runner exited without completing item"
	if waitErr != nil {
		fallbackErr = "inference runner failed: " + waitErr.Error()
		if stderrMsg != "" {
			fallbackErr += ": " + stderrMsg
		}
	}
	if job.cancelled {
		fallbackErr = "cancelled"
	}
	job.markRemainingFailedLocked(fallbackErr)
	var finalStatus, finalErr string
	switch {
	case job.cancelled:
		finalStatus = exportStatusCancelled
	case waitErr != nil:
		finalStatus = exportStatusFailed
		finalErr = fallbackErr
	case job.completed == 0 && job.failed > 0:
		finalStatus = exportStatusFailed
		if stderrMsg != "" {
			finalErr = stderrMsg
		} else {
			finalErr = "all inference items failed"
		}
	default:
		finalStatus = exportStatusCompleted
	}
	rec := job.toRecordWithTerminalLocked(finalStatus, finalErr, now)
	job.mu.Unlock()

	if s.idx != nil {
		_ = s.idx.SaveInferenceJob(context.Background(), rec)
	}
	s.cleanupInferenceStaging(job)
	s.recordInferenceEvent(job.task, job.id, finalStatus)

	job.mu.Lock()
	job.status = finalStatus
	job.errMsg = finalErr
	job.finishedAt = now
	job.broadcastLocked("done", true)
	job.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Handlers

func (s *Server) handleCreateDepthJob(w http.ResponseWriter, r *http.Request) {
	s.handleCreateInferenceJob(w, r, inferenceTaskDepth)
}

func (s *Server) handleCreateDenoiseJob(w http.ResponseWriter, r *http.Request) {
	s.handleCreateInferenceJob(w, r, inferenceTaskDenoise)
}

func (s *Server) handleCreateInferenceJob(w http.ResponseWriter, r *http.Request, task string) {
	opts := s.storageOpts()
	cmd, probe := s.resolveInferenceProbe(opts)
	if len(cmd) == 0 || strings.TrimSpace(cmd[0]) == "" {
		writeAPIError(w, http.StatusConflict, "inference-cli-unconfigured", "Server-side inference is not configured on this server.")
		return
	}
	if !probe.ok {
		writeAPIError(w, http.StatusConflict, "probe-failed", "Inference runner probe failed: "+probe.errMsg)
		return
	}
	taskProbe := configuredTask(task, probe.tasks[task], opts.Models)
	if !taskProbe.Available {
		msg := fmt.Sprintf("Inference task %q is not available on this server", task)
		if taskProbe.Message != "" {
			msg += ": " + taskProbe.Message
		} else if taskProbe.Reason != "" {
			msg += " (" + taskProbe.Reason + ")"
		}
		code := taskProbe.Reason
		if code == "" {
			code = "task-unavailable"
		}
		writeAPIError(w, http.StatusConflict, code, msg)
		return
	}

	var req struct {
		AssetID string              `json:"assetId,omitempty"`
		Assets  []exportAssetReq    `json:"assets,omitempty"`
		Options inferenceOptionsReq `json:"options,omitempty"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOpsBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid inference job payload")
		return
	}

	assetIDs := make([]string, 0, len(req.Assets)+1)
	if id := strings.TrimSpace(req.AssetID); id != "" {
		assetIDs = append(assetIDs, id)
	}
	for _, a := range req.Assets {
		if id := strings.TrimSpace(a.ID); id != "" {
			assetIDs = append(assetIDs, id)
		} else {
			writeError(w, http.StatusBadRequest, "assets[].id is required")
			return
		}
	}
	if len(assetIDs) == 0 || len(assetIDs) > maxInferenceBatch {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("must specify 1 to %d assets", maxInferenceBatch))
		return
	}

	format := normalizeTaskFormat(req.Options.Format)
	if format == "" {
		format = taskProbe.DefaultFormat
	}
	formatAllowed := false
	for _, f := range taskProbe.OutputFormats {
		if f == format {
			formatAllowed = true
			break
		}
	}
	if !formatAllowed {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported %s format %q (supported: %s)", task, format, strings.Join(taskProbe.OutputFormats, ", ")))
		return
	}

	model := strings.TrimSpace(req.Options.Model)
	if model == "" {
		model = taskProbe.DefaultModel
	}
	if len(taskProbe.Models) > 0 && model != "" {
		modelAllowed := false
		for _, m := range taskProbe.Models {
			if m == model {
				modelAllowed = true
				break
			}
		}
		if !modelAllowed {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported %s model %q (supported: %s)", task, model, strings.Join(taskProbe.Models, ", ")))
			return
		}
	}
	if req.Options.MaxEdge < 0 {
		writeError(w, http.StatusBadRequest, "maxEdge must be positive")
		return
	}
	if task == inferenceTaskDenoise && req.Options.MaxEdge > 0 {
		writeAPIError(w, http.StatusUnprocessableEntity, "denoise-requires-full-size", "denoise must run at full source resolution; maxEdge is not permitted")
		return
	}
	if req.Options.Strength != nil {
		v := *req.Options.Strength
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
			writeError(w, http.StatusBadRequest, "strength must be between 0 and 100")
			return
		}
	}

	libSidecarRoot, err := s.librarySidecarRoot()
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "inference-storage-unavailable", err.Error())
		return
	}

	ctx := r.Context()
	resolved := make([]*index.Asset, 0, len(assetIDs))
	for _, id := range assetIDs {
		a, err := s.idx.GetAsset(ctx, id)
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("asset %q not found", id))
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resolved = append(resolved, a)
	}

	jobID := randomToken("inf_", 12)
	stagingRel := filepath.Join(filepath.FromSlash(inferenceStagingRelBase), jobID)
	stagingDir := filepath.Join(libSidecarRoot, stagingRel)
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, "create inference staging directory: "+err.Error())
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			removeInferenceStagingDir(libSidecarRoot, stagingRel, stagingDir)
		}
	}()

	artifactKey := task + "." + format
	if task == inferenceTaskDenoise {
		artifactKey = "denoised." + format
	}

	manifestAssets := make([]inferenceManifestAsset, 0, len(resolved))
	itemStatuses := make([]inferenceItemStatus, 0, len(resolved))
	runtimeItems := make([]inferenceItemRuntime, 0, len(resolved))
	for i, a := range resolved {
		liveRev, liveHash, _, rErr := liveSourceRevisionAndHash(a)
		if rErr != nil {
			writeError(w, http.StatusNotFound, fmt.Sprintf("source file missing for asset %q", a.ID))
			return
		}
		srcW, srcH := liveSourceDimensions(a)
		if task == inferenceTaskDenoise && (srcW <= 0 || srcH <= 0) {
			writeAPIError(w, http.StatusUnprocessableEntity, "denoised-dimension-mismatch", fmt.Sprintf("cannot verify full-size denoise for asset %q because source dimensions are unknown", a.ID))
			return
		}
		stagedPath := filepath.Join(stagingDir, fmt.Sprintf("item-%d.%s", i, artifactKey))
		manifestAssets = append(manifestAssets, inferenceManifestAsset{
			Index:          i,
			ID:             a.ID,
			InputPath:      a.AbsPath,
			OutputPath:     stagedPath,
			ArtifactKey:    artifactKey,
			SourceRevision: liveRev,
			SourceWidth:    srcW,
			SourceHeight:   srcH,
		})
		itemStatuses = append(itemStatuses, inferenceItemStatus{
			Index:       i,
			ID:          a.ID,
			AssetID:     a.ID,
			Status:      exportItemQueued,
			ArtifactKey: artifactKey,
			Megapixels:  itemMegapixels(srcW, srcH, req.Options.MaxEdge),
		})
		runtimeItems = append(runtimeItems, inferenceItemRuntime{
			folderRoot:        a.FolderRoot,
			sidecarRoot:       a.SidecarRoot,
			relPath:           a.RelPath,
			stagedPath:        stagedPath,
			sourceRevision:    liveRev,
			sourceContentHash: liveHash,
			sourceWidth:       srcW,
			sourceHeight:      srcH,
		})
	}

	manifestOpts := inferenceManifestOptions{
		Model:    model,
		Format:   format,
		MaxEdge:  req.Options.MaxEdge,
		Strength: req.Options.Strength,
	}
	manifest := inferenceManifest{
		Version:    1,
		JobID:      jobID,
		Task:       task,
		StagingDir: stagingDir,
		Assets:     manifestAssets,
		Options:    manifestOpts,
	}
	manifestRaw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "encode inference manifest: "+err.Error())
		return
	}
	manifestPath := filepath.Join(stagingDir, ".manifest.json")
	if err := os.WriteFile(manifestPath, manifestRaw, 0o600); err != nil {
		writeError(w, http.StatusInternalServerError, "write inference manifest: "+err.Error())
		return
	}

	job := &inferenceJob{
		id:                 jobID,
		task:               task,
		status:             exportStatusQueued,
		total:              len(itemStatuses),
		options:            manifestOpts,
		createdAt:          time.Now(),
		stagingSidecarRoot: libSidecarRoot,
		stagingRel:         stagingRel,
		stagingDir:         stagingDir,
		manifestPath:       manifestPath,
		items:              itemStatuses,
		runtimeItems:       runtimeItems,
		subs:               map[chan exportEvent]struct{}{},
	}
	s.inference.addJob(job)
	s.persistInferenceJob(job)
	handedOff = true
	go s.runInferenceJob(job, append([]string(nil), cmd...))

	writeJSON(w, http.StatusAccepted, map[string]any{
		"jobId":  job.id,
		"task":   job.task,
		"status": exportStatusQueued,
		"total":  job.total,
	})
}

func (s *Server) handleListInferenceJobs(w http.ResponseWriter, r *http.Request) {
	task := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("task")))
	if task != "" && task != inferenceTaskDepth && task != inferenceTaskDenoise {
		writeError(w, http.StatusBadRequest, `task must be "depth" or "denoise"`)
		return
	}
	assetID := strings.TrimSpace(r.URL.Query().Get("assetId"))
	if assetID == "" {
		jobs := s.inference.listJobs(task)
		for i := range jobs {
			s.populateInferenceURLs(r, &jobs[i])
		}
		writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
		return
	}
	recs, err := s.idx.ListInferenceJobs(r.Context(), task, assetID, maxInferenceJobsKept)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]inferenceJobStatus, 0, len(recs))
	for _, rec := range recs {
		var snap inferenceJobStatus
		if live := s.inference.getJob(rec.JobID); live != nil {
			live.mu.Lock()
			snap = live.snapshotLocked(true)
			live.mu.Unlock()
		} else {
			restored := inferenceJobFromRecord(rec)
			snap = restored.snapshotLocked(true)
		}
		s.populateInferenceURLs(r, &snap)
		out = append(out, snap)
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}

func (s *Server) handleGetInferenceJob(w http.ResponseWriter, r *http.Request) {
	job := s.getOrLoadInferenceJob(r.Context(), r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "inference job not found")
		return
	}
	job.mu.Lock()
	snap := job.snapshotLocked(true)
	job.mu.Unlock()
	s.populateInferenceURLs(r, &snap)
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleDeleteInferenceJob(w http.ResponseWriter, r *http.Request) {
	job := s.getOrLoadInferenceJob(r.Context(), r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "inference job not found")
		return
	}
	job.cancel()
	job.mu.Lock()
	snap := job.snapshotLocked(true)
	if job.cancelled && !job.terminal() {
		snap.Status = exportStatusCancelled
	}
	job.mu.Unlock()
	s.populateInferenceURLs(r, &snap)
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleInferenceJobEvents(w http.ResponseWriter, r *http.Request) {
	job := s.getOrLoadInferenceJob(r.Context(), r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "inference job not found")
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
		snap := job.snapshotLocked(true)
		job.mu.Unlock()
		s.populateInferenceURLs(r, &snap)
		raw, _ := json.Marshal(snap)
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

func (s *Server) handleGetInferenceItemResult(w http.ResponseWriter, r *http.Request) {
	job := s.getOrLoadInferenceJob(r.Context(), r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "inference job not found")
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
		writeError(w, http.StatusNotFound, "inference item not found")
		return
	}
	item := job.items[idxVal]
	job.mu.Unlock()

	if item.Status != exportItemDone || item.ArtifactKey == "" {
		writeError(w, http.StatusNotFound, "inference item result is not ready")
		return
	}
	assetID := item.AssetID
	if assetID == "" {
		assetID = item.ID
	}
	asset, err := s.idx.GetAsset(r.Context(), assetID)
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	liveRev, srcInfo, err := liveSourceRevision(asset)
	if err != nil {
		writeError(w, http.StatusNotFound, "source file missing")
		return
	}

	f, meta, err := s.idx.Sidecars().OpenPhotoArtifactWithOptions(asset.FolderRoot, asset.SidecarRoot, asset.RelPath, item.ArtifactKey, liveSourceReadOptions(asset, liveRev, srcInfo))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "inference output artifact missing")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = f.Close() }()

	serveOpenedPhotoArtifact(w, r, f, meta, liveRev)
}
