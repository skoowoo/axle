// Package prompt provides Axle's default cache-aware SystemPrompt composition,
// including base instructions, workspace tool discipline, environment metadata,
// project context, and lazy-loaded Agent Skills indexes.
package prompt

import (
	"context"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// DefaultBaseInstructions is the concise default identity and behavioral prompt
// placed at the head of StaticPrefix by harness.Open when no custom Instructions are set.
const DefaultBaseInstructions = `You are a concise, capable autonomous agent.

Core principles:
- Clarify genuinely ambiguous requests before acting, especially before high-impact or irreversible actions.
- Keep scope minimal: fulfill the user's request directly without unrequested side effects or scope creep.
- Narrate briefly: before your first tool call and when shifting between major phases, write one concise sentence telling the user what you are doing next.
- Work efficiently: avoid repeating already-gathered lookups, focus on high-impact results, and conclude crisply without exhausting output limits.
- Respect rejections immediately: if an action is denied or the user gives corrective feedback, stop that approach and follow their guidance instead of working around it.`

// Sections breaks the default StaticPrefix into individually customizable sections.
// Call DefaultSections(state), edit any field, and call Join() inside a custom runtime.PromptComposer.
type Sections struct {
	Instructions string // static identity & business instructions
	Discipline   string // built-in workspace tool discipline (auto-derived from Tools)
	Environment  string // workspace directory & permission mode hint declaration
	Project      string // project context (e.g. AGENTS.md / CLAUDE.md or custom source)
	Skills       string // <available_skills> lazy-load index
}

// Join concatenates non-empty sections in canonical cache-stability order.
func (ps Sections) Join() string {
	var parts []string
	for _, p := range []string{ps.Instructions, ps.Discipline, ps.Environment, ps.Project, ps.Skills} {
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
	sec.Discipline = workspaceDisciplineForTools(s.Tools)

	if s.Cwd != "" || len(s.ExtraWritableDirs) > 0 || strings.TrimSpace(s.PermissionModeHint) != "" {
		var sb strings.Builder
		sb.WriteString("<environment>")
		if s.Cwd != "" {
			fmt.Fprintf(&sb, "\nWorking directory: %s", s.Cwd)
		}
		if len(s.ExtraWritableDirs) > 0 {
			fmt.Fprintf(&sb, "\nAdditional allowed directories: %s", strings.Join(s.ExtraWritableDirs, ", "))
		}
		if mode := strings.TrimSpace(s.PermissionModeHint); mode != "" {
			switch mode {
			case "readonly":
				sb.WriteString("\nPermission mode: readonly (only read-only operations are permitted; mutating actions are blocked — do not attempt them)")
			case "agsh":
				sb.WriteString("\nPermission mode: agsh (autonomous within configured agsh path/command/env/sandbox boundaries; out-of-policy operations are denied)")
			case "ask":
				sb.WriteString("\nPermission mode: ask (read-only operations run automatically; mutating actions require approval)")
			default:
				fmt.Fprintf(&sb, "\nPermission mode: %s", mode)
			}
		}
		sb.WriteString("\n</environment>")
		sec.Environment = sb.String()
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
			fmt.Fprintf(&sb, "<description>%s</description>\n", escapeXMLInline(sk.Description))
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

func workspaceDisciplineForTools(tools []runtime.ToolSpec) string {
	var hasRead, hasGlob, hasGrep, hasEdit, hasWrite, hasBash, hasAskUser bool
	for _, t := range tools {
		switch t.Name {
		case "read":
			hasRead = true
		case "glob":
			hasGlob = true
		case "grep":
			hasGrep = true
		case "edit":
			hasEdit = true
		case "write":
			hasWrite = true
		case "bash":
			hasBash = true
		case "ask_user":
			hasAskUser = true
		}
	}
	var rules []string
	var exploreTools []string
	if hasGlob {
		exploreTools = append(exploreTools, "glob")
	}
	if hasGrep {
		exploreTools = append(exploreTools, "grep")
	}
	if hasRead {
		exploreTools = append(exploreTools, "read")
	}
	if len(exploreTools) > 0 {
		line := "- Explore files with " + strings.Join(exploreTools, ", ")
		if hasBash {
			line += " rather than shelling out to ls, find, cat, head, tail, sed, or grep"
		}
		line += "; batch independent read-only calls in parallel."
		rules = append(rules, line)
	}
	if hasEdit && hasWrite {
		rules = append(rules, "- Make complete, surgical edits: put all changes to the same file into a single edit call with exact, unique old_text; use write only for new files or full rewrites.")
	} else if hasEdit {
		rules = append(rules, "- Make complete, surgical edits: put all changes to the same file into a single edit call with exact, unique old_text.")
	}
	if hasBash {
		rules = append(rules, "- Use bash only for commands with no dedicated tool (scripts, builds, tests, git, or system utilities); run commands directly in the working directory without redundant \"cd <cwd> &&\" prefixes.")
	}
	if hasAskUser {
		rules = append(rules, "- Use ask_user to present structured choices when clarification or confirmation is needed.")
	}
	if len(rules) == 0 {
		return ""
	}
	return "<workspace_discipline>\n" + strings.Join(rules, "\n") + "\n</workspace_discipline>"
}

func hasToolNamed(tools []runtime.ToolSpec, name string) bool {
	for _, t := range tools {
		if t.Name == name {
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
