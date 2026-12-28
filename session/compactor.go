package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/skoowoo/axle/runtime"
)

// ThresholdTrigger triggers compacting when estimated tokens cross ratio of ContextWindow.
func ThresholdTrigger(ratio float64) runtime.CompactTrigger {
	if ratio <= 0 || ratio >= 1 {
		ratio = 0.80
	}
	return runtime.CompactTriggerFunc(func(_ context.Context, s runtime.CompactState) (bool, string) {
		if s.ContextWindow <= 0 {
			return false, ""
		}
		limit := int(float64(s.ContextWindow) * ratio)
		if s.EstimatedTokens >= limit {
			return true, fmt.Sprintf("tokens %d >= %d", s.EstimatedTokens, limit)
		}
		return false, ""
	})
}

const defaultCompactPrompt = `Produce a concise, structured rolling conversation checkpoint so the agent can seamlessly continue a long-horizon session (covering personal assistant, research, planning, or coding work) without losing precision.

Rolling update & pruning rules:
- If a [Previous checkpoint] is provided, merge and update it incrementally rather than rewriting from scratch.
- Keep "User Preferences & Standing Constraints" intact across topic shifts unless explicitly superseded by the user.
- Keep "Active Goal & Current State" focused on what is actively in progress now; demote completed or parked goals to a one-line pointer under "Earlier Topics (Recall Pointers)".
- Remove resolved pitfalls/questions from "Open Items & Pitfalls"; keep only lessons or blockers that still matter.
- Stay compact (aim for under ~1200 tokens); omit any empty section.

Use this exact Markdown structure:
## User Preferences & Standing Constraints
- User-stated preferences, formatting/tone rules, boundaries, and do-not-do rules that stay active across topic shifts.

## Active Goal & Current State
- Current user objective, latest progress, verification status (e.g. builds/tests or external confirmations), and immediate next steps.

## Key Decisions & Conclusions
- Settled choices, trade-offs, agreements, and verified conclusions (do not revisit unless asked).

## Key Facts, Entities & Artifacts
- Exact concrete details that must never be paraphrased away: file paths & code changes, URLs, IDs (PR/issue/order/MCP resource), dates/times, numbers/budgets, names, and produced outputs.

## Open Items & Pitfalls
- Pending questions, awaiting approvals or external inputs, unresolved blockers, and ruled-out paths or pitfalls still relevant.

## Earlier Topics (Recall Pointers)
- One-line pointers for completed or parked earlier topics with distinctive keywords so recall_history can retrieve full details if revisited.

Be factual, concise, and exact with identifiers, numbers, and paths.`

// SummaryCompactor summarizes history using a configurable Provider and Model.
type SummaryCompactor struct {
	Provider        runtime.Provider
	Model           string
	Prompt          string
	MaxInputChars   int // optional cap on transcript length sent to the summary model
	MaxOutputTokens int // optional cap on checkpoint output length (defaults to 2048)
}

func (c *SummaryCompactor) Compact(ctx context.Context, state runtime.CompactState) (runtime.CompactOutput, error) {
	streamFn := state.Stream
	if c.Provider != nil {
		streamFn = c.Provider.Stream
	}
	if streamFn == nil {
		return runtime.CompactOutput{}, errors.New("compactor: provider or stream function is required")
	}
	model := c.Model
	if model == "" {
		model = state.Model
	}
	prompt := c.Prompt
	if strings.TrimSpace(prompt) == "" {
		prompt = defaultCompactPrompt
	}

	maxChars := c.MaxInputChars
	if maxChars <= 0 {
		if state.ContextWindow > 0 {
			maxChars = state.ContextWindow * 2
		} else {
			maxChars = 160_000
		}
		if maxChars < 16_000 {
			maxChars = 16_000
		}
		if maxChars > 400_000 {
			maxChars = 400_000
		}
	}

	// Use ActiveWindowRecords so rolling compaction merges:
	//   [Previous checkpoint] + [previous kept tail] + [newly aged-out turns]
	// without skipping the previous KeepFrom tail or re-reading already-compacted ancient turns.
	active := runtime.ActiveWindowRecords(state.Records)

	var sections []string
	for _, r := range active {
		if r.Kind == runtime.RecordCompact && r.Summary != "" {
			sections = append(sections, "[Previous checkpoint]\n"+r.Summary+"\n")
			continue
		}
		if r.Kind != runtime.RecordMessage || r.Message == nil {
			continue
		}
		var sec strings.Builder
		fmt.Fprintf(&sec, "[%s]\n", r.Message.Role)
		for _, b := range r.Message.Blocks {
			switch b.Type {
			case runtime.BlockText:
				sec.WriteString(b.Text + "\n")
			case runtime.BlockImage:
				mime := b.MimeType
				if mime == "" {
					mime = "image"
				}
				fmt.Fprintf(&sec, "[attached %s]\n", mime)
			case runtime.BlockToolCall:
				if b.ToolCall != nil {
					inp := string(b.ToolCall.Input)
					if len(inp) > 1000 {
						inp = inp[:runtime.AlignUTF8End(inp, 1000)] + "...[truncated]"
					}
					fmt.Fprintf(&sec, "tool_call %s(%s)\n", b.ToolCall.Name, inp)
				}
			case runtime.BlockToolResult:
				if b.ToolResult != nil {
					content := b.ToolResult.TextContent()
					if len(content) > 1000 {
						content = content[:runtime.AlignUTF8End(content, 1000)] + "...[truncated]"
					}
					if b.ToolResult.HasImages() {
						content += " [with image output]"
					}
					fmt.Fprintf(&sec, "tool_result %s: %s\n", b.ToolResult.Name, content)
				}
			}
		}
		sections = append(sections, sec.String())
	}

	// Keep the most recent sections within maxChars (preserving any leading previous summary if present).
	transcript := fitTranscriptBudget(sections, maxChars)

	maxOut := c.MaxOutputTokens
	if maxOut <= 0 {
		maxOut = 2048
	}
	stream, err := streamFn(ctx, runtime.ModelRequest{
		SessionID: state.SessionID,
		Model:     model,
		System: runtime.SystemPrompt{
			StaticPrefix: prompt,
		},
		Messages: []runtime.Message{
			{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(transcript)}},
		},
		MaxTokens: maxOut,
	})
	if err != nil {
		return runtime.CompactOutput{}, err
	}
	defer stream.Close()

	var sb strings.Builder
	var usage runtime.Usage
	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return runtime.CompactOutput{}, err
		}
		switch ev.Type {
		case runtime.ModelEventTextDelta:
			sb.WriteString(ev.Delta)
		case runtime.ModelEventUsage:
			if ev.Usage != nil {
				usage.Add(*ev.Usage)
			}
		}
	}
	var usagePtr *runtime.Usage
	if usage.Total() > 0 {
		u := usage
		usagePtr = &u
	}
	return runtime.CompactOutput{
		Summary: strings.TrimSpace(sb.String()),
		Usage:   usagePtr,
		Meta:    map[string]any{"compactor": "summary", "model": model},
	}, nil
}

func fitTranscriptBudget(sections []string, maxChars int) string {
	total := 0
	for _, s := range sections {
		total += len(s) + 1
	}
	if total <= maxChars {
		return strings.Join(sections, "\n")
	}

	const omissionMarker = "[Earlier messages omitted to fit compaction budget]"
	var prefix string
	body := sections
	used := len(omissionMarker) + 2

	// Always preserve a leading rolling checkpoint if it fits within half the budget,
	// so long active turns never silently discard prior checkpoint state.
	if len(sections) > 0 && strings.HasPrefix(sections[0], "[Previous checkpoint]\n") {
		cp := sections[0]
		if len(cp)+2 < maxChars/2 {
			prefix = cp
			body = sections[1:]
			used += len(cp) + 2
		}
	}

	// Preserve most recent sections within the remaining budget.
	var kept []string
	for i := len(body) - 1; i >= 0; i-- {
		s := body[i]
		remaining := maxChars - used
		if remaining <= 0 {
			break
		}
		if len(s) > remaining {
			if len(kept) == 0 {
				start := len(s) - remaining
				for start < len(s) && !utf8.RuneStart(s[start]) {
					start++
				}
				kept = append(kept, s[start:])
			}
			break
		}
		kept = append(kept, s)
		used += len(s) + 1
	}
	// Reverse kept back to chronological order.
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}

	var out strings.Builder
	if prefix != "" {
		out.WriteString(prefix)
		out.WriteString("\n\n")
	}
	out.WriteString(omissionMarker)
	if len(kept) > 0 {
		out.WriteString("\n\n")
		out.WriteString(strings.Join(kept, "\n"))
	}
	return out.String()
}
