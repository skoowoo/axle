package policy

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDestructiveGitClassificationAndScope(t *testing.T) {
	destructive := [][]string{
		{"git", "reset", "--hard", "HEAD"},
		{"git", "clean", "-fd"},
		{"git", "push", "--force", "origin", "main"},
		{"git", "push", "-f"},
		{"git", "push", "-uf", "origin", "main"},
		{"git", "push", "--mirror", "origin"},
		{"git", "push", "--prune", "origin"},
		{"git", "push", "origin", "+main"},
		{"git", "push", "+main"},
		{"git", "push", "origin", ":old-branch"},
		{"git", "rm", "main.go"},
		{"git", "rebase", "--exec", "rm -rf /", "HEAD~2"},
		{"git", "rebase", "-x", "echo hi", "HEAD~2"},
		{"git", "rebase", "-i", "HEAD~2"},
		{"git", "branch", "-D", "feature"},
		{"git", "branch", "--delete", "--force", "feature"},
		{"git", "branch", "-df", "feature"},
		{"git", "tag", "-d", "v1.0.0"},
		{"git", "tag", "--delete", "v1.0.0"},
		{"git", "stash", "drop"},
		{"git", "stash", "clear"},
		{"git", "restore", "."},
		{"git", "restore", "main.go"},
		{"git", "restore", "--worktree", "--staged", "main.go"},
		{"git", "reflog", "expire", "--all"},
		{"git", "filter-branch", "--tree-filter", "true"},
		{"git", "switch", "-f", "main"},
		{"git", "switch", "--discard-changes", "main"},
		{"git", "checkout", "-f", "main"},
		{"git", "checkout", "--force", "main"},
		{"git", "checkout", "--", "main.go"},
		{"git", "checkout", "."},
	}
	for _, argv := range destructive {
		cat, reason := ClassifyCommand(argv)
		if cat != CategoryDestructive {
			t.Errorf("%v: expected CategoryDestructive, got %s (%s)", argv, cat, reason)
		}
		if scope := ApprovalScope(argv); scope != "" {
			t.Errorf("%v: expected empty ApprovalScope for destructive command, got %q", argv, scope)
		}
	}

	nonDestructive := []struct {
		argv  []string
		cat   CommandCategory
		scope string
	}{
		{[]string{"git", "status"}, CategoryReadOnly, ""},
		{[]string{"git", "add", "-A"}, CategoryMutating, "git add"},
		{[]string{"git", "commit", "-m", "hello"}, CategoryMutating, "git commit"},
		{[]string{"git", "commit", "--amend", "-m", "rewrite"}, CategoryMutating, ""},
		{[]string{"git", "checkout", "main"}, CategoryMutating, ""},
		{[]string{"git", "restore", "--staged", "main.go"}, CategoryMutating, "git restore"},
		{[]string{"git", "branch", "-d", "merged"}, CategoryMutating, ""},
		{[]string{"git", "push", "origin", "main"}, CategoryMutating, ""},
		{[]string{"gofmt", "-l", "."}, CategoryReadOnly, "gofmt"},
		{[]string{"gofmt", "-d", "main.go"}, CategoryReadOnly, "gofmt"},
		{[]string{"gofmt", "-w", "main.go"}, CategoryUnknown, "gofmt"},
		{[]string{"cd", "/tmp"}, CategoryReadOnly, ""},
		{[]string{"env"}, CategoryReadOnly, ""},
		{[]string{"env", "rm", "-rf", "/"}, CategoryExecWrapper, ""},
		{[]string{"command", "-v", "git"}, CategoryReadOnly, ""},
		{[]string{"command", "rm", "-rf", "/"}, CategoryExecWrapper, ""},
		{[]string{"sysctl", "kern.ostype"}, CategoryReadOnly, ""},
		{[]string{"sysctl", "-w", "kern.foo=1"}, CategoryUnknown, ""},
		{[]string{"sysctl", "-p", "/etc/sysctl.conf"}, CategoryUnknown, ""},
	}
	for _, tc := range nonDestructive {
		cat, _ := ClassifyCommand(tc.argv)
		if cat != tc.cat {
			t.Errorf("%v: expected %s, got %s", tc.argv, tc.cat, cat)
		}
		if scope := ApprovalScope(tc.argv); scope != tc.scope {
			t.Errorf("%v: expected scope %q, got %q", tc.argv, tc.scope, scope)
		}
	}
}

func TestExplainRedirectDecisionJSONAndFormat(t *testing.T) {
	eng := NewEngine(Config{Mode: ModeSafe})

	readExp := Explain(eng, "cat < input.txt", "/repo")
	b, err := json.Marshal(readExp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"decision":{"action":""}`) {
		t.Fatalf("read redirect should omit empty decision in JSON: %s", b)
	}

	writeExp := Explain(eng, "echo hi > out.txt", "/repo")
	if len(writeExp.Redirects) != 1 || writeExp.Redirects[0].Decision == nil || writeExp.Redirects[0].Decision.Action != Ask {
		t.Fatalf("expected write redirect Ask decision, got %+v", writeExp.Redirects)
	}
	formatted := FormatExplanation(writeExp)
	if !strings.Contains(formatted, "redir[0]: ask") {
		t.Fatalf("FormatExplanation should include redirect decision:\n%s", formatted)
	}
}
