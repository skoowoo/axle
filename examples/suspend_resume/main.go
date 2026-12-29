// Command suspend_resume demonstrates axle's cross-process Suspend & Resume
// mechanism across two independent Harness lifecycles sharing an on-disk
// JSONL Session.Dir (simulating Process A suspending and exiting, followed by
// Process B resuming when an approval card or webhook callback arrives):
//
//  1. SuspendKindApproval: human approval card using runtime.SuspendApprover().
//  2. SuspendKindTool: async external job / webhook callback returning runtime.Suspend().
//
// Run directly with:
//
//	go run ./examples/suspend_resume
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

func main() {
	ctx := context.Background()

	// Shared persistent session directory (in production: a shared disk, volume, or DB SessionStore).
	sessionDir, err := os.MkdirTemp("", "axle-suspend-example-*")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(sessionDir)

	if err := runApprovalCardScenario(ctx, sessionDir); err != nil {
		log.Fatal(err)
	}
	fmt.Println()
	if err := runAsyncWebhookToolScenario(ctx, sessionDir); err != nil {
		log.Fatal(err)
	}
}

// Scenario 1: Async human approval card (IM bot / Web console / Serverless).
func runApprovalCardScenario(ctx context.Context, sessionDir string) error {
	fmt.Println("=== Scenario 1: Async Approval Card (SuspendKindApproval) ===")

	type publishInput struct {
		Version string `json:"version" jsonschema:"Release tag to publish"`
	}
	publishTool := axle.NewFuncTool(
		"publish_release",
		"Publish a release tag to production",
		func(_ context.Context, in publishInput) (string, error) {
			return fmt.Sprintf("Release %s published to production.", in.Version), nil
		},
	)

	// --- Process A: receive user request, suspend on approval, exit immediately ---
	procAProv := &demoProvider{
		turns: [][]runtime.ModelEvent{
			{
				{
					Type: runtime.ModelEventToolCall,
					ToolCall: &runtime.ToolCall{
						ID:    "call-pub-1",
						Name:  "publish_release",
						Input: json.RawMessage(`{"version":"v1.4.0"}`),
					},
				},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
		},
	}

	hA, err := axle.Open(ctx, axle.Config{
		Model:      axle.ModelConfig{LLMProvider: procAProv, Model: "demo/model"},
		Tools:      axle.ToolsConfig{Static: []runtime.Tool{publishTool}},
		Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeSupervised}, Approver: runtime.SuspendApprover()},
		Session:    axle.SessionConfig{Dir: sessionDir},
	})
	if err != nil {
		return err
	}

	const sessionID = "sess-approval-card"
	resA, err := hA.RunText(ctx, sessionID, "Publish v1.4.0 to production.")
	_ = hA.Close() // Process A exits here; zero goroutines kept alive.
	if err != nil {
		return err
	}
	if resA.StopReason != "suspended" || resA.PendingAction == nil {
		return fmt.Errorf("expected suspended result, got stop_reason=%q", resA.StopReason)
	}

	// Persist or embed (sessionID, token) in your Feishu / Slack / Web approval card.
	token := resA.PendingAction.Token
	fmt.Printf("[Process A] Suspended (%s): tool=%s reason=%q token=%s\n",
		resA.PendingAction.Kind, resA.PendingAction.ToolCall.Name, resA.PendingAction.Reason, token)

	// --- Process B: hours later, user clicks "Approve" in callback handler ---
	procBProv := &demoProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventTextDelta, Delta: "Done! v1.4.0 has been published to production."},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	hB, err := axle.Open(ctx, axle.Config{
		Model:      axle.ModelConfig{LLMProvider: procBProv, Model: "demo/model"},
		Tools:      axle.ToolsConfig{Static: []runtime.Tool{publishTool}},
		Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeSupervised}, Approver: runtime.SuspendApprover()},
		Session:    axle.SessionConfig{Dir: sessionDir},
	})
	if err != nil {
		return err
	}
	defer hB.Close()

	// Tip: if approval timed out instead, call hB.Agent.CancelPending(ctx, sessionID, "approval timed out").
	approved := true
	resB, err := hB.ResumeSuspended(ctx, axle.ResumeInput{
		SessionID: sessionID,
		Token:     token,
		Approved:  &approved,
	})
	if err != nil {
		return err
	}
	fmt.Printf("[Process B] Resumed (%s): %s\n", resB.StopReason, resB.Message.Text())
	return nil
}

// Scenario 2: Async external tool / Webhook callback (SuspendKindTool).
func runAsyncWebhookToolScenario(ctx context.Context, sessionDir string) error {
	fmt.Println("=== Scenario 2: Async External Tool / Webhook (SuspendKindTool) ===")

	deployTool := asyncDeployTool{}

	// --- Process A: tool starts CI job and suspends waiting for webhook ---
	procAProv := &demoProvider{
		turns: [][]runtime.ModelEvent{
			{
				{
					Type: runtime.ModelEventToolCall,
					ToolCall: &runtime.ToolCall{
						ID:    "call-ci-1",
						Name:  "trigger_deploy",
						Input: json.RawMessage(`{"env":"staging"}`),
					},
				},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
		},
	}

	hA, err := axle.Open(ctx, axle.Config{
		Model:      axle.ModelConfig{LLMProvider: procAProv, Model: "demo/model"},
		Tools:      axle.ToolsConfig{Static: []runtime.Tool{deployTool}},
		Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModePermissive}},
		Session:    axle.SessionConfig{Dir: sessionDir},
	})
	if err != nil {
		return err
	}

	const sessionID = "sess-webhook-deploy"
	resA, err := hA.RunText(ctx, sessionID, "Deploy latest build to staging.")
	_ = hA.Close() // Process A exits here while CI runs for 20 minutes.
	if err != nil {
		return err
	}
	if resA.StopReason != "suspended" || resA.PendingAction == nil {
		return fmt.Errorf("expected suspended result, got stop_reason=%q", resA.StopReason)
	}

	// Store job_id -> (sessionID, token) in your DB so the CI webhook can look it up.
	token := resA.PendingAction.Token
	jobID := resA.PendingAction.Payload["job_id"]
	fmt.Printf("[Process A] Suspended (%s): tool=%s job_id=%v token=%s\n",
		resA.PendingAction.Kind, resA.PendingAction.ToolCall.Name, jobID, token)

	// --- Process B: 20 minutes later, CI webhook delivers the deploy result ---
	procBProv := &demoProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventTextDelta, Delta: "Staging deploy succeeded and is live at https://staging.example.com."},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	hB, err := axle.Open(ctx, axle.Config{
		Model:      axle.ModelConfig{LLMProvider: procBProv, Model: "demo/model"},
		Tools:      axle.ToolsConfig{Static: []runtime.Tool{deployTool}},
		Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModePermissive}},
		Session:    axle.SessionConfig{Dir: sessionDir},
	})
	if err != nil {
		return err
	}
	defer hB.Close()

	resB, err := hB.ResumeSuspended(ctx, axle.ResumeInput{
		SessionID: sessionID,
		Token:     token,
		ToolResult: &runtime.ToolResult{
			Content: "CI job ci-job-42 succeeded: https://staging.example.com",
		},
	})
	if err != nil {
		return err
	}
	fmt.Printf("[Process B] Resumed (%s): %s\n", resB.StopReason, resB.Message.Text())
	return nil
}

type asyncDeployTool struct{}

func (asyncDeployTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "trigger_deploy",
		Description: "Trigger an asynchronous CI deployment and await webhook completion",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"env":{"type":"string"}},"required":["env"]}`),
	}
}

func (asyncDeployTool) Execute(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	// In real code: call your CI API to start the job and get back a job ID.
	jobID := "ci-job-42"
	return runtime.ToolResult{}, runtime.Suspend("waiting for CI deploy webhook", map[string]any{
		"job_id": jobID,
		"input":  string(call.Input),
	})
}

// demoProvider replays scripted model turns so the example runs offline with no API keys.
type demoProvider struct {
	turns [][]runtime.ModelEvent
	idx   int
}

func (p *demoProvider) ID() string { return "demo" }
func (p *demoProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *demoProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	var evs []runtime.ModelEvent
	if p.idx < len(p.turns) {
		evs = p.turns[p.idx]
	}
	p.idx++
	return &demoStream{evs: evs}, nil
}

type demoStream struct {
	evs []runtime.ModelEvent
	i   int
}

func (s *demoStream) Next() (runtime.ModelEvent, error) {
	if s.i >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}
func (s *demoStream) Close() error { return nil }
