# Session Architecture and Long-Horizon Compaction

Axle's session system supports **long-running, continuous single-session conversations** across personal assistant, research, planning, and coding workflows.

- **Append-only linear log with automatic rotation**: Immutable JSONL timeline with monotonically increasing sequence numbers (`seq`), transparently rotating older compacted history into `archive/<session-id>/` when long-running active files cross semantic boundaries.
- **Independent branching via `Fork`**: Copies a history prefix into a brand-new, decoupled session with lineage metadata while leaving the source session untouched.
- **Decoupled blob storage**: Externalizes inline images and `>16 KiB` tool outputs into content-addressed `blobs/<sha256>` files; only records from the latest `KeepFrom` onward are hydrated on load.
- **Two-tier compaction & recall**: Immutable prefixes within each active log for full prompt-cache hits, cache-warm rolling checkpoints with rule-based overflow fallback, and on-demand `recall_history` retrieval with zero-cost lexical cues.

> **Scope**: `session` handles within-session persistence, forking, and long-horizon compaction only. Cross-session memory is injected separately by the host via `RunInput.Reminder` or `runtime.WithRunReminders` (see [Prompt Management](./prompts.md)).

---

## 1. Storage Layout (`JSONL + archive/ + blobs/ + index.json`)

The default local store, `store.JSONLStore` in `github.com/skoowoo/axle/session/store` (CLI default `~/.local/share/axle/sessions`; configurable via `AXLE_DATA_DIR` or `axle.Config.Session.Dir`, or assembled together with compaction via `session.Open`), needs no database or CGO:

```text
<sessions-dir>/
├── <session-id>.jsonl              # Active JSONL log (one Record per line)
├── archive/<session-id>/           # Immutable archive files rotated on compaction (created on demand)
│   └── 000001.jsonl
├── blobs/<sha256>                  # Externalized payloads (>16 KiB, images)
├── .locks/<session-id>.lock        # Stable cross-process session lockfiles
└── index.json                      # Self-healing metadata index
```

### 1.1 Record Kinds (`runtime.Record`)

Every record carries a unique `id`, monotonic `seq`, `kind`, and `createdAt` timestamp:

| `RecordKind` | Purpose | Key Fields |
| :--- | :--- | :--- |
| `meta` | Session header (`sessionId`, `cwd`, `model`), title updates (`Rename`), and fork lineage | `Meta`, `ForkedFrom` |
| `message` | Single conversation message (`user` / `assistant` / `tool`) | `Message` |
| `compact` | Rolling checkpoint: summary plus start pointer of the retained tail window | `Summary`, `KeepFrom` |
| `suspend` | Cross-process suspension checkpoint (approval or async tool execution) | `Suspend` |
| `resume` | Confirmation record resuming a suspended session | `ResumeToken` |

### 1.2 Blob Externalization & KeepFrom Hydration

- **Write-time externalization (`JSONLStore.Append`)**: Offloads all inline base64 images (`BlockImage`) and any `ToolResult.Content` over **16 KiB** to `blobs/<sha256>`. The JSONL record keeps only a UTF-8-aligned preview (first **2 KiB** + last **1 KiB**), `BlobRef`, and `ByteCount`.
- **KeepFrom hydration (`JSONLStore.Load`)**: Hydrates blobs only from the latest `RecordCompact` and its `KeepFrom` boundary onward; compacted screenshots and logs remain on disk.
- **On-demand reads**: `recall_history` fetches full historical payloads transparently via the optional `session.BlobReader` interface.
- **Zero-copy deduplication**: Forked sessions share identical SHA-256 blobs with their parent session without duplicating files.

### 1.3 Automatic Rotation on Compaction & Archive Retention

Long-running single sessions (personal bots, autonomous ops agents) stay bounded without changing `sessionID`:

- **Transparent rotation on `Compact`**: Rotation runs only when a `RecordCompact` carrying a valid `KeepFrom` boundary is appended (never on ordinary turns and never while an unresolved `RecordSuspend` checkpoint is active), governed by `store.RotationConfig` (`store.WithRotation`, or `store.WithoutRotation` to opt out):
  1. **New-day idle boundary (strict AND)**: When activity both crossed a calendar day **and** was idle for at least `RotateIdleGap` (default **12h**), records before the latest `KeepFrom` rotate into `archive/<session-id>/<NNNNNN>.jsonl` so a new day starts clean without splitting midnight conversations.
  2. **Continuous-work lag**: During continuous work, the active `<session-id>.jsonl` keeps up to `KeepCheckpoints` (default **1**) checkpoint so recently compacted turns remain in memory for fast lexical cues; once exceeded, older completed history through the evicted checkpoint rotates into `archive/<session-id>/<NNNNNN>.jsonl` in strictly monotonic `seq` order.
  3. **Size backstop**: When the active file reaches `MaxActiveBytes` (default **4 MiB**), records before the latest `KeepFrom` rotate out to bound active file size.
- **Active load (`Load`) vs. complete timeline (`LoadHistory`)**: `SessionStore.Load` returns the active log needed to continue execution (`Run`, `session.Compact`, `Pending`, and in-memory lexical cues stay bounded to `<session-id>.jsonl`). Full-history readers (`session.History`, `axle sessions show`, ACP `session/load` replay, `session.Fork`, and on-demand `recall_history`) read across all retained archive files plus the active file via `session.HistoryReader` (`LoadHistory`).
- **Archive retention & blob reclamation**: By default all archive files are kept (`store.ArchiveRetention{}` has zero limits). Configure retention separately with `store.WithArchiveRetention(store.ArchiveRetention{MaxFiles, MaxAge})`, call `st.PruneArchives()` to prune across idle sessions, and follow with `st.GCBlobs()` to reclaim blobs no longer referenced by any active file or retained archive file.
- **`IdleTrigger` vs. `RotateIdleGap`**: These are independent knobs—`compact.IdleTrigger(idleAfter, minRatio)` controls *when to compact* (e.g., 30 min after provider prompt-cache TTL expires), whereas `store.RotationConfig.RotateIdleGap` controls *when a compaction rotates out to archive* (default 12h + calendar day change).

### 1.4 Index Self-Healing, Locking & Crash Recovery

- **Self-healing `index.json`**: `List` validates each `.jsonl` file's byte size and `mtime` against the index. Missing, corrupted, or stale entries trigger an automatic rescan across retained archives and the active file with atomic write (temp file + `rename`).
- **Concurrency & repair**: Per-session access is protected by an in-process mutex and a stable cross-process lockfile (`.locks/<session-id>.lock`, unaffected by atomic `rename` during rotation or repair). Atomic rewrites call `fsync` before `rename`, rotation deduplicates against the latest archive file so crash recovery is idempotent, and `JSONLStore.Repair` atomically strips broken trailing lines and rebuilds the index.

---

## 2. Linear Topology: Fork, Rename & Lookup

- **Independent branching (`Fork`)**: Copies the complete retained source timeline (archives + active log) up to `atRecordID` (default: latest record) into a new session with `ForkedFrom: {SessionID, RecordID}` and appends `(fork)` to any existing title. Transient `suspend` / `resume` records are skipped so the fork is immediately runnable. Both sessions evolve independently while sharing SHA-256 blobs.
- **Naming (`Rename`)**: Appends `RecordMeta{Meta: {"title": title}}` and updates `index.json`. Listings prefer the explicit title and fall back to a preview of the first user message.
- **Prefix resolution (`ResolveID`)**: Matches either an exact session ID or a unique prefix (e.g., `axle sessions show a1b2`).

---

## 3. Two-Tier Context Compaction & Recall

Axle keeps message prefixes **strictly immutable within each active log** so provider prompt caches stay hot on every step (trading higher in-log memory and token retention of tool outputs before checkpoint rotation for 100% prompt-cache stability and uninterrupted reasoning; per-tool output caps in `agsh` and `dispatch.DefaultOutputTruncator` bound single tool outputs at ingress). All ratio-based thresholds operate against the **effective input window** (`E = ContextWindow - ReservedOutput`, where `ReservedOutput` is `min(MaxTokens, ContextWindow/4)` when `MaxTokens > 0`, or `min(compact.DefaultOutputReserveTokens, ContextWindow/5)`—16k on large windows—when `MaxTokens == 0`):

```text
Estimated projected tokens
  ├── >= 65% E (post-run)──▶ Optional async pre-compaction (TUI / ACP, cache-warm)
  ├── >= 80% E           ──▶ Cache-warm rolling checkpoint + verbatim tail
  ├── Context overflow   ──▶ Reactive forceCompact (LLM -> rule fallback) + retry
  └── After compaction   ──▶ Inject recall_history tool + zero-cost lexical cues
```

### 3.1 Rolling Compaction, Cache-Warm Reuse, Rule Fallback & Async Pre-Compaction

Runs when estimated tokens cross the configured trigger (default `compact.ThresholdTrigger(0.80)` on `EffectiveWindow()`), on manual `/session-compact` (`session.Compact`), optionally asynchronously after a completed turn (`axle.SessionConfig{AsyncCompaction: true}`, `compact.WithAsync(true)`, or `h.SetAsyncCompaction(true)`), or reactively via `forceCompact` after a context-overflow error:

- **Cache-warm same-model compaction**: `compact.SummaryCompactor` (in `github.com/skoowoo/axle/session/compact`) always tries cache-warm prefix reuse first, then falls back to standalone budgeted transcript summarization. Across automatic step compaction, post-run async pre-compaction, and manual `/session-compact` on the same model, it first reuses the main conversation's `System`, `Tools`, and `ProjectedMessages` with an ephemeral tail summarization instruction to hit warm provider prompt caches, and transparently falls back to standalone budgeted transcript summarization (`MaxInputChars`) when a separate llm/model is configured or if cache-warm fails/returns empty text.
- **Deterministic zero-model overflow fallback**: On context overflow (`forceCompact`), if no compactor is configured or LLM summarization fails/returns empty, Axle automatically falls back to deterministic rule-based compaction—structurally truncating the older prefix while preserving any prior checkpoint plus `recall_history` pointers for dropped user turns.
- **Optional post-run async pre-compaction**: Enabled declaratively via `axle.SessionConfig{AsyncCompaction: true}`, `compact.WithAsync(true)` (on `compact.NewEngine(...)`), or dynamically via `h.SetAsyncCompaction(true)` (on by default for long-lived interactive TUI and ACP hosts; off for one-shot CLI). After a normal `StopEndTurn` when the configured `compact.Trigger` fires (default `compact.ThresholdTrigger(0.80)`), summarization runs lock-free in the background while the prompt cache is hot and commits via optimistic tail-record check. New turns cancel in-flight background compaction immediately without blocking; `Agent.Close()` / `Harness.Close()` is a terminal shutdown hook that cancels and drains cleanly.
- **Verbatim tail (`KeepFrom`)**: Compaction always preserves a verbatim tail whenever at least two compactable records exist. With `>= 2` user turns in the active window, `selectCompactTail` walks backward along `RoleUser` boundaries to retain roughly **1/6 of the effective window** (defaulting to **16,000 tokens** when no window size is configured), always keeping at least the latest user turn verbatim; on single-turn sessions it falls back to keeping the latest non-`RoleTool` message. Only last-resort overflow recovery on a single oversized message compacts without a `KeepFrom` tail.
- **Incremental rolling merge (`compact.ActiveWindowRecords`)**: Reconstructs logical order across the `KeepFrom` pointer:
  ```text
  [Previous checkpoint] + [Previous KeepFrom tail] + [Aged-out turns]
  ```
  When running in transcript mode, `compact.SummaryCompactor` folds only this logical prefix—never re-summarizing ancient compacted records and never dropping the prior tail. When input exceeds `MaxInputChars`, it keeps the leading `[Previous checkpoint]` and trims older intermediate turns on UTF-8 rune boundaries.
- **6-section checkpoint structure**: Targets ~1200 tokens (default `MaxOutputTokens: 2048`), omitting empty sections:

| Section | Preserved Content | Rolling Update & Eviction Rules |
| :--- | :--- | :--- |
| `## User Preferences & Standing Constraints` | Explicit preferences, style/formatting rules, hard constraints, boundaries | Retained across topics until explicitly revoked |
| `## Active Goal & Current State` | Ongoing goals, latest progress, verification status, next steps | Active goals only; completed/parked goals become one-line pointers |
| `## Key Decisions & Conclusions` | Settled design/plan choices, trade-offs, verified conclusions | Kept concise to avoid re-litigating settled decisions |
| `## Key Facts, Entities & Artifacts` | Exact paths/changes, URLs, IDs, dates/times, numbers/budgets, artifacts | Preserved verbatim; vague paraphrasing prohibited |
| `## Open Items & Pitfalls` | Open questions, pending approvals/inputs, active blockers or gotchas | Resolved items removed to bound summary size |
| `## Earlier Topics (Recall Pointers)` | One-line summaries with distinctive keywords for finished/shelved topics | Hot index for targeted `recall_history` lookups |

### 3.2 On-Demand History Recall (`recall_history`) & Lexical Cues

- **Conditional injection**: Exposed only when `session.HasCompactedHistory(records)` is `true`, adding zero tool-schema overhead to short sessions.
- **Zero-cost lexical cue reminder (`session.NewRecallCueReminder`)**: Wired automatically by `axle.Open` as an ephemeral `WithRunReminders` hook. When a compacted session receives a prompt mentioning distinctive identifiers, file paths, or rare terms from compacted in-memory records still in the active log (including inline tool-result previews, never reading archive files or blob files from disk), it injects concise tail cues with matching `record_id`s without touching `StaticPrefix` or cached history.
- **Read-only permission**: Automatically allowed under `supervised` / `readonly` permission modes without prompting for approval.

| Mode | Arguments | Behavior |
| :--- | :--- | :--- |
| **Timeline overview** | *(none)* | Lists `record_id`, `seq`, and a one-line summary for all user turns and checkpoints |
| **Keyword search** | `query`, optional `limit` (default `8`, max `20`) | Case-insensitive whitespace-AND match in reverse chronological order; scans externalized blobs (first **64 KiB** per record) and returns snippets with `record_id` |
| **Contextual read** | `record_id`, optional `surrounding` (default `1`, max `4`, `0` for target only) | Returns the target record (auto-hydrating any externalized blob up to **24 KiB**) together with neighboring before/after message records (up to **4 KiB** each) so subsequent corrections or rejections are never missed |

---

## 4. Go SDK Usage & Extension

### 4.1 Persistence and Session Operations

```go
st, err := store.NewJSONLStore("/path/to/sessions")
if err != nil {
	return err
}

h, err := axle.Open(ctx, axle.Config{
	Model:     axle.ModelConfig{Router: routerCfg},
	Workspace: axle.WorkspaceConfig{Cwd: cwd},
	Permission:    axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeSupervised}},
	Session:   axle.SessionConfig{Store: st}, // Or set Dir: "/path/to/sessions" directly
})
if err != nil {
	return err
}
defer h.Close()

// 1. Multi-turn continuous conversation on the Harness (embeds *runtime.Agent)
res, err := h.RunText(ctx, "trip-plan-01", "Help me plan a 5-day Kyoto itinerary")

// 2. Manually trigger rolling compaction via the independent session subsystem
summary, err := session.Compact(ctx, session.CompactOptions{
	Agent:     h.Agent,
	SessionID: res.SessionID,
})

// 3. Fork an independent session from the latest (or a specific) record ID
forkID, err := session.Fork(ctx, session.ForkOptions{
	Agent:           h.Agent,
	SourceSessionID: res.SessionID,
})

// 4. Load full session history records across active log + archives
records, err := session.History(ctx, h.Store, res.SessionID)

// 5. Delete a session (lock-coordinated with the live Agent) and optionally reclaim blobs
if err := session.Delete(ctx, session.DeleteOptions{
	Agent:     h.Agent,
	SessionID: res.SessionID,
}); err != nil {
	return err
}
gcReport, err := st.GCBlobs() // mark-and-sweep across all live sessions (preserves forks)
_ = forkID
```

> `axle.Open` and `session.Open` use `compact.DefaultEngine()` (`compact.ThresholdTrigger(0.80)` + `compact.SummaryCompactor`) backed by the active Router/Provider. `compact.NewEngine(...)` keeps projection defaults and leaves trigger/compactor opt-in. Omitting both `Session.Dir` and `Session.Store` keeps sessions in memory via `runtime.EphemeralStore`. `axle.Open` also wires `session.NewRecallToolSource` and `session.NewRecallCueReminder`.

### 4.2 Pluggable Extension Interfaces

| Interface | Default Implementation | Typical Customization Use Cases |
| :--- | :--- | :--- |
| `runtime.SessionStore` | `store.JSONLStore` (or `runtime.EphemeralStore`) | Backing sessions with Postgres, SQLite, Redis, or S3 (`Load` returns the active log needed to continue execution) |
| `runtime.SessionEngine` | `compact.Engine` (or `runtime` pass-through projector when omitted) | Replacing the core projection + sync/overflow compaction contract plugged into `runtime.WithSessionEngine` |
| `runtime.AsyncCompactor` *(optional)* | `compact.Engine` | Post-run background pre-compaction coordinated with per-session locks (implement `io.Closer` as well for `Agent.Close()` drain) |
| `session.ManualCompactor` *(optional)* | `compact.Engine.ManualCompact` | Explicit user-initiated rolling compaction via `session.Compact` |
| `session.BlobReader` *(optional)* | `store.JSONLStore.ReadBlob` | Bounded/full blob externalization and on-demand `recall_history` hydration in custom stores |
| `session.HistoryReader` *(optional)* | `store.JSONLStore.LoadHistory` | Complete cross-archive timeline for `History`, `Fork`, CLI `show`, ACP `session/load`, and `recall_history` while `Load` stays bounded to the active log |
| `session.CompactionChecker` *(optional)* | `store.JSONLStore.HasCompactedHistory` / `runtime.EphemeralStore.HasCompactedHistory` | O(1) compacted-history probe so `recall_history` can appear without loading the active log |
| `session.Forker` *(optional)* | `store.JSONLStore.Fork` | Native high-efficiency forking (`session.Fork` falls back to generic copying if unimplemented) |
| `session.Deleter` *(optional)* | `store.JSONLStore.Delete` / `runtime.EphemeralStore.Delete` | Session deletion via `session.Delete` (with optional `Agent` per-session lock coordination) |
| `store.Directory` | `store.JSONLStore` | Host-facing persistence port for CLI/TUI/ACP listing, inspection, and session admin |
| `compact.HistoryView` | `compact.DefaultHistoryView` | Custom message trimming, filtering old thinking blocks, or model-specific adaptation |
| `compact.TokenEstimator` | `compact.DefaultTokenEstimator` | Exact tokenizers or provider `count_tokens` endpoints |
| `compact.Trigger` | `compact.ThresholdTrigger(0.80)` | Composing `ThresholdTrigger`, `IdleTrigger(idleAfter, minRatio)` (cache-TTL-aware), and `AnyTrigger(...)` |
| `compact.Compactor` | `compact.SummaryCompactor` | Routing summarization to a cheaper/faster model, custom checkpoint templates, or rule-based compaction |

### 4.3 Custom Compactor, Idle Trigger & Archive Retention Example

```go
st, err := store.NewJSONLStore(sessionDir, store.WithArchiveRetention(store.ArchiveRetention{
	MaxFiles: 20,
	MaxAge:   30 * 24 * time.Hour,
}))
if err != nil {
	return err
}

compactor := &compact.SummaryCompactor{
	LLMProvider:     router,
	Model:           "deepseek/deepseek-flash", // Fast, low-cost model dedicated to summarization
	MaxInputChars:   120_000,
	MaxOutputTokens: 2048,
	// Empty Prompt uses the built-in 6-section rolling checkpoint template
}

h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{Router: routerCfg},
	Session: axle.SessionConfig{
		Store: st,
		Engine: compact.NewEngine(
			compact.WithTrigger(compact.AnyTrigger(
				compact.ThresholdTrigger(0.75),
				compact.IdleTrigger(30*time.Minute, 0.35), // compact once prompt cache has gone cold
			)),
			compact.WithCompactor(compactor),
		),
	},
})
if err != nil {
	return err
}
defer h.Close()
```

See [`examples/custom_compactor/main.go`](../examples/custom_compactor/main.go) for a complete runnable example implementing both a custom `compact.Trigger` and `compact.Compactor`.

---

## 5. Host Surface Matrix (CLI / TUI / ACP)

All host surfaces share the same `JSONLStore` format and compaction + recall pipeline:

| Capability | CLI Subcommand / Flags | TUI Interaction | ACP Method |
| :--- | :--- | :--- | :--- |
| List & Resume | `axle sessions list` / `axle -c` / `--session-id <id>` | `/session-resume` | `session/list` / `session/load` / `session/resume` |
| Inspect Details | `axle sessions show <id> [-v] [--json]` | — | `session/load` (auto-replays history) |
| Independent Fork | `axle sessions fork <id> [--at <rec>]` / `axle --fork <id>` | `/session-fork [title]` | `_local.axle/session/fork` |
| Rename | `axle sessions rename <id> <title>` | `/session-rename <title>` | — |
| Manual Compact | — | `/session-compact` | `_local.axle/session/compact` |
| Delete Session | `axle sessions delete <id> [id...]` | — | `session/delete` |

See the [CLI Guide](./cli.md) and [ACP Integration](./acp.md) for surface-specific details.
