// Command agsh is an agent-native POSIX/Bash shell with runtime policy
// enforcement, OS-level sandboxing, workspace path guards, output budgeting,
// and JSONL auditing.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/skoowoo/agsh/audit"
	"github.com/skoowoo/agsh/output"
	"github.com/skoowoo/agsh/policy"
	"github.com/skoowoo/agsh/runtime"
	"github.com/skoowoo/agsh/sandbox"
)

const version = "0.2.0-m2"

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type cliOptions struct {
	mode               string
	root               string
	dir                string
	restrictReads      bool
	timeout            time.Duration
	maxBytes           int
	artifactDir        string
	auditLog           string
	noSanitize         bool
	noSpill            bool
	jsonOut            bool
	sandboxName        string
	netMode            string
	writablePaths      stringList
	scrubEnv           bool
	passEnv            stringList
	noProtectGitHooks  bool
	allowRules         stringList
	denyRules          stringList
	askRules           stringList
}

func main() {
	// Linux Landlock self-exec trampoline (instant no-op on normal invocations / non-Linux).
	sandbox.MaybeRunTrampoline()
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-V":
			fmt.Fprintf(stdout, "agsh %s\n", version)
			return 0
		case "explain":
			return runExplain(args[1:], stdout, stderr)
		case "doctor":
			return runDoctor(args[1:], stdout, stderr)
		case "help", "-h", "--help":
			printUsage(stdout)
			return 0
		}
	}

	return runExec(args, stdin, stdout, stderr)
}

func bindCommonFlags(fs *flag.FlagSet, opts *cliOptions) {
	fs.StringVar(&opts.mode, "mode", "safe", "policy mode: readonly | safe | allowlist | bypass")
	fs.StringVar(&opts.root, "root", "", "workspace root boundary (default: working directory, '-' disables)")
	fs.StringVar(&opts.dir, "cwd", "", "initial working directory")
	fs.BoolVar(&opts.restrictReads, "restrict-reads", false, "deny reads/globs outside --root")
	fs.BoolVar(&opts.jsonOut, "json", false, "emit structured JSON output")
	fs.Var(&opts.writablePaths, "writable", "additional writable directory inside workspace/sandbox (repeatable)")
	fs.Var(&opts.allowRules, "allow", "explicit allow command prefix rule (repeatable, e.g. --allow 'go test')")
	fs.Var(&opts.denyRules, "deny", "explicit deny command prefix rule (repeatable, e.g. --deny 'git push')")
	fs.Var(&opts.askRules, "ask", "explicit ask command prefix rule (repeatable)")
}

func buildPolicy(opts *cliOptions, defaultDir string) (*policy.DefaultEngine, *policy.PathGuard, error) {
	mode, ok := policy.ParseMode(opts.mode)
	if !ok {
		return nil, nil, fmt.Errorf("invalid --mode %q (want readonly|safe|allowlist|bypass)", opts.mode)
	}
	root := opts.root
	if root == "" {
		root = defaultDir
	}
	var pg *policy.PathGuard
	if root != "-" {
		pg = policy.NewPathGuard(policy.PathGuardConfig{
			Root:          root,
			RestrictReads: opts.restrictReads,
			WritableExtra: opts.writablePaths,
		})
	}
	var rules []policy.Rule
	for _, p := range opts.denyRules {
		rules = append(rules, policy.Rule{Action: policy.Deny, Prefix: p})
	}
	for _, p := range opts.askRules {
		rules = append(rules, policy.Rule{Action: policy.Ask, Prefix: p})
	}
	for _, p := range opts.allowRules {
		rules = append(rules, policy.Rule{Action: policy.Allow, Prefix: p})
	}
	return policy.NewEngine(policy.Config{
		Mode:      mode,
		Rules:     rules,
		PathGuard: pg,
	}), pg, nil
}

func runDoctor(args []string, stdout, stderr io.Writer) int {
	var jsonOut bool
	fs := flag.NewFlagSet("agsh doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&jsonOut, "json", false, "emit structured JSON report")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	report := sandbox.Doctor()
	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
		return 0
	}

	fmt.Fprintf(stdout, "agsh %s doctor\n", version)
	fmt.Fprintf(stdout, "host:        %s/%s\n", report.OS, report.Arch)
	fmt.Fprintf(stdout, "recommended: %s (enforcing=%v)\n", report.Recommended, report.Active.Enforcing)
	if report.Active.Detail != "" {
		fmt.Fprintf(stdout, "status:      %s\n", report.Active.Detail)
	}
	fmt.Fprintf(stdout, "env-scrub:   available (use --scrub-env to strip secret env vars from child processes)\n")
	fmt.Fprintln(stdout, "\nbackends:")
	for _, b := range report.Backends {
		fmt.Fprintf(stdout, "  %-10s available=%-5v enforcing=%-5v fs_read=%-5v fs_write=%-5v net=%-5v  %s\n",
			b.Name, b.Available, b.Enforcing, b.FSReadLimit, b.FSWriteLimit, b.NetworkLimit, b.Detail)
	}
	if len(report.DeniedReadPaths) > 0 {
		fmt.Fprintf(stdout, "\ndefault protected sensitive paths (%d):\n", len(report.DeniedReadPaths))
		for _, p := range report.DeniedReadPaths {
			fmt.Fprintf(stdout, "  - %s\n", p)
		}
	}
	return 0
}

func runExplain(args []string, stdout, stderr io.Writer) int {
	var opts cliOptions
	fs := flag.NewFlagSet("agsh explain", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindCommonFlags(fs, &opts)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, "agsh explain: missing command string")
		return 2
	}
	script := strings.Join(fs.Args(), " ")

	dir := opts.dir
	if dir == "" {
		dir, _ = os.Getwd()
	}
	eng, _, err := buildPolicy(&opts, dir)
	if err != nil {
		fmt.Fprintf(stderr, "agsh: %v\n", err)
		return 2
	}

	exp := policy.Explain(eng, script, dir)
	if opts.jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(exp)
	} else {
		fmt.Fprint(stdout, policy.FormatExplanation(exp))
	}
	if exp.Overall == policy.Deny {
		return 126
	}
	return 0
}

func runExec(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var opts cliOptions
	var cmdStr string

	fs := flag.NewFlagSet("agsh", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindCommonFlags(fs, &opts)
	fs.StringVar(&cmdStr, "c", "", "execute command string (POSIX sh -c compatible)")
	fs.StringVar(&opts.sandboxName, "sandbox", "auto", "OS sandbox backend: auto | strict | seatbelt | landlock | off")
	fs.StringVar(&opts.netMode, "net", "", "sandbox network mode: none | localhost | all (default: none, or all in bypass mode)")
	fs.BoolVar(&opts.scrubEnv, "scrub-env", false, "strip sensitive credential/token env vars before spawning child processes")
	fs.Var(&opts.passEnv, "pass-env", "env var name preserved when --scrub-env is enabled (repeatable)")
	fs.BoolVar(&opts.noProtectGitHooks, "no-protect-git-hooks", false, "allow writes to .git/hooks and .git/config inside OS sandboxes")
	fs.DurationVar(&opts.timeout, "timeout", runtime.DefaultTimeout, "execution timeout (e.g. 30s, 2m)")
	fs.IntVar(&opts.maxBytes, "max-bytes", output.DefaultHeadBytes+output.DefaultTailBytes, "max captured bytes per stream before head/tail truncation")
	fs.StringVar(&opts.artifactDir, "artifact-dir", "", "directory for spilled full output logs on overflow")
	fs.StringVar(&opts.auditLog, "audit-log", "", "append structured JSONL audit records to this file")
	fs.BoolVar(&opts.noSanitize, "no-sanitize", false, "disable ANSI escape and progress-bar stripping")
	fs.BoolVar(&opts.noSpill, "no-spill", false, "disable writing full output artifact files on overflow")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	var script string
	switch {
	case cmdStr != "":
		script = cmdStr
	case fs.NArg() > 0:
		data, err := os.ReadFile(fs.Arg(0))
		if err != nil {
			fmt.Fprintf(stderr, "agsh: %v\n", err)
			return 127
		}
		script = string(data)
	default:
		data, err := io.ReadAll(stdin)
		if err != nil {
			fmt.Fprintf(stderr, "agsh: read stdin: %v\n", err)
			return 1
		}
		script = string(data)
	}

	dir := opts.dir
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "agsh: %v\n", err)
			return 1
		}
	}

	eng, pg, err := buildPolicy(&opts, dir)
	if err != nil {
		fmt.Fprintf(stderr, "agsh: %v\n", err)
		return 2
	}

	sb, err := sandbox.Resolve(opts.sandboxName)
	if err != nil {
		fmt.Fprintf(stderr, "agsh: %v\n", err)
		return 2
	}

	var netPtr *sandbox.NetworkMode
	if opts.netMode != "" {
		nm, ok := sandbox.ParseNetworkMode(opts.netMode)
		if !ok {
			fmt.Fprintf(stderr, "agsh: invalid --net %q (want none|localhost|all)\n", opts.netMode)
			return 2
		}
		netPtr = &nm
	}

	var sink audit.Sink = audit.NopSink{}
	if opts.auditLog != "" {
		s, err := audit.OpenJSONLFile(opts.auditLog)
		if err != nil {
			fmt.Fprintf(stderr, "agsh: open audit log: %v\n", err)
			return 1
		}
		sink = s
		defer s.Close()
	}

	head := opts.maxBytes / 2
	tail := opts.maxBytes - head
	sh, err := runtime.New(runtime.Config{
		Dir:                    dir,
		Policy:                 eng,
		PathGuard:              pg,
		Sandbox:                sb,
		NetworkMode:            netPtr,
		WritablePaths:          opts.writablePaths,
		DisableProtectGitHooks: opts.noProtectGitHooks,
		ScrubEnv:               opts.scrubEnv,
		PassEnv:                opts.passEnv,
		Audit:                  sink,
		Timeout:                opts.timeout,
		Output: output.BudgetConfig{
			HeadBytes:   head,
			TailBytes:   tail,
			ArtifactDir: opts.artifactDir,
			SpillToFile: !opts.noSpill,
			Sanitize:    !opts.noSanitize,
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "agsh: %v\n", err)
		return 1
	}
	defer sh.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res := sh.Run(ctx, script)

	if opts.jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(res)
		return res.ExitCode
	}

	if res.Stdout.Text != "" {
		_, _ = io.WriteString(stdout, res.Stdout.Text)
	}
	if res.Stderr.Text != "" {
		_, _ = io.WriteString(stderr, res.Stderr.Text)
	}
	if res.Denied && res.DenyReason != "" {
		fmt.Fprintln(stderr, res.DenyReason)
	} else if res.TimedOut {
		fmt.Fprintf(stderr, "agsh: command timed out after %s\n", opts.timeout)
	}
	return res.ExitCode
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `agsh %s - agent-native shell with runtime policy & OS sandboxing

Usage:
  agsh [flags] -c "<script>"
  agsh [flags] <script-file>
  agsh explain [flags] "<script>"
  agsh doctor [--json]
  agsh version

Policy & Sandbox flags:
  --mode <readonly|safe|allowlist|bypass>  Policy posture (default: safe)
  --root <dir|->                           Workspace root boundary ('-' disables)
  --restrict-reads                         Block reads/globs outside --root
  --sandbox <auto|strict|seatbelt|landlock|off>
                                           OS sandbox backend (default: auto)
  --net <none|localhost|all>               Sandbox network mode (default: none)
  --writable <dir>                         Extra writable directory (repeatable)
  --scrub-env                              Strip sensitive secret/token env vars
  --pass-env <KEY>                         Preserve env var when --scrub-env is set
  --no-protect-git-hooks                   Allow writing .git/hooks and .git/config
  --allow / --deny / --ask <prefix>        Explicit command prefix rules (repeatable)

Runtime & Output flags:
  --timeout <dur>                          Per-command timeout (default: 2m)
  --max-bytes <n>                          Max bytes per stream before head/tail truncation
  --audit-log <file>                       Append structured JSONL audit events
  --json                                   Emit structured JSON result
`, version)
}
