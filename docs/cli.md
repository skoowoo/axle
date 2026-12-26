# CLI Guide

`axle` ships as a single binary backed by one config (`~/.config/axle/config.toml`), one MCP registry, one Agent Skills discovery pipeline, and one local session store across **Interactive TUI**, **Headless (`-p`)**, and **ACP Server** modes.

---

## 1. Execution Modes

### Interactive TUI (Default)

```sh
axle                    # Start a new session
axle -c                 # Continue the most recent saved session
axle --fork <id>        # Fork a new independent session from an existing one
axle --session-id <id>  # Open or resume a specific session (unique prefix supported)
axle -m deepseek/deepseek-flash
```

| Command | Action |
| :--- | :--- |
| `/model` | Switch model (persisted as `default_model`) |
| `/resume` | Pick and resume a previous session |
| `/new` / `/clear` / `/exit` / `/help` | Start a new session / clear screen / exit / show help |
| `/fork [title]` / `/rename <title>` | Fork into a new session / rename the current session |
| `/skills [name]` | Browse discovered Agent Skills or inspect one skill |
| `/mcp [server]` | Inspect configured MCP servers, status, and tools |
| `/permissions` | Inspect the active `agsh` policy and session allow rules |
| `/context [dump [path]]` | Inspect latest LLM prompt context, token breakdown, and cache hash (or dump to a file) |
| `/compact` | Compact the current session context |
| `/reasoning` | Switch reasoning effort (`default`, `off`, `low`, `medium`, `high`, etc.) |

**In-flight interaction**: The input box stays live during a run; submitting text sends a `Steer` at the next tool boundary. Approval cards accept `[y]` allow once, `[a]` allow for this session, `[p]` save to active `agsh.json`, `[r]` deny with feedback, and `[n/Esc]` deny (high-risk commands like `git reset --hard`, `git restore .`, and `rm -rf` allow single-use approval only).

### Headless One-Shot (`-p`)

Triggered by `-p`, positional arguments, or piped stdin. `stdout` always receives **only the final answer** (safe for pipes and redirection); progress and diagnostics go to `stderr`.

```sh
axle -p "Summarize the repository layout"
echo "Check README for typos" | axle

# Continue the same session across turns (shared with the TUI store)
axle -p "Review the execution loop in runtime/loop.go"
axle -c -p "Explain how read-only tools run concurrently"

# Stream structured JSONL events to stdout
axle -p "List all Go packages" --format json

# Override policy, dump per-step LLM context, attach images, or skip session persistence
axle -p "Fix the failing tests" --shell-config .axle/agsh.json
axle -p "Review runtime/loop.go" --dump-context ./tmp/ctx  # or '-' for stderr; also AXLE_DUMP_CONTEXT
axle -p "Explain this screenshot" -i ./error.png --no-session
```

| Flag | `stderr` Output |
| :--- | :--- |
| *(default)* | Silent except errors and truncation warnings |
| `-v` | Phase narration, grouped read-only summaries, mutating/error tools, thinking summary, elapsed time, and usage |
| `-vv` | Phase narration, every individual tool call with byte counts, per-step thinking summaries, and usage |
| `-vvv` | Full streamed `[thinking]`, raw JSON tool arguments, every tool result, and usage |

### Workspace & Security Policy Defaults

- **Safe workspace default**: When launched without `--cwd` from `$HOME` or `/`, `axle` automatically runs in an isolated ephemeral temp workspace (cleaned up on exit) instead of mounting `$HOME` or `/`. Pass `--cwd <dir>` to mount a directory explicitly (and `--add-dir <dir>` for extra allowed paths).
- **Policy precedence**: `axle` loads `agsh` security rules in order: `--shell-config <path>` > `<cwd>/.axle/agsh.json` > `~/.config/axle/agsh.json` > built-in 8/10 baseline (with the active `agsh.json` write-protected). High-impact actions prompt in the TUI and fail closed in headless mode; see [Permissions, Approvals & Security Boundaries](./permissions.md).

---

## 2. Subcommands

### `axle prompt`

Preview the assembled static system prompt, per-section sizes, and registered tools for a workspace with zero LLM calls or API keys (see [Prompt Management & Customization](./prompts.md#4-debugging-and-inspecting-assembled-context)):

```sh
axle prompt [--cwd <dir>] [--schemas] [--json]
```

### `axle models`

Query live models across configured providers (see [Multi-Model Routing and Custom Protocols](./providers.md)):

```sh
axle models [--json]
```

### `axle sessions` *(alias: `session`)*

Manage append-only JSONL sessions in `~/.local/share/axle/sessions` (see [Session Architecture and Long-Horizon Compaction](./sessions.md)):

```sh
axle sessions list                   # Recent sessions chronologically (--cwd, -n, --json)
axle sessions show <id>              # Replay session records (prefix match, --json)
axle sessions fork <id> [--at <rec>] # Fork a new session (optionally at a specific record)
axle sessions rename <id> <title>    # Rename a session
axle sessions repair <id>            # Strip corrupted JSONL lines and rebuild index.json
axle sessions delete <id>            # Delete a session (prefix match)
```

### `axle skills` *(alias: `skill`)*

Inspect Agent Skills for the current workspace. Discovery order (first match wins on duplicate names): `--skills-dir` > `<cwd>/.agents/skills` > `<cwd>/.claude/skills` > `~/.agents/skills` > `~/.claude/skills`.

```sh
axle skills list                   # Group skills by source (-v, --cwd, --skills-dir, --json)
axle skills show <name> [rel-path] # Print SKILL.md or a companion file (--raw for raw text)
axle skills validate               # Validate all SKILL.md files against the spec (--json)
```

### `axle mcp`

Manage `[mcp_servers.*]` entries in `config.toml` (shared across TUI, Headless, and ACP). For one-off runs, override or append servers with `--mcp-config '{...}'`.

```sh
# Add HTTP/SSE server (default --type auto; supports auto/http/sse, --allow-tool, --deny-tool, --timeout)
axle mcp add docs --url https://mcp.example.com --header "Authorization=Bearer xxx"

# Add Stdio server (command and args follow --)
axle mcp add fs --env "ROOT=/tmp" -- npx -y @modelcontextprotocol/server-filesystem .

axle mcp list                      # List configured servers (-v, --json)
axle mcp status                    # Probe connectivity, latency, and capabilities (--json)
axle mcp tools [server]            # Inspect exposed tools (-v, --json)
axle mcp resources [server]        # Inspect exposed resources (-v, --json)
axle mcp prompts [server]          # Inspect exposed prompt templates (-v, --json)
axle mcp remove docs               # Remove a server
```

### `axle config`

Inspect and update `config.toml` (API keys are masked and tagged with source `env` or `config`):

```sh
axle config path
axle config show
axle config set-model deepseek/deepseek-flash
```

### `axle acp`

Run as an **ACP v1** (JSON-RPC 2.0 over stdio) server for IDEs and non-Go hosts; see [ACP Protocol Integration](./acp.md).

```sh
axle acp
```

---

## 3. Configuration (`config.toml`)

Location: `~/.config/axle/config.toml` (template: [config.toml.example](../config.toml.example)). Environment variables override file values.

```toml
default_model = "deepseek/deepseek-flash"

[deepseek]
api_key = "sk-..."

[anthropic]
api_key = "sk-ant-..."

[openai]
api_key = "sk-..."

[google]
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

**Environment variables**: `DEEPSEEK_API_KEY`, `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `OPENCODE_API_KEY`, `AXLE_MODEL`, `AXLE_DATA_DIR`, `AXLE_DUMP_CONTEXT`, `AXLE_COMPAT_BASE_URL`, `AXLE_COMPAT_API_KEY`.
