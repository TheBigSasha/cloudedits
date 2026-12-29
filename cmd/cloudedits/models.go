package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/models"
)

func cmdModels(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: cloudedits models <list|recommend|install|remove> [flags] [args]")
		return exitUsage
	}
	sub := args[0]
	fs := flag.NewFlagSet("models "+sub, flag.ContinueOnError)
	dataDir := fs.String("data-dir", config.DefaultDataDir(), "config/index directory")
	preset := fs.String("preset", "", "model tier preset for install: auto | compact | standard | large")
	manifestPath := fs.String("manifest", "", "optional JSON manifest file with pinned download URLs and SHA-256 digests")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	positional, err := parseInterspersed(fs, args[1:])
	if err != nil {
		return exitUsage
	}

	cfg, err := config.Load(*dataDir)
	if err != nil {
		return failOut(*jsonOut, exitStorage, "load config failed", err)
	}
	modelsDir := cfg.EffectiveModelsDir()

	switch sub {
	case "list":
		catalog := models.Catalog()
		installed := models.ListInstalled(modelsDir)
		installedSet := map[string]bool{}
		for _, m := range installed {
			installedSet[m.ID] = true
		}
		hw := models.DetectHardware(context.Background())
		rec := models.RecommendDefaults(hw)
		selections := map[string]config.TaskModelConfig{}
		for _, t := range models.ValidTasks {
			sel := cfg.ModelSelection(string(t))
			if sel.Model == "" {
				sel.Model = rec.Tasks[t]
			}
			if sel.Backend == "" {
				sel.Backend = string(models.BackendLocal)
			}
			selections[string(t)] = sel
		}
		var lines []string
		lines = append(lines, fmt.Sprintf("models: %s", formatHardwareSummary(hw)))
		for _, s := range catalog {
			status := "not installed"
			if installedSet[s.ID] {
				status = "installed"
			}
			mark := ""
			if selections[string(s.Task)].Model == s.ID {
				mark = " *"
			}
			lines = append(lines, fmt.Sprintf("  %-7s %-24s %-8s ~%4d MB  %s%s", s.Task, s.ID, s.Tier, s.ApproxSizeMB, status, mark))
		}
		emitOutput(*jsonOut, map[string]any{
			"hardware":    hw,
			"recommended": rec,
			"catalog":     catalog,
			"selections":  selections,
			"installed":   installed,
		}, strings.Join(lines, "\n"))
		return exitOK

	case "recommend":
		hw := models.DetectHardware(context.Background())
		rec := models.RecommendDefaults(hw)
		msg := fmt.Sprintf("recommended tier: %s (%s)\n  depth:   %s\n  denoise: %s",
			rec.Tier, rec.Reason, rec.Tasks[models.TaskDepth], rec.Tasks[models.TaskDenoise])
		emitOutput(*jsonOut, rec, msg)
		return exitOK

	case "install":
		var ids []string
		if p := strings.ToLower(strings.TrimSpace(*preset)); p != "" {
			var tier models.Tier
			if p == "auto" {
				tier = models.RecommendDefaults(models.DetectHardware(context.Background())).Tier
			} else {
				var ok bool
				tier, ok = models.ParseTier(p)
				if !ok {
					return failOut(*jsonOut, exitUsage, "preset must be auto, compact, standard, or large", nil)
				}
			}
			byTask := models.ModelsForTier(tier)
			for _, t := range models.ValidTasks {
				if id := byTask[t]; id != "" {
					ids = append(ids, id)
				}
			}
		} else {
			ids = positional
		}
		if len(ids) == 0 {
			return failOut(*jsonOut, exitUsage, "specify --preset <auto|compact|standard|large> or one or more model ids", nil)
		}

		var manifest models.Manifest
		if mp := strings.TrimSpace(*manifestPath); mp != "" {
			manifest, err = models.LoadManifestFile(mp)
			if err != nil {
				return failOut(*jsonOut, exitUsage, "load manifest failed", err)
			}
		}

		var installed []models.InstalledModel
		for _, id := range ids {
			spec, ok := models.Lookup(id)
			if !ok {
				return failOut(*jsonOut, exitUsage, fmt.Sprintf("unknown model %q", id), nil)
			}
			var override *models.ModelSource
			if src, found := manifest.Models[spec.ID]; found {
				cp := src
				override = &cp
			}
			meta, iErr := models.Install(context.Background(), spec, models.InstallOptions{
				ModelsDir:      modelsDir,
				SourceOverride: override,
			})
			if iErr != nil {
				code := exitStorage
				if errors.Is(iErr, models.ErrDownloadNotConfigured) {
					code = exitActionRequired
				}
				return failOut(*jsonOut, code, "install "+spec.ID+" failed", iErr)
			}
			cfg.SetModelSelection(string(spec.Task), spec.ID, string(models.BackendLocal))
			installed = append(installed, meta)
		}
		if err := config.Save(cfg); err != nil {
			return failOut(*jsonOut, exitStorage, "save config failed", err)
		}
		var names []string
		for _, m := range installed {
			names = append(names, m.ID)
		}
		emitOutput(*jsonOut, map[string]any{"ok": true, "installed": installed}, "installed: "+strings.Join(names, ", "))
		return exitOK

	case "remove":
		if len(positional) < 1 {
			return failOut(*jsonOut, exitUsage, "missing model id", nil)
		}
		spec, ok := models.Lookup(positional[0])
		if !ok {
			return failOut(*jsonOut, exitUsage, fmt.Sprintf("unknown model %q", positional[0]), nil)
		}
		removed, err := models.Remove(modelsDir, spec)
		if err != nil {
			return failOut(*jsonOut, exitStorage, "remove "+spec.ID+" failed", err)
		}
		emitOutput(*jsonOut, map[string]any{"ok": true, "id": spec.ID, "removed": removed}, fmt.Sprintf("removed=%v (%s)", removed, spec.ID))
		return exitOK

	default:
		return failOut(*jsonOut, exitUsage, "unknown models subcommand "+sub, nil)
	}
}

func formatHardwareSummary(hw models.HardwareInfo) string {
	switch {
	case hw.UnifiedMemory && hw.SystemRAMMB > 0:
		return fmt.Sprintf("%s (%d GB unified, %s)", hw.GPUName, hw.SystemRAMMB/1024, hw.Backend)
	case hw.VRAMMB > 0:
		return fmt.Sprintf("%s (%d GB VRAM, %s)", hw.GPUName, hw.VRAMMB/1024, hw.Backend)
	default:
		return "GPU VRAM unknown"
	}
}

func doctorModelsCheck(ctx context.Context, cfg *config.Config) doctorCheck {
	hw := models.DetectHardware(ctx)
	rec := models.RecommendDefaults(hw)
	installed := models.ListInstalled(cfg.EffectiveModelsDir())
	byID := map[string]bool{}
	for _, m := range installed {
		byID[m.ID] = true
	}
	parts := make([]string, 0, len(models.ValidTasks))
	for _, t := range models.ValidTasks {
		sel := cfg.ModelSelection(string(t)).Model
		if sel == "" {
			sel = rec.Tasks[t]
		}
		state := "not installed"
		if byID[sel] {
			state = "installed"
		}
		parts = append(parts, fmt.Sprintf("%s=%s (%s)", t, sel, state))
	}
	detail := fmt.Sprintf("optional; recommended=%s; %s", rec.Tier, strings.Join(parts, ", "))
	return doctorCheck{Name: "models", Status: "ok", Detail: detail}
}
