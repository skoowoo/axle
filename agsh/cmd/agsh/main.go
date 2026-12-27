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
	"path/filepath"
	"strings"
	"syscall"

	"github.com/skoowoo/axle/agsh"
)

const version = "0.2.0-m2"

type cliFlags struct {
	configPath string
	mode       string
	cwd        string
	jsonOut    bool
}

func main() {
	// Linux Landlock self-exec trampoline (instant no-op on normal invocations / non-Linux).
	agsh.MaybeRunTrampoline()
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

func bindCommonFlags(fs *flag.FlagSet, f *cliFlags) {
	fs.StringVar(&f.configPath, "config", "", "path to JSON config file (default: ~/.config/agsh/config.json if present; '-' disables)")
	fs.StringVar(&f.mode, "mode", "", "policy mode override: readonly | safe | allowlist | bypass (default: safe)")
	fs.StringVar(&f.cwd, "cwd", "", "initial working directory (also default workspace root)")
	fs.BoolVar(&f.jsonOut, "json", false, "emit structured JSON output")
}

func defaultCLIConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "agsh", "config.json")
}

func loadCLIConfig(path string) (agsh.FileConfig, error) {
	if path == "-" {
		return agsh.FileConfig{}, nil
	}
	if path != "" {
		return agsh.LoadConfigFile(path)
	}
	defPath := defaultCLIConfigPath()
	if defPath == "" {
		return agsh.FileConfig{}, nil
	}
	if _, err := os.Stat(defPath); os.IsNotExist(err) {
		return agsh.FileConfig{}, nil
	}
	return agsh.LoadConfigFile(defPath)
}

func runDoctor(args []string, stdout, stderr io.Writer) int {
	var jsonOut bool
	fs := flag.NewFlagSet("agsh doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&jsonOut, "json", false, "emit structured JSON report")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	report := agsh.Doctor()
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
	fmt.Fprintf(stdout, "env-scrub:   available (enable via env.deny_sensitive in config)\n")
	fmt.Fprintln(stdout, "\nbackends:")
	for _, b := range report.Backends {
		fmt.Fprintf(stdout, "  %-10s available=%-5v enforcing=%-5v fs_read=%-5v fs_write=%-5v net=%-5v  %s\n",
			b.Name, b.Available, b.Enforcing, b.FSReadLimit, b.FSWriteLimit, b.NetworkLimit, b.Detail)
	}
	return 0
}

func runExplain(args []string, stdout, stderr io.Writer) int {
	var flags cliFlags
	fs := flag.NewFlagSet("agsh explain", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindCommonFlags(fs, &flags)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, "agsh explain: missing command string")
		return 2
	}
	script := strings.Join(fs.Args(), " ")

	fc, err := loadCLIConfig(flags.configPath)
	if err != nil {
		fmt.Fprintf(stderr, "agsh: %v\n", err)
		return 2
	}
	dir, err := fc.ResolveDir(flags.cwd)
	if err != nil {
		fmt.Fprintf(stderr, "agsh: %v\n", err)
		return 1
	}
	eng, err := fc.BuildPolicy(dir, flags.mode)
	if err != nil {
		fmt.Fprintf(stderr, "agsh: %v\n", err)
		return 2
	}

	exp := agsh.Explain(eng, script, dir)
	if flags.jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(exp)
	} else {
		fmt.Fprint(stdout, agsh.FormatExplanation(exp))
	}
	if exp.Overall == agsh.Deny {
		return 126
	}
	return 0
}

func runExec(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var flags cliFlags
	var cmdStr string

	fs := flag.NewFlagSet("agsh", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindCommonFlags(fs, &flags)
	fs.StringVar(&cmdStr, "c", "", "execute command string (POSIX sh -c compatible)")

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

	fc, err := loadCLIConfig(flags.configPath)
	if err != nil {
		fmt.Fprintf(stderr, "agsh: %v\n", err)
		return 2
	}
	cfg, _, err := fc.BuildConfig(flags.cwd, flags.mode)
	if err != nil {
		fmt.Fprintf(stderr, "agsh: %v\n", err)
		return 2
	}

	sh, err := agsh.New(cfg)
	if err != nil {
		if cfg.Audit != nil {
			_ = cfg.Audit.Close()
		}
		fmt.Fprintf(stderr, "agsh: %v\n", err)
		return 1
	}
	defer sh.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res := sh.Run(ctx, script)

	if flags.jsonOut {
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
		fmt.Fprintf(stderr, "agsh: command timed out after %s\n", cfg.Timeout)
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

Flags:
  -c "<script>"                            Execute command string (POSIX sh -c compatible)
  --config <file|->                        JSON config file (default: ~/.config/agsh/config.json; '-' disables)
  --mode <readonly|safe|allowlist|bypass>  Policy mode override (default: safe)
  --cwd <dir>                              Working directory (also default workspace root)
  --json                                   Emit structured JSON output
`, version)
}
