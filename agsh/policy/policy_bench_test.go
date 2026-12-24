package policy

import "testing"

func BenchmarkEvalCommandReadOnly(b *testing.B) {
	eng := NewEngine(Config{Mode: ModeSafe})
	req := CommandRequest{Argv: []string{"git", "log", "-n", "10", "--oneline"}, Cwd: "/tmp"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d := eng.EvalCommand(req)
		if d.Action != Allow {
			b.Fatal("unexpected")
		}
	}
}

func BenchmarkEvalCommandWithRules(b *testing.B) {
	eng := NewEngine(Config{
		Mode: ModeSafe,
		Rules: []Rule{
			{Action: Deny, Prefix: "git push"},
			{Action: Deny, Prefix: "rm -rf"},
			{Action: Allow, Prefix: "go test"},
			{Action: Allow, Prefix: "go vet"},
		},
	})
	req := CommandRequest{Argv: []string{"go", "test", "-count=1", "./..."}, Cwd: "/tmp"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d := eng.EvalCommand(req)
		if d.Action != Allow {
			b.Fatal("unexpected")
		}
	}
}

func BenchmarkExplainFastPath(b *testing.B) {
	eng := NewEngine(Config{Mode: ModeSafe})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		exp := Explain(eng, "git log -n 10 --oneline", "/tmp")
		if !exp.FastPath || exp.Overall != Allow {
			b.Fatal("unexpected")
		}
	}
}

func BenchmarkExplainFullAST(b *testing.B) {
	eng := NewEngine(Config{Mode: ModeSafe})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		exp := Explain(eng, "git status --short | head -n 20", "/tmp")
		if exp.Overall != Allow {
			b.Fatal("unexpected")
		}
	}
}
