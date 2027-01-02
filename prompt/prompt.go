// Package prompt provides Axle's default cache-aware SystemPrompt composition,
// including base instructions, host environment metadata, cross-tool runtime
// facts, project context, and optional static sections (such as Agent Skills).
package prompt

import (
	"context"
	"fmt"
	goruntime "runtime"
	"strings"
	"sync"

	"github.com/skoowoo/axle/runtime"
)

const maxRunSnapshots = 64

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

// --- Composer ---

// Config configures Axle's default PromptComposer.
type Config struct {
	Instructions       string
	Cwd                string
	ExtraWritableDirs  []string
	ProjectContext     ProjectContextSource
	Skills             func(ctx context.Context) (string, error)
	MaxToolConcurrency int
	// OmitWorkspacePaths omits per-invocation Cwd/ExtraWritableDirs from
	// StaticPrefix (keeping only Host OS/arch when Cwd is non-empty) so
	// ephemeral scratch workspaces share one prompt cache.
	OmitWorkspacePaths bool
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
	if c.cfg.OmitWorkspacePaths {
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
	Skills             string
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
	sec.Skills = strings.TrimSpace(s.Skills)

	return sec
}

// --- Internal Snapshot Helpers ---

type runSnapshot struct {
	projectCtx string
	skills     string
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
	if c.cfg.Skills != nil {
		section, err := c.cfg.Skills(ctx)
		if err != nil {
			return runSnapshot{}, err
		}
		snap.skills = section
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
