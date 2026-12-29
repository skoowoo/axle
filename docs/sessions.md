# Session Architecture and Long-Horizon Compaction

Axle's session system supports **long-running, continuous single-session conversations** across personal assistant, research, planning, and coding workflows.

- **Append-only linear log**: Immutable JSONL timeline with monotonically increasing sequence numbers (`seq`), avoiding complex tree state.
- **Independent branching via `Fork`**: Copies a history prefix into a brand-new, decoupled session with lineage metadata while leaving the source session untouched.
- **Decoupled blob storage**: Externalizes inline images and `>16 KiB` tool outputs into content-addressed `blobs/<sha256>` files; only the active window is hydrated on load.
- **Three-tier compaction (L1 + L2 + L3)**: Zero-cost tool output pruning first, rolling 6-section checkpoints second, and on-demand `recall_history` retrieval after any pruning or compaction.

> **Scope**: `session` handles within-session persistence, forking, and long-horizon compaction only. Cross-session memory is injected separately by the host via `RunInput.Reminder` or `runtime.WithRunReminders` (see [Prompt Management](./prompts.md)).

---

## 1. Storage Layout (`JSONL + blobs/ + index.json`)

The default local store, `session.JSONLStore` (CLI default `~/.local/share/axle/sessions`; configurable via `AXLE_DATA_DIR` or `axle.Config.SessionDir`), needs no database or CGO:

```text
<sessions-dir>/
├── <session-id>.jsonl  # Append-only log (one Record per line)
├── blobs/<sha256>      # Externalized payloads (>16 KiB, images)
└── index.json          # Self-healing metadata index
```

### 1.1 Record Kinds (`runtime.Record`)

Every record carries a unique `id`, monotonic `seq`, `kind`, and `createdAt` timestamp:

| `RecordKind` | Purpose | Key Fields |
| :--- | :--- | :--- |
| `meta` | Session header (`sessionId`, `cwd`, `model`), title updates (`Rename`), and fork lineage | `Meta`, `ForkedFrom` |
| `message` | Single conversation message (`user` / `assistant` / `tool`) | `Message` |
| `prune` | **L1 pruning watermark**: collapses older large tool outputs during projection | `PruneUpTo` |
| `compact` | **L2 rolling checkpoint**: summary plus start pointer of the retained tail window | `Summary`, `KeepFrom` |
| `suspend` | Cross-process suspension checkpoint (approval or async tool execution) | `Suspend` |
| `resume` | Confirmation record resuming a suspended session | `ResumeToken` |

### 1.2 Blob Externalization & Active-Window Hydration

- **Write-time externalization (`JSONLStore.Append`)**: Offloads all inline base64 images (`BlockImage`) and any `ToolResult.Content` over **16 KiB** to `blobs/<sha256>`. The JSONL record keeps only a UTF-8-aligned preview (first **2 KiB** + last **1 KiB**), `BlobRef`, and `ByteCount`.
- **Active-window hydration (`JSONLStore.Load`)**: Hydrates blobs only from the latest `RecordCompact` and its `KeepFrom` boundary onward; compacted screenshots and logs remain on disk.
- **On-demand reads**: `recall_history` fetches full historical payloads transparently via the optional `runtime.BlobReader` interface.
- **Zero-copy deduplication**: Forked sessions share identical SHA-256 blobs with their parent session without duplicating files.

### 1.3 Index Self-Healing, Locking & Crash Recovery

- **Self-healing `index.json`**: `List` validates each `.jsonl` file's byte size and `mtime` against the index. Missing, corrupted, or stale entries trigger an automatic rescan and atomic write (temp file + `rename`).
- **Concurrency & repair**: Per-session access is protected by an in-process mutex and a cross-process file lock. If a crash truncates the final JSONL line, `JSONLStore.Repair` atomically strips the broken trailing line and rebuilds the index.

---

## 2. Linear Topology: Fork, Rename & Lookup

- **Independent branching (`Fork`)**: Copies the source log up to `atRecordID` (default: latest record) into a new session with `ForkedFrom: {SessionID, RecordID}` and appends `(fork)` to any existing title. Transient `suspend` / `resume` records are skipped so the fork is immediately runnable. Both sessions evolve independently while sharing SHA-256 blobs.
- **Naming (`Rename`)**: Appends `RecordMeta{Meta: {"title": title}}` and updates `index.json`. Listings prefer the explicit title and fall back to a preview of the first user message.
- **Prefix resolution (`ResolveID`)**: Matches either an exact session ID or a unique prefix (e.g., `axle sessions show a1b2`).

---

## 3. Three-Tier Context Compaction (L1 + L2 + L3)

Axle compresses context progressively to **delay destructive summarization, preserve prompt caching, and keep exact history retrievable**:

```text
Estimated projected tokens
  ├── >= 60% window   ──▶ [L1] Prune old large tool results (no LLM)
  ├── >= 80% window   ──▶ [L2] Rolling checkpoint + verbatim tail
  ├── Context overflow ──▶ [L2] Reactive forceCompact + step retry
  └── After L1 / L2   ──▶ [L3] Inject read-only recall_history tool
```

### 3.1 L1: Zero-Cost Tool Output Pruning

- **Trigger**: Estimated context usage reaches **60%** of the window (`runtime.DefaultPruneSoftRatio`), capped at **128k tokens** (`runtime.DefaultPruneMaxTokens`) so ultra-large windows (e.g. 1M) still prune stale outputs—and using **128k tokens** directly when no context window size is known (`ContextWindow == 0`).
- **Protected tail**: Keeps the **2** most recent `RoleTool` results and the current turn (`keepFrom`) untouched; scans only older `RoleTool` records.
- **Mechanism**: Appends `RecordPrune{PruneUpTo: cutoffID}` with no LLM call. During `projectRecords`, any `tool_result` at or before the watermark with `>= 480` characters (`runtime.DefaultPruneMinChars`) or images is folded into a placeholder:
  ```text
  [pruned tool output: read (18420 bytes); use recall_history with record_id="..."]
  ```
- **Effect**: Originals and blobs stay intact on disk, zero summarization tokens are spent, and L2 compaction is pushed back.

### 3.2 L2: Rolling Checkpoint + Verbatim Tail Window

Runs when usage still meets the trigger after L1 (default `session.ThresholdTrigger(0.80)`), on manual `/compact` (`Agent.Compact`), or reactively via `forceCompact` after a context-overflow error:

- **Verbatim tail (`KeepFrom`)**: `selectCompactTail` walks backward along `RoleUser` boundaries to retain roughly **1/6 of the context window** verbatim (defaulting to **16,000 tokens** when no window size is configured).
- **Incremental rolling merge (`runtime.ActiveWindowRecords`)**: Reconstructs logical order across the `KeepFrom` pointer:
  ```text
  [Previous checkpoint] + [Previous KeepFrom tail] + [Aged-out turns]
  ```
  `session.SummaryCompactor` folds only this logical prefix—never re-summarizing ancient compacted records and never dropping the prior tail. When input exceeds `MaxInputChars`, it keeps the leading `[Previous checkpoint]` and trims older intermediate turns on UTF-8 rune boundaries.
- **6-section checkpoint structure**: Targets ~1200 tokens (default `MaxOutputTokens: 2048`), omitting empty sections:

| Section | Preserved Content | Rolling Update & Eviction Rules |
| :--- | :--- | :--- |
| `## User Preferences & Standing Constraints` | Explicit preferences, style/formatting rules, hard constraints, boundaries | Retained across topics until explicitly revoked |
| `## Active Goal & Current State` | Ongoing goals, latest progress, verification status, next steps | Active goals only; completed/parked goals become one-line pointers |
| `## Key Decisions & Conclusions` | Settled design/plan choices, trade-offs, verified conclusions | Kept concise to avoid re-litigating settled decisions |
| `## Key Facts, Entities & Artifacts` | Exact paths/changes, URLs, IDs, dates/times, numbers/budgets, artifacts | Preserved verbatim; vague paraphrasing prohibited |
| `## Open Items & Pitfalls` | Open questions, pending approvals/inputs, active blockers or gotchas | Resolved items removed to bound summary size |
| `## Earlier Topics (Recall Pointers)` | One-line summaries with distinctive keywords for finished/shelved topics | Hot index for targeted L3 `recall_history` lookups |

### 3.3 L3: On-Demand History Recall (`recall_history`)

- **Conditional injection**: Exposed only when `runtime.HasCompactedOrPrunedHistory(records)` is `true`, adding zero tool-schema overhead to short sessions.
- **Read-only permission**: Automatically allowed under `supervised` / `readonly` permission modes without prompting for approval.

| Mode | Arguments | Behavior |
| :--- | :--- | :--- |
| **Timeline overview** | *(none)* | Lists `record_id`, `seq`, and a one-line summary for all user turns and checkpoints |
| **Keyword search** | `query`, optional `limit` (default `8`, max `20`) | Case-insensitive whitespace-AND match in reverse chronological order; scans externalized blobs (first **64 KiB** per record) and returns snippets with `record_id` |
| **Exact read** | `record_id` | Returns full record content, auto-hydrating any externalized blob (capped at **24 KiB** per call) |

---

## 4. Go SDK Usage & Extension

### 4.1 Persistence and Session Operations

```go
store, err := session.NewJSONLStore("/path/to/sessions")
if err != nil {
	return err
}

h, err := axle.Open(ctx, axle.Config{
	Model:     axle.ModelConfig{Router: routerCfg},
	Workspace: axle.WorkspaceConfig{Cwd: cwd},
	Safety:    axle.SafetyConfig{Mode: axle.ModeSupervised},
	Session:   axle.SessionConfig{Store: store}, // Or set Dir: "/path/to/sessions" directly
})
if err != nil {
	return err
}
defer h.Close()

// Bind a reusable handle to one conversation (empty ID auto-generates a UUID)
s := h.Session("trip-plan-01")

// 1. Multi-turn continuous conversation
res, err := s.RunText(ctx, "Help me plan a 5-day Kyoto itinerary")

// 2. Manually trigger L2 rolling compaction (retains a verbatim recent tail window)
summary, err := s.Compact(ctx, "")

// 3. Fork an independent session from the latest (or a specific) record ID
forked, err := s.Fork(ctx, "", "")

// 4. Load session history records
records, err := s.History(ctx)

// 5. Delete a session and reclaim unreferenced content-addressed blobs
if err := store.Delete(res.SessionID); err != nil {
	return err
}
gcReport, err := store.GCBlobs() // mark-and-sweep across all live sessions (preserves forks)
_ = forked
```

> `axle.Open` automatically enables `session.ThresholdTrigger(0.80)` and `session.SummaryCompactor` backed by the active Router/Provider. Omitting both `SessionDir` and `SessionStore` keeps sessions in memory only.

### 4.2 Pluggable Extension Interfaces

| Interface | Default Implementation | Typical Customization Use Cases |
| :--- | :--- | :--- |
| `runtime.SessionStore` | `session.JSONLStore` (or in-memory store) | Backing sessions with Postgres, SQLite, Redis, or S3 |
| `runtime.BlobReader` *(optional)* | `session.JSONLStore.ReadBlob` | Blob externalization and on-demand `recall_history` hydration in custom stores |
| `runtime.SessionForker` *(optional)* | `session.JSONLStore.Fork` | Native high-efficiency forking (`Agent.Fork` falls back to generic copying if unimplemented) |
| `runtime.HistoryView` | `runtime.DefaultHistoryView` | Custom message trimming, filtering old thinking blocks, or model-specific adaptation |
| `runtime.TokenEstimator` | `runtime.DefaultTokenEstimator` | Exact tokenizers or provider `count_tokens` endpoints |
| `runtime.CompactTrigger` | `session.ThresholdTrigger(0.80)` | Triggering compaction by step count, byte size, or idle duration |
| `runtime.Compactor` | `session.SummaryCompactor` | Routing summarization to a cheaper/faster model, custom checkpoint templates, or rule-based compaction |

### 4.3 Custom Compactor Example

```go
compactor := &session.SummaryCompactor{
	Provider:        router,
	Model:           "deepseek/deepseek-flash", // Fast, low-cost model dedicated to summarization
	MaxInputChars:   120_000,
	MaxOutputTokens: 2048,
	// Empty Prompt uses the built-in 6-section rolling checkpoint template
}

h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{Router: routerCfg},
	Session: axle.SessionConfig{
		Dir:            sessionDir,
		CompactTrigger: session.ThresholdTrigger(0.75),
		Compactor:      compactor,
	},
})
if err != nil {
	return err
}
defer h.Close()
```

See [`examples/custom_compactor/main.go`](../examples/custom_compactor/main.go) for a complete runnable example implementing both a custom `CompactTrigger` and `Compactor`.

---

## 5. Host Surface Matrix (CLI / TUI / ACP)

All host surfaces share the same `JSONLStore` format and L1/L2/L3 compaction pipeline:

| Capability | CLI Subcommand / Flags | TUI Interaction | ACP Method |
| :--- | :--- | :--- | :--- |
| List & Resume | `axle sessions list` / `axle -c` / `--session-id <id>` | `/resume` | `session/list` / `session/load` / `session/resume` |
| Inspect Details | `axle sessions show <id> [-v] [--json]` | — | `session/load` (auto-replays history) |
| Independent Fork | `axle sessions fork <id> [--at <rec>]` / `axle --fork <id>` | `/fork [title]` | `_local.axle/session/fork` |
| Rename | `axle sessions rename <id> <title>` | `/rename <title>` | — |
| Manual Compact | — | `/compact` | `_local.axle/session/compact` |
| Delete Session | `axle sessions delete <id> [id...]` | — | `session/delete` |

See the [CLI Guide](./cli.md) and [ACP Integration](./acp.md) for surface-specific details.
