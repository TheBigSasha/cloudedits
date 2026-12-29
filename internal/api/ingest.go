package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/formats"
	"github.com/thebigsasha/cloudedits/internal/hlc"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

const (
	maxImportBatch     = 500
	maxImportItemBytes = int64(4) << 30
	importSessionIdle  = 24 * time.Hour
	ingestDevice       = "cloudedits-ingest"
	importCopyName     = "Import copy"

	// Import status values of one item.
	importPending   = "pending"
	importCommitted = "committed"
	importDuplicate = "duplicate"

	codeImportDirUnconfigured = "import-dir-unconfigured"
	codeImportDirUnavailable  = "import-dir-unavailable"
)

var (
	clientIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	sha256Pattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// StorageOptions are the write destinations the operator configured. They can
// change while the server runs (config reload); see Server.SetStorage.
type StorageOptions struct {
	// ImportDir receives uploads from POST /imports. Empty disables ingest.
	ImportDir string
	// ExportDir receives server-side batch exports. Empty means
	// <sidecar root of the first folder>/exports.
	ExportDir string
	// ExportCommand is the external renderer argv. Empty disables export.
	ExportCommand []string
	// InferenceCommand is the external depth/denoise inference runner argv.
	// Empty disables dedicated inference unless ExportCommand advertises it.
	InferenceCommand []string
	// CombineCommand is the external multi-image combine/stitch runner argv.
	// Empty disables dedicated combine unless ExportCommand advertises it.
	CombineCommand []string
	// Models stores optional local model selections/directory overrides used to
	// surface selected and installed models in GET /capabilities without
	// exposing local filesystem paths.
	Models *config.ModelsConfig
	// DataDir resolves the default <dataDir>/models directory internally.
	// Never exposed in HTTP responses.
	DataDir string
}

// SetStorage swaps the configured write destinations in. A changed export,
// inference, or combine command is probed again.
func (s *Server) SetStorage(o StorageOptions) {
	o.ExportCommand = append([]string(nil), o.ExportCommand...)
	o.InferenceCommand = append([]string(nil), o.InferenceCommand...)
	o.CombineCommand = append([]string(nil), o.CombineCommand...)
	o.Models = cloneModelsConfig(o.Models)
	s.storageMu.Lock()
	prev := s.storage
	s.storage = o
	s.storageMu.Unlock()
	if !equalArgv(prev.ExportCommand, o.ExportCommand) {
		s.exports.reprobe(o.ExportCommand)
	}
	if !equalArgv(prev.InferenceCommand, o.InferenceCommand) {
		s.inference.reprobe(o.InferenceCommand)
	}
	if !equalArgv(prev.CombineCommand, o.CombineCommand) {
		s.combine.reprobe(o.CombineCommand)
	}
}

func (s *Server) storageOpts() StorageOptions {
	s.storageMu.RLock()
	defer s.storageMu.RUnlock()
	return s.storage
}

func equalArgv(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// importTarget is where uploads land: a loaded library folder and the import
// directory's path inside it.
type importTarget struct {
	folder  config.FolderConfig
	relDir  string // POSIX, "" when the import dir is the folder itself
	absDir  string
	sidecar string
}

// ingestError is an actionable error that blocks every ingest route.
type ingestError struct {
	status int
	code   string
	msg    string
	hint   string
}

func ingestMessage(source, problem string) string {
	noun := "tethered"
	if source == "remote" {
		noun = "imported"
	}
	return "Cannot upload " + noun + " images, " + problem
}

// resolveImportTarget maps the configured import dir onto a loaded folder.
func (s *Server) resolveImportTarget(source string) (*importTarget, *ingestError) {
	dir := strings.TrimSpace(s.storageOpts().ImportDir)
	if dir == "" {
		return nil, &ingestError{
			status: http.StatusConflict,
			code:   codeImportDirUnconfigured,
			msg:    ingestMessage(source, "no import destination folder is setup on the remote server"),
			hint:   "Run `cloudedits setup --import-dir <folder>` or choose an import folder in the setup window.",
		}
	}
	unavailable := func(detail string) *ingestError {
		return &ingestError{
			status: http.StatusServiceUnavailable,
			code:   codeImportDirUnavailable,
			msg:    ingestMessage(source, "the import destination folder on the remote server is unavailable"),
			hint:   detail,
		}
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, unavailable("Check that " + dir + " exists and is mounted on the server.")
	}
	fc, rel, ok := config.FolderContaining(s.idx.Folders(), dir)
	if !ok {
		return nil, unavailable("The import folder is not part of the library; run `cloudedits setup --import-dir " + dir + "` again.")
	}
	sc, err := s.idx.SidecarRootFor(fc.ID)
	if err != nil {
		return nil, unavailable(err.Error())
	}
	return &importTarget{folder: fc, relDir: rel, absDir: filepath.Clean(dir), sidecar: sc}, nil
}

func writeIngestError(w http.ResponseWriter, e *ingestError) {
	body := map[string]string{"code": e.code, "message": e.msg}
	if e.hint != "" {
		body["hint"] = e.hint
	}
	writeJSON(w, e.status, map[string]any{"error": body})
}

func (s *Server) ingestCaps() map[string]any {
	c := map[string]any{
		"enabled":      false,
		"hash":         "sha-256",
		"pairing":      []string{"raw+jpeg"},
		"dedup":        "content-sha256",
		"maxItemBytes": maxImportItemBytes,
	}
	if _, e := s.resolveImportTarget("tether"); e != nil {
		c["reason"], c["message"] = e.code, e.msg
		return c
	}
	c["enabled"] = true
	return c
}

// ---------------------------------------------------------------------------
// Session state

type pendingRecipe struct {
	value  any
	hlc    string
	device string
}

type importItem struct {
	// uploadMu serializes uploads of one item; mu guards the fields and is
	// only held briefly, so status reads never wait for an upload.
	uploadMu    sync.Mutex
	mu          sync.Mutex
	ClientID    string
	Name        string
	Size        int64
	SHA256      string
	Status      string
	AssetID     string
	RelPath     string
	DuplicateOf string
	VariantID   string
	PairID      string
	absPath     string
	recipe      *pendingRecipe
}

type importSession struct {
	mu            sync.Mutex
	id            string
	source        string
	createdAt     time.Time
	touched       time.Time
	target        importTarget
	items         []*importItem
	byClient      map[string]*importItem
	bytesReceived int64
}

type ledgerEntry struct {
	SHA256  string `json:"sha256"`
	AssetID string `json:"assetId"`
	RelPath string `json:"relPath"`
	Size    int64  `json:"size"`
	At      string `json:"at"`
}

type ingestState struct {
	mu       sync.Mutex
	sessions map[string]*importSession
	// reserved holds the destination paths of items not yet committed, so
	// two uploads never pick the same name.
	reserved map[string]bool

	ledgerMu sync.Mutex
	ledgers  map[string]map[string]ledgerEntry // ledger path -> sha -> entry
}

func newIngestState() *ingestState {
	return &ingestState{
		sessions: map[string]*importSession{},
		reserved: map[string]bool{},
		ledgers:  map[string]map[string]ledgerEntry{},
	}
}

func randomToken(prefix string, n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// sweep drops sessions idle past importSessionIdle and frees their names.
func (st *ingestState) sweep(now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for id, sess := range st.sessions {
		sess.mu.Lock()
		idle := now.Sub(sess.touched) > importSessionIdle
		if idle {
			for _, it := range sess.items {
				it.mu.Lock()
				if it.Status == importPending {
					delete(st.reserved, it.absPath)
				}
				it.mu.Unlock()
			}
		}
		sess.mu.Unlock()
		if idle {
			delete(st.sessions, id)
		}
	}
}

func (st *ingestState) session(id string) *importSession {
	st.mu.Lock()
	defer st.mu.Unlock()
	sess := st.sessions[id]
	if sess != nil {
		sess.mu.Lock()
		sess.touched = time.Now()
		sess.mu.Unlock()
	}
	return sess
}

func (st *ingestState) release(absPath string) {
	st.mu.Lock()
	delete(st.reserved, absPath)
	st.mu.Unlock()
}

// ledgerPath is where the content-hash ledger of one import folder lives:
// inside its sidecar root, under a dot directory the scanner never indexes.
func ledgerPath(sidecarRoot string) string {
	return filepath.Join(sidecarRoot, ".ingest", "ledger.jsonl")
}

func (st *ingestState) loadLedgerLocked(p string) map[string]ledgerEntry {
	if m, ok := st.ledgers[p]; ok {
		return m
	}
	m := map[string]ledgerEntry{}
	if raw, err := os.ReadFile(p); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			var e ledgerEntry
			if strings.TrimSpace(line) == "" || json.Unmarshal([]byte(line), &e) != nil || !sha256Pattern.MatchString(e.SHA256) {
				continue
			}
			m[e.SHA256] = e
		}
	}
	st.ledgers[p] = m
	return m
}

func (st *ingestState) ledgerLookup(sidecarRoot, sha string) (ledgerEntry, bool) {
	st.ledgerMu.Lock()
	defer st.ledgerMu.Unlock()
	e, ok := st.loadLedgerLocked(ledgerPath(sidecarRoot))[sha]
	return e, ok
}

func (st *ingestState) ledgerAppend(sidecarRoot string, e ledgerEntry) error {
	st.ledgerMu.Lock()
	defer st.ledgerMu.Unlock()
	p := ledgerPath(sidecarRoot)
	m := st.loadLedgerLocked(p)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if fsyncEnabled() {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	m[e.SHA256] = e
	return nil
}

func fsyncEnabled() bool { return os.Getenv("CLOUDEDITS_FSYNC") != "0" }

// duplicateOf returns the indexed asset already holding content sha, if any.
func (s *Server) duplicateOf(ctx context.Context, t *importTarget, sha string, size int64) (*index.Asset, bool) {
	e, ok := s.ingest.ledgerLookup(t.sidecar, sha)
	if !ok {
		return nil, false
	}
	a, err := s.idx.GetAsset(ctx, e.AssetID)
	if err != nil || a == nil || a.SizeBytes != size {
		return nil, false
	}
	return a, true
}

// createVirtualCopy adds a variant to asset that starts from recipe (or the
// asset's current recipe when recipe is nil): the duplicate upload becomes a
// virtual copy instead of a second file.
func (s *Server) createVirtualCopy(ctx context.Context, a *index.Asset, variantID string, rec *pendingRecipe) error {
	value := map[string]any{"id": variantID, "name": importCopyName}
	op := sidecar.TruthOp{HLC: s.clock.Tick(), Device: ingestDevice, AssetKey: a.ID, Field: "variant"}
	if rec != nil {
		value["recipe"] = rec.value
		op.HLC, op.Device = rec.hlc, rec.device
	} else if res, err := s.idx.Sidecars().Read(a.FolderRoot, a.SidecarRoot, a.RelPath); err == nil && res.Sidecar != nil && res.Sidecar.Recipe != nil && res.Sidecar.Recipe.V != nil {
		value["recipe"] = res.Sidecar.Recipe.V
	}
	op.Value = value
	return s.applySingleOp(ctx, op)
}

func (s *Server) applySingleOp(ctx context.Context, op sidecar.TruthOp) error {
	receipts, err := s.idx.ApplyOpsBatch(ctx, []sidecar.TruthOp{op})
	if err != nil {
		return err
	}
	if _, msg, rejected := singleOpRejection(receipts); rejected {
		return errors.New(msg)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Naming

func splitExt(name string) (stem, ext string) {
	ext = filepath.Ext(name)
	return strings.TrimSuffix(name, ext), ext
}

func validImportName(name string) bool {
	if name == "" || len(name) > 255 || strings.ContainsAny(name, "/\\\x00") || filepath.Base(name) != name {
		return false
	}
	if formats.ShouldSkipName(name) {
		return false
	}
	return formats.IsSupportedFile(name)
}

// importDay is the dated subfolder an item lands in: its capture day when
// known, else today on the server's clock.
func importDay(captureTime string, now time.Time) string {
	if t, err := time.Parse(time.RFC3339, captureTime); err == nil {
		return t.Format("2006-01-02")
	}
	return now.Format("2006-01-02")
}

func defaultPairKey(name, captureTime string) string {
	stem, _ := splitExt(name)
	return strings.ToLower(stem) + "|" + captureTime
}

func pathFree(st *ingestState, abs string) bool {
	if st.reserved[abs] {
		return false
	}
	_, err := os.Lstat(abs)
	return errors.Is(err, os.ErrNotExist)
}

// reserveGroup picks one suffix that frees every member's name at once (so a
// RAW+JPEG pair keeps a common stem) and reserves the resulting paths.
// Caller holds st.mu.
func reserveGroup(st *ingestState, t *importTarget, day string, members []*importItem) error {
	dirRel := path.Join(t.relDir, day)
	if t.relDir == "" {
		dirRel = day
	}
	for n := 0; n < 10000; n++ {
		suffix := ""
		if n > 0 {
			suffix = "-" + strconv.Itoa(n)
		}
		names := make([]string, len(members))
		ok := true
		seen := map[string]bool{}
		for i, it := range members {
			stem, ext := splitExt(it.Name)
			names[i] = stem + suffix + ext
			abs := filepath.Join(t.folder.Path, filepath.FromSlash(path.Join(dirRel, names[i])))
			key := strings.ToLower(abs)
			if seen[key] || !pathFree(st, abs) {
				ok = false
				break
			}
			seen[key] = true
		}
		if !ok {
			continue
		}
		for i, it := range members {
			it.RelPath = path.Join(dirRel, names[i])
			it.absPath = filepath.Join(t.folder.Path, filepath.FromSlash(it.RelPath))
			it.AssetID = index.MakeAssetID(t.folder.ID, it.RelPath)
			st.reserved[it.absPath] = true
		}
		return nil
	}
	return errors.New("no free file name")
}

// ---------------------------------------------------------------------------
// Handlers

type importItemReq struct {
	ClientID    string `json:"clientId"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	CaptureTime string `json:"captureTime"`
	PairKey     string `json:"pairKey"`
}

func (s *Server) handleCreateImport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Source string          `json:"source"`
		Items  []importItemReq `json:"items"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOpsBodyBytes)
	decodeErr := json.NewDecoder(r.Body).Decode(&req)
	source := req.Source
	if source != "remote" {
		source = "tether"
	}
	target, ierr := s.resolveImportTarget(source)
	if ierr != nil {
		writeIngestError(w, ierr)
		return
	}
	if decodeErr != nil {
		writeError(w, http.StatusBadRequest, "invalid import payload")
		return
	}
	if req.Source != "tether" && req.Source != "remote" {
		writeError(w, http.StatusBadRequest, `source must be "tether" or "remote"`)
		return
	}
	if len(req.Items) == 0 || len(req.Items) > maxImportBatch {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("items must hold 1 to %d entries", maxImportBatch))
		return
	}
	now := time.Now()
	s.ingest.sweep(now)

	sess := &importSession{
		id:        randomToken("imp_", 12),
		source:    source,
		createdAt: now.UTC(),
		touched:   now,
		target:    *target,
		byClient:  map[string]*importItem{},
	}
	for i, in := range req.Items {
		sha := strings.ToLower(strings.TrimSpace(in.SHA256))
		switch {
		case !clientIDPattern.MatchString(in.ClientID):
			writeError(w, http.StatusBadRequest, fmt.Sprintf("items[%d].clientId must match [A-Za-z0-9_-]{1,64}", i))
			return
		case sess.byClient[in.ClientID] != nil:
			writeError(w, http.StatusBadRequest, fmt.Sprintf("items[%d].clientId repeats %q", i, in.ClientID))
			return
		case !validImportName(in.Name):
			writeError(w, http.StatusBadRequest, fmt.Sprintf("items[%d].name %q is not a supported photo file name", i, in.Name))
			return
		case in.Size <= 0 || in.Size > maxImportItemBytes:
			writeError(w, http.StatusBadRequest, fmt.Sprintf("items[%d].size must be 1 to %d bytes", i, maxImportItemBytes))
			return
		case !sha256Pattern.MatchString(sha):
			writeError(w, http.StatusBadRequest, fmt.Sprintf("items[%d].sha256 must be 64 hex digits", i))
			return
		}
		it := &importItem{ClientID: in.ClientID, Name: in.Name, Size: in.Size, SHA256: sha, Status: importPending}
		sess.items = append(sess.items, it)
		sess.byClient[in.ClientID] = it
	}

	// Duplicates of content already in the library become virtual copies;
	// nothing is uploaded for them.
	ctx := r.Context()
	type group struct {
		day     string
		members []*importItem
	}
	var groups []*group
	byKey := map[string]*group{}
	for i, it := range sess.items {
		if dup, ok := s.duplicateOf(ctx, target, it.SHA256, it.Size); ok {
			it.Status, it.DuplicateOf, it.AssetID, it.RelPath = importDuplicate, dup.ID, dup.ID, dup.RelPath
			it.VariantID = randomToken("vc-", 8)
			if err := s.createVirtualCopy(ctx, dup, it.VariantID, nil); err != nil {
				writeApplyFailure(w, err)
				return
			}
			continue
		}
		in := req.Items[i]
		key := in.PairKey
		if key == "" {
			key = defaultPairKey(in.Name, in.CaptureTime)
		}
		day := importDay(in.CaptureTime, now)
		key = day + "\x00" + key
		g := byKey[key]
		if g == nil {
			g = &group{day: day}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.members = append(g.members, it)
	}

	s.ingest.mu.Lock()
	for _, g := range groups {
		if err := reserveGroup(s.ingest, target, g.day, g.members); err != nil {
			for _, it := range sess.items {
				if it.Status == importPending && it.absPath != "" {
					delete(s.ingest.reserved, it.absPath)
				}
			}
			s.ingest.mu.Unlock()
			writeError(w, http.StatusConflict, "could not reserve a file name in the import folder")
			return
		}
		if len(g.members) > 1 {
			pairID := randomToken("pair-", 6)
			for _, it := range g.members {
				it.PairID = pairID
			}
		}
	}
	s.ingest.sessions[sess.id] = sess
	s.ingest.mu.Unlock()

	items := make([]map[string]any, 0, len(sess.items))
	for _, it := range sess.items {
		items = append(items, s.itemResponse(it, nil))
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"importId": sess.id,
		"items":    items,
	})
}

func (s *Server) lookupImportItem(w http.ResponseWriter, r *http.Request) (*importSession, *importItem, bool) {
	sess := s.ingest.session(r.PathValue("importId"))
	source := "tether"
	if sess != nil {
		source = sess.source
	}
	if _, ierr := s.resolveImportTarget(source); ierr != nil {
		writeIngestError(w, ierr)
		return nil, nil, false
	}
	if sess == nil {
		writeAPIError(w, http.StatusNotFound, "import-not-found", "import session not found or expired")
		return nil, nil, false
	}
	sess.mu.Lock()
	it := sess.byClient[r.PathValue("clientId")]
	sess.mu.Unlock()
	if it == nil {
		writeAPIError(w, http.StatusNotFound, "import-item-not-found", "no such item in this import")
		return nil, nil, false
	}
	return sess, it, true
}

func (s *Server) itemResponse(it *importItem, ack map[string]any) map[string]any {
	it.mu.Lock()
	defer it.mu.Unlock()
	out := map[string]any{
		"clientId": it.ClientID,
		"assetId":  it.AssetID,
		"relPath":  it.RelPath,
		"status":   it.Status,
	}
	if ack != nil {
		out["ack"] = ack
	}
	if it.PairID != "" {
		out["pairId"] = it.PairID
	}
	if it.DuplicateOf != "" {
		out["duplicateOf"] = it.DuplicateOf
	}
	if it.VariantID != "" {
		out["variantId"] = it.VariantID
	}
	return out
}

func (s *Server) handlePutImportItem(w http.ResponseWriter, r *http.Request) {
	sess, it, ok := s.lookupImportItem(w, r)
	if !ok {
		return
	}
	it.uploadMu.Lock()
	defer it.uploadMu.Unlock()

	declared := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Content-SHA256")))
	if declared != it.SHA256 {
		writeAPIError(w, http.StatusBadRequest, "bad-request", "X-Content-SHA256 must equal the sha256 declared in POST /imports")
		return
	}
	it.mu.Lock()
	status := it.Status
	it.mu.Unlock()
	switch status {
	case importCommitted:
		writeJSON(w, http.StatusOK, s.itemResponse(it, map[string]any{"sha256": it.SHA256, "bytes": it.Size, "durable": true}))
		return
	case importDuplicate:
		writeJSON(w, http.StatusOK, s.itemResponse(it, nil))
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != it.Size {
		writeAPIError(w, http.StatusBadRequest, "size-mismatch", fmt.Sprintf("Content-Length %d differs from the declared size %d", r.ContentLength, it.Size))
		return
	}
	ctx := r.Context()
	t := &sess.target

	// Content that landed since the session was created (another upload of
	// the same file) also becomes a virtual copy.
	if dup, found := s.duplicateOf(ctx, t, it.SHA256, it.Size); found {
		if err := s.convertToDuplicate(ctx, it, dup); err != nil {
			writeApplyFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.itemResponse(it, nil))
		return
	}

	dir := filepath.Dir(it.absPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, "create import folder: "+err.Error())
		return
	}
	tmp, err := os.CreateTemp(dir, ".cloudedits-upload-*.part")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "create upload file: "+err.Error())
		return
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	h := sha256.New()
	body := http.MaxBytesReader(w, r.Body, it.Size+1)
	n, copyErr := io.Copy(io.MultiWriter(tmp, h), body)
	if copyErr != nil {
		cleanup()
		var mbe *http.MaxBytesError
		if errors.As(copyErr, &mbe) {
			writeAPIError(w, http.StatusUnprocessableEntity, "size-mismatch", fmt.Sprintf("body is larger than the declared size %d", it.Size))
			return
		}
		writeError(w, http.StatusBadRequest, "upload interrupted: "+copyErr.Error())
		return
	}
	if n != it.Size {
		cleanup()
		writeAPIError(w, http.StatusUnprocessableEntity, "size-mismatch", fmt.Sprintf("received %d bytes, declared %d", n, it.Size))
		return
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != it.SHA256 {
		cleanup()
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": map[string]string{
			"code":     "checksum-mismatch",
			"message":  "uploaded bytes do not match the declared sha256; nothing was kept",
			"expected": it.SHA256,
			"actual":   actual,
		}})
		return
	}
	if fsyncEnabled() {
		if err := tmp.Sync(); err != nil {
			cleanup()
			writeError(w, http.StatusInternalServerError, "sync upload: "+err.Error())
			return
		}
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		writeError(w, http.StatusInternalServerError, "close upload: "+err.Error())
		return
	}
	finalAbs, err := s.placeUpload(t, it, tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		writeError(w, http.StatusInternalServerError, "store upload: "+err.Error())
		return
	}
	if fsyncEnabled() {
		syncDir(filepath.Dir(finalAbs))
	}

	if err := s.ingest.ledgerAppend(t.sidecar, ledgerEntry{
		SHA256: it.SHA256, AssetID: it.AssetID, RelPath: it.RelPath, Size: it.Size, At: time.Now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "record upload: "+err.Error())
		return
	}
	if _, err := s.idx.IndexFile(ctx, t.folder.ID, it.RelPath); err != nil {
		writeError(w, http.StatusInternalServerError, "index upload: "+err.Error())
		return
	}
	it.mu.Lock()
	it.Status = importCommitted
	rec := it.recipe
	it.recipe = nil
	it.mu.Unlock()
	sess.mu.Lock()
	sess.bytesReceived += n
	sess.mu.Unlock()
	if rec != nil {
		if err := s.applySingleOp(ctx, sidecar.TruthOp{HLC: rec.hlc, Device: rec.device, AssetKey: it.AssetID, Field: "recipe", Value: rec.value}); err != nil {
			writeApplyFailure(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, s.itemResponse(it, map[string]any{"sha256": actual, "bytes": n, "durable": fsyncEnabled()}))
}

// convertToDuplicate turns a pending item into a virtual copy of dup.
func (s *Server) convertToDuplicate(ctx context.Context, it *importItem, dup *index.Asset) error {
	variantID := randomToken("vc-", 8)
	if err := s.createVirtualCopy(ctx, dup, variantID, nil); err != nil {
		return err
	}
	s.ingest.release(it.absPath)
	it.mu.Lock()
	it.Status, it.DuplicateOf, it.AssetID, it.RelPath, it.VariantID = importDuplicate, dup.ID, dup.ID, dup.RelPath, variantID
	rec := it.recipe
	it.absPath, it.recipe = "", nil
	it.mu.Unlock()
	if rec != nil {
		return s.createVirtualCopy(ctx, dup, variantID, rec)
	}
	return nil
}

// placeUpload moves the verified temp file to the item's reserved name
// without ever replacing an existing file. When something outside the server
// took the name meanwhile, the next free name is used and the item's asset
// ID follows it.
func (s *Server) placeUpload(t *importTarget, it *importItem, tmpPath string) (string, error) {
	for attempt := 0; attempt < 100; attempt++ {
		err := os.Link(tmpPath, it.absPath)
		if err == nil {
			_ = os.Remove(tmpPath)
			s.ingest.release(it.absPath)
			return it.absPath, nil
		}
		if !errors.Is(err, os.ErrExist) {
			// Filesystems without hard links (exFAT, some network shares):
			// check, then rename, while the name is reserved in-process.
			if _, statErr := os.Lstat(it.absPath); errors.Is(statErr, os.ErrNotExist) {
				if err := os.Rename(tmpPath, it.absPath); err != nil {
					return "", err
				}
				s.ingest.release(it.absPath)
				return it.absPath, nil
			}
		}
		// Name taken: reserve the next free one.
		s.ingest.mu.Lock()
		old := it.absPath
		delete(s.ingest.reserved, old)
		day := path.Base(path.Dir(it.RelPath))
		it.mu.Lock()
		err = reserveGroup(s.ingest, t, day, []*importItem{it})
		it.mu.Unlock()
		s.ingest.mu.Unlock()
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("no free file name")
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func (s *Server) handlePutImportRecipe(w http.ResponseWriter, r *http.Request) {
	_, it, ok := s.lookupImportItem(w, r)
	if !ok {
		return
	}
	var req struct {
		Recipe json.RawMessage `json:"recipe"`
		HLC    string          `json:"hlc"`
		Device string          `json:"device"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOpsBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Recipe) == 0 || string(req.Recipe) == "null" {
		writeError(w, http.StatusBadRequest, `body must be {"recipe": <recipe>, "hlc"?: string, "device"?: string}`)
		return
	}
	var value any
	if err := json.Unmarshal(req.Recipe, &value); err != nil {
		writeError(w, http.StatusBadRequest, "invalid recipe")
		return
	}
	rec := &pendingRecipe{value: value, hlc: strings.TrimSpace(req.HLC), device: strings.TrimSpace(req.Device)}
	if rec.hlc == "" {
		rec.hlc = s.clock.Tick()
	} else if _, err := hlc.Parse(rec.hlc); err != nil {
		writeError(w, http.StatusBadRequest, "invalid hlc")
		return
	} else {
		_ = s.clock.Observe(rec.hlc)
	}
	if rec.device == "" {
		rec.device = ingestDevice
	}

	ctx := r.Context()
	it.mu.Lock()
	status, assetID, variantID := it.Status, it.AssetID, it.VariantID
	if status == importPending {
		it.recipe = rec
	}
	it.mu.Unlock()
	switch status {
	case importCommitted:
		if err := s.applySingleOp(ctx, sidecar.TruthOp{HLC: rec.hlc, Device: rec.device, AssetKey: assetID, Field: "recipe", Value: rec.value}); err != nil {
			writeApplyFailure(w, err)
			return
		}
	case importDuplicate:
		a, err := s.idx.GetAsset(ctx, assetID)
		if err != nil {
			writeError(w, http.StatusNotFound, "asset not found")
			return
		}
		if err := s.createVirtualCopy(ctx, a, variantID, rec); err != nil {
			writeApplyFailure(w, err)
			return
		}
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"state": "provisional", "assetId": assetID, "clientId": it.ClientID})
		return
	}
	out := map[string]any{"state": "durable", "assetId": assetID, "clientId": it.ClientID}
	if variantID != "" {
		out["variantId"] = variantID
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetImport(w http.ResponseWriter, r *http.Request) {
	sess := s.ingest.session(r.PathValue("importId"))
	source := "tether"
	if sess != nil {
		source = sess.source
	}
	if _, ierr := s.resolveImportTarget(source); ierr != nil {
		writeIngestError(w, ierr)
		return
	}
	if sess == nil {
		writeAPIError(w, http.StatusNotFound, "import-not-found", "import session not found or expired")
		return
	}
	sess.mu.Lock()
	received := sess.bytesReceived
	sess.mu.Unlock()
	items := make([]map[string]any, 0, len(sess.items))
	var committed, duplicates, pending int
	for _, it := range sess.items {
		item := s.itemResponse(it, nil)
		switch item["status"] {
		case importCommitted:
			committed++
		case importDuplicate:
			duplicates++
		default:
			pending++
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"importId":      sess.id,
		"source":        sess.source,
		"createdAt":     sess.createdAt.Format(time.RFC3339Nano),
		"total":         len(sess.items),
		"committed":     committed,
		"duplicates":    duplicates,
		"pending":       pending,
		"bytesReceived": received,
		"items":         items,
	})
}
