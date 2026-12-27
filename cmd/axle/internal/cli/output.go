package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// OutputFormat defines the CLI output contract:
//   - FormatText:       human-readable formatted text (Markdown; ANSI-styled on TTY, plain UTF-8 on pipes)
//   - FormatJSON:       single self-contained JSON document on stdout (root & management subcommands)
//   - FormatStreamJSON: real-time NDJSON runtime.Event stream on stdout (root headless execution only)
type OutputFormat string

const (
	FormatText       OutputFormat = "text"
	FormatJSON       OutputFormat = "json"
	FormatStreamJSON OutputFormat = "stream-json"
)

// Process exit codes shared across all CLI output formats.
const (
	ExitOK          = 0
	ExitRuntime     = 1
	ExitUsage       = 2
	ExitPermission  = 3
	ExitTimeout     = 124
	ExitInterrupted = 130
)

// CLI-level error kinds complementing runtime.ErrorKind.
const (
	ErrKindInvalidInput     runtime.ErrorKind = "invalid_input"
	ErrKindConfig           runtime.ErrorKind = "config"
	ErrKindPermission       runtime.ErrorKind = "permission"
	ErrKindSession          runtime.ErrorKind = "session"
	ErrKindTimeout          runtime.ErrorKind = "timeout"
	ErrKindCancelled        runtime.ErrorKind = "cancelled"
	ErrKindSchemaValidation runtime.ErrorKind = "schema_validation"
	ErrKindStopCondition    runtime.ErrorKind = "stop_condition"
	ErrKindTruncated        runtime.ErrorKind = "truncated"
)

// CLIError carries structured error metadata so text, json, and stream-json modes
// report consistent categories, hints, retryability, and exit codes without duplication.
type CLIError struct {
	Kind        runtime.ErrorKind
	Message     string
	Hint        string
	IsRetryable bool
	ExitCode    int
	Reported    bool
	Cause       error
}

func (e *CLIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Hint != "" {
		if e.Message != "" {
			return e.Message + "; " + e.Hint
		}
		return e.Hint
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "unknown error"
}

func (e *CLIError) Unwrap() error { return e.Cause }

// ErrorKind implements runtime.ClassifiedError so CLI errors returned from
// hooks like Approver flow through runtime.Agent with structured classification.
func (e *CLIError) ErrorKind() runtime.ErrorKind {
	if e.Kind != "" {
		return e.Kind
	}
	return runtime.ErrKindUnknown
}

// Retryable implements runtime.ClassifiedError.
func (e *CLIError) Retryable() bool { return e.IsRetryable }

// JSONErrorDetail is the structured error object emitted in --format json mode.
type JSONErrorDetail struct {
	Kind      runtime.ErrorKind `json:"kind"`
	Message   string            `json:"message"`
	Hint      string            `json:"hint,omitempty"`
	Retryable bool              `json:"retryable,omitempty"`
	ExitCode  int               `json:"exitCode,omitempty"`
}

// JSONErrorEnvelope is the standalone error document emitted in --format json mode.
type JSONErrorEnvelope struct {
	OK    bool            `json:"ok"`
	Error JSONErrorDetail `json:"error"`
}

func (e *CLIError) Detail() *JSONErrorDetail {
	if e == nil {
		return nil
	}
	kind := e.Kind
	if kind == "" {
		kind = runtime.ErrKindUnknown
	}
	msg := e.Message
	if msg == "" && e.Cause != nil {
		msg = e.Cause.Error()
	}
	return &JSONErrorDetail{
		Kind:      kind,
		Message:   msg,
		Hint:      e.Hint,
		Retryable: e.IsRetryable,
		ExitCode:  e.ExitCode,
	}
}

func usageError(msg, hint string) *CLIError {
	return &CLIError{
		Kind:     ErrKindInvalidInput,
		Message:  strings.TrimSpace(msg),
		Hint:     strings.TrimSpace(hint),
		ExitCode: ExitUsage,
	}
}

func configError(msg, hint string, cause error) *CLIError {
	m := strings.TrimSpace(msg)
	if m == "" && cause != nil {
		m = cause.Error()
	}
	return &CLIError{
		Kind:     ErrKindConfig,
		Message:  m,
		Hint:     strings.TrimSpace(hint),
		ExitCode: ExitUsage,
		Cause:    cause,
	}
}

func authError(msg, hint string) *CLIError {
	return &CLIError{
		Kind:     runtime.ErrKindAuth,
		Message:  strings.TrimSpace(msg),
		Hint:     strings.TrimSpace(hint),
		ExitCode: ExitUsage,
	}
}

func sessionError(msg string, cause error) *CLIError {
	m := strings.TrimSpace(msg)
	if m == "" && cause != nil {
		m = cause.Error()
	}
	return &CLIError{
		Kind:     ErrKindSession,
		Message:  m,
		ExitCode: ExitUsage,
		Cause:    cause,
	}
}

func permissionError(msg, hint string) *CLIError {
	return &CLIError{
		Kind:     ErrKindPermission,
		Message:  strings.TrimSpace(msg),
		Hint:     strings.TrimSpace(hint),
		ExitCode: ExitPermission,
	}
}

func schemaError(msg string, cause error) *CLIError {
	m := strings.TrimSpace(msg)
	if m == "" && cause != nil {
		m = cause.Error()
	}
	return &CLIError{
		Kind:     ErrKindSchemaValidation,
		Message:  m,
		ExitCode: ExitRuntime,
		Cause:    cause,
	}
}

func reportedError(exitCode int, cause error) *CLIError {
	if exitCode == 0 {
		exitCode = ExitRuntime
	}
	var ce *CLIError
	if errors.As(cause, &ce) {
		cp := *ce
		cp.Reported = true
		cp.ExitCode = exitCode
		return &cp
	}
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	return &CLIError{
		Kind:     runtime.ErrKindUnknown,
		Message:  msg,
		ExitCode: exitCode,
		Reported: true,
		Cause:    cause,
	}
}

func classifyCLIError(err error) *CLIError {
	if err == nil {
		return nil
	}
	var ce *CLIError
	if errors.As(err, &ce) {
		cp := *ce
		if cp.Kind == "" {
			cp.Kind = runtime.ErrKindUnknown
		}
		if cp.ExitCode == 0 {
			cp.ExitCode = ExitRuntime
		}
		if cp.Message == "" && cp.Cause != nil {
			cp.Message = cp.Cause.Error()
		}
		return &cp
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &CLIError{
			Kind:        ErrKindTimeout,
			Message:     err.Error(),
			IsRetryable: true,
			ExitCode:    ExitTimeout,
			Cause:       err,
		}
	}
	if errors.Is(err, context.Canceled) {
		return &CLIError{
			Kind:     ErrKindCancelled,
			Message:  "run cancelled",
			ExitCode: ExitInterrupted,
			Cause:    err,
		}
	}
	if errors.Is(err, session.ErrSessionNotFound) ||
		errors.Is(err, session.ErrAmbiguousSessionID) ||
		errors.Is(err, session.ErrInvalidSessionID) {
		return &CLIError{
			Kind:     ErrKindSession,
			Message:  err.Error(),
			ExitCode: ExitUsage,
			Cause:    err,
		}
	}
	if errors.Is(err, runtime.ErrSessionSuspended) {
		return &CLIError{
			Kind:     ErrKindSession,
			Message:  err.Error(),
			ExitCode: ExitRuntime,
			Cause:    err,
		}
	}
	kind, retryable := runtime.ClassifyError(err)
	if kind == "" {
		kind = runtime.ErrKindUnknown
	}
	return &CLIError{
		Kind:        kind,
		Message:     err.Error(),
		IsRetryable: retryable,
		ExitCode:    ExitRuntime,
		Cause:       err,
	}
}

func parseOutputFormat(raw string, allowStream bool) (OutputFormat, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", string(FormatText):
		return FormatText, nil
	case string(FormatJSON):
		return FormatJSON, nil
	case string(FormatStreamJSON):
		if !allowStream {
			return FormatText, usageError(
				"--format stream-json is only supported for prompt execution",
				"use --format text or --format json",
			)
		}
		return FormatStreamJSON, nil
	default:
		if allowStream {
			return FormatText, usageError(
				fmt.Sprintf("invalid --format %q (want text, json, or stream-json)", raw),
				"",
			)
		}
		return FormatText, usageError(
			fmt.Sprintf("invalid --format %q (want text or json)", raw),
			"",
		)
	}
}

func bindSubcommandFormatFlags(cmd *cobra.Command, format *string, asJSON *bool) {
	cmd.Flags().StringVar(format, "format", string(FormatText), "Output format: text or json")
	cmd.Flags().BoolVar(asJSON, "json", false, "Shorthand for --format json")
}

func resolveSubcommandFormat(cmd *cobra.Command, format string, asJSON bool) (OutputFormat, error) {
	if asJSON {
		if cmd.Flags().Changed("format") {
			f, err := parseOutputFormat(format, false)
			if err != nil {
				return FormatText, err
			}
			if f != FormatJSON {
				return FormatText, usageError("--json and --format "+string(f)+" cannot be used together", "")
			}
		}
		return FormatJSON, nil
	}
	return parseOutputFormat(format, false)
}

var managementSubcommands = map[string]bool{
	"models":   true,
	"sessions": true,
	"session":  true,
	"skills":   true,
	"skill":    true,
	"mcp":      true,
	"config":   true,
	"acp":      true,
}

var valueTakingFlags = map[string]bool{
	"-p": true, "--prompt": true,
	"-m": true, "--model": true,
	"--reasoning": true, "--cwd": true,
	"--session-id": true, "--fork": true,
	"--permission-mode": true, "--shell-config": true,
	"--add-dir": true, "--skills-dir": true,
	"-i": true, "--image": true,
	"--mcp-config": true, "--system-prompt": true, "--system-prompt-file": true,
	"--output-schema": true, "--max-steps": true, "--max-total-tokens": true,
	"--timeout": true, "--dump-context": true,
	"--url": true, "--type": true, "--header": true, "--env": true,
	"--allow-tool": true, "--deny-tool": true, "--at": true,
	"-n": true, "--limit": true,
}

// detectFormatFromArgs inspects raw CLI arguments before Cobra parsing so
// flag/usage errors can still be reported in the caller's requested format.
func detectFormatFromArgs(args []string) OutputFormat {
	isSubcmd := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if valueTakingFlags[a] || a == "--format" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if managementSubcommands[a] {
			isSubcmd = true
		}
		break
	}

	var detected OutputFormat
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if valueTakingFlags[a] {
			i++
			continue
		}
		switch {
		case a == "--json" || a == "--json=true":
			detected = FormatJSON
		case a == "--format" && i+1 < len(args):
			v := strings.ToLower(strings.TrimSpace(args[i+1]))
			switch v {
			case string(FormatJSON):
				detected = FormatJSON
			case string(FormatStreamJSON):
				if isSubcmd {
					detected = FormatText
				} else {
					detected = FormatStreamJSON
				}
			case string(FormatText):
				detected = FormatText
			}
			i++
		case strings.HasPrefix(a, "--format="):
			v := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--format=")))
			switch v {
			case string(FormatJSON):
				detected = FormatJSON
			case string(FormatStreamJSON):
				if isSubcmd {
					detected = FormatText
				} else {
					detected = FormatStreamJSON
				}
			case string(FormatText):
				detected = FormatText
			}
		}
	}
	if detected == "" {
		return FormatText
	}
	return detected
}

func writeJSONDoc(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func writeNDJSONEvent(w io.Writer, ev runtime.Event) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	_, _ = w.Write(append(b, '\n'))
}

func writeCLIError(stdout, stderr io.Writer, format OutputFormat, ce *CLIError, styledStderr bool) {
	if ce == nil || ce.Reported {
		return
	}
	detail := ce.Detail()
	switch format {
	case FormatStreamJSON:
		meta := map[string]any{}
		if detail.ExitCode != 0 {
			meta["exitCode"] = detail.ExitCode
		}
		if detail.Hint != "" {
			meta["hint"] = detail.Hint
		}
		if len(meta) == 0 {
			meta = nil
		}
		writeNDJSONEvent(stdout, runtime.Event{
			Type:      runtime.EventError,
			Error:     detail.Message,
			ErrorKind: detail.Kind,
			Retryable: detail.Retryable,
			Meta:      meta,
		})
	case FormatJSON:
		_ = writeJSONDoc(stdout, JSONErrorEnvelope{
			OK:    false,
			Error: *detail,
		})
	default:
		prefix := "error:"
		if detail.Kind != "" && detail.Kind != runtime.ErrKindUnknown {
			prefix = fmt.Sprintf("error [%s]:", detail.Kind)
		}
		if styledStderr {
			th := tui.DefaultTheme()
			fmt.Fprintf(stderr, "%s %s\n", th.Danger.Bold(true).Render(prefix), detail.Message)
			if detail.Hint != "" {
				fmt.Fprintf(stderr, "%s %s\n", th.Muted.Bold(true).Render("hint:"), detail.Hint)
			}
		} else {
			fmt.Fprintf(stderr, "%s %s\n", prefix, detail.Message)
			if detail.Hint != "" {
				fmt.Fprintf(stderr, "hint: %s\n", detail.Hint)
			}
		}
	}
}

// Execute runs the axle CLI with unified output formatting, error reporting,
// and process exit codes. It is the single entry point used by main().
func Execute(ctx context.Context, args []string) int {
	return executeWithIO(ctx, args, os.Stdin, os.Stdout, os.Stderr)
}

func executeWithIO(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	cmd := NewRootCmd()
	cmd.SetArgs(args)
	cmd.SetIn(stdin)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)

	err := cmd.ExecuteContext(ctx)
	if err == nil {
		return ExitOK
	}

	ce := classifyCLIError(err)
	// Flag parsing or arg validation errors from Cobra happen before RunE and
	// are not wrapped in CLIError yet; normalize them to invalid_input / ExitUsage.
	var alreadyCLI *CLIError
	if !errors.As(err, &alreadyCLI) && isCobraUsageError(err) {
		ce.Kind = ErrKindInvalidInput
		ce.ExitCode = ExitUsage
	}

	if !ce.Reported {
		format := detectFormatFromArgs(args)
		writeCLIError(stdout, stderr, format, ce, shouldStyleWriter(stderr))
	}
	return ce.ExitCode
}

func isCobraUsageError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, prefix := range []string{
		"unknown flag:",
		"unknown shorthand flag:",
		"unknown command ",
		"flag needs an argument:",
		"invalid argument ",
		"accepts ",
		"requires at least ",
		"requires at most ",
		"required flag(s) ",
	} {
		if strings.Contains(msg, prefix) {
			return true
		}
	}
	return false
}

func isWriterTerminal(w io.Writer) bool {
	if f, ok := w.(*os.File); ok {
		return isTerminal(f)
	}
	return false
}

func shouldStyleWriter(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return isWriterTerminal(w)
}

func writerContentWidth(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if width, _, err := term.GetSize(int(f.Fd())); err == nil && width > 0 {
			return min(max(width, 56), 96)
		}
	}
	return 88
}
