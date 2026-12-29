package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/thebigsasha/cloudedits/internal/index"
)

func (s *Server) handleCreateCombine(w http.ResponseWriter, r *http.Request) {
	opts := s.storageOpts()
	cmd, probe := s.resolveCombineProbe(opts)
	if !probe.ok {
		reason := probe.reason
		if reason == "" {
			reason = "combine-unavailable"
		}
		writeAPIError(w, http.StatusConflict, reason, probe.errMsg)
		return
	}

	var req combineRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	op := strings.ToLower(strings.TrimSpace(req.Op))
	if !slices.Contains(probe.result.Ops, op) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported combine op %q (supported: %s)", req.Op, strings.Join(probe.result.Ops, ", ")))
		return
	}
	maxFrames := probe.result.MaxFrames
	if maxFrames < 2 {
		maxFrames = defaultMaxCombineFrames
	}
	if len(req.AssetIDs) < 2 {
		writeError(w, http.StatusBadRequest, "combine requires at least 2 assetIds")
		return
	}
	if len(req.AssetIDs) > maxFrames {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("combine accepts at most %d assetIds", maxFrames))
		return
	}

	ctx := r.Context()
	inputs := make([]combineManifestInput, 0, len(req.AssetIDs))
	for i, rawID := range req.AssetIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("assetIds[%d] is required", i))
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
		inputs = append(inputs, combineManifestInput{
			Index:     i,
			ID:        a.ID,
			Name:      a.Name,
			InputPath: a.AbsPath,
		})
	}

	baseDir := s.resolveExportBaseDir()
	if baseDir == "" {
		writeAPIError(w, http.StatusServiceUnavailable, "combine-dir-unavailable", "no working directory is available for combine jobs")
		return
	}

	jobID := randomToken("cmb_", 12)
	jobDir := filepath.Join(baseDir, ".combine", jobID)
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, "create combine staging directory: "+err.Error())
		return
	}

	outName := sanitizeCombineFilename(req.Options.OutputName, inputs[0].Name, op, "")
	outPath := filepath.Join(jobDir, outName)
	var depthName, depthPath string
	if op == "focus-stack" && req.Options.IncludeDepthMap {
		depthName = sanitizeCombineFilename("", strings.TrimSuffix(outName, filepath.Ext(outName)), "depth", "")
		depthPath = filepath.Join(jobDir, depthName)
	}

	manifest := combineManifest{
		Version:         1,
		JobID:           jobID,
		Op:              op,
		Inputs:          inputs,
		OutputPath:      outPath,
		DepthOutputPath: depthPath,
		Options:         req.Options,
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		_ = os.RemoveAll(jobDir)
		writeError(w, http.StatusInternalServerError, "encode combine manifest: "+err.Error())
		return
	}
	manifestPath := filepath.Join(jobDir, "manifest.json")
	if err := os.WriteFile(manifestPath, manifestBytes, 0o600); err != nil {
		_ = os.RemoveAll(jobDir)
		writeError(w, http.StatusInternalServerError, "write combine manifest: "+err.Error())
		return
	}

	aligned := true
	if req.Options.Align != nil {
		aligned = *req.Options.Align
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	job := &combineJob{
		status: combineJobStatus{
			JobID:           jobID,
			Op:              op,
			Status:          combineStatusQueued,
			Total:           len(inputs),
			OutputName:      outName,
			DepthOutputName: depthName,
			Aligned:         aligned,
			ReferenceIndex:  req.Options.ReferenceIndex,
		},
		jobDir:          jobDir,
		outputPath:      outPath,
		depthOutputPath: depthPath,
		persistToLib:    req.Options.PersistToLib,
		startedAt:       time.Now(),
		cancel:          cancel,
		subs:            map[chan combineEvent]struct{}{},
	}
	s.combine.addJob(job)
	go s.runCombineJob(jobCtx, job, append([]string(nil), cmd...), manifestPath)

	writeJSON(w, http.StatusAccepted, map[string]any{
		"jobId":  jobID,
		"status": combineStatusQueued,
		"total":  len(inputs),
	})
}

func (s *Server) runCombineJob(ctx context.Context, job *combineJob, cmd []string, manifestPath string) {
	defer func() {
		if job.cancel != nil {
			job.cancel()
		}
	}()
	select {
	case s.combine.sem <- struct{}{}:
		defer func() { <-s.combine.sem }()
	case <-ctx.Done():
		job.mu.Lock()
		if !job.terminal() {
			job.status.Status = combineStatusCancelled
			job.status.ElapsedMs = time.Since(job.startedAt).Milliseconds()
			job.broadcastLocked("done")
		}
		job.mu.Unlock()
		return
	}

	job.mu.Lock()
	if job.terminal() {
		job.mu.Unlock()
		return
	}
	job.status.Status = combineStatusRunning
	job.status.Stage = "running"
	job.broadcastLocked("progress")
	job.mu.Unlock()

	args := append(append([]string(nil), cmd[1:]...), "--combine", manifestPath)
	c := exec.CommandContext(ctx, cmd[0], args...)
	c.WaitDelay = 2 * time.Second
	stdout, err := c.StdoutPipe()
	if err != nil {
		s.failCombineJob(job, "prepare combine runner stdout: "+err.Error())
		return
	}
	stderr := &tailBuffer{max: combineStderrCapBytes}
	c.Stderr = stderr

	if err := c.Start(); err != nil {
		s.failCombineJob(job, "start combine runner: "+err.Error())
		return
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg combineRunnerLine
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		job.mu.Lock()
		if !job.terminal() {
			applyCombineRunnerLine(&job.status, msg)
			job.broadcastLocked("progress")
		}
		job.mu.Unlock()
	}

	waitErr := c.Wait()
	if ctx.Err() != nil {
		job.mu.Lock()
		if !job.terminal() {
			job.status.Status = combineStatusCancelled
			job.status.ElapsedMs = time.Since(job.startedAt).Milliseconds()
			job.broadcastLocked("done")
		}
		job.mu.Unlock()
		return
	}
	if waitErr != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			s.failCombineJob(job, fmt.Sprintf("combine runner failed: %v (%s)", waitErr, detail))
		} else {
			s.failCombineJob(job, fmt.Sprintf("combine runner failed: %v", waitErr))
		}
		return
	}
	if err := validateExrFile(job.outputPath); err != nil {
		s.failCombineJob(job, "invalid combine output EXR: "+err.Error())
		return
	}

	var persistedAsset *index.Asset
	var persistedDepth *index.Asset
	if job.persistToLib {
		job.mu.Lock()
		job.status.Stage = "persist"
		job.status.Message = "Saving result to library…"
		job.broadcastLocked("progress")
		job.mu.Unlock()

		var pErr error
		persistedAsset, pErr = s.persistCombineFile(ctx, job.outputPath, job.status.OutputName)
		if pErr != nil {
			s.failCombineJob(job, "persist combine result to library: "+pErr.Error())
			return
		}
		if job.depthOutputPath != "" {
			if err := validateExrFile(job.depthOutputPath); err == nil {
				persistedDepth, _ = s.persistCombineFile(ctx, job.depthOutputPath, job.status.DepthOutputName)
			}
		}
	}

	job.mu.Lock()
	if !job.terminal() {
		job.status.Status = combineStatusCompleted
		job.status.Done = job.status.Total
		job.status.Stage = "done"
		job.status.ElapsedMs = time.Since(job.startedAt).Milliseconds()
		if persistedAsset != nil {
			job.status.Persisted = true
			job.status.AssetID = persistedAsset.ID
			job.status.RelPath = persistedAsset.RelPath
		}
		if persistedDepth != nil {
			job.status.DepthAssetID = persistedDepth.ID
		}
		job.broadcastLocked("done")
	}
	job.mu.Unlock()
}

func applyCombineRunnerLine(st *combineJobStatus, msg combineRunnerLine) {
	if msg.Stage != "" {
		st.Stage = msg.Stage
	}
	if msg.Message != "" {
		st.Message = msg.Message
	}
	if msg.Done != nil {
		st.Done = *msg.Done
	}
	if msg.Total != nil && *msg.Total > 0 {
		st.Total = *msg.Total
	}
	if msg.Aligned != nil {
		st.Aligned = *msg.Aligned
	}
	if msg.ReferenceIndex != nil {
		st.ReferenceIndex = *msg.ReferenceIndex
	}
	if len(msg.Shifts) > 0 {
		st.Shifts = msg.Shifts
	}
	if len(msg.EvOffsets) > 0 {
		st.EvOffsets = msg.EvOffsets
	}
	if msg.Stats != nil {
		st.Stats = msg.Stats
	}
}

func (s *Server) failCombineJob(job *combineJob, msg string) {
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.terminal() {
		return
	}
	job.status.Status = combineStatusFailed
	job.status.Error = msg
	job.status.ElapsedMs = time.Since(job.startedAt).Milliseconds()
	job.broadcastLocked("done")
}

func validateExrFile(absPath string) error {
	f, err := os.Open(absPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	var hdr [4]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return err
	}
	if !bytes.Equal(hdr[:], exrMagicBytes) {
		return errors.New("output does not start with OpenEXR magic header")
	}
	return nil
}

// persistCombineFile atomically copies a completed combine EXR into the
// configured library import folder with a collision-free name (never
// overwriting any existing file) and indexes it immediately in SQLite.
func (s *Server) persistCombineFile(ctx context.Context, srcPath, preferredName string) (*index.Asset, error) {
	target, ierr := s.resolveImportTarget("remote")
	if ierr != nil {
		return nil, errors.New(ierr.msg)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = src.Close() }()

	root, err := os.OpenRoot(target.absDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	ext := filepath.Ext(preferredName)
	if ext == "" {
		ext = ".exr"
	}
	stem := strings.TrimSuffix(preferredName, ext)

	var chosenName string
	var dst *os.File
	for attempt := 0; attempt < 200; attempt++ {
		candidate := preferredName
		if attempt > 0 {
			candidate = fmt.Sprintf("%s_%d%s", stem, attempt+1, ext)
		}
		f, openErr := root.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if openErr == nil {
			chosenName = candidate
			dst = f
			break
		}
		if !errors.Is(openErr, os.ErrExist) {
			return nil, openErr
		}
	}
	if dst == nil {
		return nil, errors.New("could not allocate unique filename in import directory")
	}

	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = root.Remove(chosenName)
		return nil, err
	}
	if fsyncEnabled() {
		if err := dst.Sync(); err != nil {
			_ = dst.Close()
			_ = root.Remove(chosenName)
			return nil, err
		}
	}
	if err := dst.Close(); err != nil {
		_ = root.Remove(chosenName)
		return nil, err
	}
	if fsyncEnabled() {
		syncDir(target.absDir)
	}

	relPosix := chosenName
	if target.relDir != "" && target.relDir != "." {
		relPosix = path.Join(filepath.ToSlash(target.relDir), chosenName)
	}
	return s.idx.IndexFile(ctx, target.folder.ID, relPosix)
}

func (s *Server) handleGetCombine(w http.ResponseWriter, r *http.Request) {
	job := s.combine.getJob(r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "combine job not found")
		return
	}
	job.mu.Lock()
	snap := job.snapshotLocked()
	job.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleDeleteCombine(w http.ResponseWriter, r *http.Request) {
	job := s.combine.getJob(r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "combine job not found")
		return
	}
	job.mu.Lock()
	if !job.terminal() {
		job.status.Status = combineStatusCancelled
		job.status.ElapsedMs = time.Since(job.startedAt).Milliseconds()
		job.broadcastLocked("done")
		if job.cancel != nil {
			job.cancel()
		}
	}
	snap := job.snapshotLocked()
	job.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleCombineEvents(w http.ResponseWriter, r *http.Request) {
	job := s.combine.getJob(r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "combine job not found")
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

	ch := make(chan combineEvent, 16)
	job.mu.Lock()
	if job.terminal() {
		raw, _ := json.Marshal(job.snapshotLocked())
		job.mu.Unlock()
		_, _ = fmt.Fprintf(w, "event: done\ndata: %s\n\n", raw)
		flusher.Flush()
		return
	}
	initRaw, _ := json.Marshal(job.snapshotLocked())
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

func (s *Server) handleGetCombineResult(w http.ResponseWriter, r *http.Request) {
	s.serveCombineOutput(w, r, false)
}

func (s *Server) handleGetCombineDepth(w http.ResponseWriter, r *http.Request) {
	s.serveCombineOutput(w, r, true)
}

func (s *Server) serveCombineOutput(w http.ResponseWriter, r *http.Request, depth bool) {
	job := s.combine.getJob(r.PathValue("jobId"))
	if job == nil {
		writeError(w, http.StatusNotFound, "combine job not found")
		return
	}
	job.mu.Lock()
	ready := job.status.Status == combineStatusCompleted
	targetPath := job.outputPath
	downloadName := job.status.OutputName
	if depth {
		targetPath = job.depthOutputPath
		downloadName = job.status.DepthOutputName
	}
	job.mu.Unlock()

	if !ready || targetPath == "" || downloadName == "" {
		writeError(w, http.StatusNotFound, "combine output not available")
		return
	}
	f, err := os.Open(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "combine output file missing")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "combine output file unavailable")
		return
	}
	w.Header().Set("Content-Type", "image/x-exr")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, filepath.Base(downloadName)))
	http.ServeContent(w, r, filepath.Base(downloadName), info.ModTime(), f)
}
