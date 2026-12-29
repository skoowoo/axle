package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
)

func main() {
	memFS := workspace.NewMemFS(map[string]string{
		"/README.md": "# Demo\n",
	})
	router := llmprovider.NewRouter("anthropic",
		llmprovider.NewAnthropic(llmprovider.AnthropicConfig{APIKey: os.Getenv("ANTHROPIC_API_KEY")}),
	)

	ag, err := runtime.New(
		runtime.WithLLMProvider(router),
		runtime.WithModel("anthropic/claude-sonnet-4-5"),
		runtime.WithTools(tool.DefaultWorkspaceTools(memFS, nil)...),
		runtime.WithCompactTrigger(runtime.CompactTriggerFunc(func(_ context.Context, s runtime.CompactState) (bool, string) {
			return s.StepsSinceLastCompact >= 12, "custom_step_budget"
		})),
		runtime.WithCompactor(runtime.CompactorFunc(func(_ context.Context, s runtime.CompactState) (runtime.CompactOutput, error) {
			return runtime.CompactOutput{
				Summary: fmt.Sprintf("Compacted %d records for session %s.", len(s.Records), s.SessionID),
			}, nil
		})),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		})),
	)
	if err != nil {
		panic(err)
	}
	_, _ = ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("Read /README.md and summarize it.")},
	})
}
