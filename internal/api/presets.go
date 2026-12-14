package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

const (
	maxPresets      = 2000
	maxPresetBytes  = maxOpsBodyBytes
	presetsDirName  = "presets"
	fieldPresetFeed = "preset"
)

// presetsMu serializes preset writes so If-Match checks and writes are atomic
// with respect to each other within this process.
var presetsMu sync.Mutex

type presetDoc struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Group     string `json:"group,omitempty"`
	Recipe    any    `json:"recipe"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

// presetsRoot is the sidecar root of the first library folder: presets live
// in <root>/presets/<id>.json (normally <folder>/.hdrtoys/presets/), inside
// the hidden sidecar root that the scanner never indexes.
func (s *Server) presetsRoot() (sidecarRoot, dir string, err error) {
	folders := s.idx.Folders()
	if len(folders) == 0 {
		return "", "", errors.New("no library folder is configured")
	}
	root, err := s.idx.SidecarRootFor(folders[0].ID)
	if err != nil {
		return "", "", err
	}
	return root, filepath.Join(root, presetsDirName), nil
}

func presetETag(raw []byte) string {
	sum := sha256.Sum256(raw)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

func readPreset(dir, id string) (*presetDoc, string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return nil, "", err
	}
	var doc presetDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, "", err
	}
	doc.ID = id
	return &doc, presetETag(raw), nil
}

func presetJSON(doc *presetDoc, etag string) map[string]any {
	out := map[string]any{
		"id":        doc.ID,
		"name":      doc.Name,
		"recipe":    doc.Recipe,
		"createdAt": doc.CreatedAt,
		"updatedAt": doc.UpdatedAt,
		"etag":      etag,
	}
	if doc.Group != "" {
		out["group"] = doc.Group
	}
	return out
}

func (s *Server) presetsDirOrFail(w http.ResponseWriter) (string, string, bool) {
	root, dir, err := s.presetsRoot()
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "presets-unavailable", err.Error())
		return "", "", false
	}
	return root, dir, true
}

func (s *Server) handleListPresets(w http.ResponseWriter, _ *http.Request) {
	_, dir, ok := s.presetsDirOrFail(w)
	if !ok {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	list := make([]map[string]any, 0, len(entries))
	type named struct {
		name, id string
		v        map[string]any
	}
	var docs []named
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if !clientIDPattern.MatchString(id) {
			continue
		}
		doc, etag, err := readPreset(dir, id)
		if err != nil {
			continue
		}
		docs = append(docs, named{name: strings.ToLower(doc.Name), id: id, v: presetJSON(doc, etag)})
		if len(docs) >= maxPresets {
			break
		}
	}
	sort.Slice(docs, func(i, j int) bool {
		if docs[i].name != docs[j].name {
			return docs[i].name < docs[j].name
		}
		return docs[i].id < docs[j].id
	})
	for _, d := range docs {
		list = append(list, d.v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"presets": list})
}

func presetID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("presetId")
	if !clientIDPattern.MatchString(id) {
		writeError(w, http.StatusBadRequest, "preset id must match [A-Za-z0-9_-]{1,64}")
		return "", false
	}
	return id, true
}

func (s *Server) handleGetPreset(w http.ResponseWriter, r *http.Request) {
	id, ok := presetID(w, r)
	if !ok {
		return
	}
	_, dir, ok := s.presetsDirOrFail(w)
	if !ok {
		return
	}
	doc, etag, err := readPreset(dir, id)
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "preset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("ETag", etag)
	writeJSON(w, http.StatusOK, presetJSON(doc, etag))
}

func (s *Server) handlePutPreset(w http.ResponseWriter, r *http.Request) {
	id, ok := presetID(w, r)
	if !ok {
		return
	}
	root, dir, ok := s.presetsDirOrFail(w)
	if !ok {
		return
	}
	var req struct {
		Name   string          `json:"name"`
		Group  string          `json:"group"`
		Recipe json.RawMessage `json:"recipe"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPresetBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid preset payload")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 200 {
		writeError(w, http.StatusBadRequest, "name must be 1 to 200 characters")
		return
	}
	if len(req.Recipe) == 0 || string(req.Recipe) == "null" {
		writeError(w, http.StatusBadRequest, "recipe is required")
		return
	}
	var recipe any
	if err := json.Unmarshal(req.Recipe, &recipe); err != nil {
		writeError(w, http.StatusBadRequest, "invalid recipe")
		return
	}

	presetsMu.Lock()
	defer presetsMu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	doc := &presetDoc{ID: id, Name: name, Group: strings.TrimSpace(req.Group), Recipe: recipe, CreatedAt: now, UpdatedAt: now}
	existing, etag, err := readPreset(dir, id)
	switch {
	case err == nil:
		doc.CreatedAt = existing.CreatedAt
	case errors.Is(err, os.ErrNotExist):
		etag = ""
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" && ifMatch != "*" && ifMatch != etag {
		writeAPIError(w, http.StatusPreconditionFailed, "precondition-failed", "preset changed since it was read")
		return
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := sidecar.WriteAtomic(root, filepath.Join(dir, id+".json"), raw); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	newTag := presetETag(raw)
	_ = s.idx.NoteLibraryEvent(r.Context(), fieldPresetFeed, map[string]any{"kind": "preset", "id": id})
	w.Header().Set("ETag", newTag)
	writeJSON(w, http.StatusOK, presetJSON(doc, newTag))
}

func (s *Server) handleDeletePreset(w http.ResponseWriter, r *http.Request) {
	id, ok := presetID(w, r)
	if !ok {
		return
	}
	_, dir, ok := s.presetsDirOrFail(w)
	if !ok {
		return
	}
	presetsMu.Lock()
	defer presetsMu.Unlock()
	_, etag, err := readPreset(dir, id)
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "preset not found")
		return
	}
	if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" && ifMatch != "*" && ifMatch != etag {
		writeAPIError(w, http.StatusPreconditionFailed, "precondition-failed", "preset changed since it was read")
		return
	}
	if err := os.Remove(filepath.Join(dir, id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if fsyncEnabled() {
		syncDir(dir)
	}
	_ = s.idx.NoteLibraryEvent(r.Context(), fieldPresetFeed, map[string]any{"kind": "preset", "id": id, "deleted": true})
	w.WriteHeader(http.StatusNoContent)
}
