package permission_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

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
