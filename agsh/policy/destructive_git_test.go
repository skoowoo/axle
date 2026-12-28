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
		{"rm", "-rf", "build"},
		{"rm", "-r", "build"},
		{"rm", "-R", "build"},
		{"rm", "--recursive", "build"},
		{"rm", "-fr", "build"},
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
		{[]string{"rm", "tmp.txt"}, CategoryMutating, ""},
		{[]string{"rm", "-f", "tmp.txt"}, CategoryMutating, ""},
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

func TestInspectRedirectsAndPathGuard(t *testing.T) {
	readIns := Inspect(DefaultClassifier(), "cat < input.txt")
	b, err := json.Marshal(readIns)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"input.txt"`) {
		t.Fatalf("expected input.txt redirect in JSON: %s", b)
	}

	writeIns := Inspect(DefaultClassifier(), "echo hi > out.txt")
	if len(writeIns.Redirects) != 1 || !writeIns.Redirects[0].Write || writeIns.Redirects[0].Target != "out.txt" {
		t.Fatalf("expected write redirect out.txt, got %+v", writeIns.Redirects)
	}
	formatted := FormatInspection(writeIns)
	if !strings.Contains(formatted, "redir[0]: > out.txt (write)") {
		t.Fatalf("FormatInspection missing write redirect:\n%s", formatted)
	}

	// Relative paths must resolve against cwd under PathGuard.
	pg := NewPathGuard(PathGuardConfig{
		Root: "/repo",
		Rules: []PathRule{
			{Deny: true, Op: FileWrite, Path: ".git/config"},
			{Deny: false, Op: FileWrite, Path: "."},
		},
	})
	if chk := pg.Check(FileRequest{Path: "out.txt", Op: FileWrite, Cwd: "/repo"}); !chk.Allowed {
		t.Fatalf("expected relative in-workspace write allowed, got %+v", chk)
	}
	if chk := pg.Check(FileRequest{Path: "out.txt", Op: FileWrite, Cwd: "sub"}); !chk.Allowed {
		t.Fatalf("expected relative cwd 'sub' in-workspace write allowed, got %+v", chk)
	}
	if chk := pg.Check(FileRequest{Path: ".git/config", Op: FileWrite, Cwd: "/repo"}); chk.Allowed || !strings.Contains(chk.Rule, ".git/config") {
		t.Fatalf("expected relative .git/config write denied by rule, got %+v", chk)
	}
	if chk := pg.Check(FileRequest{Path: "/etc/hosts", Op: FileWrite, Cwd: "/repo"}); chk.Allowed {
		t.Fatalf("expected outside workspace write denied, got %+v", chk)
	}
}

func TestIsCatastrophicRM(t *testing.T) {
	catastrophic := [][]string{
		{"rm", "-rf", "/"},
		{"rm", "-r", "-f", "/"},
		{"rm", "--recursive", "--force", "/"},
		{"rm", "-r", "--", "/"},
		{"rm", "-rf", "/*"},
		{"rm", "-rf", "~"},
		{"rm", "-rf", "~/"},
		{"rm", "-rf", "~/*"},
		{"rm", "-rf", "."},
		{"rm", "-rf", "./"},
		{"rm", "-Rf", ".."},
		{"rm", "-rf", "../other"},
		{"rm", "-rf", "*"},
		{"rm", "-rf", "./*"},
		{"rm", "-rf", "/etc"},
		{"rm", "-rf", "/Users"},
	}
	for _, argv := range catastrophic {
		if !IsCatastrophicRM(argv) {
			t.Errorf("expected IsCatastrophicRM(%v) = true", argv)
		}
	}

	nonCatastrophic := [][]string{
		{"rm", "tmp.txt"},
		{"rm", "-f", "/"},
		{"rm", "-rf", "build"},
		{"rm", "-rf", "./build"},
		{"rm", "-rf", "/tmp/my-build"},
		{"rm", "--", "-rf"},
	}
	for _, argv := range nonCatastrophic {
		if IsCatastrophicRM(argv) {
			t.Errorf("expected IsCatastrophicRM(%v) = false", argv)
		}
	}
}

func TestDockerCommandClassification(t *testing.T) {
	readOnly := [][]string{
		{"docker", "--version"},
		{"docker", "version"},
		{"docker", "ps", "-a"},
		{"docker", "inspect", "-f", "{{.Id}}", "web"},
		{"docker", "images"},
		{"docker", "logs", "--follow=false", "web"},
		{"docker", "system", "df", "-v"},
		{"docker", "--context", "default", "system", "df"},
		{"docker", "buildx", "du", "--verbose"},
		{"docker", "builder", "du"},
		{"docker", "volume", "ls"},
		{"docker", "volume", "inspect", "hylo-data"},
		{"docker", "image", "ls"},
		{"docker", "container", "ls"},
		{"docker", "network", "ls"},
		{"docker", "context", "show"},
		{"docker", "compose", "-f", "compose.yml", "ps"},
		{"docker", "compose", "logs", "--tail", "50"},
	}
	for _, argv := range readOnly {
		cat, reason := ClassifyCommand(argv)
		if cat != CategoryReadOnly {
			t.Errorf("%v: expected CategoryReadOnly, got %s (%s)", argv, cat, reason)
		}
	}

	destructive := [][]string{
		{"docker", "system", "prune", "-a", "--volumes", "-f"},
		{"docker", "-H", "unix:///var/run/docker.sock", "system", "prune", "-f"},
		{"docker", "volume", "prune", "-a", "-f"},
		{"docker", "volume", "rm", "hylo-data"},
		{"docker", "image", "prune", "-af"},
		{"docker", "image", "rm", "alpine"},
		{"docker", "container", "prune", "-f"},
		{"docker", "container", "rm", "-f", "web"},
		{"docker", "network", "prune", "-f"},
		{"docker", "builder", "prune", "-af"},
		{"docker", "buildx", "prune", "-af"},
		{"docker", "rm", "-f", "web"},
		{"docker", "rmi", "alpine"},
		{"docker", "kill", "web"},
		{"docker", "compose", "rm", "-f"},
		{"docker", "compose", "down", "-v"},
		{"docker", "compose", "down", "--volumes"},
		{"docker", "compose", "down", "--rmi", "all"},
		{"docker", "swarm", "leave", "--force"},
	}
	for _, argv := range destructive {
		cat, reason := ClassifyCommand(argv)
		if cat != CategoryDestructive {
			t.Errorf("%v: expected CategoryDestructive, got %s (%s)", argv, cat, reason)
		}
		if scope := ApprovalScope(argv); scope != "" {
			t.Errorf("%v: expected empty ApprovalScope for destructive docker command, got %q", argv, scope)
		}
	}

	nonDestructiveMutating := [][]string{
		{"docker", "logs", "-f", "web"},
		{"docker", "logs", "-ft", "web"},
		{"docker", "logs", "--follow=true", "web"},
		{"docker", "compose", "logs", "-f"},
		{"docker", "compose", "logs", "-tf"},
		{"docker", "compose", "down"},
		{"docker", "run", "--rm", "alpine", "ls"},
		{"docker", "exec", "web", "ps"},
		{"docker", "pull", "alpine"},
	}
	for _, argv := range nonDestructiveMutating {
		cat, reason := ClassifyCommand(argv)
		if cat != CategoryMutating {
			t.Errorf("%v: expected CategoryMutating, got %s (%s)", argv, cat, reason)
		}
	}
}
