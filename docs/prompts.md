# Prompt Management & Context Inspection

Axle composes prompts inside a dedicated `prompt.Middleware` wrapping `runtime.Model`. Its core design principle is simple: **keep the static prefix byte-stable across turns and push everything dynamic to an ephemeral tail**, so LLM provider prompt caches stay hot on every step.

```text
┌─────────────────────────────────────────────────────────────────┐
│ Cached Prefix (byte-stable across runs)                         │
│   Tools  ──▶  StaticPrefix (5 sections)  ──▶  History           │
└────────────────────────────────┬────────────────────────────────┘
                                 │  ◀── Provider cache breakpoint
                                 ▼
┌─────────────────────────────────────────────────────────────────┐
│ Ephemeral Tail (never persisted to SessionStore)                │
│   <system-reminder>  (host reminders + built-in loop notices)   │
└─────────────────────────────────────────────────────────────────┘
```

---

## 1. Static Prefix vs. Ephemeral Reminders

### Static System Prompt (`StaticPrefix`)

Built once from stable inputs via `prompt.NewComposer` (wired automatically by `axle.Open`). Its five sections are assembled in descending order of stability, and empty sections are omitted automatically:

| Order | Section | Driven By | Content |
| :--- | :--- | :--- | :--- |
| 1 | `Instructions` | `Prompt.Instructions` | Agent role and static domain rules (defaults to `prompt.DefaultBaseInstructions`; isolated sub-agents start from `axle.DefaultSubAgentInstructions` and append custom instructions after it). |
| 2 | `Environment` | `Workspace.Cwd`, `ExtraWritableDirs` | Host OS/architecture and writable workspace paths. For sub-agents, random temp paths move to an ephemeral run reminder so repeated calls share the same cached prefix. |
| 3 | `Tools` | Active step tools & `MaxConcurrency` | Cross-tool concurrency and barrier rules (individual tool contracts live in each tool's own description). |
| 4 | `Project` | `Prompt.ProjectContext` | Repository rules—auto-loads `AGENTS.md` from `Cwd` by default; disable with `prompt.NoProjectContext()` or supply a custom `ProjectContextSource` (e.g. from a database). |
| 5 | `Skills` | `Skills.Sources` | Compact `<available_skills>` catalog listing each skill's name, description, and optional compatibility. |

### Ephemeral Tail (`<system-reminder>`)

Changing runtime context never mutates `StaticPrefix` and is never written to `SessionStore`. Instead, Axle merges all active reminders into one ephemeral tail message per model call:

- **Run-wide reminders (`axle.RunInput.Reminder`, `Prompt.RunReminders`)**: Evaluated once when a run starts and reused across every step of that run (including across `Suspend`/`Resume`). Ideal for memory/RAG recall, live ticket details, or per-request constraints.
- **Single-step reminders (`Prompt.StepReminders`)**: Evaluated immediately before each model call and applied only to that step (return an empty string to stay silent). Ideal for live status probes or mid-run state changes.
- **Built-in loop notices (`policy.Notices`)**: Automatically injected by the policy chain on every model call—step budget, elapsed time, previous-step tool summary, wrap-up warnings, and failure notices. (Tool-less wrap-up turns omit host step reminders and retry notices.)
- **Persisted mid-run guidance**: Use `h.Steer` instead of reminders when mid-run user input should remain permanently in conversation history.

---

## 2. Customization Options

- **Replace role instructions**: Set `Prompt.Instructions` (or CLI `--system-prompt` / `--system-prompt-file`) while keeping Environment, Tools, Project, and Skills intact. Use `prompt.Static(...)` when you want only a fixed system prompt with no extra sections.
- **Override project context**: Pass `prompt.NoProjectContext()` to turn off `AGENTS.md` auto-loading, or implement `prompt.ProjectContextSource` (`prompt.ProjectContextFunc`) to load rules from memory or a database.
- **Edit one section or replace composition entirely**: Supply a custom `Prompt.Composer` (`runtime.PromptComposer`). Call `prompt.DefaultSections` to modify or drop individual sections before joining, or construct any `runtime.SystemPrompt` directly.

---

## 3. On-Demand Agent Skills

Keep large playbooks out of the initial prompt by registering `skill.Source` providers in `Skills.Sources`:

- Only lightweight metadata (`name`, `description`, optional `compatibility`) enters `<available_skills>` in the static prefix.
- The full `SKILL.md` body and companion files load lazily when the model calls `load_skill` (or `read`).
- Built-in sources cover local directories (`NewDirSource`, automatically mounted read-only), embedded files (`NewFSSource`), in-memory definitions (`NewStaticSource`), and pre-filtered metadata (`NewMetaSource`).

---

## 4. Context Inspection & Debugging (`observe`)

To inspect the exact payload sent to the LLM on every step—after prompt composition, compaction, dynamic tool resolution, and `<system-reminder>` injection—Axle provides zero-overhead inspection tools built on `runtime.ModelMiddleware` in `github.com/skoowoo/axle/observe`.

Every diagnostic view reports:
- **Token breakdown**: Estimated wire tokens split across `system`, `tools`, `history`, and `reminder` (plus stored `thought` tokens when present).
- **Prompt cache health (`prefix_hash`)**: Short SHA-256 hash over `StaticPrefix + Tools`, marking steps as `unchanged — cache-hot` vs. `CHANGED — cache miss`.
- **Cross-step folding & sanitization**: Unchanged prefixes and tool schemas collapse after step 1 by default, and base64 images render as compact size placeholders.

| Surface | How to Inspect |
| :--- | :--- |
| **CLI / TUI / ACP** | Pass `--dump-context <dir>` (writes one `0600` file per step), `--dump-context -` (streams to `stderr` in headless mode), or set `AXLE_DUMP_CONTEXT`. |
| **Interactive TUI** | Run `/context-inspect` for a compact token & cache-status summary, or `/context-dump [path]` to save the full request and response to a file. |
| **Go SDK (`observe`)** | Add `observe.DumpToDir`, `observe.DumpToWriter`, or `observe.NewContextRecorder().Middleware()` to `Model.Middlewares`, and format snapshots with `observe.FormatRequest` or `observe.AnalyzeRequest`. |

---

## 5. Examples

### Go SDK: Static Instructions, Dynamic Reminders & Context Dump

```go
rec := observe.NewContextRecorder()

h, err := axle.Open(ctx, axle.Config{
	Model: axle.ModelConfig{
		Router:      routerCfg,
		Middlewares: []runtime.ModelMiddleware{rec.Middleware()},
	},
	Prompt: axle.PromptConfig{
		Instructions:   "You are a concise Go code reviewer.",
		ProjectContext: prompt.NoProjectContext(),
		RunReminders: []runtime.Reminder{
			runtime.ReminderFunc(func(ctx context.Context, st runtime.ReminderState) (string, error) {
				return "<memory>User prefers concise bullet points.</memory>", nil
			}),
		},
	},
})
if err != nil {
	return err
}
defer h.Close()

// Per-call ephemeral reminder (never written to SessionStore)
_, err = h.Run(ctx, axle.RunInput{
	SessionID: "review-1",
	Blocks:    []runtime.ContentBlock{runtime.TextBlock("Review the latest changes")},
	Reminder:  "Limit the answer to 3 bullet points.",
})
```

### CLI: Dump Per-Step Context

```sh
# Write one readable Markdown file per step
axle -p "Review runtime/loop.go" --dump-context ./tmp/ctx

# Stream context diagnostics to stderr while keeping stdout clean
axle -p "Review runtime/loop.go" --dump-context -
```
