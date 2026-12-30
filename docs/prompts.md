# Prompt Management & Customization

Axle separates session-stable instructions from per-run dynamic context to **maximize LLM prompt cache hit rates**:

```text
┌─────────────────────────────────────────────────────────────────┐
│ Cached Prefix (byte-stable across runs)                         │
│   Tools  ──▶  StaticPrefix (5 sections)  ──▶  History           │
└────────────────────────────────┬────────────────────────────────┘
                                 │  ◀── Anthropic cache breakpoint
                                 ▼
┌─────────────────────────────────────────────────────────────────┐
│ Ephemeral Tail (not persisted)                                  │
│   <system-reminder>  (host reminders + built-in loop notices)   │
└─────────────────────────────────────────────────────────────────┘
```

- **Static System Prompt (`SystemPrompt.StaticPrefix`)**: Invariant across runs so provider prefix caches stay hot.
- **Dynamic Reminders (`<system-reminder>`)**:
  - **Run-wide (`RunInput.Reminder`, `WithRunReminders`)**: Evaluated once per `Run` and reused across every step of that run (ideal for memory/RAG recall or live tenant/ticket context).
  - **Single-step transient (`WithStepReminders`)**: Evaluated before each individual model call and applies **only to that single step** (ideal for live status probes or mid-run notices).
  - **Built-in loop notices**: Every model call, including a sub-agent's tool-less wrap-up, assembles runtime notices through one step-planning pipeline: step budget, elapsed time, actual previous-step tool/parallel usage, wrap-up warnings, and failure notices (tool-less wrap-up omits host `StepReminders` and retry-oriented failure notices). The loop records the previous-step summary when tools finish, including after `ResumeSuspended`, and clears it after no-tool steps.
  - Host reminders (`RunInput.Reminder`, `RunReminders`, `StepReminders`) stay on the separate integration path. Both streams merge into one ephemeral tail message that is **never persisted** to the session store and never invalidates the cached `Tools + StaticPrefix + History` prefix. Use `Agent.Steer` when mid-run context should persist into conversation history.

---

## 1. Five Sections of `StaticPrefix`

`prompt.NewComposer(prompt.Config{...})` (wired automatically by `axle.Open`) builds `StaticPrefix` via `prompt.DefaultSections(in)` in descending order of stability. Sections are independent and omitted when unconfigured:

| Order | `prompt.Sections` Field | Driven By (`prompt.Config`) | Content |
| :--- | :--- | :--- | :--- |
| 1 | `Instructions` | `Instructions` | Role and static domain rules (defaults to `prompt.DefaultBaseInstructions`; isolated sub-agents always start with `prompt.DefaultSubAgentInstructions` and append custom `SubAgentConfig.Instructions` after it) |
| 2 | `Environment` | `Cwd`, `ExtraWritableDirs` | `<environment>` declaring host OS/arch, working directory, and any extra writable directories (`SubAgent: true` keeps static `Host` while moving the random temp path into an ephemeral run-wide `Reminder`) |
| 3 | `Tools` | Active step tools & `MaxToolConcurrency` | `<tools>` declaring cross-tool read-only concurrency and barrier semantics (individual tool contracts such as `agsh` live in each tool's own `ToolSpec.Description`) |
| 4 | `Project` | `ProjectContext` | Project rules (defaults to `AGENTS.md` in `Cwd` via `prompt.DefaultProjectContextSource()`; pass `prompt.NoProjectContext()` or `nil` to disable) |
| 5 | `Skills` | `Skills` (`[]skill.Source`) | `<available_skills>` catalog (name, description, optional compatibility) loaded on demand via `load_skill`. `AllowedTools` in skill metadata is display-only. |

---

## 2. Usage Patterns

### Pattern A: Static Role & Domain Instructions

Replaces `DefaultBaseInstructions` at the head of `StaticPrefix` while keeping all other sections intact (maps to `axle.Config.Prompt.Instructions` and CLI `--system-prompt` / `--system-prompt-file`):

```go
ag, _ := runtime.New(
    runtime.WithLLMProvider(router),
    runtime.WithSessionEngine(compact.NewEngine()),
    runtime.WithSessionStore(store.NewEphemeralStore()),
    runtime.WithPromptComposer(prompt.Static("You are a Go code review assistant. Focus strictly on real bugs and concurrency risks.")),
)
```

### Pattern B: Dynamic Memory (Run-Wide) & Transient Step Reminders

Inject changing state at the request tail as `<system-reminder>` without mutating `StaticPrefix` or session history:

```go
ag, _ := runtime.New(
    runtime.WithLLMProvider(router),
    runtime.WithSessionEngine(compact.NewEngine()),
    runtime.WithSessionStore(store.NewEphemeralStore()),
    // Evaluated once per Run; automatically active across every step of the run:
    runtime.WithRunReminders(runtime.ReminderFunc(func(ctx context.Context, st runtime.ReminderState) (string, error) {
        return "<memory>\nThe user prefers concise technical answers.\n</memory>", nil
    })),
    // Evaluated before each model step; applies only to that single step:
    runtime.WithStepReminders(runtime.ReminderFunc(func(ctx context.Context, st runtime.ReminderState) (string, error) {
        return "", nil
    })),
)

// Or pass a one-off run-wide reminder directly at call time:
_, err := ag.Run(ctx, runtime.RunInput{
    SessionID: sid,
    Blocks:    []runtime.ContentBlock{runtime.TextBlock("Review the current changes")},
    Reminder:  "Keep your response to at most 3 bullet points for this run.",
})
```

### Pattern C: Disable or Override Project Context

```go
// Disable automatic AGENTS.md loading in axle.Config.Prompt
Prompt: axle.PromptConfig{ProjectContext: prompt.NoProjectContext()}

// Supply project rules from a database or memory
Prompt: axle.PromptConfig{
    ProjectContext: prompt.ProjectContextFunc(func(ctx context.Context, cwd string) string {
        return "<project_context>\nRepo rules from DB...\n</project_context>"
    }),
}
```

### Pattern D: Edit or Clear One Section (`prompt.DefaultSections`)

```go
runtime.WithPromptComposer(runtime.PromptComposerFunc(func(_ context.Context, s runtime.PromptState) (runtime.SystemPrompt, error) {
    sec := prompt.DefaultSections(prompt.SectionInput{
        Instructions: prompt.DefaultBaseInstructions,
        Cwd:          cwd,
        Tools:        s.Tools,
    })
    sec.Tools = "" // Drop <tools> concurrency note; keep all other sections
    return runtime.SystemPrompt{StaticPrefix: sec.Join()}, nil
}))
```

### Pattern E: Full Custom Composition

Pass a custom `runtime.PromptComposer` to return any `runtime.SystemPrompt` directly.

---

## 3. Agent Skills (On-Demand Loading)

Keep specialized playbooks out of the initial prompt by registering skill sources. Only each skill's `name`, `description`, and optional `compatibility` enter `<available_skills>`; the full `SKILL.md` body (frontmatter stripped) and companion files load on demand when the model calls `load_skill` (or `read`).

```go
src := skill.NewDirSource(".agents/skills", "/path/to/shared/skills")

// axle.Open wires load_skill and prompt skill indexing automatically when Config.Skills.Sources is set.
// With runtime.New directly, pass skills to prompt.NewComposer and register skill.NewToolSource:
runtime.WithPromptComposer(prompt.NewComposer(prompt.Config{Skills: []skill.Source{src}})),
runtime.WithToolSources(skill.NewToolSource(src)),
```

Other built-in sources that avoid directory scanning: `skill.NewFSSource(embedFS, "skills")`, `skill.NewStaticSource(...)`, and host-filtered `skill.NewMetaSource(...)`.

---

## 4. Debugging and Inspecting Assembled Context

To see the **exact** context sent to the LLM at every loop step—after prompt composition, compaction, dynamic tool resolution (`load_skill`, `recall_history`, MCP), and ephemeral `<system-reminder>` injection—Axle provides built-in inspection tools with zero overhead when unused.

Every diagnostic view includes:
- **Token breakdown**: Estimated wire prompt tokens across `system`, `tools`, `history`, and `reminder` (with stored `thought` tokens reported separately when present).
- **Prompt cache health (`prefix_hash`)**: Short SHA-256 hash over `StaticPrefix + Tools`, flagging `unchanged — cache-hot` vs. `CHANGED — cache miss` across steps.
- **Cross-step folding & image sanitization**: Unchanged `StaticPrefix` and `Tools` collapse on subsequent steps by default, and base64 images render as `[image <mime> · ~size]`.

### 4.1 Per-Step Context Dumps (`--dump-context` / `AXLE_DUMP_CONTEXT`)

Works across **TUI**, **Headless (`-p`)**, and **ACP** without disturbing interactive UIs or protocol streams:

```sh
# Write one 0600 file per step (e.g. 001-a1b2c3d4-step1.md) — ideal for editor search & diffing
axle --dump-context ./tmp/ctx
axle -p "Review runtime/loop.go" --dump-context ./tmp/ctx
axle acp --dump-context ./tmp/ctx

# Stream directly to stderr in headless mode (stdout remains clean)
axle -p "Review runtime/loop.go" --dump-context -

# Or enable globally via environment variable
export AXLE_DUMP_CONTEXT=./tmp/ctx
```

### 4.2 Interactive TUI Inspection (`/context-inspect` & `/context-dump`)

Inside the TUI (even mid-run):
- `/context-inspect` — Prints a compact card with the latest step's model, `prefix_hash` cache status, token breakdown, message count, and active tools.
- `/context-dump [path]` — Writes the full assembled `ModelRequest` and its captured assistant response to `path` (or a temp `.md` file if omitted) for reading in your editor.

### 4.3 Go SDK Interceptors (`observe` package)

Context dumping and inspection live in `github.com/skoowoo/axle/observe` and plug directly into `runtime.WithModelInterceptors` (keeping `runtime/` and `prompt/` focused):

```go
// Write one readable Markdown (or JSON) file per LLM step
h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{
		Router: routerCfg,
		Interceptors: []runtime.ModelInterceptor{
			observe.DumpToDir("./debug-ctx", observe.FormatOptions{
				// Full: true,               // Disable cross-step prefix folding
				// IncludeToolSchemas: true, // Print tool JSON schemas
				// JSON: true,               // Emit sanitized JSON (.json) instead of Markdown (.md)
			}),
		},
	},
})

// Or stream to any io.Writer (e.g. os.Stderr or a logger buffer)
runtime.WithModelInterceptors(observe.DumpToWriter(os.Stderr, observe.FormatOptions{}))

// Or capture the latest request in memory for on-demand inspection
rec := observe.NewContextRecorder()
runtime.WithModelInterceptors(rec.Interceptor())
// Later: req, step, prevHash, ok := rec.Last()
//        text := observe.FormatRequest(req, observe.FormatOptions{Step: step, PrevPrefixHash: prevHash, Full: true})
```
