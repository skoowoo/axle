# Prompt Management & Customization

Axle separates session-stable instructions from per-turn dynamic context to **maximize LLM prompt cache hit rates**:

```text
┌─────────────────────────────────────────────────────────────────┐
│ Cached Prefix (byte-stable across turns)                        │
│   Tools  ──▶  StaticPrefix (5 sections)  ──▶  History           │
└────────────────────────────────┬────────────────────────────────┘
                                 │  ◀── Anthropic cache breakpoint
                                 ▼
┌─────────────────────────────────────────────────────────────────┐
│ Ephemeral Tail (not persisted)                                  │
│   <system-reminder>  (Reminder + ContextSources)                │
└─────────────────────────────────────────────────────────────────┘
```

- **Static System Prompt (`SystemPrompt.StaticPrefix`)**: Invariant across turns so provider prefix caches stay hot.
- **Dynamic Context (`<system-reminder>`)**: `RunInput.Reminder` and `WithContextSources` (memory/RAG/live state) are merged into a transient tail message on each request. It is **never persisted** to the session store and never invalidates the cached `Tools + StaticPrefix + History` prefix.

---

## 1. Five Sections of `StaticPrefix`

`prompt.DefaultComposer` (wired automatically by `harness.Open`) builds `StaticPrefix` via `prompt.DefaultSections(state)` in descending order of stability. Sections are independent and omitted when unconfigured:

| Order | `prompt.Sections` Field | Driven By | Content |
| :--- | :--- | :--- | :--- |
| 1 | `Instructions` | `WithInstructions` | Role and static domain rules (defaults to `prompt.DefaultBaseInstructions`) |
| 2 | `Discipline` | Registered workspace tools | `<workspace_discipline>` tailored to registered `read`/`glob`/`grep`/`edit`/`write`/`bash`/`ask_user` tools |
| 3 | `Environment` | `WithCwd`, `WithExtraWritableDirs`, mode hint | `<environment>` declaring working directory, extra allowed dirs, and permission mode |
| 4 | `Project` | `WithProjectContext` | Project rules (defaults to `AGENTS.md` / `CLAUDE.md` in `Cwd`; pass `WithProjectContext(nil)` to disable) |
| 5 | `Skills` | `WithSkillSources` | `<available_skills>` catalog (name, description, optional compatibility) loaded on demand via `load_skill` or `read` |

---

## 2. Usage Patterns

### Pattern A: Static Role & Domain Instructions

Replaces `DefaultBaseInstructions` at the head of `StaticPrefix` while keeping all other sections intact (maps to `harness.Config.Instructions` and CLI `--system-prompt-file`):

```go
ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithInstructions("You are a Go code review assistant. Focus strictly on real bugs and concurrency risks."),
)
```

### Pattern B: Dynamic Memory & Per-Turn Reminders

Injects changing state at the request tail as `<system-reminder>` without mutating `StaticPrefix` or session history:

```go
ag, _ := runtime.New(
    runtime.WithProvider(router),
    runtime.WithContextSources(runtime.ContextSourceFunc(func(ctx context.Context, st runtime.ContextState) (string, error) {
        return "<memory>\nThe user prefers concise technical answers.\n</memory>", nil
    })),
)

_, err := ag.Run(ctx, runtime.RunInput{
    SessionID: sid,
    Blocks:    []runtime.ContentBlock{runtime.TextBlock("Review the current changes")},
    Reminder:  "Keep your response to at most 3 bullet points for this turn.",
})
```

### Pattern C: Disable or Override Project Context

```go
// Disable automatic AGENTS.md / CLAUDE.md loading
runtime.WithProjectContext(nil)

// Supply project rules from a database or memory
runtime.WithProjectContext(runtime.ProjectContextFunc(func(ctx context.Context, cwd string) string {
    return "<project_context>\nRepo rules from DB...\n</project_context>"
}))
```

### Pattern D: Edit or Clear One Section (`prompt.DefaultSections`)

```go
runtime.WithPromptComposer(runtime.PromptComposerFunc(func(_ context.Context, s runtime.PromptState) (runtime.SystemPrompt, error) {
    sec := prompt.DefaultSections(s)
    sec.Discipline = "" // Drop workspace tool discipline; keep all other sections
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

// harness.Open wires load_skill automatically when SkillSource is set.
// With runtime.New directly, register both the prompt source and tool source:
runtime.WithSkillSources(src),
runtime.WithToolSources(skill.NewToolSource(src)),
```

Other built-in sources that avoid directory scanning: `skill.NewFSSource(embedFS, "skills")`, `skill.NewStaticSource(...)`, and host-filtered `skill.NewPathSource(...)`.
