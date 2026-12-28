package setupui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/models"
)

// ModelsProvider is optionally implemented by a StateProvider (or used in tests)
// to supply deterministic hardware probes or pinned model source overrides.
type ModelsProvider interface {
	DetectHardware(ctx context.Context) models.HardwareInfo
	SourceOverrides() map[string]models.ModelSource
}

type modelInstallState struct {
	mu      sync.Mutex
	Running bool   `json:"running"`
	ModelID string `json:"modelId,omitempty"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Error   string `json:"error,omitempty"`
	Code    string `json:"code,omitempty"`
}

func (m *modelInstallState) snapshot() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return map[string]any{
		"running": m.Running,
		"modelId": m.ModelID,
		"done":    m.Done,
		"total":   m.Total,
		"error":   m.Error,
		"code":    m.Code,
	}
}

type modelsService struct {
	sp      StateProvider
	hwOnce  sync.Once
	hw      models.HardwareInfo
	install modelInstallState
}

func (ms *modelsService) detectHardware(ctx context.Context) models.HardwareInfo {
	if mp, ok := ms.sp.(ModelsProvider); ok {
		return mp.DetectHardware(ctx)
	}
	ms.hwOnce.Do(func() {
		ms.hw = models.DetectHardware(ctx)
	})
	return ms.hw
}

func (ms *modelsService) sourceOverride(id string) *models.ModelSource {
	mp, ok := ms.sp.(ModelsProvider)
	if !ok {
		return nil
	}
	ov := mp.SourceOverrides()
	if ov == nil {
		return nil
	}
	src, found := ov[id]
	if !found {
		return nil
	}
	cp := src
	return &cp
}

func (ms *modelsService) summary(ctx context.Context) map[string]any {
	cfg := ms.sp.GetConfig()
	hw := ms.detectHardware(ctx)
	rec := models.RecommendDefaults(hw)
	catalog := models.Catalog()
	for i := range catalog {
		if ov := ms.sourceOverride(catalog[i].ID); ov != nil && strings.TrimSpace(ov.URL) != "" && strings.TrimSpace(ov.SHA256) != "" {
			catalog[i].DownloadPinned = true
		}
	}
	installed := models.ListInstalled(cfg.EffectiveModelsDir())
	if installed == nil {
		installed = []models.InstalledModel{}
	}
	selections := map[string]config.TaskModelConfig{}
	for _, t := range models.ValidTasks {
		key := string(t)
		sel := cfg.ModelSelection(key)
		if sel.Model == "" {
			sel.Model = rec.Tasks[t]
		}
		if sel.Backend == "" {
			sel.Backend = string(models.BackendLocal)
		}
		selections[key] = sel
	}
	return map[string]any{
		"hardware":       hw,
		"recommended":    rec,
		"catalog":        catalog,
		"selections":     selections,
		"installed":      installed,
		"installJob":     ms.install.snapshot(),
		"downloadNotice": "Upstream model weights are not yet pinned; install requires a pinned URL and SHA-256 manifest.",
	}
}

func (ms *modelsService) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/models", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, ms.summary(r.Context()))
	})

	mux.HandleFunc("POST /api/models/selection", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Task    string `json:"task"`
			Model   string `json:"model"`
			Backend string `json:"backend"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
			return
		}
		spec, err := models.ValidateSelection(req.Task, req.Model)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		backend, err := models.NormalizeBackend(req.Backend)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cfg := ms.sp.GetConfig()
		cfg.SetModelSelection(string(spec.Task), spec.ID, string(backend))
		if err := ms.sp.SaveConfig(cfg); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		ms.sp.ConfigChanged(r.Context())
		writeJSON(w, http.StatusOK, ms.summary(r.Context()))
	})

	mux.HandleFunc("POST /api/models/install", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IDs    []string `json:"ids"`
			Preset string   `json:"preset"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
			return
		}
		var ids []string
		if p := strings.ToLower(strings.TrimSpace(req.Preset)); p != "" {
			var tier models.Tier
			if p == "auto" {
				tier = models.RecommendDefaults(ms.detectHardware(r.Context())).Tier
			} else {
				var ok bool
				tier, ok = models.ParseTier(p)
				if !ok {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "preset must be auto, compact, standard, or large"})
					return
				}
			}
			rec := models.ModelsForTier(tier)
			for _, t := range models.ValidTasks {
				if id := rec[t]; id != "" {
					ids = append(ids, id)
				}
			}
		} else {
			ids = req.IDs
		}
		if len(ids) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "specify preset or at least one model id"})
			return
		}

		specs := make([]models.ModelSpec, 0, len(ids))
		anyUnpinned := false
		for _, rawID := range ids {
			id := strings.TrimSpace(rawID)
			if !models.IsValidID(id) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid model id"})
				return
			}
			spec, ok := models.Lookup(id)
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown model id: " + id})
				return
			}
			ov := ms.sourceOverride(spec.ID)
			if !spec.DownloadPinned && (ov == nil || strings.TrimSpace(ov.URL) == "" || strings.TrimSpace(ov.SHA256) == "") {
				anyUnpinned = true
			}
			specs = append(specs, spec)
		}
		if anyUnpinned {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": models.ErrDownloadNotConfigured.Error(),
				"code":  "download-not-configured",
				"ids":   ids,
			})
			return
		}

		ms.install.mu.Lock()
		if ms.install.Running {
			ms.install.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]string{"error": "model install already running"})
			return
		}
		ms.install.Running = true
		ms.install.ModelID = specs[0].ID
		ms.install.Done = 0
		ms.install.Total = len(specs)
		ms.install.Error = ""
		ms.install.Code = ""
		ms.install.mu.Unlock()

		modelsDir := ms.sp.GetConfig().EffectiveModelsDir()
		go func() {
			for i, spec := range specs {
				ms.install.mu.Lock()
				ms.install.ModelID = spec.ID
				ms.install.Done = i
				ms.install.mu.Unlock()

				_, err := models.Install(context.Background(), spec, models.InstallOptions{
					ModelsDir:      modelsDir,
					SourceOverride: ms.sourceOverride(spec.ID),
				})
				if err != nil {
					code := "install-failed"
					switch {
					case errors.Is(err, models.ErrDownloadNotConfigured):
						code = "download-not-configured"
					case errors.Is(err, models.ErrChecksumMismatch):
						code = "checksum-mismatch"
					}
					ms.install.mu.Lock()
					ms.install.Running = false
					ms.install.Error = err.Error()
					ms.install.Code = code
					ms.install.mu.Unlock()
					return
				}
			}
			ms.install.mu.Lock()
			ms.install.Running = false
			ms.install.Done = len(specs)
			ms.install.ModelID = ""
			ms.install.mu.Unlock()
		}()
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "installJob": ms.install.snapshot()})
	})

	mux.HandleFunc("POST /api/models/remove", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
			return
		}
		id := strings.TrimSpace(req.ID)
		if !models.IsValidID(id) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid model id"})
			return
		}
		spec, ok := models.Lookup(id)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown model id"})
			return
		}
		removed, err := models.Remove(ms.sp.GetConfig().EffectiveModelsDir(), spec)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		out := ms.summary(r.Context())
		out["removed"] = removed
		writeJSON(w, http.StatusOK, out)
	})
}
