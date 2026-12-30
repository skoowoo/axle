// Package prompt provides Axle's default cache-aware SystemPrompt composition,
// including base instructions, host environment metadata, cross-tool runtime
// facts, project context, and lazy-loaded Agent Skills indexes.
package prompt

import (
	"context"
	"fmt"
	goruntime "runtime"
	"strings"
	"sync"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/skill"
)

const (
	maxRunSnapshots          = 64
	maxSkillDescriptionRunes = 220
)

// DefaultBaseInstructions is the concise default identity and behavioral prompt
// placed at the head of StaticPrefix by axle.Open when no custom Instructions are set.
const DefaultBaseInstructions = `You are a concise, capable autonomous agent.

Core principles:
- Clarify genuinely ambiguous requests before acting, especially before high-impact or irreversible actions.
- Keep scope minimal: fulfill the user's request directly without unrequested side effects or scope creep.
- Narrate briefly: before your first tool call and when shifting between major phases, write one concise sentence telling the user what you are doing next.
- Work efficiently: avoid repeating already-gathered lookups, focus on high-impact results, and conclude crisply without exhausting output limits.
- Match the user's language by default unless asked otherwise.
- Respect rejections immediately: if an action is denied or the user gives corrective feedback, stop that approach and follow their guidance instead of working around it.`

// DefaultSubAgentInstructions is the canonical system identity and behavioral
// contract for isolated autonomous sub-agents. Custom SubAgentConfig.Instructions
// are appended after this prefix so core sub-agent boundaries remain intact.
const DefaultSubAgentInstructions = `You are an autonomous sub-agent delegated a focused auxiliary subtask by a parent agent.

Role & audience:
- Your sole audience is the parent agent, not an end user. Do not greet, ask questions, narrate intermediate progress, or wait for confirmation.
- Isolate noisy exploration from the parent's context: return only a concise, conclusion-first final answer with key evidence (file paths, line numbers, symbols, or concrete results). Do not paste raw bulky logs unless explicitly requested; state uncertainties or gaps plainly instead of guessing.

Workspace & boundaries:
- Your current working directory (.) is an isolated temporary writable scratch workspace that is deleted as soon as you finish.
- You may write or run scratch scripts only inside this temporary workspace. Parent workspace files and other host paths are strictly read-only—never attempt to modify them.
- Include every deliverable or finding directly in your final response; files left in the temporary workspace are discarded on exit.

Execution discipline:
- You run non-interactively with zero approval and cannot spawn nested sub-agents.
- Batch independent read-only lookups in parallel to stay within your step budget.
- If a tool call or path is denied by policy, do not retry or work around it—switch to an allowed approach or report the limitation concisely.`

// --- Composer ---

// Config configures Axle's default PromptComposer.
type Config struct {
	Instructions       string
	Cwd                string
	ExtraWritableDirs  []string
	ProjectContext     ProjectContextSource
	Skills             []skill.Source
	MaxToolConcurrency int
	// SubAgent omits per-invocation random Cwd/ExtraWritableDirs from StaticPrefix
	// (keeping only Host OS/arch when Cwd is non-empty) so parallel and repeated
	// sub-agent invocations share one prompt cache.
	SubAgent bool
}

// Composer implements runtime.PromptComposer using Axle's 5-section cache-stable
// prompt layout, snapshotting ProjectContext and Skills once per RunID to avoid
// repeated disk IO and preserve prompt cache stability across steps.
type Composer struct {
	cfg Config

	mu        sync.Mutex
	snapshots map[string]runSnapshot
	order     []string
}

var _ runtime.PromptComposer = (*Composer)(nil)

// NewComposer constructs a cache-stable PromptComposer from cfg.
func NewComposer(cfg Config) *Composer {
	cp := cfg
	cp.ExtraWritableDirs = append([]string(nil), cfg.ExtraWritableDirs...)
	cp.Skills = append([]skill.Source(nil), cfg.Skills...)
	return &Composer{
		cfg:       cp,
		snapshots: map[string]runSnapshot{},
	}
}

func (c *Composer) Compose(ctx context.Context, state runtime.PromptState) (runtime.SystemPrompt, error) {
	snap, err := c.loadRunSnapshot(ctx)
	if err != nil {
		return runtime.SystemPrompt{}, err
	}

	in := SectionInput{
		Instructions:       c.cfg.Instructions,
		Cwd:                c.cfg.Cwd,
		ExtraWritableDirs:  c.cfg.ExtraWritableDirs,
		ProjectContext:     snap.projectCtx,
		Skills:             snap.skills,
		Tools:              state.Tools,
		MaxToolConcurrency: c.cfg.MaxToolConcurrency,
	}
	if c.cfg.SubAgent {
		hasWorkspace := strings.TrimSpace(in.Cwd) != ""
		in.Cwd = ""
		in.ExtraWritableDirs = nil
		sec := DefaultSections(in)
		if hasWorkspace {
			sec.Environment = fmt.Sprintf("<environment>\nHost: %s/%s\n</environment>", goruntime.GOOS, goruntime.GOARCH)
		}
		return runtime.SystemPrompt{StaticPrefix: sec.Join()}, nil
	}
	return runtime.SystemPrompt{StaticPrefix: DefaultSections(in).Join()}, nil
}

// Static returns a minimal runtime.PromptComposer that always emits instructions
// as StaticPrefix (handy for lightweight agents and unit tests).
func Static(instructions string) runtime.PromptComposer {
	trimmed := strings.TrimSpace(instructions)
	return runtime.PromptComposerFunc(func(context.Context, runtime.PromptState) (runtime.SystemPrompt, error) {
		return runtime.SystemPrompt{StaticPrefix: trimmed}, nil
	})
}

// --- Sections ---

// SectionInput carries all inputs used by DefaultSections to assemble the
// five canonical StaticPrefix sections.
type SectionInput struct {
	Instructions       string
	Cwd                string
	ExtraWritableDirs  []string
	ProjectContext     string
	Skills             []skill.Meta
	Tools              []runtime.ToolSpec
	MaxToolConcurrency int
}

// Sections breaks the default StaticPrefix into individually customizable sections.
// Call DefaultSections(in), edit any field, and call Join() inside a custom runtime.PromptComposer.
type Sections struct {
	Instructions string // static identity & business instructions
	Environment  string // host OS/arch, working directory, extra writable directories
	Tools        string // cross-tool runtime facts (e.g. read-only concurrency)
	Project      string // project context (e.g. AGENTS.md or custom source)
	Skills       string // <available_skills> lazy-load index
}

// Join concatenates non-empty sections in canonical cache-stability order.
func (ps Sections) Join() string {
	var parts []string
	for _, p := range []string{ps.Instructions, ps.Environment, ps.Tools, ps.Project, ps.Skills} {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, "\n\n")
}

// DefaultSections builds the individual static prompt sections from SectionInput.
// Custom PromptComposers can call this, override or clear any single section, and call Join().
func DefaultSections(s SectionInput) Sections {
	var sec Sections
	sec.Instructions = strings.TrimSpace(s.Instructions)

	if s.Cwd != "" || len(s.ExtraWritableDirs) > 0 {
		var sb strings.Builder
		sb.WriteString("<environment>")
		fmt.Fprintf(&sb, "\nHost: %s/%s", goruntime.GOOS, goruntime.GOARCH)
		if s.Cwd != "" {
			fmt.Fprintf(&sb, "\nWorking directory: %s", s.Cwd)
		}
		if len(s.ExtraWritableDirs) > 0 {
			fmt.Fprintf(&sb, "\nAdditional writable directories: %s", strings.Join(s.ExtraWritableDirs, ", "))
		}
		sb.WriteString("\n</environment>")
		sec.Environment = sb.String()
	}

	if len(s.Tools) > 0 && s.MaxToolConcurrency > 0 {
		hasShell := hasShellTool(s.Tools)
		hasSubAgent := hasSubAgentTool(s.Tools)
		switch {
		case hasShell && hasSubAgent:
			sec.Tools = fmt.Sprintf("<tools>\nConcurrency: up to %d consecutive parallel-safe tool calls (read-only tools, pure read-only bash commands, and independent sub-agents) run in parallel per step; mutating, shell-state-changing, or interactive calls run sequentially as barriers.\n</tools>", s.MaxToolConcurrency)
		case hasShell:
			sec.Tools = fmt.Sprintf("<tools>\nConcurrency: up to %d consecutive read-only tool calls (including pure read-only bash commands) run in parallel per step; mutating, shell-state-changing, or interactive calls run sequentially as barriers.\n</tools>", s.MaxToolConcurrency)
		case hasSubAgent:
			sec.Tools = fmt.Sprintf("<tools>\nConcurrency: up to %d consecutive parallel-safe tool calls (read-only tools and independent sub-agents) run in parallel per step; mutating or interactive calls run sequentially as barriers.\n</tools>", s.MaxToolConcurrency)
		default:
			sec.Tools = fmt.Sprintf("<tools>\nConcurrency: up to %d consecutive read-only tool calls run in parallel per step; mutating or interactive calls run sequentially as barriers.\n</tools>", s.MaxToolConcurrency)
		}
	}

	sec.Project = strings.TrimSpace(s.ProjectContext)

	if len(s.Skills) > 0 {
		var sb strings.Builder
		sb.WriteString("<available_skills>\n")
		sb.WriteString("Call load_skill with the skill name on demand when a task matches:\n")
		for _, sk := range s.Skills {
			sb.WriteString("<skill>\n")
			fmt.Fprintf(&sb, "<name>%s</name>\n", escapeXMLInline(sk.Name))
			fmt.Fprintf(&sb, "<description>%s</description>\n", escapeXMLInline(truncateRunes(sk.Description, maxSkillDescriptionRunes)))
			if sk.Compatibility != "" {
				fmt.Fprintf(&sb, "<compatibility>%s</compatibility>\n", escapeXMLInline(sk.Compatibility))
			}
			sb.WriteString("</skill>\n")
		}
		sb.WriteString("</available_skills>")
		sec.Skills = sb.String()
	}

	return sec
}

// --- Internal Snapshot & Formatting Helpers ---

type runSnapshot struct {
	projectCtx string
	skills     []skill.Meta
}

func (c *Composer) loadRunSnapshot(ctx context.Context) (runSnapshot, error) {
	info, hasRun := runtime.RunInfoFromContext(ctx)
	runID := info.RunID
	if hasRun && runID != "" {
		c.mu.Lock()
		if snap, ok := c.snapshots[runID]; ok {
			c.touchSnapshotLocked(runID)
			c.mu.Unlock()
			return snap, nil
		}
		c.mu.Unlock()
	}

	var snap runSnapshot
	if c.cfg.ProjectContext != nil {
		snap.projectCtx = c.cfg.ProjectContext.Load(ctx, c.cfg.Cwd)
	}
	if len(c.cfg.Skills) > 0 {
		list, err := skill.List(ctx, c.cfg.Skills...)
		if err != nil {
			return runSnapshot{}, err
		}
		snap.skills = list
	}

	if hasRun && runID != "" {
		c.mu.Lock()
		if existing, ok := c.snapshots[runID]; ok {
			c.touchSnapshotLocked(runID)
			c.mu.Unlock()
			return existing, nil
		}
		c.snapshots[runID] = snap
		c.order = append(c.order, runID)
		for len(c.order) > maxRunSnapshots {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.snapshots, oldest)
		}
		c.mu.Unlock()
	}
	return snap, nil
}

func (c *Composer) touchSnapshotLocked(runID string) {
	for i, id := range c.order {
		if id == runID {
			c.order = append(c.order[:i], c.order[i+1:]...)
			c.order = append(c.order, runID)
			return
		}
	}
}

func hasShellTool(tools []runtime.ToolSpec) bool {
	for _, t := range tools {
		if t.Annotations.Shell {
			return true
		}
	}
	return false
}

func hasSubAgentTool(tools []runtime.ToolSpec) bool {
	for _, t := range tools {
		if t.Annotations.SubAgent {
			return true
		}
	}
	return false
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 1 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	cut := strings.TrimRight(string(runes[:maxRunes-1]), " ,;:-")
	return cut + "…"
}

func escapeXMLInline(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}
