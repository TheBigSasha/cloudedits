package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxCombineFrames = 32
	maxCombineJobsKept      = 50
	combineProbeTimeout     = 10 * time.Second
	combineStderrCapBytes   = 4096

	combineStatusQueued    = "queued"
	combineStatusRunning   = "running"
	combineStatusCompleted = "completed"
	combineStatusFailed    = "failed"
	combineStatusCancelled = "cancelled"
)

var allowedCombineOps = []string{"mean", "median", "hdr-merge", "focus-stack", "panorama"}
var exrMagicBytes = []byte{0x76, 0x2f, 0x31, 0x01}

type combineProbeResult struct {
	Available bool     `json:"available"`
	Ops       []string `json:"ops"`
	MaxFrames int      `json:"maxFrames,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}

type combineProbeState struct {
	probed bool
	ok     bool
	errMsg string
	reason string
	cmd    []string
	result combineProbeResult
}

type combineOptionsReq struct {
	Align           *bool     `json:"align,omitempty"`
	MaxShift        int       `json:"maxShift,omitempty"`
	ReferenceIndex  int       `json:"referenceIndex,omitempty"`
	MeanMode        string    `json:"meanMode,omitempty"`
	Kappa           float64   `json:"kappa,omitempty"`
	MedianMode      string    `json:"medianMode,omitempty"`
	Trim            float64   `json:"trim,omitempty"`
	EvOffsets       []float64 `json:"evOffsets,omitempty"`
	SatStart        float64   `json:"satStart,omitempty"`
	SatEnd          float64   `json:"satEnd,omitempty"`
	SharpnessPower  float64   `json:"sharpnessPower,omitempty"`
	Tau             float64   `json:"tau,omitempty"`
	Depth           string    `json:"depth,omitempty"`
	IncludeDepthMap bool      `json:"includeDepthMap,omitempty"`
	OutputName      string    `json:"outputName,omitempty"`
	PersistToLib    bool      `json:"persistToLibrary,omitempty"`
}

type combineRequest struct {
	Op       string            `json:"op"`
	AssetIDs []string          `json:"assetIds"`
	Options  combineOptionsReq `json:"options"`
}

type combineShift struct {
	DX         float64 `json:"dx"`
	DY         float64 `json:"dy"`
	Score      float64 `json:"score,omitempty"`
	Confidence float64 `json:"confidence,omitempty"`
}

type combineStats struct {
	Width          int        `json:"width"`
	Height         int        `json:"height"`
	FrameCount     int        `json:"frameCount"`
	MinRgb         [3]float64 `json:"minRgb,omitempty"`
	MaxRgb         [3]float64 `json:"maxRgb,omitempty"`
	PeakLinear     float64    `json:"peakLinear,omitempty"`
	HasNegativeAp1 bool       `json:"hasNegativeAp1,omitempty"`
	HasHdrAboveOne bool       `json:"hasHdrAboveOne,omitempty"`
}

type combineJobStatus struct {
	JobID           string         `json:"jobId"`
	Op              string         `json:"op"`
	Status          string         `json:"status"`
	Total           int            `json:"total"`
	Done            int            `json:"done,omitempty"`
	Stage           string         `json:"stage,omitempty"`
	Message         string         `json:"message,omitempty"`
	OutputName      string         `json:"outputName,omitempty"`
	DepthOutputName string         `json:"depthOutputName,omitempty"`
	AssetID         string         `json:"assetId,omitempty"`
	RelPath         string         `json:"relPath,omitempty"`
	DepthAssetID    string         `json:"depthAssetId,omitempty"`
	Persisted       bool           `json:"persisted,omitempty"`
	Aligned         bool           `json:"aligned,omitempty"`
	ReferenceIndex  int            `json:"referenceIndex,omitempty"`
	Shifts          []combineShift `json:"shifts,omitempty"`
	EvOffsets       []float64      `json:"evOffsets,omitempty"`
	Stats           *combineStats  `json:"stats,omitempty"`
	ElapsedMs       int64          `json:"elapsedMs,omitempty"`
	Error           string         `json:"error,omitempty"`
}

type combineManifestInput struct {
	Index     int    `json:"index"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	InputPath string `json:"inputPath"`
}

type combineManifest struct {
	Version         int                    `json:"version"`
	JobID           string                 `json:"jobId"`
	Op              string                 `json:"op"`
	Inputs          []combineManifestInput `json:"inputs"`
	OutputPath      string                 `json:"outputPath"`
	DepthOutputPath string                 `json:"depthOutputPath,omitempty"`
	Options         combineOptionsReq      `json:"options"`
}

type combineRunnerLine struct {
	Event          string         `json:"event,omitempty"`
	Stage          string         `json:"stage,omitempty"`
	Done           *int           `json:"done,omitempty"`
	Total          *int           `json:"total,omitempty"`
	Message        string         `json:"message,omitempty"`
	Aligned        *bool          `json:"aligned,omitempty"`
	ReferenceIndex *int           `json:"referenceIndex,omitempty"`
	Shifts         []combineShift `json:"shifts,omitempty"`
	EvOffsets      []float64      `json:"evOffsets,omitempty"`
	Stats          *combineStats  `json:"stats,omitempty"`
	Error          string         `json:"error,omitempty"`
}

type combineEvent struct {
	name string
	data []byte
}

type combineJob struct {
	mu              sync.Mutex
	status          combineJobStatus
	jobDir          string
	outputPath      string
	depthOutputPath string
	persistToLib    bool
	startedAt       time.Time
	cancel          context.CancelFunc
	subs            map[chan combineEvent]struct{}
}

func (j *combineJob) terminal() bool {
	s := j.status.Status
	return s == combineStatusCompleted || s == combineStatusFailed || s == combineStatusCancelled
}

func (j *combineJob) snapshotLocked() combineJobStatus {
	cp := j.status
	if j.status.Shifts != nil {
		cp.Shifts = append([]combineShift(nil), j.status.Shifts...)
	}
	if j.status.EvOffsets != nil {
		cp.EvOffsets = append([]float64(nil), j.status.EvOffsets...)
	}
	if j.status.Stats != nil {
		st := *j.status.Stats
		cp.Stats = &st
	}
	return cp
}

func (j *combineJob) broadcastLocked(eventName string) {
	if len(j.subs) == 0 {
		return
	}
	raw, err := json.Marshal(j.snapshotLocked())
	if err != nil {
		return
	}
	ev := combineEvent{name: eventName, data: raw}
	for ch := range j.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

type combineManager struct {
	mu        sync.Mutex
	probe     combineProbeState
	jobs      map[string]*combineJob
	order     []string
	sem       chan struct{}
	removeDir func(string) error
}

func newCombineManager() *combineManager {
	return &combineManager{
		jobs:      map[string]*combineJob{},
		sem:       make(chan struct{}, 1),
		removeDir: os.RemoveAll,
	}
}

func (m *combineManager) reprobe(cmd []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.probe = combineProbeState{cmd: append([]string(nil), cmd...)}
}

func (m *combineManager) getProbe(cmd []string) combineProbeState {
	m.mu.Lock()
	if m.probe.probed && equalArgv(m.probe.cmd, cmd) {
		st := m.probe
		m.mu.Unlock()
		return st
	}
	m.mu.Unlock()

	st := runCombineProbe(cmd)
	m.mu.Lock()
	m.probe = st
	m.mu.Unlock()
	return st
}

func parseCombineProbe(res combineProbeResult, cmd []string) combineProbeState {
	st := combineProbeState{probed: true, cmd: append([]string(nil), cmd...)}
	ops := make([]string, 0, len(res.Ops))
	seen := map[string]bool{}
	for _, op := range res.Ops {
		op = strings.ToLower(strings.TrimSpace(op))
		if slices.Contains(allowedCombineOps, op) && !seen[op] {
			seen[op] = true
			ops = append(ops, op)
		}
	}
	if !res.Available || len(ops) == 0 {
		st.reason = strings.TrimSpace(res.Reason)
		if st.reason == "" {
			st.reason = "combine-unsupported"
		}
		st.errMsg = "combine runner reported no supported operations"
		return st
	}
	maxFrames := res.MaxFrames
	if maxFrames < 2 {
		maxFrames = defaultMaxCombineFrames
	}
	st.ok = true
	st.result = combineProbeResult{Available: true, Ops: ops, MaxFrames: maxFrames}
	return st
}

func runCombineProbe(cmd []string) combineProbeState {
	st := combineProbeState{probed: true, cmd: append([]string(nil), cmd...)}
	if len(cmd) == 0 || strings.TrimSpace(cmd[0]) == "" {
		st.reason = "combine-command-unconfigured"
		st.errMsg = "combine command not configured"
		return st
	}
	ctx, cancel := context.WithTimeout(context.Background(), combineProbeTimeout)
	defer cancel()

	args := append(append([]string(nil), cmd[1:]...), "--probe")
	c := exec.CommandContext(ctx, cmd[0], args...)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		st.reason = "combine-probe-failed"
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			st.errMsg = fmt.Sprintf("probe failed: %v (%s)", err, detail)
		} else {
			st.errMsg = fmt.Sprintf("probe failed: %v", err)
		}
		return st
	}
	var wrapper struct {
		Available bool                `json:"available"`
		Ops       []string            `json:"ops"`
		MaxFrames int                 `json:"maxFrames,omitempty"`
		Reason    string              `json:"reason,omitempty"`
		Combine   *combineProbeResult `json:"combine,omitempty"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &wrapper); err != nil {
		st.reason = "combine-probe-invalid"
		st.errMsg = fmt.Sprintf("probe returned invalid JSON: %v", err)
		return st
	}
	if wrapper.Combine != nil {
		return parseCombineProbe(*wrapper.Combine, cmd)
	}
	return parseCombineProbe(combineProbeResult{
		Available: wrapper.Available,
		Ops:       wrapper.Ops,
		MaxFrames: wrapper.MaxFrames,
		Reason:    wrapper.Reason,
	}, cmd)
}

func (m *combineManager) addJob(j *combineJob) {
	var evictedDirs []string
	m.mu.Lock()
	m.jobs[j.status.JobID] = j
	m.order = append(m.order, j.status.JobID)
	for len(m.order) > maxCombineJobsKept {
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
			dir := old.jobDir
			old.mu.Unlock()
			if term {
				delete(m.jobs, id)
				m.order = append(m.order[:i], m.order[i+1:]...)
				if dir != "" {
					evictedDirs = append(evictedDirs, dir)
				}
				evicted = true
				break
			}
		}
		if !evicted {
			break
		}
	}
	removeFn := m.removeDir
	m.mu.Unlock()

	if removeFn == nil {
		removeFn = os.RemoveAll
	}
	for _, dir := range evictedDirs {
		_ = removeFn(dir)
	}
}

func (m *combineManager) getJob(id string) *combineJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jobs[id]
}

// ActiveCombineCount reports the number of queued or running combine jobs.
func (s *Server) ActiveCombineCount() int {
	s.combine.mu.Lock()
	jobs := make([]*combineJob, 0, len(s.combine.jobs))
	for _, j := range s.combine.jobs {
		jobs = append(jobs, j)
	}
	s.combine.mu.Unlock()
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

func (s *Server) resolveCombineProbe(opts StorageOptions) ([]string, combineProbeState) {
	if len(opts.CombineCommand) > 0 && strings.TrimSpace(opts.CombineCommand[0]) != "" {
		return opts.CombineCommand, s.combine.getProbe(opts.CombineCommand)
	}
	if len(opts.ExportCommand) > 0 && strings.TrimSpace(opts.ExportCommand[0]) != "" {
		expProbe := s.exports.getProbe(opts.ExportCommand)
		if expProbe.ok && expProbe.result.Combine != nil {
			return opts.ExportCommand, parseCombineProbe(*expProbe.result.Combine, opts.ExportCommand)
		}
	}
	return nil, combineProbeState{probed: true, reason: "combine-command-unconfigured", errMsg: "combine command not configured"}
}

func (s *Server) combineCaps() map[string]any {
	opts := s.storageOpts()
	_, st := s.resolveCombineProbe(opts)
	_, importErr := s.resolveImportTarget("remote")
	persists := st.ok && importErr == nil

	out := map[string]any{
		"enabled":           st.ok,
		"ops":               []string{},
		"persistsToLibrary": persists,
		"maxFrames":         defaultMaxCombineFrames,
	}
	if st.ok {
		out["ops"] = st.result.Ops
		out["maxFrames"] = st.result.MaxFrames
		return out
	}
	if st.reason != "" {
		out["reason"] = st.reason
	} else {
		out["reason"] = "combine-command-unconfigured"
	}
	return out
}

func sanitizeCombineFilename(raw, fallbackStem, op, suffix string) string {
	name := strings.TrimSpace(raw)
	if name != "" {
		name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
		name = sanitizeFilenameToken(name)
	}
	if name == "" {
		stem := sanitizeFilenameToken(strings.TrimSuffix(fallbackStem, filepath.Ext(fallbackStem)))
		if stem == "" {
			stem = "stack"
		}
		name = fmt.Sprintf("%s_%s%s.exr", stem, op, suffix)
	}
	if !strings.EqualFold(filepath.Ext(name), ".exr") {
		name = strings.TrimSuffix(name, filepath.Ext(name)) + ".exr"
	}
	return name
}
