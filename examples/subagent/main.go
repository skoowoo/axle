// Command subagent demonstrates embedding Axle's isolated sub-agent tool:
//   - Registering a reusable subagent as a standard tool on the parent Harness
//   - Automatic read-only inheritance of the parent workspace + isolated temp scratch dir
//   - Running multiple subagent calls in parallel inside a single parent turn
//   - Observing live child progress via EventSubAgent and rolled-up TotalUsage
//
// Run with any supported provider API key in your environment:
//
//	export DEEPSEEK_API_KEY="sk-..."   # or ANTHROPIC / OPENAI / GEMINI / OPENCODE / AXLE_COMPAT_BASE_URL
//	go run ./examples/subagent
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/runtime"
)

func main() {
	// Required on Linux so agsh's Landlock sandbox trampoline works cleanly.
	axle.MaybeRunTrampoline()

	routerCfg := llmprovider.RouterConfig{}.WithEnv()
	if !routerCfg.HasLLMProvider() {
		fmt.Fprintln(os.Stderr, "Set DEEPSEEK_API_KEY (or ANTHROPIC_API_KEY / OPENAI_API_KEY / GEMINI_API_KEY / OPENCODE_API_KEY / AXLE_COMPAT_BASE_URL) and re-run.")
		os.Exit(1)
	}

	cwd, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}

	// Share one Router across the parent Harness and sub-agents so HTTP pools
	// and model presets are reused.
	router := llmprovider.BuildRouter(routerCfg)

	// Build a reusable sub-agent tool. Each invocation gets its own fresh
	// temporary writable workspace (deleted on return) and automatically inherits
	// the parent agent's workspace read-only without copying files.
	subTool, err := axle.NewSubAgentTool(axle.SubAgentConfig{
		Name:        "subagent",
		Description: "Delegate a focused auxiliary research or analysis subtask to an isolated sub-agent. Safe to call multiple times in parallel; returns only a concise final result.",
		LLMProvider: router,
		// Optionally pin a faster/cheaper model for auxiliary work:
		// Model: "deepseek/deepseek-flash",
		Reasoning: runtime.ReasoningMedium,
		MaxSteps:  12,
	})
	if err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()
	h, err := axle.Open(ctx, axle.Config{
		Model: axle.ModelConfig{
			LLMProvider: router,
		},
		Prompt: axle.PromptConfig{
			Instructions: "You are a concise engineering coordinator. When asked to inspect multiple independent areas of a repository, call the subagent tool in parallel and synthesize their findings concisely.",
		},
		Tools: axle.ToolsConfig{
			Static: []runtime.Tool{subTool},
		},
		Workspace: axle.WorkspaceConfig{
			Cwd: cwd,
		},
		Permission: axle.PermissionConfig{
			Rules: &permission.Rules{Mode: permission.ModeStandard},
		},
		Policies: axle.PolicyConfig{Chain: policy.WithGuards(
			policy.MaxSteps(64),
			policy.RepeatFail(3),
			policy.MaxTotalTokens(120_000), // enforced live across parent + all concurrent sub-agents
		)},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			switch ev.Type {
			case runtime.EventSubAgent:
				if ev.SubAgent != nil && ev.SubAgent.Event.Type == runtime.EventToolStart && ev.SubAgent.Event.ToolCall != nil {
					fmt.Fprintf(os.Stderr, "  ↳ [%s:%s] %s\n", ev.SubAgent.Name, ev.SubAgent.ToolCallID, ev.SubAgent.Event.ToolCall.Name)
				}
			case runtime.EventTextDelta:
				fmt.Print(ev.Delta)
			}
		})},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer h.Close()

	res, err := h.RunText(ctx, "subagent-demo",
		"Use two parallel subagent calls to inspect (1) the top-level Go packages in this repository and (2) the docs/ directory, then combine both findings into a 5-line summary.")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("\n\n[stop=%s steps=%d total_tokens=%d (includes sub-agents)]\n",
		res.StopReason, res.Steps, res.TotalUsage.Total())
}
