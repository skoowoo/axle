# CLI & Headless Integration Guide

`axle` ships as a single binary (`cmd/axle`) built on top of `*axle.Harness`. One config (`~/.config/axle/config.toml` or `AXLE_CONFIG`), one MCP registry, one Agent Skills discovery pipeline, and one local session store are shared across **Headless (`-p`)**, **Interactive TUI**, and **ACP Server** modes.

## Install

```sh
go install github.com/skoowoo/axle/cmd/axle@latest
# Or build from a local checkout:
go build -o axle ./cmd/axle
```

---

## 1. Headless Integration (`-p`)

Built for clean subprocess integration from Python, Node.js, Go, Rust, CI/CD, cron jobs, and Unix pipelines. Headless mode activates automatically whenever `-p` / `--prompt`, positional arguments, or piped non-TTY `stdin` are supplied.

### Output Formats & Structured JSON

- **`--format text` *(default)***: `stdout` receives **only the final assistant answer** (ANSI-rendered Markdown on an interactive TTY when `NO_COLOR` is unset; pure UTF-8 Markdown when piped). Diagnostics, progress, warnings, and errors go strictly to `stderr`:
  - *(default)*: silent except warnings and errors.
  - `-v`: phase narration, grouped read-only summaries, mutating/error tools, thinking summary, elapsed time, and usage.
  - `-vv`: every individual tool call with byte counts, per-step thinking summaries, and usage.
  - `-vvv`: full streamed `[thinking]`, raw JSON tool arguments, every tool result, and usage.
- **`--format json`**: Emits **one self-contained JSON document** on `stdout` for both success (`"ok": true`) and failure (`"ok": false`, `"error": {kind, message, hint, retryable, exitCode}`), without duplicating error text to `stderr`.
- **`--format stream-json`**: Streams **real-time NDJSON** `runtime.Event` frames on `stdout` (`run_start`, `step_start`, `thought_delta`, `text_delta`, `tool_start`, `tool_end`, `subagent`, `compact_start`, `compact_end`, `usage`, `step_end`, `status`, `error`, `run_end`). Deltas flush immediately without coalescing, and failures emit a structured `error` event on `stdout`.
- **`--output-schema <json-or-file>`**: Enforces a JSON Schema on the final answer (inline JSON or file path, optional `@` prefix), automatically runs repair turns on validation failure, and prints only the validated JSON in `text` mode (or populates `"structured"` in `json` mode).

### Exit Codes & Error Contract

All formats share one exit-code and error-classification contract (each error is reported once):

| Exit Code | Meaning | Typical `error.kind` |
| :---: | :--- | :--- |
| `0` | Run completed normally (`end_turn`, passing `--output-schema` if set) | — |
| `1` | Runtime, provider, tool, stop-condition, truncation, or schema validation failure | `rate_limit`, `server`, `network`, `context_overflow`, `truncated`, `stop_condition`, `schema_validation`, `unknown` |
| `2` | Invalid flags/arguments, malformed config/schema, missing credentials, or session lookup failure | `invalid_input`, `config`, `auth`, `session` |
| `3` | Permission rules blocked an action (headless mode always fails closed on `Ask`) | `permission` |
| `124` | Execution timed out (`--max-duration`) | `timeout` |
| `130` | Interrupted or cancelled (`SIGINT` / `SIGTERM`) | `cancelled` |

### Safety Defaults & Guardrails

- **Permission modes**: Select `readonly`, `supervised`, `standard` *(default)*, or `permissive` via `--permission-mode`, layered cleanly over any `permissions.json` rules file (see [Permissions & Security](./permissions.md#6-declarative-rules-files)).
- **Workspace safety**: Launching without `--cwd` from `$HOME` or `/` automatically creates an isolated temporary workspace cleaned up on exit. Pass `--cwd <dir>` (plus repeatable `--add-dir`) to mount explicit directories, or `--no-workspace` to disable built-in file/shell tools and project context.
- **Execution guardrails**: Bound unattended runs with `--max-steps`, `--max-total-tokens`, and `--max-duration`.
- **Per-worker isolation**: Set `AXLE_CONFIG` and `AXLE_DATA_DIR` to isolate config and session storage per worker or tenant without touching `$HOME`.

### Headless Examples

```sh
# Single-shot read-only audit & pipe with structured JSON output
git diff | axle -p "Assess release risk" --permission-mode readonly --output-schema @./schemas/review.json

# Machine-readable summary or real-time NDJSON stream with guardrails
axle -p "List all Go packages" --format json --max-steps 8 --max-duration 2m | jq '{ok, sessionId, usage, text}'
axle -p "List all Go packages" --format stream-json | tail -n 1

# Multi-turn continuity, branching, or stateless tool-less execution
axle -p "Inspect runtime/loop.go" --session-id pr-128
axle --fork pr-128 -p "Try an alternative approach"
axle -p "Draft a release note" --no-workspace --no-session
```

### Headless Flags Reference

| Flag | Default | Purpose |
| :--- | :--- | :--- |
| `-p, --prompt <text>` | — | Single-shot prompt (`-` reads solely from `stdin`; piped `stdin` is appended when `-p` is set) |
| `--format <text\|json\|stream-json>` | `text` | Final Markdown, single summary JSON object, or real-time NDJSON event stream |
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
| `--system-prompt <text>` / `--system-prompt-file <path>` | — | Override static system instructions |
| `--session-id <id>` / `-c, --continue` / `--fork <id>` / `--no-session` | auto | Select, continue, fork, or skip session persistence |
| `--max-steps` / `--max-total-tokens` / `--max-duration` | `64` / unlimited | Execution guardrails |
| `--dump-context <dir\|->` | — | Dump per-step assembled LLM context to dir or `stderr` (`-`); also `AXLE_DUMP_CONTEXT` |
| `-v / -vv / -vvv` | `0` | Diagnostic verbosity to `stderr` |
| `-V, --version` | `false` | Print version and exit (supports `--format json`) |

---

## 2. Interactive TUI

Run `axle` with no prompt in a terminal to open the interactive AI workbench (`axle -c` continues the last session; `axle --fork <id>` branches from an existing session; `axle --session-id <id>` resumes a specific session).

- **First-run setup**: If no provider is configured, a fullscreen wizard guides provider selection, credential verification, and default model choice (re-run anytime via `axle setup`).
- **Live controls**: Press `Shift+Tab` while idle to cycle everyday permission modes (`Standard` → `Read-only` → `Supervised`), `Ctrl+O` (or `/details`) to toggle raw tool/token telemetry, and `Tab` on an empty prompt to cycle starter suggestions.
- **In-flight steering & approvals**: Submit text while a run is active to steer at the next tool boundary. Approval cards support `[y]` allow once, `[a]` allow for this session, `[p]` persist to `permissions.json`, `[r]` deny with feedback, and `[n/Esc]` deny (high-risk commands allow single-use approval only).
- **Transcript rendering**: Assistant Markdown is fitted to the terminal, including headings, lists, code blocks, and GFM tables. Piped headless output stays raw Markdown.
- **Layout**: The workbench uses the fullscreen terminal. Transcript, welcome card, composer, and status bar share one frame. Resize redraws every block from its source. Scroll the transcript with the mouse wheel or `PgUp`/`PgDn`.

| Slash Command | Action |
| :--- | :--- |
| `/model`, `/reasoning` | Switch default model or reasoning effort (`none`–`max`) |
| `/permission-mode [mode]`, `/permission-rules` | Switch permission mode or inspect active rules |
| `/session-new`, `/session-resume`, `/session-fork [title]`, `/session-rename <title>`, `/session-compact` | Manage session lifecycle and manual rolling compaction |
| `/skills [name]`, `/mcp [server]` | Inspect discovered Agent Skills or configured MCP servers |
| `/context-inspect`, `/context-dump [path]` | Inspect latest prompt token/cache breakdown or dump full request |
| `/details`, `/clear`, `/help`, `/exit` | Toggle details (`Ctrl+O`), clear screen, help, or exit |

---

## 3. Management Subcommands

Management subcommands (`models`, `sessions`, `skills`, `mcp`, `config`) support `--format text|json` (shorthand `--json`), emitting a structured JSON envelope on both success and failure in JSON mode:

| Subcommand | Purpose |
| :--- | :--- |
| `axle setup` | Interactive provider setup wizard (saves `config.toml` with `0600` permissions) |
| `axle models` | Query live models across configured providers |
| `axle sessions list\|show\|fork\|rename\|delete` | Inspect, branch, rename, or delete local JSONL sessions (prefix match supported; alias `session`, `rm`) |
| `axle skills list\|show\|validate` | Inspect and validate Agent Skills (`--skills-dir` > `<cwd>/.agents/skills` > `~/.agents/skills`; alias `skill`) |
| `axle mcp add\|list\|status\|remove` | Manage HTTP/SSE/Stdio MCP tool servers in `config.toml` (supports MCP Tools only) |
| `axle config [show\|path\|set-model]` | Inspect masked config values, locate `config.toml`, or change `default_model` |
| `axle acp` | Start the ACP v1 JSON-RPC 2.0 stdio server (see [ACP Integration](./acp.md)) |

---

## 4. Configuration (`config.toml`) & Environment Variables

Default path: `~/.config/axle/config.toml` (override via `AXLE_CONFIG`; full template in [config.toml.example](../config.toml.example)). Environment variables always override file values.

```toml
default_model = "deepseek/deepseek-flash"
# data_dir = "~/.local/share/axle"

[deepseek]
api_key = "sk-..."

[mcp_servers.docs]
type = "http"
url = "https://mcp.example.com"
```

| Environment Variable | Purpose |
| :--- | :--- |
| `DEEPSEEK_API_KEY`, `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `OPENCODE_API_KEY` | Official provider API keys |
| `AXLE_COMPAT_BASE_URL`, `AXLE_COMPAT_API_KEY`, `AXLE_COMPAT_MODEL` | OpenAI-compatible endpoint (Ollama, vLLM, LiteLLM, gateways) |
| `AXLE_MODEL` | Overrides `default_model` |
| `AXLE_CONFIG` | Overrides `config.toml` path |
| `AXLE_DATA_DIR` | Overrides `data_dir` (sessions stored in `<data_dir>/sessions`) |
| `AXLE_DUMP_CONTEXT` | Default target for `--dump-context` (directory or `-` for `stderr`) |
