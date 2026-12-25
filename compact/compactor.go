package compact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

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

const defaultCompactPrompt = `Summarize the conversation history so the agent can seamlessly continue work.
Preserve:
1. Current goal and user constraints.
2. Exact file paths read, modified, or created.
3. Key decisions, errors encountered, and remaining next steps.
Be concise and factual.`

// SummaryCompactor summarizes history using a configurable Provider and Model.
type SummaryCompactor struct {
	Provider      runtime.Provider
	Model         string
	Prompt        string
	MaxInputChars int // optional cap on transcript length sent to the summary model
}

func (c *SummaryCompactor) Compact(ctx context.Context, state runtime.CompactState) (runtime.CompactOutput, error) {
	if c.Provider == nil {
		return runtime.CompactOutput{}, errors.New("compactor: provider is required")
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

	var sections []string
	for _, r := range state.Records {
		if r.Kind == runtime.RecordCompact && r.Summary != "" {
			sections = append(sections, "[Previous summary]\n"+r.Summary+"\n")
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
						inp = inp[:1000] + "...[truncated]"
					}
					fmt.Fprintf(&sec, "tool_call %s(%s)\n", b.ToolCall.Name, inp)
				}
			case runtime.BlockToolResult:
				if b.ToolResult != nil {
					content := b.ToolResult.TextContent()
					if len(content) > 1000 {
						content = content[:1000] + "...[truncated]"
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

	stream, err := c.Provider.Stream(ctx, runtime.ModelRequest{
		SessionID: state.SessionID,
		Model:     model,
		System: runtime.SystemPrompt{
			StaticPrefix: prompt,
		},
		Messages: []runtime.Message{
			{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(transcript)}},
		},
		MaxTokens: 2048,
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
	// Preserve most recent sections within budget, adding an omission marker at the front.
	var kept []string
	used := 64
	for i := len(sections) - 1; i >= 0; i-- {
		s := sections[i]
		if len(s) > maxChars-used {
			if len(kept) == 0 {
				kept = append(kept, s[len(s)-(maxChars-used):])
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
	return "[Earlier messages omitted to fit compaction budget]\n\n" + strings.Join(kept, "\n")
}
