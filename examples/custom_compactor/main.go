package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/workspace"
)

func main() {
	memFS := workspace.NewMemFS(map[string]string{
		"/README.md": "# Demo\n",
	})
	router := llmprovider.NewRouter("anthropic",
		llmprovider.NewAnthropic(llmprovider.AnthropicConfig{APIKey: os.Getenv("ANTHROPIC_API_KEY")}),
	)

	h, err := axle.Open(context.Background(), axle.Config{
		Model: axle.ModelConfig{
			LLMProvider: router,
			Model:       "anthropic/claude-sonnet-4-5",
		},
		Workspace: axle.WorkspaceConfig{
			Cwd: "/",
			FS:  memFS,
		},
		Session: axle.SessionConfig{
			Engine: session.NewCompactionEngine(
				session.WithTrigger(session.TriggerFunc(func(_ context.Context, s session.CompactState) (bool, string) {
					return s.StepsSinceLastCompact >= 12, "custom_step_budget"
				})),
				session.WithCompactor(session.CompactorFunc(func(_ context.Context, s session.CompactState) (session.CompactOutput, error) {
					return session.CompactOutput{
						Summary: fmt.Sprintf("Compacted %d records for session %s.", len(s.Records), s.SessionID),
					}, nil
				})),
			),
		},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		})},
	})
	if err != nil {
		panic(err)
	}
	defer h.Close()

	_, _ = h.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("Read /README.md and summarize it.")},
	})
}
