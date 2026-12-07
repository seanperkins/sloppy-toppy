# sloppy-toppy

[![CI](https://github.com/seanperkins/sloppy-toppy/actions/workflows/ci.yml/badge.svg)](https://github.com/seanperkins/sloppy-toppy/actions/workflows/ci.yml)

`top`, for the sloppy ones. A live terminal monitor for your AI agents —
token burn rate, context fill, cost, subscription quota headroom, and a
stuck-agent heartbeat, across every agent runtime on the box.

The resources `top` measures (CPU, RAM) are mostly meaningless for an agent
process that's 95% idle waiting on an API call. What actually matters:

- **TOK/s** — how fast it's burning tokens (input, output, reasoning, and cache writes)
- **CTX%** — how full its context window is (amber ≥70%, red ≥90%)
- **$/HR** — what it's costing right now
- **HEADROOM** — 5h / 7d subscription quota utilization, reset countdown, and pace forecast (`~1h40m at pace`)
- **STATE** — ACTIVE / WAITING / STUCK / IDLE, with a heartbeat detector that
  flags unattended agents that stopped making progress

```
AGENT             MODEL                      TOK/s    CTX%    $/HR STATE  TOOL          UPTIME  TITLE
claude:api-server claude-opus-5              128.9   43.2%   63.23 ACTIVE Bash           27m04  Refactor the auth middleware
claude:etl        claude-sonnet-5             12.1   88.4%    4.02 STUCK  Read            3h11  Nightly ingest run
codex:parser      gpt-5.3-codex               14.2   39.7%    2.80 ACTIVE exec_command   1h03  Track down the flaky test
agy:97bec4c5      gemini-3-pro                18.5   24.1%    1.45 ACTIVE edit_file      12m10  Audit the router middleware
hermes:default    deepseek-v3                  2.6   ~4.4%    0.00 IDLE   web_search      4h52  Draft the release notes
```

## Install

Single static binary, no runtime required. Downloads to a temp file and
verifies against release checksums before installing:

```sh
REPO=seanperkins/sloppy-toppy
ASSET="sloppy-toppy_$(uname -s)_$(uname -m).tar.gz"
BASE="https://github.com/$REPO/releases/latest/download"

tmp=$(mktemp -d) && cd "$tmp" &&
curl -fsSL -O "$BASE/$ASSET" &&
curl -fsSL -O "$BASE/checksums.txt" &&
shasum -a 256 --ignore-missing -c checksums.txt &&
tar -xzf "$ASSET" sloppy-toppy &&
sudo install -m 0755 sloppy-toppy /usr/local/bin/sloppy-toppy
```

Or build from source (Go 1.26+, matching `go.mod`):

```sh
go install github.com/seanperkins/sloppy-toppy/cmd/sloppy-toppy@latest
```

## Usage

```sh
sloppy-toppy                            # live TUI (auto-discovers all installed runtimes)
sloppy-toppy --once                     # one snapshot as a table (cron-friendly)
sloppy-toppy --once --json              # one snapshot as JSON lines
sloppy-toppy --watch                    # stream NDJSON snapshots continuously
sloppy-toppy --format statusline        # compact one-liner for shell prompts / SketchyBar / Waybar
sloppy-toppy --format tmux              # tmux status-right formatted string
sloppy-toppy --fail-on stuck,ctx>=90    # exit 10 (warn) or 11 (stuck/crit) for cron/CI checks
sloppy-toppy -a                         # include finished sessions
sloppy-toppy --sort cost                # sort by $/hr (state|cost|total_cost|tokens|ctx|uptime)
sloppy-toppy --providers claude,codex   # poll specific runtimes only
```

### Subcommands

```sh
sloppy-toppy doctor                     # diagnose discovered runtimes, config, pricing, and unpriced (?) models
sloppy-toppy init                       # write a starter ~/.config/sloppy-toppy/config.toml
sloppy-toppy config show                # print effective merged config with provenance (default/env/file/flag)
sloppy-toppy pricing update             # sync latest model prices & context windows from models.dev / LiteLLM / OpenRouter
sloppy-toppy pricing check              # flag any model in recent sessions missing rates (exits 1 if gaps exist)
sloppy-toppy pricing list [filter]      # list known models and sources (override / cache / embedded)
sloppy-toppy pricing show <model>       # inspect normalized key, rates, cache tiers, and context window
sloppy-toppy statusline --install       # opt-in Claude Code statusLine hook for official 5h/7d quotas (zero network/Keychain)
```

### TUI keys

- `j`/`k` or `↑`/`↓` move · `PgUp`/`PgDn` or `Ctrl+u`/`Ctrl+d` page · `g`/`G` top/bottom
- `d`/`Enter` toggle detail pane (includes `cache-hit%` and subagent count)
- `s` cycle sort (`state` → `cost` → `total_cost` → `tokens` → `ctx` → `uptime`)
- `/` live filter (provider, instance, model, title, tool, state)
- `space` pause/resume live polling · `a` toggle ended sessions · `r` refresh now
- `?` keybinding help · `Esc` close overlay / clear filter / quit · `q` quit

Piping to a file or another process automatically behaves like `--once`, so
`sloppy-toppy > snapshot.txt` works without a TTY.

## Configuration

`sloppy-toppy` works with **zero configuration** out of the box. It
auto-discovers installed runtimes and honors upstream environment variables
automatically. When customized, values resolve in strict order:

1. **Built-in defaults**
2. **Upstream env vars**: `CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `HERMES_HOME`,
   `GEMINI_DATA_DIR`, `ANTIGRAVITY_HOME`, `XDG_DATA_HOME`, `XDG_CONFIG_HOME`,
   `XDG_CACHE_HOME`, `XDG_STATE_HOME`, `NO_COLOR`
3. **Config file**: `--config` > `$SLOPPY_TOPPY_CONFIG` > `$XDG_CONFIG_HOME/sloppy-toppy/config.toml`
   *(legacy `pricing.json` is still auto-loaded for backward compatibility)*
4. **`SLOPPY_TOPPY_*` env vars**: `SLOPPY_TOPPY_PROVIDERS`, `SLOPPY_TOPPY_REFRESH`,
   `SLOPPY_TOPPY_SORT`, `SLOPPY_TOPPY_LOOKBACK`, `SLOPPY_TOPPY_NO_SPEND`, `SLOPPY_TOPPY_THEME`, etc.
5. **CLI flags**

Run `sloppy-toppy init` to generate a commented starter `config.toml`, or
`sloppy-toppy config show` to verify where every effective setting came from.

## Supported runtimes

| | **Claude Code** | **Codex** | **Hermes** | **OpenCode** | **Gemini CLI** | **Antigravity** |
|---|---|---|---|---|---|---|
| Storage | JSONL transcripts | JSONL rollouts | sqlite `state.db` | sqlite `opencode.db` | JSON chats | JSONL transcripts |
| Env override | `CLAUDE_CONFIG_DIR` | `CODEX_HOME` | `HERMES_HOME` | `XDG_DATA_HOME` | `GEMINI_DATA_DIR` | `ANTIGRAVITY_HOME` |
| Token counters | per-call (deduped) | cumulative (per-model deltas) | cumulative | per-message | per-message | per-step |
| Cost | multi-vendor catalog (+5m/1h cache) | multi-vendor catalog | reported by runtime | reported / catalog | multi-vendor catalog | multi-vendor catalog |
| Context fill | measured | measured | lower bound (`~`) | measured | measured | measured |
| Quotas (5h/7d) | opt-in `statusline` bridge | built-in `rate_limits` | — | — | — | — |
| Live `TOOL` | `tool_use` blocks | `function_call` items | `messages` table | `part` table | `toolCalls` | `tool_calls` |

**OpenRouter** surfaces as a separate remote spend strip on its own slow poll
(60s by default), enabled when `OPENROUTER_API_KEY` is set (disable with `--no-spend`).

## How it reads agents

- **Incremental polling.** File-based adapters (`claude`, `codex`, `antigravity`)
  tail transcripts incrementally via inode/offset caching so unchanged sessions
  cost a single `stat` and appended transcripts parse only newly flushed lines.
  Codex prunes old `YYYY/MM/DD` directories, and SQLite adapters reuse
  read-only (`mode=ro`) handles scoped to active sessions.
- **Sliding-window rates.** Token and cost burn rates diff cumulative counters
  over a 30s sliding window so 2s refreshes don't flicker between LLM turns.
  Finished sessions report `0.0` burn.
- **Honest unknowns & provenance.** Embedded pricing covers Anthropic, OpenAI/Codex,
  Google Gemini, DeepSeek, xAI, and Qwen, layered under `pricing update` cache
  and `[pricing.models]` overrides (preserving explicit `0.0` for local/Ollama
  models and supporting `context_window` overrides). Unlisted models still show
  `?` — never `$0.00`.
- **Subagent rollups.** Claude Code subagent transcripts (`subagents/agent-*.jsonl`)
  roll into their parent session's totals with a `[+N sub]` badge by default
  (configurable via `roll_up_subagents = false`).
- **Terminal safety.** All provider-supplied text (table rows, detail pane,
  provider errors, and `--json` fields) is stripped of 7-bit ESC and 8-bit C1
  control sequences and truncated by terminal display cell width (`go-runewidth`).
- **Read-only, always.** SQLite databases open with `mode=ro`, no adapter
  mutates runtime state, and no credentials or OS Keychain entries are read.

## Development

```sh
make check   # gofmt, go vet, go test — the full release gate
make race    # race detector (needs a C toolchain)
make cover   # per-package + total coverage
make help    # everything else
```

Tests are 100% hermetic using synthetic fixtures and stubbed HTTP transports —
nothing in the test suite touches the network or reads live home directories.

## Building a release

```sh
make snapshot                # cross-compile all targets, publish nothing
goreleaser release --clean   # tag must already be pushed
```

All four targets (`darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`)
cross-compile from a single machine with `CGO_ENABLED=0` and pure-Go `modernc.org/sqlite`.
