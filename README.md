# Axle

**Axle** is a lightweight, embeddable, code-extensible Go AI Agent Harness built for application integration:

- **Go SDK** (`github.com/skoowoo/axle` / `runtime.New`) — single-import, minimal-dependency Go SDK isolated from CLI/TUI libraries
- **CLI Headless** (`axle -p`) — invoke as a clean subprocess from Python, Node.js, CI/CD, cron, or shell pipelines
- **ACP** (`axle acp`) — JSON-RPC 2.0 stdio server for editors and non-Go clients (plus an interactive TUI via `axle`)

## Why Axle

- **Embed-first & minimal deps**: Single-import `axle.Open` — zero implicit `~/.config/axle` reads, zero home-directory scans, zero startup network calls. CLI/TUI/TOML live in the separate `cmd/axle` module, and MCP attaches opt-in via `mcpclient.WithServers`.
- **Minimal & fast**: Single Go binary, zero third-party LLM SDK bloat, fast cold starts.
- **Pluggable in Go**: Swap prompts, tools, permissions, compaction, session stores, or wire protocols via small interfaces.
- **Open protocols**: Native MCP (HTTP / SSE / Stdio), on-demand Agent Skills, and ACP v1 (JSON-RPC 2.0).
- **Safe by default**: Unified workspace & shell guardrails powered by [`agsh`](./agsh/README.md) (PathGuard + shell AST + OS sandbox).
- **Long-horizon sessions**: Append-only JSONL + content-addressed `blobs/`, independent `Fork`, and L1/L2/L3 compaction with on-demand `recall_history`.

## Architecture

```text
┌─────────────────────────────────────────────────────────────────┐
│ Surfaces                                                        │
│   CLI · TUI · ACP · Go SDK                                      │
└────────────────────────────────┬────────────────────────────────┘
                                 │
                                 ▼
┌─────────────────────────────────────────────────────────────────┐
│ Harness                                                         │
└────────────────────────────────┬────────────────────────────────┘
                                 │
                                 ▼
┌─────────────────────────────────────────────────────────────────┐
│ Core Runtime                                                    │
│   Agent Loop · Events · Interceptors                            │
└─────────┬──────────────────────┬──────────────────────┬─────────┘
          │                      │                      │
          ▼                      ▼                      ▼
┌───────────────────┐  ┌───────────────────┐  ┌───────────────────┐
│ Capabilities      │  │ Safety            │  │ Context           │
│   LLM Providers   │  │   Permission      │  │   Prompt          │
│   Tools           │  │   FS / Exec       │  │   Session         │
│   MCP             │  │   agsh            │  │                   │
│   Skills          │  │                   │  │                   │
└───────────────────┘  └───────────────────┘  └───────────────────┘
```

- `runtime/` is a pure orchestration kernel with zero UI, CLI, or OS dependencies.
- `axle` (root package `github.com/skoowoo/axle`) assembles `runtime/` with sensible defaults into a single-import, minimal-dependency Go SDK; optional capabilities like `mcpclient` plug in via `axle.Option`.
- `cmd/axle/` is a separate Go module isolating `internal/{cli,tui,acp,config}` and all CLI/TUI dependencies from SDK consumers.
- File tools (`read`/`edit`/`write`) run on `workspace.FS` and `bash` runs in `agsh/`, sharing one `agsh.PathGuard` + `permission/` boundary.

## Go SDK Quickstart

```sh
go get github.com/skoowoo/axle
```

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle"
)

func main() {
	h, err := axle.Open(context.Background(), axle.Config{
		Router: axle.RouterConfig{
			DeepSeek: axle.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
		},
		Sink: axle.EventSinkFunc(func(ev axle.Event) {
			if ev.Type == axle.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		}),
	})
	if err != nil {
		panic(err)
	}
	defer h.Close()

	if _, err := h.RunText(context.Background(), "demo", "Introduce yourself in one sentence."); err != nil {
		panic(err)
	}
}
```

See the [Go SDK Embedding Guide](./docs/embed.md) for full SDK integration, or call `runtime.New` directly to assemble from scratch.

## CLI Headless Quickstart

```sh
# Install directly (or build from source: go build -o axle ./cmd/axle)
go install github.com/skoowoo/axle/cmd/axle@latest
export DEEPSEEK_API_KEY="sk-..."   # or ANTHROPIC / OPENAI / GEMINI / OPENCODE / AXLE_COMPAT_*

# Single-shot headless (final answer to stdout; progress/errors to stderr via -v / -vv / -vvv)
axle -p "Summarize this repo" --permission-mode readonly

# Unix pipes + structured JSON output validated against a JSON Schema
git diff | axle -p "Review this diff" --output-schema '{"type":"object","properties":{"risk":{"type":"string"},"issues":{"type":"array","items":{"type":"string"}}},"required":["risk","issues"]}'

# Single JSON summary or real-time NDJSON event stream for subprocess integration
axle -p "List all Go packages" --format json --max-steps 8 --timeout 2m
axle -p "List all Go packages" --format stream-json --max-steps 8 --timeout 2m

# Multi-turn session continuity or stateless tool-less runs
axle -p "Analyze runtime/loop.go" --session-id review-42
axle -p "Now list the concurrency risks" --session-id review-42
axle -p "Draft a release note" --no-workspace --no-session

# Interactive TUI, live models, and ACP server
axle                               # Interactive TUI (type / to browse commands)
axle models                        # List live available models
axle acp                           # Run as ACP v1 server over stdio
```

> Local config (`~/.config/axle/config.toml`, overridable via `AXLE_CONFIG`) and default skill-directory scanning exist only in the CLI, never in `axle.Open`.

## Documentation

| Guide | Topics |
| :--- | :--- |
| [Go SDK Embedding Guide](./docs/embed.md) | `axle.Open`, long-lived servers, tools/skills/MCP, structured output, sub-agents, steering, suspend/resume |
| [CLI & Headless Integration Guide](./docs/cli.md) | Headless `-p` contract (pipes, JSONL, `--output-schema`, exit codes, guardrails), TUI, subcommands, `config.toml` |
| [Permissions & Security](./docs/permissions.md) | Permission modes, custom policies, sync vs. async approvals, `agsh` sandboxing, sub-agent isolation |
| [Prompt Management](./docs/prompts.md) | Cache-stable static prefix, ephemeral `<system-reminder>` context, Agent Skills, context debugging |
| [Tools & Extensions](./docs/tools.md) | Built-in workspace tools, `NewFuncTool` / `NewTypedTool`, overrides, dynamic `ToolSource`, MCP, interceptors |
| [Sessions & Compaction](./docs/sessions.md) | JSONL + `blobs/` storage, `Fork`, L1/L2/L3 compaction, `recall_history`, blob GC, custom stores |
| [Providers & Routing](./docs/providers.md) | Built-in providers, aliases, `Router.Reload`, capability normalization, dynamic auth, custom `WireCodec` |
| [ACP Integration](./docs/acp.md) | ACP v1 stdio server, standard methods, events, and `_local.axle/*` extensions |
| [`agsh` Agent Shell](./agsh/README.md) | Sandboxed POSIX/Bash shell for AI agents (Go SDK + CLI) with Command/Path/Env guardrails and OS sandboxing |
