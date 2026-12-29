// Command quickstart demonstrates embedding Axle with a single import
// ("github.com/skoowoo/axle"): streaming output, a typed custom Go tool, and
// schema-validated structured output via axle.RunTyped.
//
// Run with any supported provider API key in your environment:
//
//	export DEEPSEEK_API_KEY="sk-..."   # or ANTHROPIC / OPENAI / GEMINI / OPENCODE / AXLE_COMPAT_BASE_URL
//	go run ./examples/quickstart
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/runtime"
)

type weatherInput struct {
	City string `json:"city" jsonschema:"City name, e.g. Tokyo"`
}

type tripAdvice struct {
	City    string   `json:"city"`
	Summary string   `json:"summary"`
	Packing []string `json:"packing"`
}

func main() {
	routerCfg := axle.RouterConfig{}.WithEnv()
	if !routerCfg.HasLLMProvider() {
		fmt.Fprintln(os.Stderr, "Set DEEPSEEK_API_KEY (or ANTHROPIC_API_KEY / OPENAI_API_KEY / GEMINI_API_KEY / OPENCODE_API_KEY / AXLE_COMPAT_BASE_URL) and re-run.")
		os.Exit(1)
	}

	weatherTool := axle.NewFuncTool(
		"get_weather",
		"Return the current weather forecast for a city",
		func(_ context.Context, in weatherInput) (string, error) {
			return fmt.Sprintf("%s: 19C, light rain in the evening", in.City), nil
		},
		axle.ToolReadOnly(),
	)

	ctx := context.Background()
	h, err := axle.Open(ctx, axle.Config{
		Model:     axle.ModelConfig{Router: routerCfg},
		Prompt:    axle.PromptConfig{Instructions: "You are a concise travel assistant. Use get_weather before giving weather advice."},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{weatherTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Sinks: []axle.EventSink{axle.EventSinkFunc(func(ev axle.Event) {
			if ev.Type == runtime.EventTextDelta {
				fmt.Print(ev.Delta)
			}
		})},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer h.Close()

	// 1. Streamed text response with tool calling.
	fmt.Println("=== Streamed Reply ===")
	res, err := h.RunText(ctx, "quickstart", "What is the weather in Tokyo today?")
	if err != nil {
		kind, retryable := runtime.ClassifyError(err)
		log.Fatalf("run failed (kind=%s retryable=%v): %v", kind, retryable, err)
	}
	fmt.Printf("\n[stop=%s steps=%d tokens=%d]\n\n", res.StopReason, res.Steps, res.TotalUsage.Total())

	// 2. Structured JSON output decoded directly into a Go struct.
	fmt.Println("=== Structured Output (RunTyped) ===")
	typed, err := axle.RunTyped[tripAdvice](ctx, h, axle.RunInput{
		SessionID: "quickstart",
		Blocks:    []axle.ContentBlock{axle.TextBlock("Return concise packing advice for Tokyo based on that weather.")},
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("\nParsed struct: %+v\n", typed.Value)
}
