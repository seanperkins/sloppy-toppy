---
schemaVersion: 1
slug: sloppy-toppy
title: "sloppy-toppy"
tagline: "top for your AI agents: token burn, context fill, quota headroom and stuck detection."
why: "Running multiple AI coding agents in parallel makes it easy to lose track of token burn, context fill, quota headroom or a session that silently stalled. I wanted something like top in a single static Go binary that watches Claude Code, Codex, Hermes, OpenCode, Gemini CLI and Antigravity side by side."
kind: tool
tags: ["cli", "ai-agents", "go"]
launched: 2026-08-04
links:
  repo: https://github.com/seanperkins/sloppy-toppy
  other:
    - label: Releases
      url: https://github.com/seanperkins/sloppy-toppy/releases
palette:
  source: "sloppy-toppy, internal/tui/tui.go: light (ANSI 254, 253, 234, 246; muted darkened to ANSI 240 and accent to ANSI 22 for 4.5:1) and dark (ANSI 236, 237, 252, 240, 42; muted lightened to ANSI 248 for 4.5:1)."
  light:
    ground: "#e4e4e4"
    surface: "#dadada"
    ink: "#1c1c1c"
    muted: "#585858"
    rule: "#949494"
    accent: "#005f00"
  dark:
    ground: "#303030"
    surface: "#3a3a3a"
    ink: "#d0d0d0"
    muted: "#a8a8a8"
    rule: "#585858"
    accent: "#00d787"
facts:
  platform: ["macOS", "Linux"]
  tech: ["Go", "Bubble Tea"]
  license: MIT
  builtWith: "Go, written with Claude Code"
---

- A live terminal monitor for AI agents across Claude Code, Codex, Hermes, OpenCode, Gemini CLI and Antigravity.
- Shows tokens per second, context window fill, dollars per hour, subscription quota headroom with pace forecasts, and active/waiting/stuck/idle status.
- Flags unattended agents that stop making progress, with optional desktop notifications, webhook alerts, and interactive session drill-down.
- Zero-config auto-discovery with `init`, `doctor`, JSON/NDJSON streaming, and compact `statusline` / `tmux` output formats.
- Ships as a single static binary for macOS and Linux, verified against release checksums.
