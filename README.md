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
- **Safe by default**: Unified workspace & shell guardrails powered by [`agsh`](./docs/agsh.md) (PathGuard + shell AST + OS sandbox).
- **Long-horizon sessions**: Append-only JSONL + content-addressed `blobs/`, independent `Fork`, cache-warm rolling compaction, and on-demand `recall_history` with lexical cues.

## Architecture

```text
┌─────────────────────────────────────────────────────────────────┐
│ Surfaces                                                        │
│   CLI · TUI · ACP · Go SDK (axle.Open)                          │
└────────────────────────────────┬────────────────────────────────┘
                                 │
                                 ▼
┌─────────────────────────────────────────────────────────────────┐
│ Microkernel (runtime/)                                          │
│   Explicit State Machine · Subsystem Ports · Events · Steering  │
└──────────┬─────────────────────┬─────────────────────┬──────────┘
           │                     │                     │
           ▼                     ▼                     ▼
┌────────────────────┐ ┌────────────────────┐ ┌────────────────────┐
│ Core Subsystems    │ │ Tool & Execution   │ │ Guardrails         │
│   policy/          │ │   tool/            │ │   permission/      │
│   prompt/          │ │    ├─ dispatch/    │ │   workspace/       │
│   session/         │ │    └─ builtin/     │ │   agsh/            │
│    ├─ store/       │ │   llmprovider/     │ │                    │
│    └─ compact/     │ │   mcpclient · skill│ │                    │
└────────────────────┘ └────────────────────┘ └────────────────────┘
```

- `runtime/` is a lean orchestration microkernel with zero UI, CLI, JSON-schema, or OS dependencies—owning the explicit loop state machine, streaming, steering, suspend/resume, and narrow subsystem ports (`LLMProvider`, `SessionEngine`, `ToolDispatcher`, `PromptComposer`, `LoopPolicy`).
- Domain subsystems plug into `runtime/` cleanly: `session/` (`session/store`, `session/compact`), `tool/` (`tool/dispatch`, `tool/builtin`), `policy/`, `prompt/`, `llmprovider/`, `permission/`, `workspace/`, `agsh/`, `skill/`, `mcpclient/`, and `observe/`.
- `axle` (root package `github.com/skoowoo/axle`) is the Go SDK assembly backbone (`Open`, `Config`, `Harness`, `RunTyped[T]`, `NewSubAgentTool`), composing subsystem packages directly with zero alias wrappers (`Model`, `Prompt`, `Tools`, `Skills`, `Workspace`, `Permission`, `Policies`, `Session`, `Sinks`).
- `cmd/axle/` is a separate Go module isolating `internal/{config,host,cli,tui,acp}` and all CLI/TUI dependencies from SDK consumers.
- File tools (`read`/`edit`/`write`) run on `workspace.FS` and `bash` runs in `workspace.AgshExec` (`agsh/`), governed by a single `permission.Engine` + `agsh.PathGuard` boundary.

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
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/runtime"
)

func main() {
	h, err := axle.Open(context.Background(), axle.Config{
		Model: axle.ModelConfig{
			Router: llmprovider.RouterConfig{
				DeepSeek: llmprovider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
			},
		},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		})},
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

# Open the interactive AI workbench (auto-runs setup wizard on first launch; Shift+Tab switches permission mode, Ctrl+O toggles details)
axle
axle setup                         # Configure or update an AI provider anytime
axle models                        # List live available models

# Single-shot headless (final answer to stdout; progress/errors to stderr via -v / -vv / -vvv)
axle -p "Summarize the documents in this folder" --permission-mode readonly

# Unix pipes + structured JSON output validated against a JSON Schema
cat meeting-notes.md | axle -p "Extract action items and owners" --output-schema '{"type":"object","properties":{"summary":{"type":"string"},"actions":{"type":"array","items":{"type":"string"}}},"required":["summary","actions"]}'

# Single JSON summary or real-time NDJSON event stream for subprocess integration
axle -p "Inventory the files here and group by topic" --format json --max-steps 8 --max-duration 2m
axle -p "Inventory the files here and group by topic" --format stream-json --max-steps 8 --max-duration 2m

# Multi-turn session continuity or stateless tool-less runs
axle -p "Analyze Q4-report.csv and highlight anomalies" --session-id q4-review
axle -p "Draft an executive summary from those findings" --session-id q4-review
axle -p "Draft a concise status update" --no-workspace --no-session
```

> Local config (`~/.config/axle/config.toml`, overridable via `AXLE_CONFIG`) and default skill-directory scanning exist only in the CLI, never in `axle.Open`.

## ACP Quickstart

`axle acp` exposes Axle over **ACP v1** (newline-delimited JSON-RPC 2.0 on `stdin`/`stdout`, diagnostics on `stderr`) — the recommended integration protocol for IDEs and non-Go applications (Python, TypeScript, Rust, etc.).

```sh
# Start the stdio ACP server
axle acp
```

Minimal JSON-RPC 2.0 exchange (`initialize` → `session/new` → `session/prompt`):

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/path/to/workspace"}}
{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"<from session/new>","prompt":[{"type":"text","text":"Summarize this repo"}]}}
```

- Streams incremental `session/update` notifications (`agent_thought_chunk`, `agent_message_chunk`, `tool_call`, `tool_call_update`, `usage_update`) and interactive `session/request_permission` prompts.
- See the [ACP Integration Guide](./docs/acp.md) for the full wire contract, host architecture, and `_local.axle/*` extensions, or inspect the end-to-end reference stdio client in [cmd/axle/acp_client_test.go](./cmd/axle/acp_client_test.go).

## Documentation

| Guide | Topics |
| :--- | :--- |
| [Go SDK Embedding Guide](./docs/embed.md) | Resource-grouped `axle.Open` (`Model`, `Prompt`, `Tools`, `Skills`, `Workspace`, `Permission`, `Policies`, `Session`, `Sinks`), customization hooks, sub-agents, steering, suspend/resume |
| [CLI & Headless Integration Guide](./docs/cli.md) | Headless `-p` contract (pipes, JSONL, `--output-schema`, exit codes, guardrails), TUI, subcommands, `config.toml` |
| [ACP Integration](./docs/acp.md) | ACP v1 stdio server, host client architecture, standard methods, streaming updates, error codes, and `_local.axle/*` extensions |
| [Permissions & Security](./docs/permissions.md) | Permission modes, custom rules, sync vs. async approvals, `agsh` sandboxing, sub-agent isolation |
| [Prompt Management](./docs/prompts.md) | Cache-stable static prefix, ephemeral `<system-reminder>` context, Agent Skills, context debugging |
| [Tools & Extensions](./docs/tools.md) | Built-in workspace tools, `tool.NewFunc` / `tool.NewResultFunc`, overrides, dynamic `ToolSource`, MCP, interceptors |
| [Sessions & Compaction](./docs/sessions.md) | JSONL + `blobs/` storage, `Fork`, cache-warm rolling compaction, `recall_history`, blob GC, custom stores |
| [LLM Providers & Routing](./docs/llmprovider.md) | Built-in LLM providers, aliases, `Router.Reload`, capability normalization, dynamic auth, custom `WireCodec` |
| [`agsh` Agent Shell](./docs/agsh.md) | Sandboxed POSIX/Bash shell for AI agents (Go SDK + CLI) with Command/Path/Env guardrails and OS sandboxing |
