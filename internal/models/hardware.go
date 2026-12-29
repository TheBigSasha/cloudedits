// Package models provides hardware VRAM detection, tier-based default model
// recommendations, catalog metadata, and verified local weight management for
// optional depth and denoise inference tasks.
package models

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	// TierCompact targets low-VRAM (<6 GB) or unknown GPUs.
	TierCompact Tier = "compact"
	// TierStandard targets mid-range GPUs (6-11 GB VRAM or 16-23 GB Apple unified RAM).
	TierStandard Tier = "standard"
	// TierLarge targets high-VRAM (>=12 GB VRAM or >=24 GB Apple unified RAM).
	TierLarge Tier = "large"

	probeTimeout = 3 * time.Second

	// Apple Silicon unified memory budget factor (roughly 75% usable by Metal/GPU).
	appleUnifiedBudgetFactor = 0.75
)

// Tier classifies a hardware performance tier for recommended model sizes.
type Tier string

// HardwareInfo describes detected accelerator memory without exposing local
// file paths, serial numbers, or device identifiers.
type HardwareInfo struct {
	OS              string `json:"os"`
	Arch            string `json:"arch"`
	GPUName         string `json:"gpuName,omitempty"`
	Backend         string `json:"backend"` // "metal" | "cuda" | "rocm" | "unknown"
	VRAMMB          int    `json:"vramMb"`
	SystemRAMMB     int    `json:"systemRamMb,omitempty"`
	UnifiedMemory   bool   `json:"unifiedMemory,omitempty"`
	EffectiveVRAMMB int    `json:"effectiveVramMb"`
}

// Recommendation holds the hardware-derived default tier and per-task model IDs.
type Recommendation struct {
	Tier     Tier            `json:"tier"`
	Reason   string          `json:"reason"`
	Hardware HardwareInfo    `json:"hardware"`
	Tasks    map[Task]string `json:"tasks"`
}

// HardwareHooks allows tests to inject deterministic platform probes.
type HardwareHooks struct {
	GOOS       string
	GOARCH     string
	RunCommand func(ctx context.Context, name string, args ...string) ([]byte, error)
	Glob       func(pattern string) ([]string, error)
	ReadFile   func(path string) ([]byte, error)
}

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

func (h HardwareHooks) withDefaults() HardwareHooks {
	if h.GOOS == "" {
		h.GOOS = runtime.GOOS
	}
	if h.GOARCH == "" {
		h.GOARCH = runtime.GOARCH
	}
	if h.RunCommand == nil {
		h.RunCommand = defaultCommandRunner
	}
	if h.Glob == nil {
		h.Glob = filepath.Glob
	}
	if h.ReadFile == nil {
		h.ReadFile = os.ReadFile
	}
	return h
}

// DetectHardware performs a best-effort, bounded-timeout probe of local GPU/VRAM.
// Unknown or unavailable accelerators fall back safely to VRAMMB: 0.
func DetectHardware(ctx context.Context) HardwareInfo {
	return DetectHardwareWithHooks(ctx, HardwareHooks{})
}

// DetectHardwareWithHooks probes accelerator memory using injected hooks.
func DetectHardwareWithHooks(ctx context.Context, hooks HardwareHooks) HardwareInfo {
	h := hooks.withDefaults()
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	info := HardwareInfo{
		OS:      h.GOOS,
		Arch:    h.GOARCH,
		Backend: "unknown",
	}

	if h.GOOS == "darwin" {
		if sysMB := probeDarwinMemMB(pctx, h); sysMB > 0 {
			info.SystemRAMMB = sysMB
			if h.GOARCH == "arm64" {
				info.UnifiedMemory = true
				info.Backend = "metal"
				info.EffectiveVRAMMB = int(float64(sysMB) * appleUnifiedBudgetFactor)
				info.VRAMMB = info.EffectiveVRAMMB
				info.GPUName = probeDarwinCPUName(pctx, h)
				if info.GPUName == "" {
					info.GPUName = "Apple Silicon GPU"
				}
				return info
			}
		}
	}

	if name, mb, ok := probeNvidiaSMI(pctx, h); ok {
		info.GPUName = name
		info.Backend = "cuda"
		info.VRAMMB = mb
		info.EffectiveVRAMMB = mb
		return info
	}

	if h.GOOS == "linux" {
		if mb, ok := probeLinuxAMDVramMB(h); ok {
			info.GPUName = "AMD GPU"
			info.Backend = "rocm"
			info.VRAMMB = mb
			info.EffectiveVRAMMB = mb
			return info
		}
	}

	return info
}

func probeDarwinMemMB(ctx context.Context, h HardwareHooks) int {
	out, err := h.RunCommand(ctx, "sysctl", "-n", "hw.memsize")
	if err != nil {
		return 0
	}
	return parseBytesToMB(string(out))
}

func probeDarwinCPUName(ctx context.Context, h HardwareHooks) string {
	out, err := h.RunCommand(ctx, "sysctl", "-n", "machdep.cpu.brand_string")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func probeNvidiaSMI(ctx context.Context, h HardwareHooks) (string, int, bool) {
	out, err := h.RunCommand(ctx, "nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits")
	if err != nil {
		return "", 0, false
	}
	return parseNvidiaSMIOutput(string(out))
}

func parseNvidiaSMIOutput(raw string) (string, int, bool) {
	bestName := ""
	bestMB := 0
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, memStr, ok := strings.Cut(line, ",")
		if !ok {
			continue
		}
		mb, err := strconv.Atoi(strings.TrimSpace(memStr))
		if err != nil || mb <= 0 {
			continue
		}
		if mb > bestMB {
			bestMB = mb
			bestName = strings.TrimSpace(name)
		}
	}
	if bestMB <= 0 {
		return "", 0, false
	}
	return bestName, bestMB, true
}

func probeLinuxAMDVramMB(h HardwareHooks) (int, bool) {
	matches, err := h.Glob("/sys/class/drm/card*/device/mem_info_vram_total")
	if err != nil || len(matches) == 0 {
		return 0, false
	}
	bestMB := 0
	for _, p := range matches {
		b, err := h.ReadFile(p)
		if err != nil {
			continue
		}
		if mb := parseBytesToMB(string(b)); mb > bestMB {
			bestMB = mb
		}
	}
	if bestMB <= 0 {
		return 0, false
	}
	return bestMB, true
}

func parseBytesToMB(raw string) int {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return int(n / (1024 * 1024))
}

// RecommendDefaults selects the recommended tier and default Depth & Denoise
// model IDs from detected hardware memory.
func RecommendDefaults(hw HardwareInfo) Recommendation {
	var tier Tier
	var reason string

	switch {
	case hw.UnifiedMemory && hw.SystemRAMMB > 0:
		switch {
		case hw.SystemRAMMB >= 24*1024:
			tier = TierLarge
			reason = "unified memory >= 24 GB"
		case hw.SystemRAMMB >= 16*1024:
			tier = TierStandard
			reason = "unified memory >= 16 GB"
		default:
			tier = TierCompact
			reason = "unified memory < 16 GB"
		}
	case hw.VRAMMB >= 12*1024:
		tier = TierLarge
		reason = "VRAM >= 12 GB"
	case hw.VRAMMB >= 6*1024:
		tier = TierStandard
		reason = "VRAM >= 6 GB"
	case hw.VRAMMB > 0:
		tier = TierCompact
		reason = "VRAM < 6 GB"
	default:
		tier = TierCompact
		reason = "GPU VRAM unknown; defaulting to compact"
	}

	return Recommendation{
		Tier:     tier,
		Reason:   reason,
		Hardware: hw,
		Tasks:    ModelsForTier(tier),
	}
}

// ParseTier parses a tier/preset name ("compact", "standard", "large").
func ParseTier(raw string) (Tier, bool) {
	switch Tier(strings.ToLower(strings.TrimSpace(raw))) {
	case TierCompact:
		return TierCompact, true
	case TierStandard:
		return TierStandard, true
	case TierLarge:
		return TierLarge, true
	default:
		return "", false
	}
}
