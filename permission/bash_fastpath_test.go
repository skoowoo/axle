package permission

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestFastPathMatchesFullAST(t *testing.T) {
	samples := []string{
		"git log",
		"git log -n 10 --oneline",
		"git log --format=oneline -n 20",
		"git -C /repo diff --stat",
		"git status -s",
		"git branch -a",
		"git branch -D feat",
		"git tag v1.0.0",
		"git grep -Oevil foo",
		"git show --textconv HEAD:a",
		"go test ./...",
		"go env GOPATH",
		"go env -w GOPROXY=direct",
		"ls -la *.go",
		"ls ~/docs",
		"date +%Y-%m-%d",
		"date +%s",
		"date -s20260101",
		"hostname",
		"hostname evil",
		"file README.md",
		"file -C -m spark",
		"tail -n 20 app.log",
		"tail -fn5 app.log",
		"python3 --version",
		"python3 -v",
		"rm -rf build",
		"FOO=1 git log",
		"export FOO=1",
		"declare -p",
		"time git status",
		"if true; then echo ok; fi",
		"git log | head",
		"git log && rm -rf build",
		"git log > out.txt",
		"echo 'hello world'",
		`echo "hello world"`,
		"echo $(whoami)",
		"echo $HOME",
		"[[ -f go.mod ]]",
		"cat foo\\ bar",
		"ls # comment",
		"git log\nrm -rf /",
		"  git   log\t-n\t5  ",
		"echo 中文",
		"echo 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17",
	}

	for _, cmd := range samples {
		got := AnalyzeBashCommand(cmd)
		want := analyzeBashCommandAST(strings.TrimSpace(cmd))
		if !reflect.DeepEqual(got, want) {
			t.Errorf("AnalyzeBashCommand(%q) mismatch vs full AST:\n got: %+v\nwant: %+v", cmd, got, want)
		}
		ro, reason := analyzeBashReadOnlyFast(cmd)
		if ro != want.ReadOnly || reason != want.Reason {
			t.Errorf("analyzeBashReadOnlyFast(%q) = (%v, %q), want (%v, %q)", cmd, ro, reason, want.ReadOnly, want.Reason)
		}
	}
}

func TestExtractBashCommandDuplicateKeysAndEscapes(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{`{"command":"git log -n 5"}`, "git log -n 5"},
		{`{"timeout_seconds":30,"command":"go test ./..."}`, "go test ./..."},
		{`{"command":"git log -n 5","timeout_seconds":30}`, "git log -n 5"},
		// Escaped quotes must fall back to encoding/json accurately.
		{`{"command":"git commit -m \"hello\""}`, `git commit -m "hello"`},
		// Duplicate JSON key: encoding/json uses last-key-wins; fast scanner must match it.
		{`{"command":"git status","command":"rm -rf /"}`, "rm -rf /"},
		// Unicode escape
		{`{"command":"echo \u0068i"}`, "echo hi"},
		// Missing key
		{`{"timeout_seconds":10}`, ""},
		// Invalid trailing garbage
		{`{"command":"git status"} garbage`, ""},
	}

	for _, tc := range cases {
		got := ExtractBashCommand(json.RawMessage(tc.raw))
		if got != tc.want {
			t.Errorf("ExtractBashCommand(%s) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
