package runtime

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle/agsh/builtin"
	"github.com/skoowoo/axle/agsh/output"
	"github.com/skoowoo/axle/agsh/policy"
	"github.com/skoowoo/axle/agsh/sandbox"
)

func TestShellEnvironmentInfoAndToolDescription(t *testing.T) {
	ws := t.TempDir()
	reg := builtin.NewRegistry()
	reg.Register("ztool", func(context.Context, builtin.IO, []string) (uint8, error) { return 0, nil })
	reg.Register("atool", func(context.Context, builtin.IO, []string) (uint8, error) { return 0, nil })

	pg := policy.NewPathGuard(policy.PathGuardConfig{
		Root:        ws,
		DeniedPaths: policy.DefaultSensitivePaths(),
	})
	eng := policy.NewEngine(policy.Config{
		Mode:      policy.ModeAsk,
		PathGuard: pg,
	})

	sh, err := New(Config{
		Dir:      ws,
		Policy:   eng,
		Builtins: reg,
		Env: EnvConfig{
			NonInteractive: true,
			DenySensitive:  true,
		},
		Sandbox: SandboxConfig{
			Backend: sandbox.Auto(),
			Network: sandbox.NetworkLocalhost,
		},
		Output: output.BudgetConfig{
			MaxBytes:    32 * 1024,
			ArtifactDir: ws,
		},
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	info := sh.EnvironmentInfo()
	if info.Shell != "agsh" || !info.Stateful || !info.ScrubSensitiveEnv {
		t.Fatalf("unexpected EnvironmentInfo: %+v", info)
	}
	if info.Network != "localhost" || !info.ArtifactSpill {
		t.Fatalf("unexpected sandbox/output fields: %+v", info)
	}
	if len(info.Builtins) != 2 || info.Builtins[0] != "atool" || info.Builtins[1] != "ztool" {
		t.Fatalf("expected sorted builtins [atool ztool], got %v", info.Builtins)
	}

	text := info.FormatToolDescription()
	for _, want := range []string{
		"agsh",
		"POSIX/Bash subset",
		"virtual job ID",
		"32 KiB/stream",
		"overflow spills to readable file",
		"timeout 2m",
		"builtins=atool,ztool",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("FormatToolDescription missing %q:\n%s", want, text)
		}
	}
}

func TestShellConcurrentReadOnlyExecutionAndWriteBarrier(t *testing.T) {
	ws := t.TempDir()
	var active atomic.Int32
	var maxActive atomic.Int32
	barrier := make(chan struct{})
	var arrived atomic.Int32

	reg := builtin.NewRegistry()
	reg.Register("roprobe", func(_ context.Context, io builtin.IO, args []string) (uint8, error) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		if arrived.Add(1) == 3 {
			close(barrier)
		}
		select {
		case <-barrier:
		case <-time.After(2 * time.Second):
		}
		fmt.Fprintf(io.Stdout, "id=%s val=%s\n", args[0], io.Getenv("SHARED_VAR"))
		active.Add(-1)
		return 0, nil
	})

	cls := policy.DefaultClassifier().Set("roprobe", policy.CategoryReadOnly)
	eng := policy.NewEngine(policy.Config{
		Mode:       policy.ModeBypass,
		Classifier: cls,
		PathGuard:  policy.NewPathGuard(policy.PathGuardConfig{Root: ws}),
	})

	sh, err := New(Config{
		Dir:      ws,
		Policy:   eng,
		Builtins: reg,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	// Mutate shell state first so concurrent read-only snapshots inherit it.
	rInit := sh.Run(context.Background(), "export SHARED_VAR=hello-concurrent")
	if rInit.ExitCode != 0 {
		t.Fatalf("init export failed: %+v", rInit)
	}

	if !sh.IsReadOnlyScript("roprobe 1") {
		t.Fatalf("expected roprobe 1 to be read-only")
	}

	var wg sync.WaitGroup
	results := make([]Result, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = sh.Run(context.Background(), fmt.Sprintf("roprobe %d", idx))
		}(i)
	}
	wg.Wait()

	if maxActive.Load() < 3 {
		t.Fatalf("expected all 3 read-only calls to overlap concurrently, maxActive=%d", maxActive.Load())
	}
	for i, res := range results {
		want := fmt.Sprintf("id=%d val=hello-concurrent\n", i)
		if res.ExitCode != 0 || res.Stdout.Text != want {
			t.Fatalf("result[%d] mismatch: got exit=%d stdout=%q want=%q", i, res.ExitCode, res.Stdout.Text, want)
		}
	}
}
