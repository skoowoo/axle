package permission_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/env"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

func TestRulePolicyMatchingAndPrecedence(t *testing.T) {
	cwd := t.TempDir()
	pol, err := permission.NewRulePolicy(permission.New(permission.ModeSafe), cwd,
		permission.Rule{
			Decision:     runtime.PermissionDeny,
			Reason:       "no force push",
			Tools:        []string{"bash"},
			CommandRegex: `git\s+push\s+.*(--force|-f)`,
		},
		permission.Rule{
			Decision:        runtime.PermissionAllow,
			Tools:           []string{"bash"},
			CommandPrefixes: []string{"git status", "go test"},
		},
		permission.Rule{
			Decision:     runtime.PermissionDeny,
			Reason:       "protected secrets",
			PathPrefixes: []string{filepath.Join(cwd, "secrets")},
		},
		permission.Rule{
			Decision:     runtime.PermissionAllow,
			PathPrefixes: []string{"notes"},
		},
		permission.Rule{
			Decision:    runtime.PermissionDeny,
			Reason:      "no destructive github actions",
			MCPServers:  []string{"github"},
			Destructive: permission.BoolPtr(true),
		},
		permission.AllowTools("github__*"),
	)
	if err != nil {
		t.Fatalf("NewRulePolicy: %v", err)
	}

	ctx := context.Background()

	// 1. Force push denied by regex rule.
	v, _ := pol.Evaluate(ctx, runtime.ToolCall{
		Name:  "bash",
		Input: json.RawMessage(`{"command":"git push origin main --force"}`),
	}, runtime.ToolSpec{Name: "bash"})
	if v.Decision != runtime.PermissionDeny || v.Reason != "no force push" {
		t.Fatalf("expected force push deny, got %+v", v)
	}

	// 2. Allowed command prefix passes without ask.
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{
		Name:  "bash",
		Input: json.RawMessage(`{"command":"go test ./..."}`),
	}, runtime.ToolSpec{Name: "bash"})
	if v.Decision != runtime.PermissionAllow {
		t.Fatalf("expected go test allow, got %+v", v)
	}

	// 3. Unmatched command falls back to ModeSafe (Ask).
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{
		Name:  "bash",
		Input: json.RawMessage(`{"command":"rm -rf build"}`),
	}, runtime.ToolSpec{Name: "bash"})
	if v.Decision != runtime.PermissionAsk {
		t.Fatalf("expected fallback ask, got %+v", v)
	}

	// 4. Protected path denied, allowed path allowed.
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{
		Name:  "write",
		Input: json.RawMessage(`{"path":"secrets/prod.env"}`),
	}, runtime.ToolSpec{Name: "write"})
	if v.Decision != runtime.PermissionDeny {
		t.Fatalf("expected secrets path deny, got %+v", v)
	}
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{
		Name:  "write",
		Input: json.RawMessage(`{"path":"notes/daily.md"}`),
	}, runtime.ToolSpec{Name: "write"})
	if v.Decision != runtime.PermissionAllow {
		t.Fatalf("expected notes path allow, got %+v", v)
	}

	// 5. Destructive MCP tool denied; non-destructive allowed by glob rule.
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "github__delete_repo"}, runtime.ToolSpec{
		Name: "github__delete_repo",
		Meta: map[string]any{"mcp_server": "github", "destructiveHint": true},
	})
	if v.Decision != runtime.PermissionDeny {
		t.Fatalf("expected destructive github tool deny, got %+v", v)
	}
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "github__create_issue"}, runtime.ToolSpec{
		Name: "github__create_issue",
		Meta: map[string]any{"mcp_server": "github", "destructiveHint": false},
	})
	if v.Decision != runtime.PermissionAllow {
		t.Fatalf("expected non-destructive github tool allow, got %+v", v)
	}
}

func TestRulePolicyAllowPrefixDoesNotSwallowUnrelatedReadOnly(t *testing.T) {
	ctx := context.Background()
	cwd := t.TempDir()
	pol, err := permission.NewRulePolicy(
		permission.New(permission.ModeSafe),
		cwd,
		permission.Rule{Decision: runtime.PermissionAllow, Tools: []string{"bash"}, CommandPrefixes: []string{"go test"}},
		permission.Rule{Decision: runtime.PermissionDeny, Tools: []string{"bash"}, CommandPrefixes: []string{"git status"}},
	)
	if err != nil {
		t.Fatal(err)
	}

	v, _ := pol.Evaluate(ctx, runtime.ToolCall{
		Name:  "bash",
		Input: json.RawMessage(`{"command":"git status"}`),
	}, runtime.ToolSpec{Name: "bash"})
	if v.Decision != runtime.PermissionDeny {
		t.Fatalf("allow prefix 'go test' must not swallow unrelated 'git status', got %+v", v)
	}
}

func TestPermissionHelperFunctions(t *testing.T) {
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
	fc := env.DefaultHeadlessAgshConfig()
	eng, err := fc.BuildPolicy(cwd, "")
	if err != nil {
		t.Fatal(err)
	}
	pol := permission.NewAgshPolicy(eng, cwd)
	ctx := context.Background()

	// Normal workspace edit/write is allowed autonomously.
	v, _ := pol.Evaluate(ctx, runtime.ToolCall{Name: "edit", Input: json.RawMessage(`{"path":"main.go"}`)}, runtime.ToolSpec{Name: "edit"})
	if v.Decision != runtime.PermissionAllow {
		t.Fatalf("expected workspace edit allowed, got %+v", v)
	}

	// .git/config and .git/hooks writes are hard-denied for edit/write tools too!
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":".git/config"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Decision != runtime.PermissionDeny {
		t.Fatalf("expected .git/config write denied, got %+v", v)
	}
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "edit", Input: json.RawMessage(`{"path":".git/hooks/pre-commit"}`)}, runtime.ToolSpec{Name: "edit"})
	if v.Decision != runtime.PermissionDeny {
		t.Fatalf("expected .git/hooks edit denied, got %+v", v)
	}

	// Outside workspace writes are denied.
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":"/etc/hosts"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Decision != runtime.PermissionDeny {
		t.Fatalf("expected outside write denied, got %+v", v)
	}

	// Readonly FileConfig denies writes uniformly for edit/write.
	roEng, err := (agsh.FileConfig{Mode: "readonly", Path: agsh.PathFileConfig{Root: "."}}).BuildPolicy(cwd, "")
	if err != nil {
		t.Fatal(err)
	}
	roPol := permission.NewAgshPolicy(roEng, cwd)
	v, _ = roPol.Evaluate(ctx, runtime.ToolCall{Name: "write", Input: json.RawMessage(`{"path":"main.go"}`)}, runtime.ToolSpec{Name: "write"})
	if v.Decision != runtime.PermissionDeny {
		t.Fatalf("expected readonly agsh policy to deny write, got %+v", v)
	}

	// IsReadOnlyToolCallWithEngine honors custom command.classify entries on the live agsh engine.
	customCls := agsh.DefaultClassifier().Set("myinspect", agsh.CategoryReadOnly)
	customEng := agsh.NewEngine(agsh.PolicyConfig{Mode: agsh.ModeSafe, Classifier: customCls})
	if permission.IsReadOnlyToolCall("bash", json.RawMessage(`{"command":"myinspect --json"}`)) {
		t.Fatalf("default engine should not treat unknown myinspect as read-only")
	}
	if !permission.IsReadOnlyToolCallWithEngine(customEng, "bash", json.RawMessage(`{"command":"myinspect --json"}`)) {
		t.Fatalf("expected IsReadOnlyToolCallWithEngine to honor custom readonly classifier")
	}
}
