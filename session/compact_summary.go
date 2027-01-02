package session

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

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

type summaryMode string

const (
	summaryModeCacheWarm  summaryMode = "cache_warm"
	summaryModeTranscript summaryMode = "transcript"
)

// SummaryCompactor summarizes history using cache-warm prefix reuse when eligible
// and falls back to standalone budgeted transcript summarization.
type SummaryCompactor struct {
	ModelClient     runtime.Model
	Model           string
	Prompt          string
	MaxInputChars   int
	MaxOutputTokens int
}

func (c *SummaryCompactor) Compact(ctx context.Context, state CompactState) (CompactOutput, error) {
	modelClient, params, err := c.resolveParams(state)
	if err != nil {
		return CompactOutput{}, err
	}

	strategies := []summaryStrategy{
		cacheWarmStrategy{},
		transcriptStrategy{maxInputChars: c.MaxInputChars},
	}

	var (
		totalUsage runtime.Usage
		lastErr    error
		attempted  int
		lastMode   summaryMode
	)
	for _, strat := range strategies {
		if !strat.CanApply(state, params) {
			continue
		}
		attempted++
		lastMode = strat.Mode()
		req := strat.BuildRequest(state, params)
		req.Silent = true
		resp, serr := modelClient.Generate(ctx, req)
		totalUsage.Add(resp.Usage)
		summary := strings.TrimSpace(resp.Message.Text())
		if serr == nil && summary != "" {
			return CompactOutput{
				Summary: summary,
				Usage:   usagePtrOrNil(totalUsage),
				Meta:    map[string]any{"compactor": "summary", "model": params.model, "mode": string(strat.Mode())},
			}, nil
		}
		if ctx.Err() != nil {
			return CompactOutput{}, ctx.Err()
		}
		lastErr = serr
	}

	if attempted == 0 {
		return CompactOutput{}, fmt.Errorf("session: no eligible summarization strategy for this request")
	}
	if lastErr != nil {
		return CompactOutput{}, lastErr
	}
	return CompactOutput{
		Usage: usagePtrOrNil(totalUsage),
		Meta:  map[string]any{"compactor": "summary", "model": params.model, "mode": string(lastMode)},
	}, nil
}

type summaryParams struct {
	model     string
	prompt    string
	maxOut    int
	sameModel bool
}

type summaryStrategy interface {
	Mode() summaryMode
	CanApply(state CompactState, p summaryParams) bool
	BuildRequest(state CompactState, p summaryParams) runtime.ModelRequest
}

func (c *SummaryCompactor) resolveParams(state CompactState) (runtime.Model, summaryParams, error) {
	mc := state.ModelClient
	if c.ModelClient != nil {
		mc = c.ModelClient
	}
	if mc == nil {
		return nil, summaryParams{}, errors.New("session: model client is required")
	}
	model := c.Model
	if model == "" {
		model = state.Model
	}
	prompt := c.Prompt
	if strings.TrimSpace(prompt) == "" {
		prompt = defaultCompactPrompt
	}
	maxOut := c.MaxOutputTokens
	if maxOut <= 0 {
		maxOut = 2048
	}
	return mc, summaryParams{
		model:     model,
		prompt:    prompt,
		maxOut:    maxOut,
		sameModel: c.ModelClient == nil && (c.Model == "" || c.Model == state.Model),
	}, nil
}

type cacheWarmStrategy struct{}

func (cacheWarmStrategy) Mode() summaryMode { return summaryModeCacheWarm }

func (cacheWarmStrategy) CanApply(state CompactState, p summaryParams) bool {
	return p.sameModel && len(state.ProjectedMessages) > 0
}

func (cacheWarmStrategy) BuildRequest(state CompactState, p summaryParams) runtime.ModelRequest {
	warmMsgs := make([]runtime.Message, len(state.ProjectedMessages)+1)
	copy(warmMsgs, state.ProjectedMessages)
	warmMsgs[len(state.ProjectedMessages)] = runtime.Message{
		Role:      runtime.RoleUser,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock(buildCacheWarmPrompt(p.prompt))},
		Ephemeral: true,
	}
	return runtime.ModelRequest{
		SessionID: state.SessionID,
		Model:     p.model,
		System:    state.System,
		Messages:  warmMsgs,
		Tools:     state.Tools,
		MaxTokens: p.maxOut,
	}
}

func buildCacheWarmPrompt(base string) string {
	return "Pause execution and do NOT call any tools. Respond with plain text only.\n\n" +
		base +
		"\n\nNote: Recent user turns may remain verbatim after this checkpoint; focus on preserving standing constraints, active goal/state, settled decisions, exact facts/paths, open items, and recall pointers for earlier topics."
}

type transcriptStrategy struct {
	maxInputChars int
}

func (transcriptStrategy) Mode() summaryMode { return summaryModeTranscript }

func (transcriptStrategy) CanApply(CompactState, summaryParams) bool { return true }

func (s transcriptStrategy) BuildRequest(state CompactState, p summaryParams) runtime.ModelRequest {
	maxChars := s.resolveMaxChars(state.ContextWindow)
	active := store.ActiveWindowRecords(state.Records)
	transcript := fitTranscriptBudget(renderTranscriptSections(active), maxChars)
	return runtime.ModelRequest{
		SessionID: state.SessionID,
		Model:     p.model,
		System: runtime.SystemPrompt{
			StaticPrefix: p.prompt,
		},
		Messages: []runtime.Message{
			{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(transcript)}},
		},
		MaxTokens: p.maxOut,
	}
}

func (s transcriptStrategy) resolveMaxChars(contextWindow int) int {
	if s.maxInputChars > 0 {
		return s.maxInputChars
	}
	maxChars := 160_000
	if contextWindow > 0 {
		maxChars = contextWindow * 2
	}
	if maxChars < 16_000 {
		maxChars = 16_000
	}
	if maxChars > 400_000 {
		maxChars = 400_000
	}
	return maxChars
}

func usagePtrOrNil(u runtime.Usage) *runtime.Usage {
	if u.Total() <= 0 {
		return nil
	}
	cp := u
	return &cp
}

func renderTranscriptSections(active []runtime.Record) []string {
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
	return sections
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

	if len(sections) > 0 && strings.HasPrefix(sections[0], "[Previous checkpoint]\n") {
		cp := sections[0]
		if len(cp)+2 < maxChars/2 {
			prefix = cp
			body = sections[1:]
			used += len(cp) + 2
		}
	}

	var kept []string
	for i := len(body) - 1; i >= 0; i-- {
		s := body[i]
		remaining := maxChars - used
		if remaining <= 0 {
			break
		}
		if len(s) > remaining {
			if len(kept) == 0 {
				start := runtime.AlignUTF8Start(s, len(s)-remaining)
				kept = append(kept, s[start:])
			}
			break
		}
		kept = append(kept, s)
		used += len(s) + 1
	}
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
