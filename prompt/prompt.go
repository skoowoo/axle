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

// Sections breaks the default StaticPrefix into individually customizable sections.
// Call DefaultSections(state), edit any field, and call Join() inside a custom runtime.PromptComposer.
type Sections struct {
	Instructions string // static identity & business instructions
	Discipline   string // built-in workspace tool discipline (auto-derived from Tools)
	Environment  string // workspace directory & permission mode hint declaration
	Project      string // project context (e.g. AGENTS.md or custom source)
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
			case "supervised":
				sb.WriteString("\nPermission mode: supervised (read-only operations run automatically; writes and mutating actions require approval)")
			case "standard":
				sb.WriteString("\nPermission mode: standard (autonomous within workspace boundaries; destructive or publishing actions require approval)")
			case "permissive":
				sb.WriteString("\nPermission mode: permissive (autonomous within workspace boundaries without prompts; hard safety red lines still apply)")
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

func workspaceDisciplineForTools(tools []runtime.ToolSpec) string {
	var hasRead, hasEdit, hasWrite, hasBash, hasAskUser bool
	for _, t := range tools {
		switch t.Name {
		case "read":
			hasRead = true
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
	if hasRead {
		if hasBash {
			rules = append(rules, "- Read files with read (not bash cat/head/tail/sed); batch independent read calls (up to 6-8) and independent read-only lookups in parallel in one step instead of chaining sed into bash or issuing 1 call at a time.")
		} else {
			rules = append(rules, "- Read files with read; batch up to 6-8 independent read calls in parallel instead of 1-2 at a time.")
		}
	}
	if hasEdit && hasWrite {
		rules = append(rules, "- Make complete, surgical edits: put all changes to the same file into a single edit call with exact, unique old_text; use write only for new files or full rewrites.")
	} else if hasEdit {
		rules = append(rules, "- Make complete, surgical edits: put all changes to the same file into a single edit call with exact, unique old_text.")
	}
	if hasBash {
		rules = append(rules, "- Use bash for listing/searching files (ls, find, rg, grep), git, builds, tests, and scripts; run commands directly in the working directory without redundant \"cd <cwd> &&\" prefixes, and use subshells (cd subdir && ...) for subdirectory commands.")
	}
	if hasAskUser {
		rules = append(rules, "- Use ask_user to present structured choices when clarification or confirmation is needed.")
	}
	if len(rules) == 0 {
		return ""
	}
	return "<workspace_discipline>\n" + strings.Join(rules, "\n") + "\n</workspace_discipline>"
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

func escapeXMLInline(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}
