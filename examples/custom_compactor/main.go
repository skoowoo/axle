package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/sandbox"
	"github.com/skoowoo/axle/tool"
)

func main() {
	memFS := sandbox.NewMemFS(map[string]string{
		"/README.md": "# Demo\n",
	})
	router := provider.NewRouter("anthropic",
		provider.NewAnthropic(provider.AnthropicConfig{APIKey: os.Getenv("ANTHROPIC_API_KEY")}),
	)

	ag, err := agent.New(
		agent.WithProvider(router),
		agent.WithModel("anthropic/claude-sonnet-4-5"),
		agent.WithTools(tool.DefaultBuiltins(memFS, nil)...),
		agent.WithCompactTrigger(agent.CompactTriggerFunc(func(_ context.Context, s agent.CompactState) (bool, string) {
			return s.StepsSinceLastCompact >= 12, "custom_step_budget"
		})),
		agent.WithCompactor(agent.CompactorFunc(func(_ context.Context, s agent.CompactState) (agent.CompactOutput, error) {
			return agent.CompactOutput{
				Summary: fmt.Sprintf("Compacted %d records for session %s.", len(s.Records), s.SessionID),
			}, nil
		})),
		agent.WithEventSink(agent.EventSinkFunc(func(ev agent.Event) {
			if ev.Type == agent.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		})),
	)
	if err != nil {
		panic(err)
	}
	_, _ = ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("Read /README.md and summarize it.")},
	})
}
