# AGENTS.md

Principles and hard rules for contributing to `axle`.

## 1. Product Positioning

- **General-purpose embeddable Agent Harness**: Coding is one capability, not the whole identity. Keep `runtime/`, `session/`, and `prompt/` domain-agnostic.
- **Embed-first Go SDK**: Root package `github.com/skoowoo/axle` (`axle.Open`) must stay minimal, predictable, zero-network on startup, and never implicitly read user home configs or mount `$HOME`.
- **Isolated surfaces**: CLI, TUI, ACP, and host config files belong strictly in the separate `cmd/axle` Go module and must never leak dependencies into the root SDK.

## 2. Engineering Principles

- **Simple and reliable, never over-engineered**: Prefer subtraction over addition; reject speculative abstractions, parallel engines, and unnecessary knobs.
- **Single source of truth**: Avoid duplicate implementations, dead APIs, and stale wrappers.
- **Composable by small interfaces**: Extend via small, stable interfaces and optional companion interfaces — never add breaking methods to core `runtime` interfaces.
- **Keep files focused**: Split large files by responsibility.

## 3. Hard Architectural Boundaries

- **Three Go modules (`go.work`)**: root SDK (`github.com/skoowoo/axle`, no UI/CLI/TOML deps, no `replace` directives), `agsh/` (independent shell submodule; keep the `agsh` name), and `cmd/axle/` (standalone surfaces module).
- **Pure `runtime/` kernel**: Never import `os`, `path/filepath`, or any other internal Axle package in `runtime/`.
- **Single permission boundary**: Keep `agsh/` focused on shell execution, OS sandboxing, binary path guards, and objective facts (no modes, `Allow`/`Ask`/`Deny`, or approvals); keep all permission rules, mode presets, and approval workflows in `permission/` using `runtime.PermissionAction`.
- **Linear append-only sessions**: Never add non-linear session rewind; use `Fork` for branching.
- **Prompt cache stability**: Keep system prompt static prefixes byte-stable across runs and steps; attach dynamic context as ephemeral tail reminders.
- **Autonomous sub-agents**: Always zero-approval, non-nesting, and workspace-isolated.
- **Safe workspace defaults**: Empty `Cwd` creates an isolated ephemeral temp workspace cleaned up on `Close()`.

## 4. Coding & Safety Standards

- **UTF-8 safe truncation**: Always align string slicing to `utf8.RuneStart`.
- **Path & ID safety**: Validate all external paths, IDs, and symlink targets against traversal and escape.
- **Concurrency safety**: Verify with `-race`; release locks before invoking callbacks or emitting events.
- **Keep docs in sync**: Update `README.md` and `docs/*.md` when public APIs, defaults, or boundaries change.

## 5. Verification

```sh
gofmt -w .
go vet ./... && go build ./... && go test -race -count=1 ./...
(cd cmd/axle && go vet ./... && go build ./... && go test -race -count=1 ./...)
(cd agsh && go vet ./... && go test -race -count=1 ./...) # when agsh/ changed
```

## 6. Git Rules

- **One-line commit messages only**: Single concise, imperative English line (no multi-line bodies).
- **Do not push** unless explicitly requested.
- **Do not commit** unrequested build artifacts (e.g. compiled `axle` binary).
