# AGENTS.md

Guidelines for AI coding agents and human contributors working in the `axle` repository.

## 1. Product Positioning

- **General-purpose assistant Agent Harness**: Axle is a lightweight, embeddable Go SDK for building autonomous assistant agents (personal assistant, research, planning, automation, coding). Coding is **one capability**, not the whole identity — do not hardcode coding-only assumptions into `runtime/`, `session/`, or `prompt/`.
- **Embed-first DX**: `axle.Open` (root package `github.com/skoowoo/axle`) is the primary entry point for Go hosts. It must stay minimal, predictable, zero-network on startup (preset metadata lookup only), and **never** implicitly read `~/.config/axle` or scan user home directories.
- **Reference surfaces**: `cmd/axle` (its own Go module `github.com/skoowoo/axle/cmd/axle`) isolates `internal/cli`, `internal/tui`, `internal/acp`, and `internal/config` so CLI/TUI/TOML dependencies never leak into the root Go SDK module (`github.com/skoowoo/axle`). Host-specific config files, directory scanning, and UI state stay strictly inside `cmd/axle/internal/`.

## 2. Core Engineering Principles

- **Simple and reliable, never over-engineered**: Prefer subtraction over addition. Reject speculative abstractions, parallel engines doing the same job, and unnecessary config knobs.
- **Clean encapsulation, zero redundancy**: Keep one single source of truth per concern. Remove duplicate implementations, dead APIs, and stale wrappers promptly.
- **Pluggable by design**: Extend behavior through small, composable `runtime` interfaces (`Provider`, `Tool`/`ToolSource`, `SessionStore`, `PromptComposer`, `TurnReminder`, `StepReminder`, `PermissionPolicy`, `Approver`, `Compactor`, `CompactTrigger`, `StopCondition`, `EventSink`, `ModelInterceptor`, `ToolInterceptor`).
- **Keep files focused**: Split overly large monolithic files by responsibility rather than letting single files grow past readability.

## 3. Layered Architecture & Hard Boundaries

```text
Surfaces (cmd/axle module: internal/cli · internal/tui · internal/acp · internal/config)
   ↓
Go SDK (root package axle: axle.go)
   ↓
Core Runtime (runtime)
   ↓
Capabilities (provider · tool · mcpclient [opt-in axle.Option] · skill)
Safety       (permission · workspace · agsh [submodule])
Context      (prompt · session)
```

Follow these hard architectural invariants:

- **Three Go modules (`go.work`)**:
  - Root `github.com/skoowoo/axle`: pure Go SDK (no BubbleTea/Lipgloss/Cobra/TOML deps, no `replace` directives in `go.mod`).
  - `agsh/` (`github.com/skoowoo/axle/agsh`): independent agent shell module; keep the `agsh` name unchanged.
  - `cmd/axle/` (`github.com/skoowoo/axle/cmd/axle`): standalone CLI/TUI/ACP binary module isolating all UI/CLI/TOML deps and `internal/{cli,tui,acp,config}`.
- **Root Go SDK stability (`axle.go`)**: Keep `github.com/skoowoo/axle` as the single minimal-import stable entry point. Never add breaking methods to core `runtime` interfaces (use optional extension interfaces instead); keep optional heavy integrations like `mcpclient` decoupled from root `axle` via `axle.Option` (`mcpclient.WithServers`).
- **`runtime/` purity**: `runtime` is a pure orchestration kernel. It must **never** import `os`, `path/filepath`, or any other internal Axle package.
- **Permissions (`permission/`)**: Keep `permission` as a thin adapter (`ModeReadOnly` / `ModeSupervised` / `ModeStandard` / `ModePermissive`, `FileConfig`, `ApplyModeToEngine`, `NewAgshPolicy`, `NewModePolicy`, `DenyOnAsk`). Do not re-introduce parallel rule engines; file/command rules belong in `agsh.FileConfig`, custom tool/MCP rules belong in `runtime.PermissionPolicyFunc`, and approval interaction belongs in `runtime.Approver`.
- **Sessions (`session/`)**: Strictly monotonic append-only linear JSONL logs with content-addressed `blobs/<sha256>` and self-healing `index.json` (protected by `.index.lock`). Do not add non-linear session rewind; use `Fork` for branching.
- **Prompt caching (`prompt/`)**: Keep `SystemPrompt.StaticPrefix` byte-stable across turns and steps. Attach per-turn (`RunInput.Reminder`, `TurnReminder`) or single-step transient (`StepReminder`) dynamic context as ephemeral tail `<system-reminder>` messages.
- **Sub-agents (`runtime/subagent.go`, `tool/subagent.go`, `axle.go`)**: Positioned for autonomous, low-harm, isolated work — always zero-approval (no `Approver`, no `ask_user`, no `Suspend`), structurally forbidden from nesting, isolated in per-invocation ephemeral temporary workspaces, with automatic usage/budget rollup and `EventSubAgent` forwarding.
- **Workspace defaults (`axle.go`)**: When `Cwd` is empty and workspace is not disabled, `axle.Open` creates an isolated ephemeral temp workspace cleaned up on `Close()`. Never mount `$HOME` implicitly.

## 4. Coding & Safety Standards

- **UTF-8 safe truncation**: Never slice Go strings by raw byte offset without aligning to `utf8.RuneStart` — CJK/multi-byte text must remain valid UTF-8 after truncation.
- **Path & ID safety**: Validate all externally supplied relative paths, session IDs, and symlink targets against path traversal (`..`, absolute paths, symlink escape).
- **Concurrency safety**: Protect shared state cleanly and verify with `-race`; release locks before invoking external callbacks or forwarding events.
- **Keep docs in sync**: Update `README.md` and `docs/*.md` whenever public APIs, defaults, or architectural boundaries change.

## 5. Verification Before Finishing

Run formatting, static analysis, build, and race-enabled tests before committing:

```sh
gofmt -w .
go vet ./...
go build ./...
go test -race -count=1 ./...
(cd cmd/axle && go vet ./... && go build ./... && go test -race -count=1 ./...)
```

If `agsh/` was modified, also verify the submodule:

```sh
(cd agsh && go vet ./... && go test -race -count=1 ./...)
```

## 6. Git & Commit Rules

- **One-line commit messages only**: Write a single concise, imperative English summary line (no multi-line bullet bodies).
  - Good: `Remove session Rewind and harden Context layer`
  - Bad: multi-paragraph or bulleted commit messages
- **Do not push** to remote unless explicitly asked by the user.
- **Do not commit** unrequested build artifacts (e.g., compiled `axle` binary).
