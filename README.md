# Axle

**Axle** is a lightweight, embeddable, code-extensible Go AI Agent Harness.  
Embed it directly as a **Go SDK**, or use the included **CLI / TUI / ACP** reference hosts.

## Why Axle

- **Embed-first**: Explicit configuration via `harness.Open` — zero implicit `~/.config/axle` reads, zero home-directory scans, zero startup network calls.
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
- `harness/` assembles `runtime/` with sensible defaults into an embeddable Go SDK.
- `cli/`, `tui/`, and `acp/` are reference hosts isolating local config files and directory scanning.
- File tools (`read`/`glob`/`grep`/`edit`/`write`) run on `workspace.FS` and `bash` runs in `agsh/`, sharing one `agsh.PathGuard` + `permission/` boundary.

## Go SDK Quickstart

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle/harness"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
)

func main() {
	h, err := harness.Open(context.Background(), harness.Config{
		Router: provider.RouterConfig{
			DeepSeek: provider.EndpointConfig{APIKey: os.Getenv("DEEPSEEK_API_KEY")},
		},
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventTextDelta {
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

See the [Embedding Guide](./docs/embed.md) for full SDK integration, or call `runtime.New` directly to assemble from scratch.

## CLI Quickstart

```sh
go build -o axle ./cmd/axle
export DEEPSEEK_API_KEY="sk-..."   # or ANTHROPIC / OPENAI / GEMINI / OPENCODE / AXLE_COMPAT_*

./axle                             # Interactive TUI (Ctrl+K models, Ctrl+R sessions, / commands)
./axle -p "Summarize this repo"    # Headless single-shot (final answer to stdout; add -v / --format json)
./axle models                      # List live available models
./axle acp                         # Run as ACP v1 server over stdio
```

> Local config (`~/.config/axle/config.toml`) and default skill-directory scanning exist only in the CLI, never in `harness.Open`.

## Documentation

| Guide | Topics |
| :--- | :--- |
| [Embedding Guide](./docs/embed.md) | `harness.Open`, lifecycle, tools/skills/MCP, structured output, sub-agents, steering, suspend/resume |
| [Permissions & Security](./docs/permissions.md) | Permission modes, custom policies, sync vs. async approvals, `agsh` sandboxing, sub-agent isolation |
| [CLI Guide](./docs/cli.md) | Interactive TUI, headless `-p` mode, subcommands, and `config.toml` |
| [Prompt Management](./docs/prompts.md) | Cache-stable static prefix, ephemeral `<system-reminder>` context, Agent Skills |
| [Tools & Extensions](./docs/tools.md) | Built-in workspace tools, `NewFuncTool`, overrides, dynamic `ToolSource`, MCP, interceptors |
| [Sessions & Compaction](./docs/sessions.md) | JSONL + `blobs/` storage, `Fork`, L1/L2/L3 compaction, `recall_history`, custom stores |
| [Providers & Routing](./docs/providers.md) | Built-in providers, aliases, capability normalization, dynamic auth, custom `WireCodec` |
| [ACP Integration](./docs/acp.md) | ACP v1 stdio server, standard methods, events, and `_local.axle/*` extensions |
| [`agsh` Agent Shell](./agsh/README.md) | Sandboxed POSIX/Bash shell for AI agents (Go SDK + CLI) with Command/Path/Env guardrails and OS sandboxing |
