# ACP Protocol Integration

`axle acp` exposes Axle over **ACP v1** (newline-delimited JSON-RPC 2.0 on `stdin`/`stdout`, diagnostics on `stderr`). Standard ACP clients (IDEs and Python, TypeScript, or Rust hosts) work out of the box, while Axle-specific features are exposed via `_meta` fields and `_local.axle/*` extension methods advertised in `agentCapabilities._meta`.

```text
┌───────────────────────────┐   stdin (NDJSON-RPC 2.0)   ┌───────────────────────────┐
│ Host Application / Client │ ─────────────────────────▶ │ axle acp                  │
│                           │                            │  ├─ Session lifecycle     │
│  ├─ Typed session calls   │ ◀───────────────────────── │  ├─ *axle.Harness / loop  │
│  ├─ Async stream handler  │   stdout: responses,       │  ├─ workspace + agsh      │
│  └─ Permission handler    │   session/update,          │  └─ JSONL sessions + MCP  │
│                           │   request_permission       │                           │
└───────────────────────────┘                            └───────────────────────────┘
```

---

## 1. Host Integration Model

A production host integrating with `axle acp` needs four building blocks:

1. **Subprocess transport**: Spawn `axle acp` (with `AXLE_CONFIG` or provider env vars) and exchange one JSON-RPC 2.0 object per newline on `stdin`/`stdout`. Read `stderr` separately—`stdout` is strictly JSON-RPC.
2. **Single stdout demultiplexer**: Read `stdout` in one loop and route frames by shape:
   - `id` only → resolve pending client request.
   - `method` only → dispatch streaming notification (`session/update`, optional `_local.axle/session/event`).
   - `id` + `method` → handle server-initiated request (`session/request_permission`) **asynchronously** so the reader loop never stalls.
3. **Interactive permissions**: Present the pending `toolCall` from `session/request_permission` and reply with `selected` (`allow_once` or `reject_once`), or `cancelled` to stop the turn (`stopReason: "cancelled"`).
4. **Clean shutdown**: Close `stdin` (EOF) to cancel blocked permission prompts, drain any in-flight turn, and exit cleanly. Send `session/cancel` first if you want to interrupt an active turn immediately.

Reference client and end-to-end subprocess integration tests live in [cmd/axle/acp_client_test.go](../cmd/axle/acp_client_test.go) and [cmd/axle/acp_integration_test.go](../cmd/axle/acp_integration_test.go).

---

## 2. Standard ACP v1 Methods

| Method | Behavior |
| :--- | :--- |
| `initialize` | Negotiates capabilities; returns `protocolVersion: 1`, `agentInfo`, and `agentCapabilities` (including Axle extensions under `_meta`). |
| `session/new` | Creates a session (`cwd`, `mcpServers`, `additionalDirectories`, `systemPrompt`, `configOptions`); defaults to mode `standard` and `config.toml` `default_model`. |
| `session/load` | Loads an existing session and replays history (`-32002` if missing; set `_meta.replay: false` to skip replay). |
| `session/resume` | Resumes an existing session without replaying history (`-32002` if missing). |
| `session/list` | Lists persisted and active sessions (filtered by normalized `cwd` when supplied). |
| `session/close` | Closes an active session (cancels any active run and defers cleanup until it exits). |
| `session/delete` | Closes and permanently deletes a persisted session. |
| `session/prompt` | Executes a turn accepting `text`, `image`, `resource`, and `resource_link` blocks. |
| `session/cancel` | Cancels the active turn (notification or request). |
| `session/set_mode` | Switches permission mode (`readonly`, `supervised`, `standard`, `permissive`); emits `current_mode_update` and `config_option_update`. |
| `session/set_config_option` | Switches `model`, `reasoning`, or `mode` and returns updated `configOptions`. |
| `session/set_model` | Legacy model-switching method; emits `config_option_update`. |

- **Approvals**: Default `callback` mode pauses soft-fence actions via `session/request_permission`; set `_meta.approvalMode: "suspend"` for non-blocking cross-process suspend/resume.
- **Custom tools**: Inject host tools via `session/new.mcpServers` (HTTP MCP `headers` accept either ACP's `[{name, value}]` array or a JSON object map).

---

## 3. `_meta` Parameters

Standard ACP fields always take precedence over `_meta` fields:

| Request | `_meta` Keys |
| :--- | :--- |
| `session/new`, `load`, `resume` | `sessionId`, `model`, `reasoning` (`none`–`max`, default `medium`), `permissionMode` (`readonly` / `supervised` / `standard` / `permissive`), `instructions` (static), `skillsDirs`, `extraWritableDirs`, `approvalMode` (`callback` or `suspend`), `replay` (`session/load` only) |
| `session/prompt` | `reminder` (ephemeral per-turn reminder), `model`, `reasoning`, `noPersist`, `responseFormat` (JSON Schema or `{"name", "schema", "strict"}`) |

Legacy aliases still accepted: session `_meta.extraAllowedDirs` (`extraWritableDirs`) and prompt/resume `_meta.instructions` (`reminder`).

---

## 4. Streaming Updates, Capabilities & Error Codes

- **`session/update`**: Streams `agent_thought_chunk`, `agent_message_chunk`, `tool_call` (`in_progress`), `tool_call_update` (`completed`/`failed` with standard `locations`), `usage_update`, `current_mode_update`, `config_option_update`, and `available_commands_update`.
- **Skills & MCP discovery**: Session creation/loading returns discovered `skills` and `mcp` inventories in result `_meta` and emits `available_commands_update` for discovered skills.
- **Optional client capabilities** (`initialize.clientCapabilities`):
  - `session.compaction`: enables `compaction_update` notifications.
  - `session.notices`: enables `notice` notifications for status, error, and suspend messages.
  - `_meta["local.axle/events"]: true`: opt-in raw `_local.axle/session/event` stream (off by default to avoid duplicate token traffic).

| Error Code | Meaning |
| :--- | :--- |
| `-32700` | Parse error (invalid JSON line) |
| `-32601` | Method not found |
| `-32602` | Invalid parameters (unknown mode/reasoning/configId or missing required field) |
| `-32002` | Session not found |
| `-32000` | Server or runtime error (session busy, provider failure, store failure) |

---

## 5. Axle Extension Methods (`_local.axle/*`)

| Method | Description |
| :--- | :--- |
| `_local.axle/session/steer` | Redirect an in-flight run (`sessionId` + `prompt` or `message`) |
| `_local.axle/session/follow_up` | Queue a follow-up prompt after the active turn finishes |
| `_local.axle/session/pending` | Query pending approvals or suspended async tools |
| `_local.axle/session/resume` | Resume a suspended session (`token` + `approved` or `toolResult`) |
| `_local.axle/session/cancel_pending` | Cancel a pending approval or async tool |
| `_local.axle/session/compact` | Manually compact the session while preserving the recent tail window |
| `_local.axle/session/fork` | Fork a new independent session (optional `atRecordId`) |
| `_local.axle/session/skills` | List discovered Agent Skills |
| `_local.axle/session/mcp` | Query live MCP connection status and tool inventory |

---

## 6. Wire Examples

### Minimal Session Exchange

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/path/to/workspace"}}
{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"<sessionId>","prompt":[{"type":"text","text":"Summarize this repo"}]}}
```

### Suspended Prompt Response (`approvalMode: "suspend"` or Async Tool)

```json
{
  "stopReason": "end_turn",
  "_meta": {
    "local.axle/stopReason": "suspended",
    "local.axle/suspended": { "token": "...", "kind": "...", "toolCall": {}, "reason": "...", "payload": {} }
  }
}
```
