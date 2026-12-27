# ACP Protocol Integration

`axle acp` exposes Axle over **ACP v1** (JSON-RPC 2.0, newline-delimited JSON on `stdin`/`stdout`; diagnostics on `stderr`). Standard ACP clients (such as IDEs) work out of the box; Axle-specific controls are exposed via `_meta` fields and `_local.axle/*` methods advertised in `agentCapabilities._meta`.

```text
Host  ──▶  initialize  ──▶  session/new|load|resume  ──▶  session/prompt
Host  ◀──  session/update (text, thinking, tools, usage)
Host  ◀──  _local.axle/session/event (full runtime events)
Host  ◀──  session/request_permission  ──▶  approve / deny
      └─ or suspended checkpoint       ──▶  _local.axle/session/resume
```

---

## 1. Standard Methods

| Method | Behavior |
| :--- | :--- |
| `initialize` | Negotiates capabilities; returns `protocolVersion: 1` and `agentCapabilities._meta` |
| `session/new` | Creates a session (`cwd`, `mcpServers`, `additionalDirectories`, `systemPrompt`, `configOptions`); defaults to mode `standard` |
| `session/load` | Loads a session and replays history (set `_meta.replay: false` to skip replay) |
| `session/resume` | Resumes an existing session without replaying history |
| `session/list` / `session/close` / `session/delete` | Lists, closes, or deletes sessions |
| `session/options` | Returns configurable options for a session |
| `session/prompt` | Runs a turn; accepts `text`, `image`, `resource`, and `resource_link` blocks |
| `session/cancel` | Cancels the active turn |
| `session/set_mode` | Switches permission mode between `readonly`, `supervised`, `standard`, and `permissive` |
| `session/set_config_option` | Switches `model`, `reasoning`, or `mode` |
| `session/set_model` | Legacy model-switching method for older clients |

- **Approvals**: `session/new` defaults to permission mode `standard` (8/10 baseline). In default `callback` mode, soft-fence actions block via `session/request_permission`.
- **Custom tools**: Inject application tools through `session/new.mcpServers`. HTTP MCP `headers` accept either ACP's `[{name, value}]` array or a JSON object map.

---

## 2. `_meta` Parameters

Standard ACP fields always take precedence over `_meta` fields.

| Request | `_meta` Keys |
| :--- | :--- |
| `session/new`, `load`, `resume` | `sessionId`, `model`, `reasoning` (`none`/`low`/`medium`/`high`/`max`, default `medium`), `permissionMode` (`readonly`/`supervised`/`standard`/`permissive`), `instructions` (static), `skillsDirs`, `extraAllowedDirs`, `approvalMode` (`callback` default or `suspend`), `replay` (`session/load` only) |
| `session/prompt` | `instructions` (ephemeral per-turn reminder), `model`, `reasoning`, `noPersist`, `responseFormat` (JSON Schema or `{"name", "schema", "strict"}`) |

---

## 3. Events & Notifications

- **`session/update`**: Streams text, thinking traces, tool calls (with `kind` and human-readable `title`, e.g. `Load skill: <name>` or `server / tool` / `Title` annotation), and `usage_update`.
- **Skills & MCP discovery**: `session/new`, `session/load`, and `session/resume` return `skills` and `mcp` inventories in result `_meta` and emit `available_commands_update` for discovered skills.
- **Optional client capabilities**: Clients advertising `session.compaction` or `session.notices` receive compaction and notice updates.
- **`_local.axle/session/event`**: Streams full Axle lifecycle events (`step_*`, `steer`, `suspended`, etc.).

---

## 4. Axle Extension Methods (`_local.axle/*`)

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
