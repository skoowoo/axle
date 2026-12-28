package policy

import "testing"

func BenchmarkClassifyCommandReadOnly(b *testing.B) {
	cls := DefaultClassifier()
	argv := []string{"git", "log", "-n", "10", "--oneline"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cat, _ := cls.Classify(argv)
		if cat != CategoryReadOnly {
			b.Fatal("unexpected")
		}
	}
}

func BenchmarkInspectFastPath(b *testing.B) {
	cls := DefaultClassifier()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ins := Inspect(cls, "git log -n 10 --oneline")
		if !ins.FastPath || len(ins.Commands) != 1 {
			b.Fatal("unexpected")
		}
	}
}

func BenchmarkInspectFullAST(b *testing.B) {
	cls := DefaultClassifier()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ins := Inspect(cls, "git status --short | head -n 20")
		if len(ins.Commands) != 2 {
			b.Fatal("unexpected")
		}
	}
}
