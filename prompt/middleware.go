package prompt

import (
	"context"
	"strings"
	"sync"

	"github.com/skoowoo/axle/runtime"
)

// Middleware wraps a runtime.Model to compose the cache-stable SystemPrompt
// (via composer) and attach ephemeral <system-reminder> context (run-wide
// reminders cached once per RunID, per-step reminders, and req.Reminder) at the
// tail of req.Messages without mutating persisted history or StaticPrefix.
func Middleware(composer runtime.PromptComposer, runReminders, stepReminders []runtime.Reminder) runtime.ModelMiddleware {
	runCache := &runReminderCache{
		reminders: filterReminders(runReminders),
		entries:   map[string]string{},
	}
	stepList := filterReminders(stepReminders)

	return func(next runtime.Model) runtime.Model {
		return runtime.ModelFunc(func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
			if composer != nil && req.System.StaticPrefix == "" {
				sys, err := composer.Compose(ctx, runtime.PromptState{
					SessionID: req.SessionID,
					Tools:     req.Tools,
					Meta:      req.Meta,
				})
				if err != nil {
					return runtime.ModelResponse{}, err
				}
				req.System = sys
			}

			inputBlocks := latestUserBlocks(req.Messages)
			var parts []string
			if runChunk, err := runCache.get(ctx, req.SessionID, inputBlocks, req.Meta); err != nil {
				return runtime.ModelResponse{}, err
			} else if runChunk != "" {
				parts = append(parts, runChunk)
			}

			if !req.SkipStepReminders && len(stepList) > 0 {
				sState := runtime.ReminderState{
					SessionID: req.SessionID,
					Step:      req.Step,
					Input:     inputBlocks,
					Meta:      req.Meta,
				}
				for _, sr := range stepList {
					chunk, err := sr.Remind(ctx, sState)
					if err != nil {
						return runtime.ModelResponse{}, err
					}
					if trimmed := strings.TrimSpace(chunk); trimmed != "" {
						parts = append(parts, trimmed)
					}
				}
			}

			if trimmed := strings.TrimSpace(req.Reminder); trimmed != "" {
				parts = append(parts, trimmed)
			}

			if wrapped := wrapSystemReminder(parts); wrapped != "" {
				req.Messages = appendEphemeralReminder(req.Messages, wrapped)
			}
			req.Reminder = ""

			resp, err := next.Generate(ctx, req)
			if resp.System.StaticPrefix == "" {
				resp.System = req.System
			}
			return resp, err
		})
	}
}

func wrapSystemReminder(parts []string) string {
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	return "<system-reminder>\n" + strings.Join(cleaned, "\n\n") + "\n</system-reminder>"
}

func appendEphemeralReminder(msgs []runtime.Message, reminder string) []runtime.Message {
	if reminder == "" {
		return msgs
	}
	out := make([]runtime.Message, len(msgs), len(msgs)+1)
	copy(out, msgs)
	out = append(out, runtime.Message{
		Role:      runtime.RoleUser,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock(reminder)},
		Ephemeral: true,
	})
	return out
}

type runReminderCache struct {
	reminders []runtime.Reminder
	mu        sync.Mutex
	entries   map[string]string
	order     []string
}

func (c *runReminderCache) get(ctx context.Context, sessionID string, input []runtime.ContentBlock, meta map[string]any) (string, error) {
	if len(c.reminders) == 0 {
		return "", nil
	}
	runID := ""
	if info, ok := runtime.RunInfoFromContext(ctx); ok {
		runID = info.RunID
	}
	if runID != "" {
		c.mu.Lock()
		if val, ok := c.entries[runID]; ok {
			c.mu.Unlock()
			return val, nil
		}
		c.mu.Unlock()
	}

	rState := runtime.ReminderState{
		SessionID: sessionID,
		Input:     input,
		Meta:      meta,
	}
	var parts []string
	for _, rr := range c.reminders {
		chunk, err := rr.Remind(ctx, rState)
		if err != nil {
			return "", err
		}
		if trimmed := strings.TrimSpace(chunk); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	joined := strings.Join(parts, "\n\n")
	if runID != "" {
		c.mu.Lock()
		if _, exists := c.entries[runID]; !exists {
			if len(c.order) >= maxRunSnapshots {
				evict := c.order[0]
				c.order = c.order[1:]
				delete(c.entries, evict)
			}
			c.entries[runID] = joined
			c.order = append(c.order, runID)
		}
		c.mu.Unlock()
	}
	return joined, nil
}

func filterReminders(list []runtime.Reminder) []runtime.Reminder {
	var out []runtime.Reminder
	for _, r := range list {
		if r != nil {
			out = append(out, r)
		}
	}
	return out
}

func latestUserBlocks(msgs []runtime.Message) []runtime.ContentBlock {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == runtime.RoleUser && !msgs[i].Ephemeral {
			return msgs[i].Blocks
		}
	}
	return nil
}
