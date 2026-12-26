package permission_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

func TestModePolicyAndDenyOnAsk(t *testing.T) {
	ctx := context.Background()

	safe := permission.NewModePolicy(permission.ModeAsk)
	if v, _ := safe.Evaluate(ctx, runtime.ToolCall{Name: "read"}, runtime.ToolSpec{Name: "read", ReadOnly: true}); v.Action != runtime.PermissionAllow {
		t.Fatalf("safe mode should allow read-only tool, got %+v", v)
	}
	if v, _ := safe.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"git status"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAllow {
		t.Fatalf("safe mode should allow read-only bash, got %+v", v)
	}
	if v, _ := safe.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"rm -rf build"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionAsk {
		t.Fatalf("safe mode should ask on mutating bash, got %+v", v)
	}
	if v, _ := safe.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionAsk {
		t.Fatalf("safe mode should ask on write, got %+v", v)
	}

	ro := permission.NewModePolicy(permission.ModeReadOnly)
	if v, _ := ro.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionDeny {
		t.Fatalf("readonly mode should deny write, got %+v", v)
	}
	if v, _ := ro.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"touch a"}`)}, runtime.ToolSpec{Name: "bash"}); v.Action != runtime.PermissionDeny {
		t.Fatalf("readonly mode should deny mutating bash, got %+v", v)
	}

	bypass := permission.NewModePolicy(permission.ModeBypass)
	if v, _ := bypass.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionAllow {
		t.Fatalf("bypass mode should allow write, got %+v", v)
	}

	noAsk := permission.DenyOnAsk(safe)
	if v, _ := noAsk.Evaluate(ctx, runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"}); v.Action != runtime.PermissionDeny {
		t.Fatalf("DenyOnAsk should convert Ask to Deny, got %+v", v)
	}
	if v, _ := noAsk.Evaluate(ctx, runtime.ToolCall{Name: "read"}, runtime.ToolSpec{Name: "read", ReadOnly: true}); v.Action != runtime.PermissionAllow {
		t.Fatalf("DenyOnAsk should preserve Allow, got %+v", v)
	}
}

func TestPermissionInspectHelpers(t *testing.T) {
	// BashApprovalScopesFromInput
	scopeCases := []struct {
		cmd      string
		wantKeys []string
		wantOK   bool
	}{
		{`go test ./...`, []string{"bash:go test"}, true},
		{`go build ./... && go test ./...`, []string{"bash:go build", "bash:go test"}, true},
		{`git status && go test ./...`, []string{"bash:go test"}, true},
		{`go test ./... && git reset --hard HEAD`, nil, false},
		{`echo hi > out.txt`, nil, false},
		{`rm -rf build`, nil, false},
	}
	for _, tc := range scopeCases {
		raw, _ := json.Marshal(map[string]string{"command": tc.cmd})
		keys, _, ok := permission.BashApprovalScopesFromInput(raw)
		if ok != tc.wantOK || len(keys) != len(tc.wantKeys) {
			t.Errorf("BashApprovalScopesFromInput(%q) = (%v, %v), want (%v, %v)", tc.cmd, keys, ok, tc.wantKeys, tc.wantOK)
			continue
		}
		for i := range keys {
			if keys[i] != tc.wantKeys[i] {
				t.Errorf("BashApprovalScopesFromInput(%q)[%d] = %q, want %q", tc.cmd, i, keys[i], tc.wantKeys[i])
			}
		}
	}

	// IsDangerousToolCall
	if !permission.IsDangerousToolCall(runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"git restore ."}`)}) {
		t.Errorf("expected git restore . to be dangerous")
	}
	if !permission.IsDangerousToolCall(runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"git push origin +main"}`)}) {
		t.Errorf("expected git push +main to be dangerous")
	}
	if !permission.IsDangerousToolCall(runtime.ToolCall{Name: "github__delete", Meta: map[string]any{"destructiveHint": true}}) {
		t.Errorf("expected destructiveHint=true MCP tool to be dangerous")
	}
	if permission.IsDangerousToolCall(runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`)}) {
		t.Errorf("expected go test not to be dangerous")
	}

	// IsReadOnlyToolCall (including cd + glob + gofmt -l/-d)
	roCases := []struct {
		name string
		cmd  string
		want bool
	}{
		{"read", "", true},
		{"glob", "", true},
		{"grep", "", true},
		{"edit", "", false},
		{"bash", `cd /Users/demo/repo && sed -n 1,40p main.go`, true},
		{"bash", `grep -rn "EnvConfig" agsh/*.go agsh/runtime/*.go | head -20`, true},
		{"bash", `gofmt -l . ; cd agsh && gofmt -l .`, true},
		{"bash", `gofmt -d tui/app.go | head -30`, true},
		{"bash", `gofmt -w tui/app.go`, false},
		{"bash", `git commit -m "hi"`, false},
		{"bash", `echo hi > out.txt`, false},
		{"bash", `echo $(rm -rf foo)`, false},
	}
	for _, tc := range roCases {
		var raw json.RawMessage
		if tc.cmd != "" {
			raw, _ = json.Marshal(map[string]string{"command": tc.cmd})
		}
		if got := permission.IsReadOnlyToolCall(tc.name, raw); got != tc.want {
			t.Errorf("IsReadOnlyToolCall(%q, %q) = %v, want %v", tc.name, tc.cmd, got, tc.want)
		}
	}
}

func TestAgshPolicyUnifiesFileToolsWithAgshBoundaries(t *testing.T) {
	cwd := t.TempDir()
	fc := workspace.DefaultAgshFileConfig()
	eng, err := fc.BuildPolicy(cwd, "")
	if err != nil {
		t.Fatal(err)
	}
	pol := permission.NewAgshPolicy(eng, cwd)
	ctx := context.Background()

	// Normal workspace edit/write is allowed autonomously under default agsh baseline.
	v, _ := pol.Evaluate(ctx, runtime.ToolCall{Name: "edit", Input: json.RawMessage(`{"path":"main.go"}`)}, runtime.ToolSpec{Name: "edit"})
	if v.Action != runtime.PermissionAllow {
		t.Fatalf("expected workspace edit allowed, got %+v", v)
	}

	// .git/config and .git/hooks writes are hard-denied for edit/write tools too.
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":".git/config"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected .git/config write denied, got %+v", v)
	}
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "edit", Input: json.RawMessage(`{"path":".git/hooks/pre-commit"}`)}, runtime.ToolSpec{Name: "edit"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected .git/hooks edit denied, got %+v", v)
	}

	// Outside workspace writes are denied.
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":"/etc/hosts"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected outside write denied, got %+v", v)
	}

	// Switching the live engine to ModeAsk asks on normal workspace writes while keeping .git/hooks denied.
	eng.SetMode(agsh.ModeAsk)
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":"main.go"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionAsk {
		t.Fatalf("expected safe agsh policy to ask on workspace write, got %+v", v)
	}
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "edit", Input: json.RawMessage(`{"path":".git/hooks/pre-commit"}`)}, runtime.ToolSpec{Name: "edit"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected .git/hooks edit to remain denied in safe mode, got %+v", v)
	}

	// Readonly FileConfig denies writes uniformly for edit/write.
	roEng, err := (agsh.FileConfig{Mode: "readonly", Path: agsh.PathFileConfig{Root: "."}}).BuildPolicy(cwd, "")
	if err != nil {
		t.Fatal(err)
	}
	roPol := permission.NewAgshPolicy(roEng, cwd)
	v, _ = roPol.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":"main.go"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Action != runtime.PermissionDeny {
		t.Fatalf("expected readonly agsh policy to deny write, got %+v", v)
	}

	// IsReadOnlyToolCallWithEngine honors custom command.classify entries on the live agsh engine.
	customCls := agsh.DefaultClassifier().Set("myinspect", agsh.CategoryReadOnly)
	customEng := agsh.NewEngine(agsh.PolicyConfig{Mode: agsh.ModeAsk, Classifier: customCls})
	if permission.IsReadOnlyToolCall("bash", json.RawMessage(`{"command":"myinspect --json"}`)) {
		t.Fatalf("default engine should not treat unknown myinspect as read-only")
	}
	if !permission.IsReadOnlyToolCallWithEngine(customEng, "bash", json.RawMessage(`{"command":"myinspect --json"}`)) {
		t.Fatalf("expected IsReadOnlyToolCallWithEngine to honor custom readonly classifier")
	}
}
