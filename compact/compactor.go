package compact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/skoowoo/axle/agent"
)

// ThresholdTrigger triggers compacting when estimated tokens cross ratio of ContextWindow.
func ThresholdTrigger(ratio float64) agent.CompactTrigger {
	if ratio <= 0 || ratio >= 1 {
		ratio = 0.80
	}
	return agent.CompactTriggerFunc(func(_ context.Context, s agent.CompactState) (bool, string) {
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
	Provider agent.Provider
	Model    string
	Prompt   string
}

func (c *SummaryCompactor) Compact(ctx context.Context, state agent.CompactState) (agent.CompactOutput, error) {
	if c.Provider == nil {
		return agent.CompactOutput{}, errors.New("compactor: provider is required")
	}
	model := c.Model
	if model == "" {
		model = state.Model
	}
	prompt := c.Prompt
	if strings.TrimSpace(prompt) == "" {
		prompt = defaultCompactPrompt
	}

	var transcript strings.Builder
	for _, r := range state.Records {
		if r.Kind == agent.RecordCompact && r.Summary != "" {
			transcript.WriteString("[Previous summary]\n" + r.Summary + "\n\n")
			continue
		}
		if r.Kind != agent.RecordMessage || r.Message == nil {
			continue
		}
		fmt.Fprintf(&transcript, "[%s]\n", r.Message.Role)
		for _, b := range r.Message.Blocks {
			switch b.Type {
			case agent.BlockText:
				transcript.WriteString(b.Text + "\n")
			case agent.BlockToolCall:
				if b.ToolCall != nil {
					fmt.Fprintf(&transcript, "tool_call %s(%s)\n", b.ToolCall.Name, string(b.ToolCall.Input))
				}
			case agent.BlockToolResult:
				if b.ToolResult != nil {
					content := b.ToolResult.Content
					if len(content) > 1000 {
						content = content[:1000] + "...[truncated]"
					}
					fmt.Fprintf(&transcript, "tool_result %s: %s\n", b.ToolResult.Name, content)
				}
			}
		}
		transcript.WriteByte('\n')
	}

	stream, err := c.Provider.Stream(ctx, agent.ModelRequest{
		Model: model,
		System: agent.SystemPrompt{
			StaticPrefix: prompt,
		},
		Messages: []agent.Message{
			{Role: agent.RoleUser, Blocks: []agent.ContentBlock{agent.TextBlock(transcript.String())}},
		},
		MaxTokens: 2048,
	})
	if err != nil {
		return agent.CompactOutput{}, err
	}
	defer stream.Close()

	var sb strings.Builder
	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return agent.CompactOutput{}, err
		}
		if ev.Type == agent.ModelEventTextDelta {
			sb.WriteString(ev.Delta)
		}
	}
	return agent.CompactOutput{
		Summary: strings.TrimSpace(sb.String()),
		Meta:    map[string]any{"compactor": "summary", "model": model},
	}, nil
}
