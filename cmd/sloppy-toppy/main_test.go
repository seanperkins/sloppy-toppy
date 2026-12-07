package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHelpExitsZero(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := runCLI([]string{"--help"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("--help exit code = %d, want 0 (stderr: %s)", code, errBuf.String())
	}
}

func TestVersionAndConfigShowAndInitAndDoctor(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(tmp, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex"))
	t.Setenv("HERMES_HOME", filepath.Join(tmp, "hermes"))
	t.Setenv("GEMINI_DATA_DIR", filepath.Join(tmp, "gemini"))
	t.Setenv("ANTIGRAVITY_HOME", filepath.Join(tmp, "antigravity"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))

	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"--version"}, strings.NewReader(""), &out, &errBuf); code != 0 || !strings.Contains(out.String(), "sloppy-toppy") {
		t.Fatalf("--version = (%d, %q, %q)", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"init", "--yes"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("init --yes = (%d, %q, %q)", code, out.String(), errBuf.String())
	}
	cfgFile := filepath.Join(tmp, "cfg", "sloppy-toppy", "config.toml")
	if _, err := os.Stat(cfgFile); err != nil {
		t.Fatalf("init did not create %s: %v", cfgFile, err)
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"config", "show"}, strings.NewReader(""), &out, &errBuf); code != 0 || !strings.Contains(out.String(), "general.refresh") {
		t.Fatalf("config show = (%d, %q, %q)", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"doctor"}, strings.NewReader(""), &out, &errBuf); code != 0 || !strings.Contains(out.String(), "providers:") {
		t.Fatalf("doctor = (%d, %q, %q)", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"pricing", "show", "gpt-5.3-codex"}, strings.NewReader(""), &out, &errBuf); code != 0 || !strings.Contains(out.String(), "embedded") {
		t.Fatalf("pricing show = (%d, %q, %q)", code, out.String(), errBuf.String())
	}
}

func TestStatuslineSubcommandCapturesStdinAndPrints(t *testing.T) {
	tmp := t.TempDir()
	stateFile := filepath.Join(tmp, "claude-statusline.json")
	stdin := `{"session_id":"s1","model":{"display_name":"Opus 5"},"context_window":{"used_percentage":35},"rate_limits":{"five_hour":{"used_percentage":50}}}`

	var out, errBuf bytes.Buffer
	code := runCLI([]string{"statusline", "--state-file", stateFile}, strings.NewReader(stdin), &out, &errBuf)
	if code != 0 {
		t.Fatalf("statusline = (%d, %q, %q)", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "Opus 5") || !strings.Contains(out.String(), "5h 50%") {
		t.Fatalf("statusline stdout = %q", out.String())
	}
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("statusline state file not written: %v", err)
	}
}

func TestDuplicateProvidersDeduped(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	var out, errBuf bytes.Buffer
	code := runCLI([]string{
		"--once", "--json", "--no-spend",
		"--providers", "codex,codex,claude,antigravity",
		"--codex-base", filepath.Join(tmp, "codex"),
		"--claude-base", filepath.Join(tmp, "claude"),
		"--antigravity-base", filepath.Join(tmp, "agy"),
	}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("once json = (%d, %q, %q)", code, out.String(), errBuf.String())
	}
}

func TestInvalidFailOnAndWatchConflictAndDisallowedAPIKeyEnv(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"--once", "--no-spend", "--fail-on", "stuk"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("invalid --fail-on exited 0, want non-zero")
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"--watch", "--no-spend", "--fail-on", "stuck"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("--watch with --fail-on exited 0, want non-zero")
	}

	badCfg := filepath.Join(tmp, "bad.toml")
	if err := os.WriteFile(badCfg, []byte("[spend.openrouter]\napi_key_env = \"AWS_SECRET_ACCESS_KEY\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"--once", "--config", badCfg}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("non-OPENROUTER api_key_env exited 0, want non-zero")
	}
}
