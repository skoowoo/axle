# AGENTS.md

First-principles guide for working on `axle`.

## 1. What `axle` Is

`axle` is an embeddable Go AI agent harness built from three `go.work` modules:

- **Root SDK** (`github.com/skoowoo/axle`): minimal-dependency Go library (`axle.Open` and `runtime.New`) with zero UI/CLI/TOML dependencies, zero implicit `$HOME` reads, and zero startup network calls.
- **`agsh/`**: standalone sandboxed shell execution submodule (AST parsing, PathGuard, OS sandbox, objective facts).
- **`cmd/axle/`**: standalone CLI, TUI, and ACP surfaces module with shared host wiring in `cmd/axle/internal/host`.

## 2. First-Principles Engineering

- **Start from the real problem, not a framework**: Write the simplest direct solution that fits the actual data flow. Prefer subtracting code over adding layers, flags, or speculative abstractions.
- **One owner per concept**:
  - `runtime/` owns the pure agent loop and narrow port interfaces (never imports `os`, `path/filepath`, or other internal Axle packages).
  - `permission/` owns all security policy, rule evaluation, mode presets, and `Controller` orchestration (never imports `workspace/`; `agsh/` stays policy-free).
  - `workspace/` owns filesystem and shell execution (`AgshExec` is a pure executor; never imports `permission/`).
  - `session/` owns linear append-only JSONL + blob storage and compaction (branch via `Fork`; never imports `tool/`).
  - `observe/` owns context inspection, dumps, and diagnostics (not `prompt/`).
  - `mcpclient/` attaches via `runtime.Extension` (never imports root `axle`).
  - `axle` (root package) is a thin assembly root with a small entry-point alias surface (`aliases.go`); advanced customization imports focused subpackages directly.
  - `cmd/axle/internal/host` owns shared CLI/TUI/ACP host services (config/policy loading, sessions, models, MCP snapshots, workspace root checks).
- **Typed contracts over string conventions**: Express cross-layer semantics through typed structs and small companion interfaces (e.g. `ToolSpec.Annotations`, `runtime.ResourceInspector`, `runtime.Extension`), never magic `Meta[...]` keys or hardcoded tool-name switches.
- **Single source of truth**: Eliminate duplicate implementations, dead wrappers, and split configuration paths.

## 3. Practical Invariants

- **Prompt cache stability**: Keep system prompt static prefixes byte-stable across runs and steps; attach dynamic state as ephemeral tail reminders.
- **Safe defaults**: Empty `Cwd` uses an isolated temp workspace cleaned up on `Close()`. Sub-agents are always zero-approval, non-nesting, and workspace-isolated.
- **Safety & concurrency**: Use UTF-8 safe slicing (`runtime.AlignUTF8End` / `AlignUTF8Start`), validate external paths/IDs/symlinks against escape, release locks before invoking callbacks or emitting events, and verify with `-race`.
- **Keep docs in sync**: Update `README.md` and `docs/*.md` whenever public APIs, defaults, or boundaries change.

## 4. Verification

```sh
gofmt -w .
go vet ./... && go build ./... && go test -race -count=1 ./...
(cd cmd/axle && go vet ./... && go build ./... && go test -race -count=1 ./...)
(cd agsh && go vet ./... && go test -race -count=1 ./...)
```

## 5. Git Rules

- **One-line commit messages**: Single concise, imperative English line (no multi-line bodies).
- **Do not push** unless explicitly requested.
- **Do not commit** unrequested build artifacts (e.g. compiled `axle` binary).
