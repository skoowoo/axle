package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool/builtin"
	"github.com/skoowoo/axle/tool/dispatch"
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
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithTools(builtin.DefaultWorkspaceTools(memFS, nil)...),
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine(
			compact.WithTrigger(compact.TriggerFunc(func(_ context.Context, s compact.State) (bool, string) {
				return s.StepsSinceLastCompact >= 12, "custom_step_budget"
			})),
			compact.WithCompactor(compact.CompactorFunc(func(_ context.Context, s compact.State) (compact.Output, error) {
				return compact.Output{
					Summary: fmt.Sprintf("Compacted %d records for session %s.", len(s.Records), s.SessionID),
				}, nil
			})),
		)),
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
