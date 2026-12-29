// Command agsh is a sandboxed POSIX/Bash shell with runtime execution hooks,
// OS-level sandboxing, workspace path guards, output budgeting, and JSONL auditing.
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

const version = "0.3.0"

type cliFlags struct {
	configPath string
	readOnly   bool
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
		case "inspect", "explain":
			return runInspect(args[1:], stdout, stderr)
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
	fs.BoolVar(&f.readOnly, "readonly", false, "run in read-only mode (blocks non-readonly commands and writes)")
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

func defaultCLIConfig() agsh.FileConfig {
	return agsh.FileConfig{
		Path: agsh.PathFileConfig{
			Root:               ".",
			DenySensitivePaths: true,
		},
		Env: agsh.EnvFileConfig{
			NonInteractive: true,
			DenySensitive:  true,
		},
		Sandbox: agsh.SandboxFileConfig{
			Backend: "auto",
			Network: "all",
		},
	}
}

func loadCLIConfig(path string) (agsh.FileConfig, error) {
	if path == "-" {
		return defaultCLIConfig(), nil
	}
	if path != "" {
		return agsh.LoadConfigFile(path)
	}
	defPath := defaultCLIConfigPath()
	if defPath == "" {
		return defaultCLIConfig(), nil
	}
	if _, err := os.Stat(defPath); os.IsNotExist(err) {
		return defaultCLIConfig(), nil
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

func runInspect(args []string, stdout, stderr io.Writer) int {
	var flags cliFlags
	fs := flag.NewFlagSet("agsh inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindCommonFlags(fs, &flags)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, "agsh inspect: missing command string")
		return 2
	}
	script := strings.Join(fs.Args(), " ")
	ins := agsh.Inspect(agsh.DefaultClassifier(), script)
	if flags.jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(ins)
	} else {
		fmt.Fprint(stdout, agsh.FormatInspection(ins))
	}
	if ins.ParseError != "" {
		return 2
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
	cfg, err := fc.BuildConfig(flags.cwd, flags.readOnly)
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
		enc.SetIndent("", "  ")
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
	fmt.Fprintf(w, `agsh %s - sandboxed POSIX/Bash shell with runtime hooks & OS sandboxing

Usage:
  agsh [flags] -c "<script>"
  agsh [flags] <script-file>
  agsh inspect [flags] "<script>"
  agsh doctor [--json]
  agsh version

Flags:
  -c "<script>"       Execute command string (POSIX sh -c compatible)
  --config <file|->   JSON config file (default: ~/.config/agsh/config.json; '-' disables)
  --readonly          Block non-readonly commands and writes
  --cwd <dir>         Working directory (also default workspace root)
  --json              Emit structured JSON output
`, version)
}
