# ACP Protocol Integration

`axle acp` exposes Axle over **ACP v1** (newline-delimited JSON-RPC 2.0 on `stdin`/`stdout`; diagnostics on `stderr`). Standard ACP clients (IDEs, Python/TypeScript/Rust hosts) work out of the box, while Axle-specific controls are exposed cleanly via `_meta` fields and `_local.axle/*` extension methods advertised in `agentCapabilities._meta`.

```text
┌───────────────────────────┐   stdin (NDJSON-RPC 2.0)   ┌───────────────────────────┐
│ Host Application / Client │ ─────────────────────────▶ │ axle acp                  │
│                           │                            │  ├─ Session lifecycle     │
│  ├─ Typed session calls   │ ◀───────────────────────── │  ├─ runtime.Agent loop    │
│  ├─ Async stream handler  │   stdout: responses,       │  ├─ workspace + agsh      │
│  └─ Permission handler    │   session/update,          │  └─ JSONL sessions + MCP  │
│                           │   request_permission       │                           │
└───────────────────────────┘                            └───────────────────────────┘
```

---

## 1. Host Integration Architecture

A production host integrating with `axle acp` only needs four building blocks:

1. **Subprocess transport**: Spawn `axle acp` (with `AXLE_CONFIG` or provider env vars configured) and exchange one JSON-RPC 2.0 object per `\n`-delimited line on `stdin`/`stdout`. Read `stderr` separately for diagnostics — `stdout` is strictly JSON-RPC.
2. **Single stdout demultiplexer**: Read `stdout` continuously in one reader loop and route each frame:
   - `id` present, `method` empty → correlate pending client request.
   - `method` present, `id` empty → dispatch notification (`session/update`, optional `_local.axle/session/event`).
   - `method` and `id` both present → handle server-initiated request (`session/request_permission`) **asynchronously** so the reader loop never stalls.
3. **Interactive permissions**: When `session/request_permission` arrives, present the pending `toolCall` to your UI/policy and reply with `{"outcome":{"outcome":"selected","optionId":"allow_once"}}` (or `"reject_once"`), or `{"outcome":{"outcome":"cancelled"}}` to abort the turn (`stopReason: "cancelled"`).
4. **Clean shutdown**: Close `stdin` (EOF) to drain any in-flight turn and exit cleanly; any blocked `session/request_permission` immediately cancels on EOF. To interrupt an active turn first, send `session/cancel`.

### Quickstart Wire Exchange

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/path/to/workspace"}}
{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"<sessionId>","prompt":[{"type":"text","text":"Summarize this repo"}]}}
```

### Reference Client & E2E Regression Suite

See [cmd/axle/acp_client_test.go](../cmd/axle/acp_client_test.go) for a complete, minimal stdio host client (demultiplexer, typed session API, async permission callback, graceful EOF shutdown) and [cmd/axle/acp_integration_test.go](../cmd/axle/acp_integration_test.go) for full subprocess end-to-end tests:

```sh
(cd cmd/axle && go test -v -race -count=1 .)
```

---

## 2. Standard ACP v1 Methods

| Method | Behavior |
| :--- | :--- |
| `initialize` | Negotiates capabilities; returns `protocolVersion: 1`, `agentInfo`, and `agentCapabilities` (with Axle extensions under `_meta`) |
| `session/new` | Creates a session (`cwd`, `mcpServers`, `additionalDirectories`, `systemPrompt`, `configOptions`); defaults to mode `standard` and `config.toml` `default_model` |
| `session/load` | Loads an existing session and replays history (returns `-32002` if not found; set `_meta.replay: false` to skip replay) |
| `session/resume` | Resumes an existing session without replaying history (returns `-32002` if not found) |
| `session/list` | Lists persisted and active sessions (strictly filtered by normalized `cwd` when supplied) |
| `session/close` | Closes an active session (cancels any in-flight run and defers resource cleanup until it exits) |
| `session/delete` | Closes and permanently deletes a persisted session |
| `session/prompt` | Runs a turn; accepts `text`, `image`, `resource`, and `resource_link` blocks |
| `session/cancel` | Cancels the active turn (notification or request) |
| `session/set_mode` | Switches permission mode (`readonly`, `supervised`, `standard`, `permissive`); emits `current_mode_update` and `config_option_update` |
| `session/set_config_option` | Switches `model`, `reasoning`, or `mode` and returns updated `configOptions` |
| `session/set_model` | Legacy model-switching method; emits `config_option_update` |

- **Approvals**: `session/new` defaults to permission mode `standard` (8/10 baseline). In default `callback` mode, soft-fence actions block via `session/request_permission` (`allow_once` / `reject_once`).
- **Custom tools**: Inject application tools through `session/new.mcpServers`. HTTP MCP `headers` accept either ACP's `[{name, value}]` array or a JSON object map.

---

## 3. `_meta` Parameters

Standard ACP fields always take precedence over `_meta` fields.

| Request | `_meta` Keys |
| :--- | :--- |
| `session/new`, `load`, `resume` | `sessionId`, `model`, `reasoning` (`none`/`low`/`medium`/`high`/`max`, default `medium`), `permissionMode` (`readonly`/`supervised`/`standard`/`permissive`), `instructions` (static), `skillsDirs`, `extraWritableDirs`, `approvalMode` (`callback` default or `suspend`), `replay` (`session/load` only) |
| `session/prompt` | `reminder` (ephemeral per-turn reminder), `model`, `reasoning`, `noPersist`, `responseFormat` (JSON Schema or `{"name", "schema", "strict"}`) |

Legacy aliases still accepted: session `_meta.extraAllowedDirs` for `extraWritableDirs`, and prompt/resume `_meta.instructions` for `reminder`.

---

## 4. Streaming Updates, Capabilities & Error Codes

- **`session/update`**: Streams `agent_thought_chunk`, `agent_message_chunk`, `tool_call` (`in_progress`), `tool_call_update` (`completed`/`failed`, standard `locations: [{path, line?}]`), `usage_update`, `current_mode_update`, `config_option_update`, and `available_commands_update`.
- **Skills & MCP discovery**: `session/new`, `session/load`, and `session/resume` return discovered `skills` and `mcp` inventories in result `_meta` and emit `available_commands_update` for discovered skills.
- **Optional client capabilities** (advertised in `initialize.clientCapabilities`):
  - `session.compaction`: enables `compaction_update` notifications.
  - `session.notices`: enables `notice` notifications for status/error/suspend messages.
  - `_meta["local.axle/events"]: true`: opt-in stream of raw `_local.axle/session/event` runtime notifications (disabled by default so standard ACP clients do not receive duplicate token traffic).

| Error Code | Meaning |
| :--- | :--- |
| `-32700` | Parse error (invalid JSON line) |
| `-32601` | Method not found |
| `-32602` | Invalid parameters (e.g., unknown mode, reasoning, configId, or missing required field) |
| `-32002` | Resource / session not found (`session/load`, `session/resume`, or operations on unknown/closed sessions) |
| `-32000` | Server / runtime error (e.g., `session is busy`, provider failure, store failure) |

---

## 5. Axle Extension Methods (`_local.axle/*`)

| Method | Description |
| :--- | :--- |
| `_local.axle/session/steer` | Redirect an in-flight run (`sessionId` + `prompt` or `message`) |
| `_local.axle/session/follow_up` | Queue a follow-up prompt after the active turn finishes |
| `_local.axle/session/pending` | Query pending approvals or suspended async tools |
| `_local.axle/session/resume` | Resume a suspended session (`token` + `approved` for approvals, or `token` + `toolResult` for async tools) |
| `_local.axle/session/cancel_pending` | Cancel a pending approval or async tool |
| `_local.axle/session/compact` | Manually compact the session while preserving the recent tail window (see [Sessions](./sessions.md)) |
| `_local.axle/session/fork` | Fork a new session from the current one (optional `atRecordId`) |
| `_local.axle/session/skills` | List Agent Skills discovered in the session |
| `_local.axle/session/mcp` | Query live MCP connection status and tool inventory |

### Suspend Response Format

When a turn suspends (`approvalMode: "suspend"` or an async tool), `session/prompt` returns standard `stopReason: "end_turn"` plus:

```json
{
  "stopReason": "end_turn",
  "_meta": {
    "local.axle/stopReason": "suspended",
    "local.axle/suspended": { "token": "...", "kind": "...", "toolCall": {}, "reason": "...", "payload": {} }
  }
}
```
