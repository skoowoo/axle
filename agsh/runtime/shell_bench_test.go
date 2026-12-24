package runtime

import (
	"context"
	"testing"

	"github.com/skoowoo/agsh/builtin"
	"github.com/skoowoo/agsh/policy"
)

func BenchmarkShellRunBuiltinEcho(b *testing.B) {
	ws := b.TempDir()
	pg := policy.NewPathGuard(policy.PathGuardConfig{Root: ws})
	sh, err := New(Config{
		Dir:       ws,
		PathGuard: pg,
		Policy:    policy.NewEngine(policy.Config{Mode: policy.ModeReadOnly, PathGuard: pg}),
	})
	if err != nil {
		b.Fatal(err)
	}
	defer sh.Close()

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := sh.Run(ctx, `echo hello-world`)
		if res.ExitCode != 0 {
			b.Fatalf("unexpected exit %d", res.ExitCode)
		}
	}
}

func BenchmarkShellRunRegisteredGoBuiltin(b *testing.B) {
	ws := b.TempDir()
	reg := builtin.NewRegistry()
	reg.Register("noop", func(_ context.Context, io builtin.IO, _ []string) (uint8, error) {
		_, _ = io.Stdout.Write([]byte("ok\n"))
		return 0, nil
	})
	sh, err := New(Config{
		Dir:      ws,
		Builtins: reg,
		Policy:   policy.NewEngine(policy.Config{Mode: policy.ModeBypass}),
	})
	if err != nil {
		b.Fatal(err)
	}
	defer sh.Close()

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := sh.Run(ctx, `noop`)
		if res.ExitCode != 0 {
			b.Fatalf("unexpected exit %d", res.ExitCode)
		}
	}
}
