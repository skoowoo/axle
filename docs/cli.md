# CLI & Headless Integration Guide

`axle` ships as a single binary backed by one config (`~/.config/axle/config.toml` or `AXLE_CONFIG`), one MCP registry, one Agent Skills discovery pipeline, and one local session store across **Headless (`-p`)**, **Interactive TUI**, and **ACP Server** modes.

## Install

```sh
# Install directly from Go modules
go install github.com/skoowoo/axle/cmd/axle@latest

# Or build from a local checkout
go build -o axle ./cmd/axle
```

---

## 1. Headless Integration (`-p`)

Designed for subprocess integration from Python, Node.js, Go, Rust, CI/CD, cron jobs, and Unix pipelines.

### 1.1 Invocation & Input

Headless mode activates automatically when `-p` / `--prompt`, positional arguments, or non-TTY piped `stdin` are provided:

```sh
# Basic single-shot
axle -p "Summarize the repository layout"

# Pipe context via stdin + instruction via -p (stdin is appended after -p)
git diff | axle -p "Review this diff for bugs and concurrency risks"

# Read the entire prompt from stdin
echo "Check README for broken links" | axle
cat prompt.txt | axle -p -

# Attach images, inline system instructions, or run without workspace/file tools
axle -p "Explain this error screenshot" -i ./error.png --no-session
axle -p "Draft a changelog entry" --no-workspace --system-prompt "Write concise Markdown bullet points."
```

### 1.2 Output Formats & Structured JSON

- **`--format text` (default)**: `stdout` receives **only the final assistant answer** (safe for pipes and command substitution). When `stdout` is an interactive TTY (and `NO_COLOR` is unset), Markdown is rendered for terminal readability; when piped/captured by another program, `stdout` emits pure UTF-8 Markdown with zero ANSI escapes. Intermediate narration, tool progress, thinking summaries, warnings, usage, and a single formatted error (`error [<kind>]: ...` + optional `hint: ...`) go strictly to `stderr`:

  | Flag | `stderr` Diagnostics |
  | :--- | :--- |
  | *(default)* | Silent except warnings and errors |
  | `-v` | Phase narration, grouped read-only summaries, mutating/error tools, thinking summary, elapsed time, and usage |
  | `-vv` | Phase narration, every individual tool call with byte counts, per-step thinking summaries, and usage |
  | `-vvv` | Full streamed `[thinking]`, raw JSON tool arguments, every tool result, and usage |

- **`--format json`**: Emits a **single self-contained JSON document** to `stdout` (ideal for `json.Unmarshal` / `jq` when you only need the final outcome). Both success (`"ok": true`) and failure at any stage (`"ok": false`, `"error": {kind, message, hint, retryable, exitCode}`) emit valid single-document JSON on `stdout` without duplicating error text to `stderr`:

  ```sh
  # Single JSON document with final text, sessionId, usage, and ok flag
  axle -p "List all Go packages" --format json \
    | jq '{ok, sessionId, stopReason, usage, text}'
  ```

- **`--format stream-json`**: Streams **real-time newline-delimited JSON** (`runtime.Event` NDJSON) to `stdout` (`run_start`, `step_start`, `thought_delta`, `text_delta`, `tool_start`, `tool_end`, `subagent`, `compact_start`, `compact_end`, `usage`, `step_end`, `status`, `error`, `run_end`). Every `text_delta` and `thought_delta` is flushed immediately without coalescing so host programs can render live output. Startup warnings are emitted as structured `status` events (`meta.level == "warning"`), and any failure (including flag/config/auth/permission/schema errors) emits a structured `error` event on `stdout` without duplicating text on `stderr`:

  ```sh
  # Stream live events and inspect the final run_end summary
  axle -p "List all Go packages" --format stream-json \
    | tail -n 1 \
    | jq '{sessionId, stopReason, usage, text: (.message.blocks[] | select(.type=="text") | .text)}'
  ```

- **`--output-schema <json-or-file>`**: Enforces a JSON Schema on the final answer (accepts an inline JSON object or a `.json` file path, with optional `@` prefix). Axle sends the schema to the provider, validates the decoded JSON locally, automatically runs repair turns if validation fails, and writes **only the validated JSON** to `stdout` in `text` mode (or populates `"structured"` in `--format json` mode):

  ```sh
  git diff | axle -p "Assess release risk" \
    --permission-mode readonly \
    --output-schema @./schemas/review.json
  ```

### 1.3 Exit Codes & Error Contract

All formats share one consistent exit code and error classification contract (errors are reported **once** — on `stderr` for `text`, or structured on `stdout` for `json` / `stream-json`):

| Exit Code | Meaning | Typical `errorKind` / `error.kind` |
| :---: | :--- | :--- |
| `0` | Run completed normally (`stopReason == "end_turn"`, and passed `--output-schema` when enabled) | — |
| `1` | Runtime, provider, tool, stop-condition, truncation, or schema validation failure | `rate_limit`, `server`, `network`, `context_overflow`, `truncated`, `stop_condition`, `schema_validation`, `unknown` |
| `2` | Invalid flags/arguments, malformed config/schema, missing provider credentials, or session lookup failure | `invalid_input`, `config`, `auth`, `session` |
| `3` | Permission rules blocked an action in headless mode (headless always fails closed on `Ask`) | `permission` |
| `124` | Execution timed out (`--max-duration` or `max_duration`) | `timeout` |
| `130` | Interrupted / cancelled (`SIGINT` / `SIGTERM` / `cancelled`) | `cancelled` |

### 1.4 Permissions, Workspace & Guardrails

- **Restriction levels (`--permission-mode`)**: Choose `readonly`, `supervised`, `standard` *(default)*, or `permissive` directly on the CLI without creating a `permissions.json` file:
  ```sh
  axle -p "Audit auth middleware" --permission-mode readonly
  axle -p "Clean artifacts and rebuild" --permission-mode permissive
  ```
- **Rules precedence**: `--permission-rules <path>` > `<cwd>/.axle/permissions.json` > `<cwd>/.axle/policy.json` > `~/.config/axle/permissions.json` > `~/.config/axle/policy.json` > built-in `standard` 8/10 baseline (with the active rules file write-protected). Passing `--permission-mode` alongside a rules file updates the restriction level and OS sandbox network posture while preserving custom rules. See [Permissions & Security](./permissions.md).
- **Workspace safety**:
  - Launching without `--cwd` from `$HOME` or `/` automatically creates an isolated ephemeral temp workspace (cleaned up on exit) instead of mounting `$HOME` or `/`.
  - Pass `--cwd <dir>` to mount a specific directory (`--add-dir <dir>` for extra writable dirs), or `--no-workspace` to disable built-in file/shell tools and project context completely.
- **Execution guardrails** (recommended for CI/workers):
  ```sh
  axle -p "Fix failing unit tests" \
    --cwd ./repo \
    --max-steps 16 \
    --max-total-tokens 120000 \
    --max-duration 3m
  ```

### 1.5 Sessions & Service Isolation

```sh
# Deterministic session ID across multi-step automation
axle -p "Inspect runtime/loop.go" --session-id pr-128
axle -p "List edge cases in tool cancellation" --session-id pr-128

# Continue most recent session, fork a branch, or disable persistence
axle -c -p "Summarize findings"
axle --fork pr-128 -p "Try an alternative approach"
axle -p "One-off classification" --no-session

# Isolate config and session storage per worker/tenant without touching $HOME
AXLE_CONFIG=/etc/axle/prod.toml \
AXLE_DATA_DIR=/var/lib/axle/tenant-a \
  axle -p "Generate daily report" --format stream-json
```

### 1.6 Headless Flags Reference

| Flag | Default | Purpose |
| :--- | :--- | :--- |
| `-p, --prompt <text>` | — | Single-shot prompt (`-` reads prompt solely from `stdin`; piped `stdin` is appended when `-p` is set) |
| `--format <text\|json\|stream-json>` | `text` | `text` prints formatted Markdown (ANSI on TTY, plain UTF-8 when piped); `json` prints one summary JSON object; `stream-json` streams real-time NDJSON `runtime.Event` records |
| `--output-schema <json\|file>` | — | Validate final answer against JSON Schema (inline JSON or file/`@file`) with auto-repair |
| `-m, --model <llm/model>` | `default_model` | Override model for this run |
| `--reasoning <level>` | `medium` | `none\|low\|medium\|high\|max` |
| `--permission-mode <mode>` | `standard` | `readonly\|supervised\|standard\|permissive` |
| `--permission-rules <path>` | auto | Explicit permission rules JSON file |
| `--cwd <dir>` | auto | Workspace root directory |
| `--no-workspace` | `false` | Disable workspace tools (`read`/`edit`/`write`/`bash`), project context, and temp dir |
| `--add-dir <dir>` | — | Additional writable workspace directory (repeatable) |
| `--skills-dir <dir>` | — | Additional Agent Skills directory (repeatable) |
| `-i, --image <path>` | — | Attach image file (repeatable) |
| `--mcp-config <json>` | — | Inline JSON MCP server config (merges/overrides `config.toml`) |
| `--system-prompt <text>` | — | Inline static system instructions |
| `--system-prompt-file <path>` | — | Load static system instructions from file |
| `--session-id <id>` | auto | Open, create, or resume a session (unique prefix supported) |
| `-c, --continue` | `false` | Continue the most recent saved session |
| `--fork <id>` | — | Fork a new independent session from `<id>` |
| `--no-session` | `false` | Do not persist this run to the session store |
| `--max-steps <n>` | `64` | Maximum reasoning steps per run |
| `--max-total-tokens <n>` | unlimited | Cumulative token budget cap |
| `--max-duration <duration>` | unlimited | Wall-clock timeout (e.g. `30s`, `2m`) |
| `--dump-context <dir\|->` | — | Dump per-step assembled LLM context to dir or stderr (`-`); also `AXLE_DUMP_CONTEXT` |
| `-v / -vv / -vvv` | `0` | Headless progress/diagnostic verbosity to `stderr` |
| `-V, --version` | `false` | Print `axle` version and exit (supports `--format json`) |

---

## 2. Interactive TUI

Run `axle` with no prompt in a terminal to open the interactive AI workbench:

```sh
axle                    # Open workbench (auto-launches setup wizard on first run)
axle setup              # Re-run interactive provider & model setup wizard anytime
axle -c                 # Continue the most recent saved session
axle --fork <id>        # Fork a new independent session from an existing one
axle --session-id <id>  # Open or resume a specific session (unique prefix supported)
axle -m deepseek/deepseek-flash
```

**First-run & workbench ergonomics**:
- **Zero-friction setup**: If no provider is configured when opening `axle` in a terminal, an inline setup wizard guides you through choosing a provider (official APIs or local OpenAI-compatible servers like Ollama), pasting credentials, testing connectivity, and picking a default model.
- **Context-aware Welcome Card**: Fresh sessions open with a quick glance at your workspace, active permission mode, connected skills/MCP servers, and tailored starter prompts (press `Tab` on an empty input to fill/cycle suggestions, `Esc` to clear).
- **Live permission mode switching**: Press `Shift+Tab` while idle to cycle everyday permission modes (`Standard` → `Read-only` → `Supervised` → `Standard`), or use `/permission-mode` to pick any of the four modes (`readonly`, `supervised`, `standard`, `permissive`).
- **Calm progress + `Ctrl+O` details toggle**: By default, the workbench shows plain-language progress (`Reading report.md…`, `Reviewed 4 items`) and a clean status bar (only surfacing context usage when ≥ 70%). Press `Ctrl+O` (or `/details`) anytime to inspect raw tool calls, per-step timings, thinking summaries, and full token/cache telemetry.
- **Resource-first slash menu**: Type `/` to browse commands grouped by resource prefix (`/session-*`, `/permission-*`, `/context-*`), with prefix-first + substring filtering (typing `/session` lists all session commands; typing `/dump` or `/resume` jumps straight to the matching command).

| Command | Action |
| :--- | :--- |
| `/model` | Switch AI model (persisted as `default_model`) |
| `/reasoning` | Switch reasoning effort (`none`, `low`, `medium`, `high`, `max`; default `medium`) |
| `/permission-mode [mode]` | Switch permission mode (`readonly`, `supervised`, `standard`, `permissive`) |
| `/permission-rules` | Inspect active permission rules and session allow rules |
| `/session-new` | Start a fresh session |
| `/session-resume` | Pick and resume a previous session |
| `/session-fork [title]` | Fork current session into a new branch |
| `/session-rename <title>` | Rename the current session |
| `/session-compact` | Compact the current session context |
| `/skills [name]` | Browse discovered Agent Skills or inspect one skill |
| `/mcp [server]` | Inspect configured MCP servers, status, and tools |
| `/context-inspect` | Inspect latest LLM prompt context, token breakdown, and cache hash |
| `/context-dump [path]` | Dump full assembled prompt to a file |
| `/details` | Toggle technical details & token stats (`Ctrl+O`) |
| `/clear` / `/help` / `/exit` | Clear screen / show help / exit |

**In-flight interaction**: The input box stays live during a run; submitting text sends a `Steer` at the next tool boundary. Approval cards lead with a plain-language action headline above the exact file path or command, and accept `[y]` allow once, `[a]` allow for this session, `[p]` save to active `permissions.json`, `[r]` deny with feedback, and `[n/Esc]` deny (high-risk commands allow single-use approval only).

---

## 3. Subcommands

Management subcommands (`models`, `sessions`, `skills`, `mcp`, `config`) support `--format text|json` (with `--json` as shorthand for `--format json`). In `json` mode, errors also emit a single structured JSON envelope (`{"ok": false, "error": {...}}`) on `stdout`.

### `axle setup`

Launch the interactive terminal setup wizard to configure an LLM provider (DeepSeek, Anthropic, OpenAI, Google Gemini, OpenCode Go, or OpenAI-compatible endpoints such as Ollama/vLLM), verify connectivity, and save your credentials and `default_model` to `config.toml` (`0600` permissions):

```sh
axle setup
```

### `axle models`

Query live models across configured providers (marks the active `default_model`; see [LLM Providers & Routing](./llmprovider.md)):

```sh
axle models [--format json|--json]
```

### `axle sessions` *(alias: `session`)*

Manage append-only JSONL sessions in `$AXLE_DATA_DIR/sessions` (default `~/.local/share/axle/sessions`; see [Sessions & Compaction](./sessions.md)):

```sh
axle sessions list                   # Recent sessions chronologically (--cwd, -n, --json)
axle sessions show <id>              # Replay session records (prefix match, -v for tool results/thinking, --json)
axle sessions fork <id> [--at <rec>] # Fork a new session (optionally at a specific record, --json)
axle sessions rename <id> <title>    # Rename a session (--json)
axle sessions delete <id> [id...]    # Delete one or more sessions (prefix match, alias: rm, --json)
```

### `axle skills` *(alias: `skill`)*

Inspect Agent Skills for the current workspace. Discovery order (first match wins on duplicate names): `--skills-dir` > `<cwd>/.agents/skills` > `~/.agents/skills`.

```sh
axle skills list                   # Group skills by source (-v, --cwd, --skills-dir, --json)
axle skills show <name> [rel-path] # Print SKILL.md or a companion file (--raw for raw text)
axle skills validate               # Validate all SKILL.md files against the spec (--json)
```

### `axle mcp`

Manage `[mcp_servers.*]` entries in `config.toml` (shared across Headless, TUI, and ACP). For one-off runs, override or append servers with `--mcp-config '{...}'`.

> Axle's MCP client intentionally supports **MCP Tools only**; standalone MCP Resources (`resources/*`), Prompts (`prompts/*`), and Sampling/Roots are not supported.

```sh
# Add HTTP/SSE server (default --type auto; supports auto/http/sse, --allow-tool, --timeout, --json)
axle mcp add docs --url https://mcp.example.com --header "Authorization=Bearer xxx"

# Add Stdio server (command and args follow --)
axle mcp add fs --env "ROOT=/tmp" -- npx -y @modelcontextprotocol/server-filesystem .

axle mcp list                      # List configured servers (-v, --json)
axle mcp status [server]           # Probe connectivity and tool counts (-v expands exposed tools, --json)
axle mcp remove docs               # Remove a server (--json)
```

### `axle config`

Inspect and update `config.toml` (API keys are masked and tagged with source `env` or `config`; running `axle config` with no subcommand defaults to `show`):

```sh
axle config [--json]
axle config show [--json]
axle config path [--json]
axle config set-model deepseek/deepseek-flash [--json]
```

### `axle acp`

Run as an **ACP v1** (JSON-RPC 2.0 over stdio) server for IDEs and non-Go hosts; see [ACP Integration](./acp.md).

```sh
axle acp
```

---

## 4. Configuration (`config.toml`) & Environment Variables

Default path: `~/.config/axle/config.toml` (override with `AXLE_CONFIG`; template: [config.toml.example](../config.toml.example)). Environment variables override file values.

```toml
default_model = "deepseek/deepseek-flash"
# data_dir = "~/.local/share/axle"

[deepseek]
api_key = "sk-..."

[anthropic]
api_key = "sk-ant-..."

[openai]
api_key = "sk-..."

[gemini]
api_key = "AIza..."

[opencode-go]
api_key = "sk-..."

[mcp_servers.docs]
type = "http"
url = "https://mcp.example.com"

[mcp_servers.fs]
type = "stdio"
command = "npx"
args = ["-y", "@modelcontextprotocol/server-filesystem", "."]
```

| Environment Variable | Purpose |
| :--- | :--- |
| `DEEPSEEK_API_KEY`, `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `OPENCODE_API_KEY` | Official provider API keys |
| `AXLE_COMPAT_BASE_URL`, `AXLE_COMPAT_API_KEY`, `AXLE_COMPAT_MODEL` | OpenAI-compatible endpoint (Ollama, vLLM, LiteLLM, gateways) |
| `AXLE_MODEL` | Overrides `default_model` |
| `AXLE_CONFIG` | Overrides `config.toml` file path |
| `AXLE_DATA_DIR` | Overrides `data_dir` (sessions stored in `<data_dir>/sessions`) |
| `AXLE_DUMP_CONTEXT` | Default target for `--dump-context` (directory or `-` for stderr in headless/ACP) |
