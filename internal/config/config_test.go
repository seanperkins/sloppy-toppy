package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPrecedenceDefaultsEnvFileFlags(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.toml")
	tomlBody := `
[general]
refresh = "5s"
sort = "cost"
lookback = "24h"

[thresholds]
ctx_warn = 65
ctx_crit = 85

[providers.claude]
enabled = true
paths = ["/from/toml/claude"]
roll_up_subagents = false

[pricing.models."custom-model"]
input_per_mtok = 1.5
output_per_mtok = 6.0
cache_read_mult = 0.0
context_window = 300000

[alerts]
bell = true
cooldown = "2m"
on = ["stuck", "ctx>=85"]
`
	if err := os.WriteFile(cfgPath, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CODEX_HOME", "/from/env/codex")
	t.Setenv("SLOPPY_TOPPY_REFRESH", "7s")
	t.Setenv("SLOPPY_TOPPY_NO_SPEND", "true")

	refreshFlag := 3 * time.Second
	cfg, prov, err := Load(LoadOptions{
		ConfigPath: cfgPath,
		Flags: FlagOverrides{
			Refresh: &refreshFlag,
		},
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Flag beats env and file.
	if cfg.General.Refresh.Duration != 3*time.Second {
		t.Fatalf("refresh = %v, want 3s from flag", cfg.General.Refresh.Duration)
	}
	if prov.Source("general.refresh") != "flag" {
		t.Fatalf("refresh source = %q, want flag", prov.Source("general.refresh"))
	}

	// File beats default.
	if cfg.General.Sort != "cost" {
		t.Fatalf("sort = %q, want cost", cfg.General.Sort)
	}
	if cfg.Thresholds.CtxWarn != 65 || cfg.Thresholds.CtxCrit != 85 {
		t.Fatalf("thresholds = %d/%d, want 65/85", cfg.Thresholds.CtxWarn, cfg.Thresholds.CtxCrit)
	}
	if cfg.Providers.Claude.RollUpSubagents != false {
		t.Fatal("roll_up_subagents should be false from file")
	}
	if len(cfg.Providers.Claude.Paths) != 1 || cfg.Providers.Claude.Paths[0] != "/from/toml/claude" {
		t.Fatalf("claude paths = %v", cfg.Providers.Claude.Paths)
	}

	// Upstream runtime env var picked up automatically.
	if len(cfg.Providers.Codex.Paths) != 1 || cfg.Providers.Codex.Paths[0] != "/from/env/codex" {
		t.Fatalf("codex paths = %v, want [/from/env/codex]", cfg.Providers.Codex.Paths)
	}
	if !strings.HasPrefix(prov.Source("providers.codex.paths"), "env:CODEX_HOME") {
		t.Fatalf("codex paths source = %q, want env:CODEX_HOME", prov.Source("providers.codex.paths"))
	}

	// SLOPPY_TOPPY_* env var honored.
	if !cfg.NoSpend {
		t.Fatal("SLOPPY_TOPPY_NO_SPEND did not set NoSpend")
	}

	// Custom pricing model preserves explicit 0 multiplier and context window.
	cm, ok := cfg.Pricing.Models["custom-model"]
	if !ok {
		t.Fatal("custom-model missing from parsed pricing.models")
	}
	if cm.CacheReadMult == nil || *cm.CacheReadMult != 0.0 {
		t.Fatalf("cache_read_mult = %v, want explicit 0", cm.CacheReadMult)
	}
	if cm.ContextWindow != 300000 {
		t.Fatalf("context_window = %d, want 300000", cm.ContextWindow)
	}
}

func TestXDGPathsHonored(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/tmp/xdg-cfg")
	t.Setenv("XDG_CACHE_HOME", "/tmp/xdg-cache")
	t.Setenv("XDG_STATE_HOME", "/tmp/xdg-state")

	if got := DefaultConfigPath(); got != "/tmp/xdg-cfg/sloppy-toppy/config.toml" {
		t.Fatalf("DefaultConfigPath = %q", got)
	}
	if got := DefaultCachePath(); got != "/tmp/xdg-cache/sloppy-toppy/pricing-cache.json" {
		t.Fatalf("DefaultCachePath = %q", got)
	}
	if got := DefaultClaudeStatuslinePath(); got != "/tmp/xdg-state/sloppy-toppy/claude-statusline.json" {
		t.Fatalf("DefaultClaudeStatuslinePath = %q", got)
	}
}

func TestRenderStarterTOMLIsValidTOML(t *testing.T) {
	text := RenderStarterTOML([]DetectedRuntime{
		{Name: "claude", Path: "/Users/me/.claude", Found: true},
		{Name: "codex", Path: "/Users/me/.codex", Found: false},
	})
	tmp := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(LoadOptions{ConfigPath: tmp}); err != nil {
		t.Fatalf("starter TOML failed to parse: %v\n%s", err, text)
	}
}
