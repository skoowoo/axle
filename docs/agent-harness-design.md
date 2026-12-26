# Axle Agent Harness Design Document

> [!NOTE]
> **Archival Design Document**: This is an early M1 architecture and design spec kept for historical context. Some package paths, APIs, and details have evolved since it was written. For current documentation, see [`../README.md`](../README.md) and the up-to-date guides: [Embedding Guide](./embed.md), [Permissions & Security](./permissions.md), [CLI Guide](./cli.md), [Sessions & Compaction](./sessions.md), and [ACP Integration](./acp.md).

> Status: M1 MVP scaffolded (v1.0)  
> Official Name: `axle` (independent submodule `axle/`, `github.com/skoowoo/axle`)  
> Tech Stack: Go (zero reverse dependencies on Hylo)  
> Communication Protocol: ACP (Agent Client Protocol, JSON-RPC 2.0)

This document defines the product capabilities, system architecture, ACP protocol mapping, and independent Hylo integration plan for a new **Agent Harness**. The goal is to replace `pi` as the default/recommended local agent execution runtime in Hylo, while also offering it externally to developers as a **standalone CLI + Go SDK** for embedding and extension.

---

## 1. Background and Goals

### 1.1 Why Replace Pi

Hylo's existing `internal/agent` adapter layer supports multiple external CLIs, including Claude Code, Codex, OpenCode, Cursor Agent, Copilot CLI, Pi, and Agy. Among these, Pi has been the closest fit for Hylo as a lightweight multi-model harness (native `--mode rpc`, host pre-allocated `--session-id`, multimodal images, multi-provider support, reasoning effort levels), yet deep integration with Hylo has exposed structural friction:

| Pain Point | Current State in Hylo | New Harness Target |
| :--- | :--- | :--- |
| **Distribution & Cross-Platform Support** | `internal/agent/installer/pi.go` only supports macOS; relies on external scripts/runtimes, clashing with Hylo's single-binary Go Server (macOS / Linux / Docker) | Single Go binary, native cross-compilation across platforms, millisecond cold start, zero runtime dependencies |
| **Disk Pollution from MCP Injection** | `internal/agent/mcp_inject.go` must write `<cwd>/.pi/mcp.json` and pass `-a`, working around concurrent runs via `${HYLO_RUN_ID}` | Pure in-memory injection via ACP `session/new` `mcpServers` or CLI flags; zero disk pollution |
| **Fragmented System Prompt Handling** | `internal/agent/instructions.go` passing `--system-prompt` overrides built-in tool guidelines, requiring hardcoded re-injection of `piToolGuidelines`; refreshing requires restarting the process | Separate `append` vs. `replace` modes that preserve tool/skill declarations; dynamic refresh within an active ACP session |
| **Headless Blocking & Noise** | `internal/agent/pi_session.go` must intercept `extension_ui_request` and reply with cancellation; `exec_chat.go` must filter stderr noise on new sessions | Zero blocking modal prompts in Headless/ACP modes; governed by explicit permission policies; strictly pure protocol stream on stdout with no expected noise |
| **No Reuse or Embedding** | Cold-starts a subprocess on every turn (re-scanning skills + reconnecting MCP); difficult for external developers to embed in Go applications | Ships as **Standalone CLI / ACP Server / Go SDK** simultaneously; supports long-lived worker process reuse in the future |

### 1.2 Core Principles

Following **`Agent = Model + Minimal Harness + Open Protocols`**:

1. **Lightweight**: Minimal core, restrained built-in toolset, low-token base System Prompt (< 1K tokens), zero heavy runtime dependencies, and fast cold starts.
2. **Integrable**: Decoupled communication with hosts (Hylo, IDEs, other apps) via standard **ACP (JSON-RPC 2.0)**; UI-free **SDK** distributed as an independent Go module.
3. **Code-Level Customizability (Code-over-Config & IoC)**: The core is a razor-thin state-machine orchestrator; all policy, IO, storage, compaction, routing, and permission decision points are abstracted into small, orthogonal Go interfaces. **Batteries-included defaults work out of the box, while any stage can be directly replaced or wrapped (decorated) in Go code** rather than piling up sprawling configuration files.
4. **Protocol-Driven Extensibility (Open Protocols)**: External ecosystem integration is decoupled through **MCP + Agent Skills + ACP**, avoiding lock-in to any single language or vendor.

### 1.3 Explicit Non-Goals

To prevent kernel bloat, the following capabilities are **out of scope** for this harness:

- Multi-agent orchestration / swarm scheduling (owned by higher-level frameworks or hosts)
- Knowledge bases, long-term memory, scheduled triggers, or chat channel connectors (owned by Hylo Server)
- Proprietary UI card protocols tied to a specific frontend or desktop framework
- Proprietary workflows locked to a single LLM vendor

---

## 2. Module Positioning and Repository Layout

To balance **convenient co-development inside Hylo** with **standalone installation and SDK distribution**, the project is structured as an **independent Go submodule inside the Hylo repository**:

```text
hylo/
├── go.mod                          # Main Hylo module (github.com/hardhacker/hylo)
├── go.work                         # Local multi-module workspace (optional, not required by CI)
├── cmd/hylo/                       # Main Hylo binary
├── internal/agent/                 # Hylo-side agent adapter layer and installer
└── axle/                           # Independent submodule
    ├── go.mod                      # Independent module (github.com/skoowoo/axle)
    ├── cmd/axle/main.go            # CLI / TUI / ACP Server entrypoint
    ├── runtime/                    # Public Go SDK: Agent, Loop, Options, Events
    ├── harness/                    # Host wiring: Open, Config, default tools, and MCP
    ├── provider/                   # Provider interface + built-in implementations (Anthropic/OpenAI/Gemini/Compat)
    ├── tool/                       # Tool interface + built-in tools
    ├── session/                    # Append-Only JSONL SessionStore
    ├── compact/                    # Default CompactTrigger / Compactor
    ├── permission/                 # Default PermissionPolicy
    ├── env/                        # FS / Exec (agsh)
    ├── mcpclient/                  # MCP Client (reusing modelcontextprotocol/go-sdk)
    ├── skills/                     # Lazy-loading Agent Skills discovery
    ├── acp/                        # ACP (JSON-RPC 2.0) protocol layer
    ├── cli/                        # CLI wiring and Headless mode
    └── tui/                        # Interactive terminal UI (fully decoupled from core)
```

### Independence Constraints

- **Zero reverse dependencies**: `axle/` must never `import` any package from the main Hylo module (including `internal/*`), ensuring it can be packaged independently or split into its own repository at any time.
- **Independent installation and versioning**: Distributed as standalone release binaries; the main Hylo binary downloads, installs, and upgrades it on demand via `internal/agent/installer` rather than bundling it into the `hylo` binary.
- **External developer consumption**:
  - CLI: `brew install ...` / `curl | sh` / `go install github.com/skoowoo/axle/cmd/axle@latest`
  - SDK: `go get github.com/skoowoo/axle`

---

## 3. Product Capabilities Overview

### 3.1 Multi-Surface Execution Modes (Surfaces)

| Mode | Command Example | Positioning & Use Cases |
| :--- | :--- | :--- |
| **Interactive CLI (TUI)** | `axle` | Interactive developer terminal usage: streaming text/collapsible thinking, tool execution views, `/model`, `/reasoning`, `/resume`, `/new`, `/compact` |
| **Headless One-shot** | `axle -p "..." [--format json\|text]` | Scripts, CI/CD, and single-shot pipelines; supports reading prompts from stdin |
| **ACP Server** | `axle acp` | For ACP-compatible clients such as Hylo and Zed, communicating bidirectionally over `stdio` via JSON-RPC 2.0 |
| **Embedded Go SDK** | `runtime.New(opts...)` | Directly embed the core execution loop inside Go applications with custom Provider / Tool / SessionStore / Hooks |

### 3.2 Model and Multimodal Layer (Model & Provider)

- **Unified addressing**: Uses `provider/model` identifiers (e.g., `anthropic/claude-sonnet-4-5`, `openai/gpt-5`, `google/gemini-2.5-pro`, `openai-compat/<model>`).
- **Built-in Providers**:
  - Anthropic Messages API (native Prompt Caching and Extended Thinking)
  - OpenAI Responses / Chat Completions API (including Reasoning Effort and OpenAI-compatible local/proxy endpoints such as Ollama and OpenRouter)
  - Google Gemini API (including Thinking Budget / Level)
- **Unified reasoning intensity abstraction**: Provides `default / off / minimal / low / medium / high / xhigh / max` levels, mapped and safely degraded by each provider adapter.
- **Native multimodal input**: Passed uniformly via content blocks (`text`, `image`), supporting local file paths or Base64 (with built-in size, MIME, and path safety validation).
- **Machine-readable model discovery**: `axle models --json` outputs a structured manifest of models and capabilities (vision support, reasoning support, context window size), replacing brittle text table parsing.
- **Granular usage telemetry**: Reports `inputTokens`, `outputTokens`, `cacheReadTokens`, `cacheWriteTokens`, `ttftMs`, and `durationMs` per turn.

### 3.3 Minimal Built-in Tools and Safety Boundaries (Tools & Policy)

- **Built-in tools**:
  - `read`: Reads files by line range (with text and image sniffing) to avoid blowing up context in a single read.
  - `glob` / `grep`: Read-only search tools so the model does not need to spawn bash just to locate files.
  - `edit`: Localized edits based on exact snippet replacement, supporting batched edits in a single call.
  - `write`: Creates new files or overwrites entire files.
  - `bash`: Controlled shell execution (supports timeouts, output truncation, cancellation, and process group cleanup).
- **Workspace boundaries**:
  - Strictly scoped to the session `cwd`, with explicit opt-in for extra directories via `--add-dir` (and ACP parameters).
- **Structured tool metadata**:
  - Tool execution events include standardized `locations` / file paths and action types (`read` / `write`), allowing host audit mechanisms like Hylo's `NoteAccessTracker` to work without regex-guessing shell commands.
- **Permission policy (`PermissionPolicy`)**:
  - Rule tiers: `allow` / `ask` / `deny` (matched by tool name, path prefix, and shell AST command classification/rules); both `safe` and `readonly` automatically allow commands verified as purely read-only by the shell AST (e.g., `git log` / `git status`).
  - Approval routing: Interactive (TUI), Headless, and ACP are uniformly governed by `axle`'s dedicated declarative `agsh` guard configuration (`--shell-config` → `<cwd>/.axle/agsh.json` → `~/.config/axle/agsh.json`, falling back to the built-in general-purpose agent safety baseline when unconfigured) covering file tools and `bash`. Routine workspace reads/writes and safe tools are auto-allowed; system-level red lines (out-of-workspace writes, privilege escalation, sensitive secrets, `.git/hooks` / `.git/config` / `.axle/agsh.json`) are hard-denied; high-impact yellow lines (`rm -rf`, `git push`, `git reset --hard`, etc.) open a confirmation prompt in TUI, send `session/request_permission` in ACP, and fail closed automatically in Headless mode — **never hanging**.

### 3.4 Session and Context Engine (Session & Context)

- **Host-friendly session identity**:
  - Supports host pre-allocated UUIDs (loads if present, creates silently if absent, with no warning noise), as well as harness-generated IDs returned to the caller.
  - Supports stateless execution via `--no-session`.
- **Linear Append-Only JSONL + Externalized Blobs + Self-Healing Index**:
  - Every record carries a unique `id` and monotonic `seq`, preserving a strictly linear, immutable log; large tool outputs (> 16 KiB) and images are automatically externalized to content-addressed `blobs/<sha256>` files; reads hydrate only the active window; `index.json` automatically rebuilds itself if corrupted.
  - **Lossless rewind and independent forking**: `Rewind` appends a `RecordRewind` cursor to roll back the effective timeline without mutating the original log; `Fork` copies the effective history prefix into a standalone new session (preserving `ForkedFrom` lineage while sharing blobs zero-copy).
- **Three-tier context compaction (L1 + L2 + L3)**:
  - **L1 Zero-Cost Pruning (60%)**: When estimated usage reaches 60% of the context window, appends a `RecordPrune` record that folds large older tool outputs outside the protected tail window into placeholder hints referencing `record_id`, with zero LLM calls.
  - **L2 Rolling Checkpoint + Tail Preservation (80% / manual `/compact` / overflow fallback)**: Preserves a recent intact tail window (~1/6 of the context window aligned on `RoleUser` boundaries) and incrementally updates a rolling Checkpoint using a general-purpose 6-dimension schema.
  - **L3 On-Demand History Recall (`recall_history`)**: Dynamically injects the read-only `recall_history` tool only after L1/L2 compaction has occurred, supporting timeline indexing, keyword search, and full record retrieval by `record_id` (transparently hydrating externalized blobs).
  - **Code-replaceable**: `CompactTrigger` decides when to compact, and `Compactor` decides how to compact; see [Session Architecture and Long-Horizon Compaction](./sessions.md).
- **First-class System Prompt management**:
  - Clean layering: `Base Prompt (minimal tool guidelines)` + `Skills Index` + `Project Context (optional AGENTS.md)` + `Host Instructions (append or replace)`.
  - Supports per-turn updates to Host Instructions inside an active ACP session **without restarting the process** (satisfying Hylo's dynamic per-turn section assembly).

### 3.5 Open Extensibility Ecosystem (Extensibility)

1. **MCP (Model Context Protocol)**:
   - Supports Streamable HTTP / SSE and Stdio MCP servers, reusing the official `github.com/modelcontextprotocol/go-sdk`.
   - Injectable via **ACP `session/new` parameters**, **CLI `--mcp-config`**, or **config files**, with support for custom HTTP headers (e.g., `X-Hylo-Run`).
   - Supports on-demand tool discovery/filtering to prevent large MCP tool schemas from exhausting the context window.
2. **Agent Skills (Open Specification)**:
   - Scans skill directories at startup / session creation (compatible with `.agents/skills`, `.claude/skills`, and explicitly passed `skillsDirs`).
   - Lazy loading: injects only each skill's `name` and `description` into context; when matched to a task, the model reads `SKILL.md` and accompanying assets on demand using `read`.
3. **Lifecycle Interceptors**:
   - Core interception points: `ModelInterceptor` and `ToolInterceptor`; extensible later to `BeforeCompact` and `OnRunEnd`.
   - SDK users register Go functions directly; declarative external command hooks in CLI/config files are deferred to a later release.

---

## 4. System Architecture and Core Abstractions

### 4.1 Layered Architecture

```mermaid
flowchart TB
    subgraph Surface["Surface Layer (Multi-Modal Entry Points)"]
        TUI["Interactive TUI"]
        CLI["Headless CLI"]
        ACPServer["ACP Server (stdio JSON-RPC 2.0)"]
        SDK["Go SDK API"]
    end

    subgraph Protocol["Protocol Layer (Unified Event Contract)"]
        EventBus["Typed Event Stream<br/>(status / text / thought / tool / usage / error)"]
        ACPCodec["ACP Mapper & JSON-RPC Codec"]
    end

    subgraph Core["Core Runtime Layer (Zero UI / CLI Dependencies)"]
        Loop["Agent Loop<br/>(Run / Step / Tool Dispatch / Retry / Cancel)"]
        CtxMgr["PromptComposer & Compactor"]
        SessMgr["SessionStore"]
        Pipeline["Policy & Hooks Pipeline"]
    end

    subgraph Adapters["Adapters Layer (Pluggable Capabilities)"]
        LLM["Provider Registry<br/>(Anthropic / OpenAI / Gemini / Compat)"]
        BuiltinTools["Built-in Tools<br/>(read / edit / write / bash)"]
        MCPMgr["MCP Client Manager"]
        SkillLoader["Agent Skills Loader"]
        Store["Session Store (JSONL / Custom)"]
    end

    TUI & CLI --> EventBus
    ACPServer --> ACPCodec --> EventBus
    SDK --> Core
    EventBus <--> Core
    Loop --> CtxMgr & SessMgr & Pipeline
    Core --> LLM & BuiltinTools & MCPMgr & SkillLoader & Store
```

### 4.2 Execution Loop and Extension Point Wiring

Core Runtime itself is a razor-thin, immutable orchestration kernel that **contains no concrete policy logic**; during a Run lifecycle, it invokes each replaceable interface in a deterministic sequence:

```mermaid
flowchart LR
    In["User Input"] --> Sess["SessionStore<br/>(Load Session History)"]
    Sess --> Trig{"CompactTrigger<br/>(When to compact?)"}
    Trig -- "Needed" --> Comp["Compactor<br/>(How to compact)"]
    Comp --> Proj
    Trig -- "Skip" --> Proj["PromptComposer +<br/>HistoryView"]
    Proj --> MM["ModelInterceptor →<br/>Provider + RetryPolicy"]
    MM --> Stop{"StopCondition"}
    Stop -- "Done" --> Out["EventSink / ACP"]
    Stop -- "Has ToolCall" --> Perm["PermissionPolicy →<br/>Approver"]
    Perm --> TExec["ToolInterceptor →<br/>Tool (FS/Exec/MCP)"]
    TExec --> Sess
```

---

## 5. End-to-End Customizability and Extension Points (Code-over-Config)

This section catalogs **every extension point across the harness that developers can inject or replace with Go code**.

### 5.1 Five Golden Rules Against "Interface Hell"

The biggest risk of high customizability is over-abstraction. Every extension point strictly obeys these constraints:

1. **Small interfaces + function adapters first**: Prefer 1–2 method interfaces paired with `Func` adapters (e.g., `CompactTriggerFunc`) for one-line closure injection.
2. **Composition and decoration (Decorator / Interceptor)**: Developers can either **completely replace** a component or **wrap the default implementation** to insert custom logic before/after it (for example, filtering sensitive messages before delegating to the default `Compactor`).
3. **Zero-config batteries included**: `runtime.New(runtime.WithProvider(p))` runs out of the box, auto-wiring lightweight defaults for every other extension point.
4. **Separation of policy and mechanism**: Split "when to compact (`CompactTrigger`)" from "how to compact (`Compactor`)", and "permission evaluation (`PermissionPolicy`)" from "human approval interaction (`Approver`)", so tweaking one detail never forces rewriting an entire subsystem.
5. **Strongly typed context + `Meta` pass-through**: Every interface receives `context.Context` and an immutable state snapshot, alongside `Meta map[string]any` so hosts can carry private state across extension points (such as threading Hylo's `RunID` into MCP, Tools, and Observers).

---

### 5.2 Landscape of 9 Domains and 22 Orthogonal Extension Points

#### Domain 1: Model and Inference

| # | Extension Point Interface | Responsibility | Default Implementation | Code-Level Customization Examples |
| :--- | :--- | :--- | :--- | :--- |
| 1 | `Provider` / `ModelRouter` | Underlying streaming LLM calls and model resolution/routing | Built-in Anthropic / OpenAI / Gemini / Compat | Dynamic routing by context length or task type; primary/fallback failover; deterministic Mock Provider for unit tests |
| 2 | `RetryPolicy` | Error classification and retry/fallback decisions | Exponential backoff for 429/5xx/network glitches | Trigger one forced compaction and retry on context overflow; switch to a fallback provider on quota exhaustion |
| 3 | `ModelInterceptor` | Onion-style middleware around `Provider.Stream` | Empty chain (pass-through) | Inject vendor-specific Prompt Cache breakpoints; pre-request redaction; streaming response content moderation or custom rate limiting |

#### Domain 2: Context and Prompt Assembly

| # | Extension Point Interface | Responsibility | Default Implementation | Code-Level Customization Examples |
| :--- | :--- | :--- | :--- | :--- |
| 4 | `PromptComposer` | Assembles per-turn System Prompt blocks | `Base + Skills Index + Project Context + Host Instructions` | Fully take over multi-section dynamic assembly (e.g., Hylo's sections system); dynamically inject state by role or time |
| 5 | `HistoryView` | Projects immutable session history into `[]Message` sent to the LLM | Resolves `RecordRewind`, applies the latest `RecordCompact` + `KeepFrom` tail window and L1 `RecordPrune` folding | Hide `thinking` blocks older than N turns; custom tool output folding strategy; adapt message layout to vendor quirks |
| 6 | `TokenEstimator` | Estimates current context token footprint | Last turn's actual `usage` + fast character-based delta estimate | Plug in `tiktoken` or call a vendor `count_tokens` API for exact budget tracking |

#### Domain 3: Context Compaction (Decoupled Trigger & Execution)

| # | Extension Point Interface | Responsibility | Default Implementation | Code-Level Customization Examples |
| :--- | :--- | :--- | :--- | :--- |
| 7 | `CompactTrigger` | **When to compact**: returns whether to trigger and why | Triggers when context exceeds 80% of the model window | Trigger every N steps; compact only while idle after a Run ends; trigger on cumulative tool output bytes; or react passively on model overflow errors |
| 8 | `Compactor` | **How to compact**: takes a history slice and produces a new state/summary record | Calls the active model to generate a rolling Checkpoint using a general-purpose 6-dimension schema (incrementally merging prior summary and preserving the tail window) | Use a cheaper small model for summarization; prune old tool outputs purely in code; use domain-specific Checkpoint templates |

#### Domain 4: Tool System and Runtime Environment

| # | Extension Point Interface | Responsibility | Default Implementation | Code-Level Customization Examples |
| :--- | :--- | :--- | :--- | :--- |
| 9 | `Tool` / `ToolProvider` | Tool definitions and per-turn dynamic visibility | Built-in `read` / `glob` / `grep` / `edit` / `write` / `bash` + MCP tools | Dynamically hide or reveal tools by task phase or active Skill; inject pure in-memory Go business tools directly |
| 10 | `ToolInterceptor` | Concurrent/serial scheduling, timeouts, panic recovery, before/after hooks | Read-only tools run concurrently, write tools run serially + default timeout | Enforce strictly serial execution; integrate distributed tracing; uniformly record tool latency and error rates |
| 11 | `OutputTruncator` | Handling strategy for oversized tool outputs | Truncates by byte/line count while preserving head and tail | Spill oversized outputs to a temp file and return only the file path and line preview to the model; or summarize on the fly with a small model |
| 12 | `FS` / `Exec` | Underlying OS abstractions used by built-in tools | Local `os` + `os/exec` (with process group cleanup) | Run the exact same agent seamlessly against an **in-memory virtual FS (unit tests), Docker/microVM sandbox, remote SSH host, or strictly read-only mode** |

#### Domain 5: Safety, Permissions, and Human-in-the-Loop (HITL)

| # | Extension Point Interface | Responsibility | Default Implementation | Code-Level Customization Examples |
| :--- | :--- | :--- | :--- | :--- |
| 13 | `PermissionPolicy` | Decides whether a tool call is `Allow`, `Deny`, or `Ask` | Workspace `cwd` + `addDir` boundary checks | Parse bash AST to block dangerous commands; dynamic auth by user role/environment; integrate OPA or custom allowlists |
| 14 | `Approver` | Interactive resolution when policy returns `Ask` | TUI prompt in Interactive mode; `request_permission` in ACP; immediate mode-based decision in Headless | Route approval cards to WeChat / Slack / Web UI; auto-approve or auto-deny by rule in automated tests |

#### Domain 6: Loop Control and Mid-Run Steering

| # | Extension Point Interface | Responsibility | Default Implementation | Code-Level Customization Examples |
| :--- | :--- | :--- | :--- | :--- |
| 15 | `StopCondition` | Bounds max steps, cost, duration, and abnormal termination for a Run | Max step limit + context cancellation | Hard per-task cost cap (e.g., $0.50); detect N consecutive identical tool errors to abort automatically or inject a corrective prompt |
| 16 | `SteerPolicy` | Determines when new user input arriving mid-run (Steer / Follow-up) is consumed | Injects into context immediately after the current tool completes | Queue until the current Run finishes completely; or decide by message priority whether to interrupt a slow running tool |

#### Domain 7: Session and State Persistence

| # | Extension Point Interface | Responsibility | Default Implementation | Code-Level Customization Examples |
| :--- | :--- | :--- | :--- | :--- |
| 17 | `SessionStore` | Reading/writing linear session records, externalized blobs (`BlobReader`), and forking (`SessionForker`) | Local Append-Only JSONL + `blobs/` + self-healing `index.json` | Swap in SQLite (e.g., reusing the host database), Postgres, Redis, S3, or a pure in-memory store |
| 18 | `SessionCodec` | Encoding/decoding and encrypting session records | Plaintext JSONL | Encryption at rest (AES-GCM) for sensitive sessions; compressed storage; compatibility with external log formats |

#### Domain 8: External Capabilities, Discovery, and Credentials

| # | Extension Point Interface | Responsibility | Default Implementation | Code-Level Customization Examples |
| :--- | :--- | :--- | :--- | :--- |
| 19 | `SkillSource` | Discovery and content loading for Agent Skills | Scans local directories (`.agents/skills`, etc.) | Dynamically load skills from Go `embed.FS`, databases, Git repositories, or a remote registry |
| 20 | `MCPConnector` / `MCPToolFilter` | MCP transport connections, auth headers, and tool governance | Streamable HTTP/SSE + Stdio client | **In-process MCP direct connection** (zero network overhead); per-session dynamic header injection; namespace-based tool filtering/renaming |
| 21 | `CredentialProvider` | Retrieving and refreshing API keys / OAuth tokens | Environment variables + local config file | Integrate OS Keychain, cloud KMS, dynamic OAuth refresh, or real-time per-tenant pass-through from the host |

#### Domain 9: Observability and Protocol Transport

| # | Extension Point Interface | Responsibility | Default Implementation | Code-Level Customization Examples |
| :--- | :--- | :--- | :--- | :--- |
| 22 | `EventSink` / `Transport` | Structured event consumption and cross-process transport protocol | Go Channel + ACP over stdio | Integrate OpenTelemetry / Prometheus / cost accounting; Hylo `NoteAccessTracker` auditing; switch to ACP over WebSocket / Unix Socket |

---

### 5.3 Code-Level Customization Example (Compaction)

Developers do not need to wait for config knobs — they can inject "when to compact" and "how to compact" directly in Go:

```go
// 1. Define "when to compact": trigger after 20 steps or above 70% context utilization
trigger := runtime.CompactTriggerFunc(func(ctx context.Context, s runtime.CompactState) (bool, string) {
    if s.EstimatedTokens > int(float64(s.ContextWindow)*0.70) {
        return true, "token_threshold"
    }
    if s.StepsSinceLastCompact >= 20 {
        return true, "step_count"
    }
    return false, ""
})

// 2. Define "how to compact": prune old tool_result blocks in code first; if still over budget, summarize with a fast lightweight model
compactor := &MyHybridCompactor{
    SummaryProvider: fastModelProvider,
    KeepRecentSteps: 6,
}

// 3. Compose and wire into the Agent
ag, err := runtime.New(
    runtime.WithProvider(mainProvider),
    runtime.WithSessionStore(mySQLiteStore),
    runtime.WithCompactTrigger(trigger),
    runtime.WithCompactor(compactor),
    runtime.WithToolInterceptor(auditLogInterceptor),
)
```

> Likewise, Hylo or external developers who only want to tweak the default behavior can wrap the default implementation directly (e.g., instantiate `defaultCompactor := &compact.SummaryCompactor{Provider: router}`, perform custom preprocessing inside a custom `Compactor`, and then delegate to `defaultCompactor.Compact(...)`).

---

## 6. Multi-Scenario Feature Candidate Pool (Killer Features)

Different host environments place vastly different demands on an Agent Harness: personal desktop apps (like Hylo), 24/7 unattended bots (like Hylo Pulse / on-call ops), asynchronous IM channels (WeChat / Discord / Slack), multi-tenant SaaS, and developer CI/CD evaluations. This section archives **16 candidate standout features** distilled from **real Hylo scenarios** and **industry best practices** for future prioritization and scheduling.

> **Architectural Consistency Rule**: To preserve a lightweight core, almost all features below **must not intrude into the Core Loop**; instead, they are built as official optional extension packages (`axle/x/*`) or default components assembled cleanly on top of the 22 extension points in Section 5.

### 6.1 Candidate Features Summary Table

| Category | # | Feature | Primary Use Cases | Extension Points Used | Suggested Priority |
| :--- | :-: | :--- | :--- | :--- | :-: |
| **I. Interaction & Context Experience** | 1 | **Prompt Cache-Aware Dual-Zone Layout** | High-frequency multi-turn chat, lower cost & TTFT | `PromptComposer` + `Provider` | **P0 (Built-in)** |
| | 2 | **Progressive Disclosure (Dual Lazy Loading for Tools & Skills)** | Multi-MCP App integration (e.g., Hylo multi-App) | `ToolProvider` + `SkillSource` | **P0/P1** |
| | 3 | **Live Steering & Priority Preemption** | Concurrent chat queues (e.g., Hylo `chat_lane`) | `SteerPolicy` + `Loop` | **P1** |
| | 4 | **Ephemeral Branch (Sandbox Exploration Branch)** | Heavy research / multi-step retrieval without polluting main chat | `SessionStore` (tree) + `Compactor` | **P1** |
| | 5 | **Time-Travel & Workspace Checkpoints** | Desktop apps, long IDE task rollback & comparison | `SessionStore` + `ToolInterceptor` | **P1** |
| | 6 | **Live Editor Co-Editing Bridge** | Note-taking apps (Hylo `editorbus`), IDEs | `FS` + ACP/MCP | **P1** |
| **II. Safety, Privacy & Reliable Execution** | 7 | **Cost Budget & Doom-Loop Guardrails** | 24/7 background bots (Pulse), multi-tenant SaaS | `StopCondition` + `EventSink` | **P0/P1** |
| | 8 | **Quiet / Read-Only Patrol Mode** | Proactive patrols (Pulse Round), CI / monitoring shifts | `PermissionPolicy` + `StopCondition` | **P1** |
| | 9 | **Dry-Run OverlayFS & Shadow Mode** | High-risk change previews, prompt/model shadow evals | `FS` (OverlayFS) | **P1** |
| | 10 | **Local-First Privacy Air-Gap (Edge-to-Cloud Redaction Gateway)** | Private personal notes (Hylo) + frontier cloud models | `ModelInterceptor` + `ToolInterceptor` | **P1/P2** |
| | 11 | **Hybrid Local + Cloud Tiered Routing** | Low-cost 24/7 operation, offline fallback | `ModelRouter` | **P1/P2** |
| **III. Developer Productivity & Integration** | 12 | **Record & Replay (Deterministic Test Suite)** | SDK development, `go test` regressions, prod debugging | `Provider` + `ToolInterceptor` | **P0/P1** |
| | 13 | **Pause / Resume Anywhere (Cross-Process Suspend & Resume)** | WeChat/Slack async approvals, Webhooks / Serverless | `Approver` + `SessionStore` | **P1** |
| | 14 | **Type-Safe Structured Output + Auto Self-Healing** | Background automation, data extraction, workflow pipelines | `ModelInterceptor` + `StopCondition` | **P1** |
| **IV. Ecosystem & Self-Evolution** | 15 | **Dual-Role: `mcp-serve` (Agent as an MCP Server)** | Reverse-invoked by Claude Code / Cursor | `MCP` + `Runtime` | **P2** |
| | 16 | **Skills Hot-Reload & Safe Self-Evolution Governance** | Personal AI refining workflows over time (preventing prompt poisoning) | `SkillSource` + `PermissionPolicy` | **P2** |

---

### 6.2 Detailed Candidate Feature Descriptions

#### I. Interaction and Context Experience

1. **Prompt Cache-Aware Dual-Zone Layout**
   - **Pain point**: Mixing timestamps or per-turn state into the head of the System Prompt invalidates vendor prompt caches, causing multi-turn costs to spike and TTFT to degrade.
   - **Design**: The default `PromptComposer` strictly separates a **Static Prefix** (base guidelines, tool schemas, skills index, with automatic cache breakpoints) from a **Dynamic Suffix** (timestamps, per-turn dynamic instructions, ephemeral context), delivering high cache hit rates out of the box.

2. **Progressive Disclosure (Dual Lazy Loading for Tools & Skills)**
   - **Pain point**: When a host mounts many MCP apps (e.g., Hylo connecting multiple external apps plus 20+ built-in tools), loading all tool schemas consumes 20%–30% of the context window and degrades tool selection accuracy.
   - **Design**: Extend lazy loading from skills to MCP tools — expose only core primitives plus a `search_tools` meta-tool by default, letting the model search for and activate the exact tool schemas needed for the current turn.

3. **Live Steering & Priority Preemption**
   - **Pain point**: In scenarios like Hylo's `chat_lane`, when a user sends a new message or course-correction while a bot is running a background Wake or long tool chain, traditional CLIs can only crudely `kill` the process and lose intermediate progress.
   - **Design**: Support injecting high-priority steer instructions mid-run via ACP/SDK so execution pivots cleanly once the current atomic tool call finishes, or gracefully suspends low-priority background work to yield to user input.

4. **Ephemeral Branch (Sandbox Exploration Branch)**
   - **Pain point**: Launching heavy research mid-conversation (e.g., reading 20 notes or web pages in a row) floods the main thread with intermediate tool outputs and accelerates context rot.
   - **Design**: Without introducing a heavy swarm, fork a temporary exploration branch from the current session node; once complete, merge only the distilled conclusion back to the main branch while isolating and archiving the noisy exploration trace.

5. **Time-Travel & Workspace Checkpoints (Synchronized Conversation + File Rollback)**
   - **Pain point**: When a long task veers off course, users either have to start over or roll back the conversation while leaving dirty edits on disk.
   - **Design**: Pair the Append-Only JSONL session with pluggable workspace checkpoints (incremental file snapshots / Git trees), enabling forking from any point to compare approaches or rewinding both conversation state and disk files together.

6. **Live Editor Co-Editing Bridge**
   - **Pain point**: In the Hylo desktop app or an IDE, writing directly to disk while the user has a note open in the editor causes dirty overwrites.
   - **Design**: Using the `FS` abstraction and ACP/MCP routing, closed files go directly to disk while open buffers route automatically to the host editor (e.g., Hylo `editorbus`) for conflict-free live collaborative editing.

#### II. Safety, Privacy, and Reliable Execution

7. **Cost Budget & Doom-Loop Guardrails**
   - **Pain point**: A 24/7 unattended bot stuck in an "error → bad edit → error again" loop can rapidly burn through an API budget.
   - **Design**: Track USD and token spend in real time per Run / session / tenant, tripping a circuit breaker or downgrading to a cheaper wrap-up model at the cap; include built-in doom-loop detection that injects a corrective hint or exits gracefully after N consecutive similar tool failures.

8. **Quiet / Read-Only Patrol Mode**
   - **Pain point**: Proactive tasks like Hylo Pulse `Round`, CI checks, and monitoring shifts need to frequently "take a quick look" and exit silently if nothing warrants attention; relying on a prompt-level magic token like `[silent]` is brittle and cannot enforce read-only safety.
   - **Design**: Provide a first-class read-only capability profile and a structured Silent Exit signal, guaranteeing patrol tasks never accidentally mutate files, never pollute history, and run reliably at low cost.

9. **Dry-Run OverlayFS & Shadow Mode**
   - **Pain point**: Users hesitate to let an agent edit critical notes or code directly; teams hesitate to ship prompt or model upgrades straight to 100% of production traffic.
   - **Design**: Provide an in-memory copy-on-write OverlayFS layer on top of `FS` so the agent invokes `edit`/`write` normally without touching real files, producing a Unified Diff for one-click apply or discard; the same mechanism powers live-traffic Shadow Mode evaluations.

10. **Local-First Privacy Air-Gap (Edge-to-Cloud Redaction Gateway)**
    - **Pain point**: Personal knowledge bases and local repositories contain sensitive secrets and PII, yet users still want the reasoning power of frontier cloud models.
    - **Design**: Provide a local reversible redaction layer built on `ModelInterceptor` + `ToolInterceptor` — replace secrets, PII, and custom privacy terms with placeholders (e.g., `{{SECRET_1}}`) before sending requests to the cloud, and restore them automatically on model replies and before local tool execution so sensitive data never leaves the machine.

11. **Hybrid Local + Cloud Tiered Routing**
    - **Pain point**: Calling a flagship cloud model for every step makes 24/7 operation prohibitively expensive and completely unusable offline.
    - **Design**: Use `ModelRouter` for tiered routing by task phase — patrol triage, tool output summarization, and compaction run on local Ollama or cheap models, escalating to flagship cloud models only for complex reasoning and synthesis, with automatic offline fallback.

#### III. Developer Productivity and Integration

12. **Record & Replay (Deterministic Test Suite)**
    - **Pain point**: Agents are inherently non-deterministic, making production bugs hard to reproduce and integration tests against live LLMs slow, flaky, and expensive.
    - **Design**: Record LLM streams alongside tool inputs/outputs into JSONL tapes so `go test` and local debugging can replay them with **zero cost, millisecond latency, and 100% determinism**; also supports replaying recorded tool outputs while swapping in a new prompt or model for lightweight evals.

13. **Pause / Resume Anywhere (Cross-Process Suspend & Async Resume)**
    - **Pain point**: In WeChat, Telegram, Slack, or Webhook flows, waiting for human approval or follow-up input can take hours — holding a live process and connection in memory the entire time is impractical.
    - **Design**: When a tool or `Approver` returns `Suspend(token, payload)`, persist the execution checkpoint into `SessionStore` and exit cleanly; hours later, the host calls `Resume(sessionID, token, decision)` to resume seamlessly from the exact breakpoint.

14. **Type-Safe Structured Output + Auto Self-Healing**
    - **Pain point**: Business integrations (classification, extraction, approval decisions, structured Pulse briefings) are fragile when models occasionally emit malformed JSON that breaks parsing.
    - **Design**: Provide generic `runtime.RunTyped[T](ctx, prompt)` in the Go SDK (and `--output-schema` in the CLI) that derives JSON Schema from Go structs and enables vendor-native structured outputs; if local deserialization fails, automatically feed the validation error back to the model for self-repair.

#### IV. Ecosystem and Self-Evolution

15. **Dual-Role: `mcp-serve` (Both an ACP Agent and an Instant MCP Server)**
    - **Pain point**: After customizing an agent with domain skills and specialized tools, developers often want Claude Code, Cursor, or other orchestrators to invoke it in reverse.
    - **Design**: Reuse `modelcontextprotocol/go-sdk` to offer an `axle mcp-serve` subcommand that exposes the entire customized agent as a standard MCP tool, closing the bidirectional ecosystem loop.

16. **Skills Hot-Reload & Safe Self-Evolution Governance**
    - **Pain point**: Users want the agent to distill recurring workflows into new skills mid-conversation and activate them immediately, but worry about silent prompt tampering ("instruction poisoning / behavioral drift").
    - **Design**: Support runtime `skills/reload` hot reloading while gating additions and edits to skill directories behind `PermissionPolicy` auditing and diff approval, keeping self-evolution inside strict safety guardrails.

---

## 7. ACP Protocol Design

Uses standard **ACP (Agent Client Protocol, JSON-RPC 2.0 over stdio / newline-delimited JSON)** to guarantee two goals:
1. **Standard interoperability**: Any compliant ACP client (such as Zed) can drive this harness directly; Hylo's ACP client can likewise drive other ACP-compatible external agents seamlessly in the future.
2. **Hylo-specific capabilities**: Standard fields plus well-structured `_meta` extensions carry dynamic instructions, reasoning intensity, and usage telemetry without breaking protocol compatibility.

### 7.1 Interaction Sequence

```mermaid
sequenceDiagram
    participant C as Client (Hylo / IDE)
    participant A as Harness (ACP Server)

    C->>A: initialize (protocolVersion, clientCapabilities)
    A-->>C: initialize result (agentCapabilities, authMethods)

    alt New session
        C->>A: session/new (cwd, mcpServers, _meta: {sessionId, model, reasoning, instructions})
        A-->>C: { sessionId, modes, models }
    else Resume session
        C->>A: session/load (sessionId, cwd, mcpServers, _meta: {instructions})
        A-->>C: {} (+ optional replay or silent restore)
    end

    C->>A: session/prompt (sessionId, prompt: [text, image...], _meta: {instructions?})
    loop Execution steps
        A--)C: session/update (agent_thought_chunk)
        A--)C: session/update (agent_message_chunk)
        A--)C: session/update (tool_call / tool_call_update)
        opt Human approval required and client supports it
            A->>C: session/request_permission (toolCall, options)
            C-->>A: { outcome: selected | cancelled }
        end
    end
    A-->>C: session/prompt result (stopReason, _meta: {usage, durationMs, ttftMs})

    opt Host cancellation
        C--)A: session/cancel (sessionId)
    end
```

### 7.2 Core Methods and Field Mapping

| ACP Method | Direction | Responsibilities & Key Parameters |
| :--- | :--- | :--- |
| `initialize` | Client → Agent | Negotiates protocol version and capability declarations (`loadSession`, image input, HTTP MCP, permission callbacks, dynamic config) |
| `session/new` | Client → Agent | Creates a session; passes `cwd`, `mcpServers` (`stdio` and `http`/`sse` + `headers`); `_meta` supports host pre-allocated `sessionId`, `model`, `reasoning`, `instructions` (`append` or `replace`), `extraAllowedDirs`, and `skillsDirs` |
| `session/load` | Client → Agent | Loads an existing JSONL session by `sessionId`; supports refreshing `mcpServers` and `_meta.instructions` at the same time; supports `_meta.replay: false` to skip replaying full history to hosts that already persist messages |
| `session/set_model` / `session/set_mode` | Client → Agent | Hot-switches model, reasoning intensity, or permission mode inside an active session |
| `session/prompt` | Client → Agent | Sends multimodal content blocks for the turn (`text`, `image`, `resource`); `_meta` allows overriding/refreshing `instructions` per turn |
| `session/cancel` | Client → Agent | Requests immediate cancellation of active inference and subprocesses (including cleaning up bash process groups) |
| `session/update` | Agent → Client | Real-time notification stream: `agent_message_chunk`, `agent_thought_chunk`, `tool_call`, `tool_call_update` (with structured `locations` and status), `plan`, `usage_update` |
| `session/request_permission` | Agent → Client | Issued only when policy evaluates to `ask` and the client declares support; otherwise resolved locally per policy |

> **Key Design Detail**: `session/load` supports `_meta.replay: false`. Standard IDE clients typically expect the agent to replay history to populate their UI, whereas Hylo already stores chat logs in SQLite. Disabling replay eliminates redundant traffic and deduplication work when restoring long sessions (avoiding workarounds like `EnableCursorResumeMode` in `exec_chat.go` for `cursor-agent`).

---

## 8. Integration and Migration Plan in Hylo

### 8.1 Integration Approach (Remaining Independently Installable)

1. **Register a dedicated Installer**: Add an installer under `internal/agent/installer/` supporting macOS / Linux / Windows to download and verify the single binary from GitHub Releases into `~/.local/bin`, with version detection and one-click upgrades.
2. **Add a generic ACP Adapter**: Add `StreamACP` in `internal/agent/` (replacing the Pi-specific `StreamPiRPC`) to drive the new harness via a unified ACP client:
   - **MCP**: Pass Hylo's `/mcp` HTTP endpoint and `X-Hylo-Run` header directly through `session/new` `mcpServers`, eliminating all writes to project disk files.
   - **Instructions**: Pass instructions directly via `_meta.instructions` (`mode: "append"`) in `session/new` / `session/load` / `session/prompt`, eliminating temp files and hardcoded `piToolGuidelines`.
   - **Models**: Run `axle models --json` and unmarshal directly into `[]ModelOption`.
   - **NoteAccess**: Read structured path metadata directly from `tool_call` updates for accurate read/write auditing.

### 8.2 Two-Phase Rollout

- **Phase 1: Drop-in Pi Replacement (Short-Lived Subprocess)**  
  Reuse Hylo's existing per-turn `ExecChat` lifecycle while switching transport to ACP over stdio. Resolves all Pi integration pain points and cross-platform gaps while minimizing risk to Hylo Server.
- **Phase 2: Resident Worker Pool (Long-Lived ACP Connections)**  
  Leverage ACP's stateful multi-session support and dynamic `instructions` to keep a pool of warm subprocesses on demand inside Hylo Server, eliminating per-turn cold starts, skill re-scanning, and MCP reconnection latency to markedly improve time-to-first-token (TTFT).

---

## 9. Implementation Roadmap

### 9.1 M1 — MVP: Standalone CLI + Core Go SDK + ACP Server

**M1 North Star**:
**Defer Hylo integration** and focus exclusively on crafting the harness itself into a **standalone, lightweight, batteries-included single-binary CLI and customizable Go SDK** — once compiled or installed, developers can use it interactively in the terminal right away, or integrate it via standard ACP or the Go SDK.

#### M1 Deliverables (In Scope)

| Module | Concrete Deliverables |
| :--- | :--- |
| **1. Submodule & Core Skeleton** | Create independent `go.mod` submodule (zero reverse dependencies on Hylo); define immutable core data structures (`Message` / `ContentBlock` / `Record` / `Event` / `ToolCall` / `ToolResult`); implement the minimal agent loop (`Run` → `Step`, tool dispatch, `context.Context` cancellation) plus core replaceable interfaces and defaults (`Provider`, `RetryPolicy`, `ModelInterceptor`, `PromptComposer`, `HistoryView`, `CompactTrigger`, `Compactor`, `Tool`, `FS`, `Exec`, `PermissionPolicy`, `Approver`, `SessionStore`, `SkillSource`, `EventSink`) |
| **2. Model & Inference Layer** | Built-in Anthropic (Prompt Caching + Extended Thinking), OpenAI (Reasoning Effort), Gemini (Thinking), and OpenAI-Compatible (Ollama / OpenRouter / local or proxy endpoints); unified `provider/model` addressing, multimodal image input, token/cache/TTFT metrics, and `axle models --json` |
| **3. Built-in Tools, MCP & Skills** | Built-in tools (`read` / `glob` / `grep` / `edit` / `write` / `bash` backed by `FS`/`Exec` with structured path metadata); `cwd` + `--add-dir` boundaries and default `PermissionPolicy`; MCP client powered by `modelcontextprotocol/go-sdk` (HTTP/SSE + Stdio + custom headers, purely in-memory with zero disk pollution); lazy-loading Agent Skills (with configurable directories) |
| **4. Session & Context** | Append-Only JSONL `SessionStore` (pre-allocated IDs, silent creation, `--no-session`); **Prompt Cache-Aware dual-zone `PromptComposer`**; baseline `OutputTruncator` and default automatic `Compactor` (both trigger timing and compaction algorithm replaceable in code) |
| **5. Runnable CLI (Interactive + Headless)** | **Interactive terminal TUI** (run `axle` directly for streaming chat, thinking & tool call views, inline permission confirmation prompts, and `/model`, `/reasoning`, `/new`, `/resume`, `/compact`, `/exit`); **Headless One-shot** (`-p "..."`, `--format json\|text`, `models --json`, `--version`); credential loading from environment variables and `~/.config/axle/config.toml` |
| **6. ACP Server & Test Suite** | Standard ACP over stdio (`axle acp`: `initialize`, `session/new`, `session/load`, `session/prompt`, `session/cancel`, `session/update`, `session/request_permission`); deterministic unit test suite built on Mock `Provider` + in-memory `FS` |

#### M1 Explicit Non-Deliverables (Out of Scope)

To keep the MVP sharply focused, the following items are deliberately deferred to M2 / M3 (while M1's interfaces leave clean hooks for them):
- **No Hylo integration yet** (Hylo's `StreamACP` adapter, installer, and Pi replacement move to M2 to avoid two-front coupling)
- **No heavy full-screen TUI** (an inline streaming terminal UI suffices for M1)
- **No advanced optional extension packages**: OverlayFS Dry-Run/Shadow Mode, Privacy Air-Gap redaction gateway, Hybrid local+cloud routing, Time-Travel file snapshot sync, Live Steering preemption, cross-process Pause/Resume, `mcp-serve`, or Skills hot-reload governance

#### M1 Acceptance Criteria (Definition of Done)

1. **Out-of-the-box CLI**: After building the single binary, running `axle` in a terminal supports multi-turn streaming conversations, built-in and external MCP tool calls, skill loading, model switching, and resuming past sessions; `axle -p "..." --format json` works cleanly in shell pipelines.
2. **Working ACP protocol**: `axle acp` can be driven by any standard JSON-RPC 2.0 client end-to-end across `initialize → session/new → session/prompt → session/update → session/cancel` and `session/load`.
3. **Verified code-level SDK customizability**: A standalone Go example program overrides core behavior via `WithCompactTrigger` + `WithCompactor` + in-memory `FS` with zero config files and executes multi-turn tasks cleanly.
4. **Independence & cross-platform builds**: Submodule `go test ./...` and `go build` pass completely independently (zero dependency on the main Hylo module), and cross-compile cleanly to single binaries on macOS, Linux, and Windows.

---

### 9.2 M2 — End-to-End Hylo Integration + Stable Go SDK + First Wave of Extension Packages

- **Hylo integration**: Add the generic `StreamACP` adapter and cross-platform `installer` in `internal/agent`, completing a drop-in replacement of `pi` across Hylo (chat, resume, images, zero-disk Hylo MCP injection, dynamic System Prompts, NoteAccess, Pulse patrols, and Triggers)
- Freeze the v0.1 Go SDK public API alongside developer docs and examples
- Ship the first wave of official optional extension packages (`x/*`):
  - **Record & Replay** full test suite
  - **Cost Budget & Doom-Loop Guardrails** (real-time spend caps and loop circuit breakers)
  - **Type-Safe Structured Output** (`RunTyped[T]` + automatic self-healing)
  - **Progressive Disclosure** (lazy MCP tool discovery via `search_tools`)
  - **Quiet / Read-Only Patrol Mode** (tailored for Hylo Pulse and automated patrols)
- Complete branching/rollback (`Branch` / `Rewind` / `Ephemeral Branch`) and external command hooks

---

### 9.3 M3 — Enhanced Interactive Experience, Resident Reuse, and Ecosystem Extensions

- Polish the Interactive TUI experience (or keep the CLI intentionally minimal)
- Verify interoperability with third-party standard ACP clients such as Zed
- Evolve Hylo to a resident ACP worker pool (eliminating per-turn cold starts and MCP reconnect overhead)
- Deliver additional extension packages as needed: cross-process Pause/Resume, Dry-Run OverlayFS, Live Editor Co-Editing Bridge, Local-First Privacy Air-Gap, `mcp-serve`, and more

---

## 10. Naming

The project name can stand on its own, while **package names, SDK interfaces, and user-facing concepts align with mainstream agent conventions** to avoid inventing redundant terminology.

### 10.1 Project and Binary

Officially named **`axle`**: submodule directory `axle/`, module path `github.com/skoowoo/axle`, binary `axle` / `axle acp`.

### 10.2 Core Concepts and Component Glossary

| Domain | Concept / Component | Description |
| :--- | :--- | :--- |
| **Agent Runtime** | `Agent` / `Run` / `Step` | `Agent` is the top-level runtime; one complete request is a `Run`, and a single "model inference + tool execution" cycle is a `Step` |
| **Session & History** | `Session` / `SessionStore` / `Record` | `Session` is a resumable conversation; `SessionStore` is the Append-Only immutable store; `Record` is an individual immutable entry |
| **Context Pipeline** | `PromptComposer` / `HistoryView` | `PromptComposer` assembles the dual-zone System Prompt; `HistoryView` projects a Session into the message list sent to the model |
| **Context Compaction** | `CompactTrigger` / `Compactor` | Decouples when compaction triggers from how compaction executes, both injected in code; user command is `/compact` |
| **Tools & Environment** | `Tool` / `Sandbox` (`FS`, `Exec`) | Underlying primitives required by tools are consolidated under `Sandbox` (filesystem `FS` and command execution `Exec`) |
| **Safety & Approval** | `PermissionPolicy` / `Approver` | `PermissionPolicy` evaluates rules (`Allow` / `Deny` / `Ask`); `Approver` handles the approval interaction (TUI prompt / ACP callback / Headless policy) |
| **Interception & Telemetry** | `Interceptor` / `Sink` | Onion-style middleware is uniformly named `Interceptor` (`ModelInterceptor` / `ToolInterceptor`); event consumers are named `Sink` |

---

## 11. Settled Decisions

1. **Naming**: Project, submodule, and binary are all named `axle`; the public SDK kernel package is `runtime` and the host wiring package is `harness`; remaining package names and user-facing concepts align with mainstream agent conventions (`session` / `compact` / `permission`).
2. **Providers**: Lightweight custom HTTP/SSE clients rather than pulling in each vendor's official Go SDK.
3. **ACP**: Custom JSON-RPC 2.0 implementation over stdio.
4. **Configuration**: `~/.config/axle/config.toml` + environment variables; sessions stored under `~/.local/share/axle/sessions`.
5. **Built-in tools**: Ships with `read` / `glob` / `grep` / `edit` / `write` / `bash` by default.
