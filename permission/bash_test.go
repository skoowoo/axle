package permission_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

func TestAnalyzeBashCommandReadOnlyWhitelist(t *testing.T) {
	readOnlyCases := []string{
		"git log",
		"git log -n 10 --oneline",
		"git -C /repo log --stat",
		"git --no-pager diff HEAD~1",
		"git status -s",
		"git show HEAD",
		"git blame runtime/loop.go",
		"git branch",
		"git branch -a",
		"git branch --list 'feat/*'",
		"git branch --show-current",
		"git tag",
		"git tag -l 'v*'",
		"git remote -v",
		"git remote get-url origin",
		"git stash list",
		"git stash show",
		"git config --get user.name",
		"git config --list",
		"git rev-parse --is-inside-work-tree 2>/dev/null",
		"git log --oneline | head -n 20",
		"git log --oneline 2>&1 | grep feat | sort | uniq -c",
		"cd /tmp && git status && git diff --stat",
		"GIT_PAGER=cat git log -n 5",
		"LC_ALL=C sort README.md | head -n 5",
		"ls -la",
		"/usr/bin/git status",
		"pwd",
		"wc -l *.go",
		"find . -name '*.go' -maxdepth 2",
		"rg 'NewRulePolicy' permission/",
		"fd '*.go'",
		"go version",
		"go env GOPATH",
		"go doc fmt.Println",
		"docker ps -a",
		"docker logs my-container --tail 50",
		"kubectl get pods -n default",
		"node --version",
		"python3 --version",
		"env",
		"command -v go",
		"date +%Y-%m-%d",
		"date +%s",
		"hostname",
		"hostname -s",
		"file README.md",
		"[[ -f go.mod ]]",
		"[[ -f go.mod ]] && cat go.mod",
		"base64 README.md | head -n 1",
		"(git status; git log -n 1)",
	}

	for _, cmd := range readOnlyCases {
		got := permission.AnalyzeBashCommand(cmd)
		if !got.Valid || !got.ReadOnly {
			t.Errorf("expected read-only for %q, got valid=%v readOnly=%v reason=%q", cmd, got.Valid, got.ReadOnly, got.Reason)
		}
	}
}

func TestAnalyzeBashCommandBlocksMutationsAndBypasses(t *testing.T) {
	nonReadOnlyCases := []string{
		"",
		"   ",
		"git log 'unterminated",
		// Mutating git subcommands
		"git push origin main",
		"git commit -m 'msg'",
		"git checkout main",
		"git reset --hard HEAD",
		"git branch new-branch",
		"git branch -D old-branch",
		"git tag v1.0.0",
		"git tag -d v1.0.0",
		"git remote add origin https://example.com/repo.git",
		"git stash push",
		"git stash pop",
		"git config user.name evil",
		"git config --unset user.name",
		"git worktree add ../wt",
		// Dangerous git global/subcommand flags
		"git -c core.pager='sh -c id' log",
		"git --exec-path=/tmp/evil status",
		"git diff --output=/tmp/leak",
		"git diff --ext-diff",
		"git grep -Oevil pattern",
		"git grep -O sh pattern",
		"git grep --open-files-in-pager=sh pattern",
		"git show --textconv HEAD:README.md",
		"git cat-file --textconv HEAD:README.md",
		"git cat-file --filters HEAD:README.md",
		// Compound command bypass attempts
		"git log && rm -rf build",
		"git status; touch pwned",
		"git log || curl https://example.com",
		"git log | tee out.txt",
		"git log | sh",
		"git log | xargs rm",
		// Redirections
		"git log > out.txt",
		"git log >> out.txt",
		"echo hi > /tmp/a",
		"git status &> /tmp/all.log",
		"git status >&out.txt",
		"cat <> file.txt",
		// Command & process substitution
		"echo $(whoami)",
		"git log $(rm -rf /tmp/x)",
		"git log `id`",
		`echo "$(id)"`,
		"diff <(git log) <(cat a)",
		"cat <<< $(id)",
		// Dynamic command names / variable expansion
		"$CMD log",
		"git $SUBCMD",
		"git log $FLAGS",
		// Dangerous environment variables
		"LD_PRELOAD=/tmp/evil.so ls",
		"DYLD_INSERT_LIBRARIES=/tmp/evil.dylib ls",
		"GIT_PAGER='sh -c evil' git log",
		"GIT_EXTERNAL_DIFF=/tmp/evil.sh git diff",
		"PATH=/tmp/evil:$PATH ls",
		// Untrusted relative/temp binary paths
		"./git log",
		"/tmp/git status",
		"../bin/ls",
		// Dangerous flags on otherwise read-only commands
		"find . -name '*.go' -exec rm {} \\;",
		"find . -delete",
		"sort -o out.txt in.txt",
		"sort --compress-program=sh in.txt",
		"uniq in.txt out.txt",
		"base64 -o out.b64 in.txt",
		"tree -o out.txt",
		"rg --pre sh foo .",
		"fd -x rm {}",
		"tail -f app.log",
		"tail -fn5 app.log",
		"tail -Fn5 app.log",
		"date -s '2026-01-01'",
		"date -s20260101",
		"date -us '2026-01-01'",
		"date 01010000",
		"hostname evil",
		"hostname -F /etc/hostname",
		"file -C -m spark",
		"file --compile",
		"python3 -v",
		"psql -v",
		"cargo -v",
		"gh -v",
		"env rm -rf /tmp/x",
		"printf -v X hello",
		"go env -w GOPROXY=direct",
		"go test ./...",
		"go build ./...",
		"docker logs -f c1",
		"kubectl get pods -w",
		"python3 -c 'print(1)'",
		"sed -i 's/a/b/' file.txt",
		"awk '{system(\"id\")}' file.txt",
		// Background & control structures
		"git log &",
		"for f in *; do cat $f; done",
		"if git status; then echo ok; fi",
		"FOO=bar",
	}

	for _, cmd := range nonReadOnlyCases {
		got := permission.AnalyzeBashCommand(cmd)
		if got.ReadOnly {
			t.Errorf("expected non-read-only for %q, but was classified ReadOnly", cmd)
		}
	}
}

func TestModeSafeAndReadOnlyUseBashAST(t *testing.T) {
	ctx := context.Background()
	safe := permission.New(permission.ModeSafe)
	ro := permission.New(permission.ModeReadOnly)
	spec := runtime.ToolSpec{Name: "bash"}

	// Read-only bash allowed in both safe and readonly modes.
	roCall := runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"git log -n 5 --oneline | head -n 3"}`)}
	if v, _ := safe.Evaluate(ctx, roCall, spec); v.Decision != runtime.PermissionAllow {
		t.Fatalf("ModeSafe should allow read-only bash, got %+v", v)
	}
	if v, _ := ro.Evaluate(ctx, roCall, spec); v.Decision != runtime.PermissionAllow {
		t.Fatalf("ModeReadOnly should allow read-only bash, got %+v", v)
	}

	// Mutating or compound bash asks in safe, denies in readonly.
	mutCall := runtime.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":"git log && go test ./..."}`)}
	if v, _ := safe.Evaluate(ctx, mutCall, spec); v.Decision != runtime.PermissionAsk {
		t.Fatalf("ModeSafe should ask for mutating compound bash, got %+v", v)
	}
	if v, _ := ro.Evaluate(ctx, mutCall, spec); v.Decision != runtime.PermissionDeny {
		t.Fatalf("ModeReadOnly should deny mutating compound bash, got %+v", v)
	}
}

func TestRulePolicyCommandPrefixCannotBeBypassed(t *testing.T) {
	ctx := context.Background()
	pol, err := permission.NewRulePolicy(permission.New(permission.ModeSafe), t.TempDir(),
		permission.Rule{
			Decision:        runtime.PermissionDeny,
			Reason:          "no rm",
			Tools:           []string{"bash"},
			CommandPrefixes: []string{"rm"},
		},
		permission.Rule{
			Decision:        runtime.PermissionAllow,
			Tools:           []string{"bash"},
			CommandPrefixes: []string{"go test"},
		},
	)
	if err != nil {
		t.Fatalf("NewRulePolicy: %v", err)
	}
	spec := runtime.ToolSpec{Name: "bash"}

	// Allowed prefix alone and chained with a read-only command passes.
	for _, cmd := range []string{"go test ./...", "cd sub && go test ./permission"} {
		v, _ := pol.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: mustBashInput(cmd)}, spec)
		if v.Decision != runtime.PermissionAllow {
			t.Fatalf("expected Allow for %q, got %+v", cmd, v)
		}
	}

	// Prefix + another mutating command must NOT match the Allow rule.
	v, _ := pol.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: mustBashInput("go test ./... && git push")}, spec)
	if v.Decision != runtime.PermissionAsk {
		t.Fatalf("expected Ask for bypassed allow prefix, got %+v", v)
	}

	// Prefix + write redirection must NOT match the Allow rule.
	v, _ = pol.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: mustBashInput("go test ./... > /tmp/out")}, spec)
	if v.Decision != runtime.PermissionAsk {
		t.Fatalf("expected Ask for redirected allow prefix, got %+v", v)
	}

	// Deny rule catches rm even inside compound commands, nested command substitutions, or control flow.
	for _, cmd := range []string{
		"git status && rm -rf build",
		"echo $(rm -rf /tmp/x)",
		"echo $(echo $(rm -rf /tmp/x))",
		"if true; then rm -rf /tmp/x; fi",
	} {
		v, _ := pol.Evaluate(ctx, runtime.ToolCall{Name: "bash", Input: mustBashInput(cmd)}, spec)
		if v.Decision != runtime.PermissionDeny || v.Reason != "no rm" {
			t.Fatalf("expected Deny for %q, got %+v", cmd, v)
		}
	}
}

func TestBashApprovalScope(t *testing.T) {
	cases := []struct {
		cmd       string
		wantKey   string
		wantLabel string
		wantOK    bool
	}{
		{"go test ./...", "bash:go test", "go test", true},
		{"cd pkg && go test ./...", "bash:go test", "go test", true},
		{"git -C repo commit -m 'hi'", "bash:git commit", "git commit", true},
		{"npm run build", "bash:npm run build", "npm run build", true},
		{"make build", "bash:make build", "make build", true},
		{"gofmt -w .", "bash:gofmt", "gofmt", true},
		// Read-only commands do not need approval scope.
		{"git log -n 5", "", "", false},
		// Multiple distinct mutating commands cannot be generalized.
		{"go test ./... && git push", "", "", false},
		// Redirections / substitutions cannot be generalized.
		{"go test ./... > out.txt", "", "", false},
		{"go test $(echo .)", "", "", false},
		// High-risk executors/destructive commands/unlisted commands must remain one-shot.
		{"rm -rf build", "", "", false},
		{"mv a b", "", "", false},
		{"cp a b", "", "", false},
		{"tee out.txt", "", "", false},
		{"sed -i 's/a/b/' file.txt", "", "", false},
		{"python3 script.py", "", "", false},
		{"node script.js", "", "", false},
		{"git config user.name x", "", "", false},
		{"git remote set-url origin evil", "", "", false},
		{"git push origin main", "", "", false},
		{"git reset --hard HEAD", "", "", false},
		{"git branch -D feat", "", "", false},
		{"git tag -d v1", "", "", false},
		{"sudo make install", "", "", false},
		{"sh -c 'echo hi'", "", "", false},
		{"curl https://example.com", "", "", false},
	}

	for _, tc := range cases {
		key, label, ok := permission.BashApprovalScope(tc.cmd)
		if ok != tc.wantOK || key != tc.wantKey || label != tc.wantLabel {
			t.Errorf("BashApprovalScope(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.cmd, key, label, ok, tc.wantKey, tc.wantLabel, tc.wantOK)
		}
	}
}

func mustBashInput(cmd string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"command": cmd})
	return b
}
