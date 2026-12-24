package permission_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

func BenchmarkAnalyzeBashCommand(b *testing.B) {
	cases := []struct {
		name string
		cmd  string
	}{
		{"simple_git_log", "git log -n 10 --oneline"},
		{"simple_git_flag_eq", "git log --format=oneline -n 20"},
		{"simple_go_test", "go test ./permission ./tui"},
		{"pipeline", "git log --oneline 2>&1 | grep feat | sort | uniq -c"},
		{"compound_cd", "cd /tmp/repo && git status -s && git diff --stat"},
		{"quoted_complex", `GIT_PAGER=cat git -C "/tmp/my repo" log --grep="fix bug" -n 5 2>/dev/null`},
		{"nested_subst_unsafe", `echo $(echo $(rm -rf /tmp/x))`},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = permission.AnalyzeBashCommand(tc.cmd)
			}
		})
	}
}

func BenchmarkModeSafeEvaluate(b *testing.B) {
	ctx := context.Background()
	pol := permission.New(permission.ModeSafe)
	spec := runtime.ToolSpec{Name: "bash"}
	cases := []struct {
		name  string
		input json.RawMessage
	}{
		{"git_log", json.RawMessage(`{"command":"git log -n 10 --oneline"}`)},
		{"pipeline", json.RawMessage(`{"command":"git log --oneline | head -n 20"}`)},
		{"go_test", json.RawMessage(`{"command":"go test ./..."}`)},
	}
	for _, tc := range cases {
		call := runtime.ToolCall{Name: "bash", Input: tc.input}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = pol.Evaluate(ctx, call, spec)
			}
		})
	}
}

func BenchmarkRulePolicyEvaluate(b *testing.B) {
	ctx := context.Background()
	pol, err := permission.NewRulePolicy(permission.New(permission.ModeSafe), b.TempDir(),
		permission.Rule{Decision: runtime.PermissionDeny, Tools: []string{"bash"}, CommandPrefixes: []string{"rm", "sudo", "dd"}},
		permission.Rule{Decision: runtime.PermissionDeny, Tools: []string{"bash"}, CommandRegex: `git\s+push\s+.*(--force|-f)`},
		permission.Rule{Decision: runtime.PermissionAllow, Tools: []string{"bash"}, CommandPrefixes: []string{"go test", "go build", "npm run test"}},
		permission.Rule{Decision: runtime.PermissionAllow, Tools: []string{"bash"}, CommandPrefixes: []string{"cargo test", "make build"}},
	)
	if err != nil {
		b.Fatal(err)
	}
	spec := runtime.ToolSpec{Name: "bash"}
	cases := []struct {
		name  string
		input json.RawMessage
	}{
		{"allow_go_test", json.RawMessage(`{"command":"go test ./..."}`)},
		{"fallback_git_log", json.RawMessage(`{"command":"git log -n 5 --oneline"}`)},
		{"deny_nested_rm", json.RawMessage(`{"command":"echo $(echo $(rm -rf /tmp/x))"}`)},
	}
	for _, tc := range cases {
		call := runtime.ToolCall{Name: "bash", Input: tc.input}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = pol.Evaluate(ctx, call, spec)
			}
		})
	}
}

func BenchmarkBashApprovalScopeFromInput(b *testing.B) {
	cases := []struct {
		name  string
		input json.RawMessage
	}{
		{"go_test", json.RawMessage(`{"command":"go test ./..."}`)},
		{"git_commit", json.RawMessage(`{"command":"git -C repo commit -m 'fix bug'"}`)},
		{"cd_and_test", json.RawMessage(`{"command":"cd pkg && go test ./..."}`)},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _, _ = permission.BashApprovalScopeFromInput(tc.input)
			}
		})
	}
}
