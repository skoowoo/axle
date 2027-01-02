# Session Architecture & Long-Horizon Compaction

Axle's `session` subsystem is autonomous: it owns per-session serialization locks, append-only persistence, automatic archive rotation, externalized blob storage, independent session forking, rolling cache-warm compaction, suspend checkpoints, and on-demand history recall.

> **Scope**: `session` manages within-session history and compaction. Cross-session user memory or RAG context is injected separately by the host via `axle.RunInput.Reminder` or `Prompt.RunReminders` (see [Prompt Management](./prompts.md)).

---

## 1. Storage Layout (`JSONL + archive/ + blobs/ + index.json`)

The default local store (`store.JSONLStore` in `github.com/skoowoo/axle/session/store`; CLI default `~/.local/share/axle/sessions`, configured via `AXLE_DATA_DIR` or `Session.Dir`) requires no database or CGO:

```text
<sessions-dir>/
├── <session-id>.jsonl              # Active append-only log (one Record per line)
├── archive/<session-id>/           # Immutable archived history rotated on compaction
│   └── 000001.jsonl
├── blobs/<sha256>                  # Content-addressed large payloads (>16 KiB, images)
├── .locks/<session-id>.lock        # Cross-process per-session lockfile
└── index.json                      # Self-healing session metadata index
```

### Record Kinds

Every record in the linear log carries a unique `id`, monotonic `seq`, `kind`, and timestamp:

| Kind | Purpose |
| :--- | :--- |
| `message` | One conversation message (`user`, `assistant`, or `tool`). |
| `compact` | Rolling checkpoint storing a structured summary and a `KeepFrom` pointer where the verbatim tail begins. |
| `meta` | Session metadata (`cwd`, `model`), title updates (`Rename`), and `ForkedFrom` lineage. |
| `suspend` / `resume` | Cross-process suspension checkpoint and its one-time resumption confirmation. |

### Blob Externalization & Lazy Hydration

- **Write-time externalization**: Inline images and tool outputs larger than **16 KiB** are automatically stored in `blobs/<sha256>`, leaving only a UTF-8-safe head+tail preview (`2 KiB + 1 KiB`), content hash, and byte count inside the JSONL log.
- **Bounded load hydration**: Loading an active session only hydrates blobs from the latest compaction checkpoint's `KeepFrom` boundary onward. Older screenshots and logs stay on disk and are fetched on demand by `recall_history`.
- **Zero-copy sharing**: Forked sessions share identical SHA-256 blobs with their source session without duplicating files. Run `st.GCBlobs()` after deleting sessions or pruning archives to reclaim unreferenced blobs safely.

### Automatic Rotation & Crash Safety

Long-running single sessions stay bounded automatically without changing `sessionID`:

- **When rotation triggers**: Only when a `compact` record with a valid `KeepFrom` boundary is written (never mid-turn and never while a `suspend` checkpoint is active), configured via `store.RotationConfig` (`store.WithRotation` / `store.WithoutRotation`):
  1. **New-day idle boundary**: When activity crosses a calendar day *and* was idle for at least `RotateIdleGap` (default **12h**), older records rotate into `archive/<session-id>/`.
  2. **Continuous-work lag**: During continuous work, the active file retains up to `KeepCheckpoints` (default **1**) checkpoint so recent turns remain in memory for fast lexical cues; older completed history rotates out in sequence order.
  3. **Size backstop**: When the active file exceeds `MaxActiveBytes` (default **4 MiB**), records before the latest `KeepFrom` rotate out.
- **Active vs. full timeline**: Execution (`Run`, compaction, pending checkpoints, lexical cues) reads only the bounded active log (`Load`). Full-history readers (`session.History`, `axle sessions show`, ACP `session/load`, `session.Fork`, `recall_history`) read transparently across retained archives plus the active file (`LoadHistory`).
- **Retention, locks & recovery**: Archive retention is unlimited by default and configurable via `store.WithArchiveRetention` (`MaxFiles`, `MaxAge`, pruned with `st.PruneArchives()`). `index.json` self-heals on stale or missing entries, per-session access is serialized by both an in-process mutex and `.locks/<session-id>.lock`, atomic rewrites `fsync` before `rename`, and `Repair` strips truncated trailing lines.

---

## 2. Linear Topology: Fork, Rename & Lookup

- **Fork (`session.Fork`)**: Copies the complete retained history up to an optional `atRecordID` into a brand-new independent session with `ForkedFrom` metadata, skipping transient `suspend`/`resume` records so the branch is immediately runnable. Both sessions evolve independently while sharing blobs.
- **Rename**: Appends a `meta` title update and refreshes `index.json`. Listings prefer explicit titles and fall back to the first user message.
- **Unique prefix lookup**: CLI and store helpers match either an exact session ID or a unique prefix (e.g. `axle sessions show a1b2`).

---

## 3. Two-Pipeline Compaction & On-Demand Recall

Within each active log, historical messages remain **immutable** so LLM prompt caches hit 100% on every step. All ratio thresholds measure against the **effective input window** (`ContextWindow` minus reserved output tokens). Compaction is organized into **two clean pipelines**:

```text
1. Episode-Aware Pipeline (Async background + Manual /session-compact)
   ├── Adaptive async trigger (60% @ <=64k -> 50% @ 200k -> 30% @ 1M+)
   ├── Parallel cache-warm episode analysis + completed-chapter summary
   └── Idle immediate commit OR staged commit on turn end (Manual runs synchronously)

2. Synchronous Safety-Net Pipeline (MaybeCompact 80% + ForceCompact overflow)
   ├── Fixed 80% threshold: adopt/join staged async in 0ms -> else fast single-pass compact
   └── ContextOverflow: standalone transcript compact -> deterministic rule fallback + retry

After any compaction ──▶ Inject recall_history tool + zero-cost lexical cues
```

### How Rolling Compaction Works

- **Pipeline 1 — Episode-aware compaction (Async + Manual)**:
  - **Adaptive async trigger (`AdaptiveAsyncTrigger`)**: Enabled via `Session.AsyncCompaction: true` or `h.SetAsyncCompaction(true)` (on by default in interactive TUI and ACP; off in one-shot CLI). Scales dynamically with `EffectiveWindow`—**60%** on small windows (`<=64k`), **55%** at `128k`, **50%** at `200k`, **40%** at `400k`, and **30%** on `1M+` windows—starting after a turn ends or mid-run when crossing the watermark, running **in parallel with active Chat turns** without cancelling or blocking incoming turns.
  - **Episode segmentation (`ModelEpisodeSegmenter`)**: On the warm cache prefix, partitions active user turns into contiguous chronological `Episode` chapters (`completed`, `parked`, or `active`) via verbatim quote grounding without mutating the cached prefix, then computes deterministic per-episode token/message/turn/tool/time metrics. Completed/parked leading chapters are folded while active chapters stay intact; if no completed chapters exist or reclaim yield is below 20% of the async limit, async compaction skips quietly with a per-session cooldown.
  - **Cache-warm summary with exact boundary guidance**: `session.SummaryCompactor` reuses the byte-identical live `System + Tools + ProjectedMessages` prefix, appending an ephemeral instruction naming the folded episodes and `KeepFrom` boundary so summaries do not duplicate preserved tail turns.
  - **Parallel staged commit & manual trigger**: Background runs commit immediately when idle or stage and flush atomically when the active turn ends (verifying prefix-valid CAS so concurrent messages are never swallowed and newer compactions never regress). `ManualCompact` (`/session-compact`) is simply a manual trigger for the exact same async pipeline: it reuses any staged result in 0ms or awaits an in-flight background job without cancelling it, and otherwise launches the worker immediately (bypassing threshold/cooldown and falling back to heuristic tail selection when no completed chapters exist) and waits for completion.
- **Pipeline 2 — Synchronous safety net & overflow fallback**:
  - **Fixed 80% backstop (`DefaultSyncThreshold = 0.80`)**: `MaybeCompact` first adopts any ready staged async compaction in 0ms (or joins an in-flight async job) before running fast single-pass compaction.
  - **Overflow recovery & deterministic rule fallback**: On `ContextOverflow`, `ForceCompact` runs the same sync pipeline in standalone transcript mode and falls back to deterministic rule-based truncation—preserving prior checkpoints and adding `recall_history` pointers for dropped user turns—when LLM summarization is unavailable or fails.
- **Verbatim tail (`KeepFrom`) & incremental merge**: Episode-based compaction anchors `KeepFrom` on the start of the active chapter; heuristic fallback preserves roughly the latest **1/6 of the effective window** along user-turn boundaries (always keeping at least the latest user turn). Each subsequent checkpoint incrementally folds only `[Previous checkpoint] + [Previous tail] + [Aged-out turns]`, never re-summarizing ancient archived history.
- **6-section checkpoint format**: Summaries target ~1,200 tokens using six concise sections (omitting empty ones): *User Preferences & Standing Constraints*, *Active Goal & Current State*, *Key Decisions & Conclusions*, *Key Facts, Entities & Artifacts*, *Open Items & Pitfalls*, and *Earlier Topics (Recall Pointers)*.

### On-Demand History Recall (`recall_history`) & Lexical Cues

- **Zero overhead on short sessions**: `recall_history` is injected dynamically only when the active session store reports compacted history. Runs with `NoPersist: true` or a custom `RunInput.SessionStore` resolve recall strictly against that run's isolated store.
- **Zero-cost lexical cues**: When a compacted session receives a prompt mentioning distinctive identifiers, paths, or rare terms from compacted records still in the active log, an ephemeral tail reminder hints the matching `record_id`s without reading archives/blobs from disk or mutating `StaticPrefix`.
- **Three read-only query modes** (auto-allowed without approval in `readonly` / `supervised` modes):
  - **Timeline overview** (no args): Lists user turns and checkpoints with `record_id` and one-line summaries.
  - **Keyword search** (`query`, optional `limit`): Reverse-chronological AND-search scanning both records and externalized blobs (up to 64 KiB per record).
  - **Contextual read** (`record_id`, optional `surrounding`): Returns the target record (hydrating blobs up to 24 KiB) plus neighboring before/after records so follow-up corrections are never missed.

---

## 4. Extension Points

`axle.Open` defaults to `session.DefaultCompactionEngine()` (fixed `ThresholdTrigger(0.80)` sync safety net + `AdaptiveAsyncTrigger()` + `ModelEpisodeSegmenter` + `SummaryCompactor`). Swap any piece cleanly through narrow interfaces:

| Interface | Default | When to Customize |
| :--- | :--- | :--- |
| `runtime.SessionStore` | `store.JSONLStore` / `MemoryStore` | Persist sessions in Postgres, SQLite, Redis, or S3. |
| Optional store capabilities (`HistoryReader`, `BlobReader`, `CompactionChecker`, `Forker`, `Deleter`) | Implemented by `JSONLStore` | Add cross-archive history, blob hydration, O(1) compaction checks, native forking, or deletion to a custom store. |
| `session.Engine` / `AsyncEngine` / `StagedAsyncEngine` / `ManualCompactor` | `session.CompactionEngine` | Replace projection and compaction orchestration completely via `Session.Engine`. |
| `session.Trigger` (`WithTrigger` / `WithAsyncTrigger`) | `ThresholdTrigger(0.80)` / `AdaptiveAsyncTrigger()` | Combine `ThresholdTrigger`, `AdaptiveAsyncTrigger`, `IdleTrigger(idleAfter, minRatio)` (cache-TTL aware), or custom triggers via `AnyTrigger`. |
| `session.EpisodeSegmenter` (`WithEpisodeSegmenter`) | `ModelEpisodeSegmenter` | Customize chapter segmentation prompts, route segmentation to another model, or disable with `nil`. |
| `session.Compactor` | `SummaryCompactor` | Route summarization to a cheaper model, customize the summary prompt, or use rule-based compaction. |
| `session.HistoryView` / `TokenEstimator` | `store.ProjectRecords` / `DefaultTokenEstimator` | Custom message filtering or exact provider token counting. |

---

## 5. Host Surface Matrix

All surfaces share the same `JSONLStore` format, compaction engine, and `recall_history` pipeline:

| Capability | CLI | TUI | ACP |
| :--- | :--- | :--- | :--- |
| List & resume | `axle sessions list` / `axle -c` / `--session-id` | `/session-resume` | `session/list` / `session/load` / `session/resume` |
| Inspect history | `axle sessions show <id> [-v] [--json]` | — | `session/load` (replays history) |
| Fork branch | `axle sessions fork <id> [--at <rec>]` / `--fork` | `/session-fork [title]` | `_local.axle/session/fork` |
| Rename | `axle sessions rename <id> <title>` | `/session-rename <title>` | — |
| Manual compact | — | `/session-compact` | `_local.axle/session/compact` |
| Delete | `axle sessions delete <id>` | — | `session/delete` |

---

## 6. Example

See [`examples/custom_compactor/main.go`](../examples/custom_compactor/main.go) for a complete runnable custom trigger + compactor example. Below is a compact Go SDK snippet covering persistence, manual compaction, forking, deletion, and custom compaction:

```go
st, err := store.NewJSONLStore(sessionDir, store.WithArchiveRetention(store.ArchiveRetention{
	MaxFiles: 20,
	MaxAge:   30 * 24 * time.Hour,
}))
if err != nil {
	return err
}

h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{Router: routerCfg},
	Session: axle.SessionConfig{
		Store:           st,
		AsyncCompaction: true,
		Engine: session.NewCompactionEngine(
			session.WithTrigger(session.AnyTrigger(
				session.ThresholdTrigger(0.75),
				session.IdleTrigger(30*time.Minute, 0.35),
			)),
			session.WithCompactor(&session.SummaryCompactor{
				Model: "deepseek/deepseek-flash",
			}),
		),
	},
})
if err != nil {
	return err
}
defer h.Close()

res, _ := h.RunText(ctx, "trip-plan-01", "Plan a 5-day Kyoto itinerary")
_, _ = session.Compact(ctx, session.CompactOptions{Service: h.SessionService(), SessionID: res.SessionID})
forkID, _ := session.Fork(ctx, session.ForkOptions{Service: h.SessionService(), SourceSessionID: res.SessionID})
_ = session.Delete(ctx, session.DeleteOptions{Service: h.SessionService(), SessionID: forkID})
_, _ = st.GCBlobs()
```
