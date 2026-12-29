// Package prompt provides Axle's default cache-aware SystemPrompt composition,
// including base instructions, host environment metadata, cross-tool runtime
// facts, project context, and lazy-loaded Agent Skills indexes.
package prompt

import (
	"context"
	"fmt"
	goruntime "runtime"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

const maxSkillDescriptionRunes = 220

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

// Sections breaks the default StaticPrefix into individually customizable sections.
// Call DefaultSections(state), edit any field, and call Join() inside a custom runtime.PromptComposer.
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

// DefaultSections builds the individual static prompt sections from PromptState.
// Custom PromptComposers can call this, override or clear any single section, and call Join().
func DefaultSections(s runtime.PromptState) Sections {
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
		hasBash := hasToolNamed(s.Tools, "bash")
		hasSubAgent := hasSubAgentTool(s.Tools)
		switch {
		case hasBash && hasSubAgent:
			sec.Tools = fmt.Sprintf("<tools>\nConcurrency: up to %d consecutive parallel-safe tool calls (read-only tools, pure read-only bash commands, and independent sub-agents) run in parallel per step; mutating, shell-state-changing, or interactive calls run sequentially as barriers.\n</tools>", s.MaxToolConcurrency)
		case hasBash:
			sec.Tools = fmt.Sprintf("<tools>\nConcurrency: up to %d consecutive read-only tool calls (including pure read-only bash commands) run in parallel per step; mutating, shell-state-changing, or interactive calls run sequentially as barriers.\n</tools>", s.MaxToolConcurrency)
		case hasSubAgent:
			sec.Tools = fmt.Sprintf("<tools>\nConcurrency: up to %d consecutive parallel-safe tool calls (read-only tools and independent sub-agents) run in parallel per step; mutating or interactive calls run sequentially as barriers.\n</tools>", s.MaxToolConcurrency)
		default:
			sec.Tools = fmt.Sprintf("<tools>\nConcurrency: up to %d consecutive read-only tool calls run in parallel per step; mutating or interactive calls run sequentially as barriers.\n</tools>", s.MaxToolConcurrency)
		}
	}

	sec.Project = strings.TrimSpace(s.ProjectContext)

	if len(s.Skills) > 0 {
		useLoadSkill := hasToolNamed(s.Tools, "load_skill")
		var sb strings.Builder
		sb.WriteString("<available_skills>\n")
		if useLoadSkill {
			sb.WriteString("Call load_skill with the skill name on demand when a task matches:\n")
		} else {
			sb.WriteString("Read a skill's SKILL.md on demand when a task matches:\n")
		}
		for _, sk := range s.Skills {
			sb.WriteString("<skill>\n")
			fmt.Fprintf(&sb, "<name>%s</name>\n", escapeXMLInline(sk.Name))
			fmt.Fprintf(&sb, "<description>%s</description>\n", escapeXMLInline(truncateRunes(sk.Description, maxSkillDescriptionRunes)))
			if sk.Compatibility != "" {
				fmt.Fprintf(&sb, "<compatibility>%s</compatibility>\n", escapeXMLInline(sk.Compatibility))
			}
			if !useLoadSkill && sk.Path != "" {
				fmt.Fprintf(&sb, "<location>%s</location>\n", escapeXMLInline(sk.Path))
			}
			sb.WriteString("</skill>\n")
		}
		sb.WriteString("</available_skills>")
		sec.Skills = sb.String()
	}

	return sec
}

// DefaultComposer is a pure function assembling a cache-friendly SystemPrompt.
// All session-stable sections live in StaticPrefix; per-turn dynamic reminders are
// attached separately as ephemeral tail messages to keep both SystemPrompt and history cached.
func DefaultComposer(_ context.Context, s runtime.PromptState) (runtime.SystemPrompt, error) {
	return runtime.SystemPrompt{
		StaticPrefix: DefaultSections(s).Join(),
	}, nil
}

// NewComposer returns the default runtime.PromptComposer backed by DefaultComposer.
func NewComposer() runtime.PromptComposer {
	return runtime.PromptComposerFunc(DefaultComposer)
}

// SubAgentComposer returns a cache-stable PromptComposer for ephemeral sub-agents.
// It keeps Host OS/arch in <environment> when a workspace is active while omitting
// the random per-invocation temporary directory path from StaticPrefix so parallel
// and repeated sub-agent invocations share one prompt cache.
func SubAgentComposer() runtime.PromptComposer {
	return runtime.PromptComposerFunc(func(_ context.Context, s runtime.PromptState) (runtime.SystemPrompt, error) {
		hasWorkspace := strings.TrimSpace(s.Cwd) != ""
		s.Cwd = ""
		s.ExtraWritableDirs = nil
		sec := DefaultSections(s)
		if hasWorkspace {
			sec.Environment = fmt.Sprintf("<environment>\nHost: %s/%s\n</environment>", goruntime.GOOS, goruntime.GOARCH)
		}
		return runtime.SystemPrompt{StaticPrefix: sec.Join()}, nil
	})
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

func hasToolNamed(tools []runtime.ToolSpec, name string) bool {
	for _, t := range tools {
		if t.Name == name {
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

func escapeXMLInline(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}
