# Axle

**Axle** is a lightweight, embeddable, code-extensible Go AI Agent Harness built for application integration:

- **Go SDK** (`github.com/skoowoo/axle` / `runtime.Run`) — single-import, minimal-dependency Go SDK isolated from CLI and TUI libraries
- **CLI Headless** (`axle -p`) — invoke as a clean subprocess from Python, Node.js, CI/CD, cron, or shell pipelines
- **ACP** (`axle acp`) — JSON-RPC 2.0 stdio server for editors and non-Go clients (plus an interactive TUI via `axle`)

## Why Axle

- **Embed-first & minimal dependencies**: `axle.Open` never reads `~/.config/axle`, never scans home directories, and makes zero network calls on startup. CLI, TUI, ACP, and TOML config live in the separate `cmd/axle` module; MCP attaches opt-in only when enabled.
- **Minimal & fast**: Single Go binary, zero third-party LLM SDK bloat, fast cold starts.
- **Pluggable in Go**: Swap prompts, tools, permissions, policies, compaction, session stores, or LLM protocols through small, typed interfaces.
- **Open protocols**: Native MCP tools (HTTP / SSE / Stdio), on-demand Agent Skills, and ACP v1 (JSON-RPC 2.0).
- **Safe by default**: Unified workspace and shell guardrails powered by [`agsh`](./docs/agsh.md) (path boundaries, shell AST inspection, and OS kernel sandboxing).
- **Long-horizon sessions**: Append-only JSONL logs with automatic rotation, content-addressed blob storage, independent session forking, cache-warm rolling compaction, and on-demand history recall.

## Architecture

Axle is structured as a **zero-dependency microkernel** surrounded by **autonomous domain subsystems** and assembled by a **single SDK facade**:

```text
┌─────────────────────────────────────────────────────────────────┐
│ Surfaces                                                        │
│   CLI · TUI · ACP (cmd/axle)    │    Go SDK (axle.Open/Harness) │
└─────────────────────────────────┴───────────────┬───────────────┘
                                                  │
                                                  ▼
┌─────────────────────────────────────────────────────────────────┐
│ Microkernel & Shared ABI (runtime/)                             │
│   Stateless Loop · 4 Narrow Ports (Model / Conversation /       │
│   Tools / Policy) + Optional Inbox · Go Standard Library Only   │
└──────────┬─────────────────────┬─────────────────────┬──────────┘
           │                     │                     │
           ▼                     ▼                     ▼
┌────────────────────┐ ┌────────────────────┐ ┌────────────────────┐
│ State & Governance │ │ Model & Tooling    │ │ Guardrails         │
│   session/         │ │   llmprovider/     │ │   permission/      │
│   policy/          │ │   prompt/          │ │   workspace/       │
│   observe/         │ │   tool/            │ │   agsh/            │
│                    │ │   skill · mcpclient│ │                    │
└────────────────────┘ └────────────────────┘ └────────────────────┘
```

- **Microkernel (`runtime/`)**: Runs the stateless dialogue loop (`history → model → optional tool batch → history`) and defines the shared contracts (messages, events, session records, tool specs, policy decisions). It imports only the Go standard library—no filesystem, no network, no external dependencies.
- **Autonomous Subsystems**: Each domain package owns one responsibility and depends only on `runtime/`—never on root `axle` and never on sibling subsystems:
  - `llmprovider/` handles multi-provider HTTP/SSE streaming, routing, retries, and unified stream assembly.
  - `prompt/` composes cache-stable system prompts and ephemeral tail reminders as a model middleware.
  - `session/` owns per-session serialization locks, append-only persistence, automatic compaction, history recall, and suspend checkpoints.
  - `tool/` owns the tool registry, built-in workspace tools, and two-phase parallel/exclusive wave execution.
  - `policy/` governs step caps, shared token budgets across main and sub-agents, timeouts, failure cutoffs, and wrap-up notices.
  - `permission/`, `workspace/`, and `agsh/` enforce security boundaries cleanly split between permission rules and OS/shell mechanics.
  - `skill/`, `mcpclient/`, and `observe/` add on-demand Agent Skills, opt-in MCP tools, and model-call context recording/dumping.
- **Single SDK Facade (`axle`)**: Root package `github.com/skoowoo/axle` assembles subsystems into `*axle.Harness` with safe defaults, typed structured output, live steering, and isolated sub-agents.
- **Host Module (`cmd/axle/`)**: A separate Go module hosting the CLI, interactive TUI, and ACP server on top of `*axle.Harness`.

## Quickstart

### Go SDK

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

See the [Go SDK Embedding Guide](./docs/embed.md) for full SDK usage and runnable files in [`examples/`](./examples/).

### CLI & Headless Mode

```sh
# Install directly (or build from source: go build -o axle ./cmd/axle)
go install github.com/skoowoo/axle/cmd/axle@latest

# Open the interactive TUI workbench (runs setup wizard on first launch)
axle

# Single-shot headless prompt (final answer to stdout; diagnostics to stderr via -v / -vv / -vvv)
axle -p "Summarize the documents in this folder" --permission-mode readonly

# Pipe input + enforce structured JSON output
cat meeting-notes.md | axle -p "Extract action items and owners" \
  --output-schema '{"type":"object","properties":{"summary":{"type":"string"},"actions":{"type":"array","items":{"type":"string"}}},"required":["summary","actions"]}'

# Machine-readable JSON summary or real-time NDJSON event stream
axle -p "Inventory the files here" --format json --max-steps 8 --max-duration 2m
axle -p "Inventory the files here" --format stream-json --max-steps 8 --max-duration 2m
```

> Local config (`~/.config/axle/config.toml`, overridable via `AXLE_CONFIG`) and default skill-directory scanning exist only in the CLI, never in `axle.Open`.

### ACP Server

`axle acp` exposes Axle over **ACP v1** (newline-delimited JSON-RPC 2.0 on `stdin`/`stdout`, diagnostics on `stderr`) for editors and non-Go applications.

```sh
axle acp
```

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/path/to/workspace"}}
{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"<from session/new>","prompt":[{"type":"text","text":"Summarize this repo"}]}}
```

See the [ACP Integration Guide](./docs/acp.md) for the full wire contract and reference client.

## Documentation

| Guide | Topics |
| :--- | :--- |
| [Go SDK Embedding Guide](./docs/embed.md) | `axle.Open` & `*axle.Harness`, server lifecycle pattern, events, structured output, sub-agents, steering, suspend/resume, bare-metal `runtime.Run` |
| [CLI & Headless Integration Guide](./docs/cli.md) | Headless `-p` contract (pipes, JSON/NDJSON, `--output-schema`, exit codes, guardrails), TUI, subcommands, `config.toml` |
| [ACP Integration](./docs/acp.md) | ACP v1 stdio server, host architecture, standard methods, streaming updates, error codes, `_local.axle/*` extensions |
| [Permissions & Security](./docs/permissions.md) | Two-layer security model, four permission modes, custom rules & checkers, sync vs. async approvals, sub-agent isolation |
| [Prompt Management](./docs/prompts.md) | Cache-stable static prefix, ephemeral `<system-reminder>` context, Agent Skills, context inspection & dumping |
| [Tools & Extensions](./docs/tools.md) | Built-in workspace tools, two-phase wave scheduling, custom Go tools, overrides, dynamic `ToolSource`, MCP tools, interceptors |
| [Sessions & Compaction](./docs/sessions.md) | Append-only JSONL + `archive/` + `blobs/`, forking, rolling cache-warm compaction, `recall_history`, custom stores |
| [LLM Providers & Routing](./docs/llmprovider.md) | Built-in providers, routing & aliases, hot reload, capability normalization, error classification, custom gateways |
| [`agsh` Agent Shell](./docs/agsh.md) | Sandboxed POSIX/Bash shell for AI agents (Go SDK + CLI) with path/command/env guardrails and OS sandboxing |
