package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/host"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/observe"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool/builtin"
	"github.com/skoowoo/axle/workspace"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var Version = resolveVersion()

func resolveVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(bi.Main.Version); v != "" && v != "(devel)" {
			return v
		}
	}
	return "0.2.0-dev"
}

func NewRootCmd() *cobra.Command {
	var (
		promptText       string
		format           string
		model            string
		reasoning        string
		cwd              string
		noWorkspace      bool
		sessionID        string
		continueLast     bool
		forkFrom         string
		noSession        bool
		permissionMode   string
		rulesPath        string
		extraDirs        []string
		skillsDirs       []string
		imagePaths       []string
		mcpConfigJSON    string
		systemPrompt     string
		systemPromptFile string
		outputSchema     string
		maxSteps         int
		maxTotalTokens   int
		timeout          time.Duration
		dumpContext      string
		verbosity        int
		showVersion      bool
	)

	cmd := &cobra.Command{
		Use:           "axle [flags] [prompt...]",
		Short:         "Lightweight AI agent workbench & embeddable Go harness",
		Args:          cobra.ArbitraryArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			stdout := cmd.OutOrStdout()
			stderr := cmd.ErrOrStderr()
			stdin := cmd.InOrStdin()

			if showVersion {
				outFormat, err := parseOutputFormat(format, false)
				if err != nil {
					return err
				}
				if outFormat == FormatJSON {
					return writeJSONDoc(stdout, map[string]string{"version": Version})
				}
				fmt.Fprintln(stdout, Version)
				return nil
			}

			outFormat, err := parseOutputFormat(format, true)
			if err != nil {
				return err
			}

			cfg, err := axlecfg.LoadStrict()
			if err != nil {
				return configError("failed to load config", "", err)
			}
			if model == "" {
				model = cfg.DefaultModel
			}

			var parsedPermMode permission.Mode
			if strings.TrimSpace(permissionMode) != "" {
				pm, ok := permission.ParseMode(permissionMode)
				if !ok {
					return usageError(fmt.Sprintf("invalid --permission-mode %q (want readonly|supervised|standard|permissive)", permissionMode), "")
				}
				parsedPermMode = pm
			}
			parsedReasoning, ok := runtime.ParseReasoningEffort(reasoning)
			if !ok {
				return usageError(fmt.Sprintf("invalid --reasoning %q (want none|low|medium|high|max)", reasoning), "")
			}
			if noWorkspace && strings.TrimSpace(cwd) != "" {
				return usageError("--cwd and --no-workspace cannot be used together", "")
			}
			if strings.TrimSpace(systemPrompt) != "" && strings.TrimSpace(systemPromptFile) != "" {
				return usageError("--system-prompt and --system-prompt-file cannot be used together", "")
			}
			if noSession && (continueLast || strings.TrimSpace(forkFrom) != "" || strings.TrimSpace(sessionID) != "") {
				return usageError("--no-session cannot be used with --session-id, --continue, or --fork", "")
			}
			if continueLast && (strings.TrimSpace(forkFrom) != "" || strings.TrimSpace(sessionID) != "") {
				return usageError("--continue cannot be used with --session-id or --fork", "")
			}

			var instructions string
			if strings.TrimSpace(systemPrompt) != "" {
				instructions = strings.TrimSpace(systemPrompt)
			} else if systemPromptFile != "" {
				b, err := os.ReadFile(systemPromptFile)
				if err != nil {
					return usageError(fmt.Sprintf("read --system-prompt-file %q: %v", systemPromptFile, err), "")
				}
				instructions = strings.TrimSpace(string(b))
			}

			schemaBytes, resolvedSchema, err := loadOutputSchema(outputSchema)
			if err != nil {
				return err
			}

			mcpServers, err := axlecfg.ParseMCPConfigJSON(mcpConfigJSON)
			if err != nil {
				return usageError(fmt.Sprintf("invalid --mcp-config: %v", err), "")
			}

			stdinIsTTY := false
			if f, ok := stdin.(*os.File); ok {
				stdinIsTTY = isTerminal(f)
			}
			stdoutIsTTY := false
			if f, ok := stdout.(*os.File); ok {
				stdoutIsTTY = isTerminal(f)
			}
			if cmd.Flags().Changed("prompt") && len(args) > 0 {
				return usageError("cannot pass positional prompt arguments together with -p/--prompt", "")
			}
			if !cmd.Flags().Changed("prompt") && len(args) == 1 && stdinIsTTY {
				if suggestion, ok := suggestUnknownSubcommand(cmd, args[0]); ok {
					return usageError(
						fmt.Sprintf("unknown command %q", args[0]),
						fmt.Sprintf("did you mean %s? (or pass -p %q to send it as a prompt)", suggestion, args[0]),
					)
				}
			}
			isOneShot := cmd.Flags().Changed("prompt") || len(args) > 0 || !stdinIsTTY
			if isOneShot {
				promptText, err = resolveHeadlessPrompt(promptText, cmd.Flags().Changed("prompt"), args, stdin, stdinIsTTY)
				if err != nil {
					return usageError(fmt.Sprintf("read stdin prompt: %v", err), "")
				}
			} else {
				if outFormat != FormatText {
					return usageError(fmt.Sprintf("--format %s is only supported in headless (-p) mode", outFormat), "pass -p <prompt> or pipe input via stdin")
				}
				if len(schemaBytes) > 0 {
					return usageError("--output-schema is only supported in headless (-p) mode", "")
				}
			}

			var startupNotices []string
			var jsonWarnings []string
			if !cfg.HasLLMProvider() {
				if isOneShot {
					return authError("no LLM provider configured", missingProviderHint())
				}
				if stdinIsTTY && stdoutIsTTY {
					setupRes, serr := runInteractiveSetup(cfg, true)
					if serr != nil {
						return configError("setup failed", "", serr)
					}
					if setupRes.Cancelled || !setupRes.Completed {
						fmt.Fprintln(stdout, "Setup cancelled. Run `axle setup` anytime to connect an AI provider.")
						return nil
					}
					printSetupSuccess(stdout, setupRes, true)
					reloaded, rerr := axlecfg.LoadStrict()
					if rerr != nil {
						return configError("failed to reload config after setup", "", rerr)
					}
					cfg = reloaded
					if !cmd.Flags().Changed("model") {
						model = cfg.DefaultModel
					}
				} else {
					startupNotices = append(startupNotices, missingProviderMessage())
				}
			}

			var (
				resolvedCwd string
				wsNotice    string
				rules       host.LoadedRules
				modeLabel   string
			)
			if noWorkspace {
				rules = noWorkspaceRules(parsedPermMode)
				modeLabel = rules.ModeLabel
			} else {
				resolvedCwd, wsNotice, err = resolveCLICwd(cwd)
				if err != nil {
					return usageError(err.Error(), "")
				}
				if wsNotice != "" {
					startupNotices = append(startupNotices, wsNotice)
					if isOneShot {
						switch outFormat {
						case FormatText:
							if verbosity >= 1 {
								fmt.Fprintf(stderr, "· %s\n", wsNotice)
							}
						case FormatJSON:
							jsonWarnings = append(jsonWarnings, wsNotice)
						}
					}
				}

				rules, err = host.LoadRules(rulesPath, resolvedCwd, parsedPermMode)
				if err != nil {
					return configError(fmt.Sprintf("invalid permission rules: %v", err), "", err)
				}
				modeLabel = rules.ModeLabel
			}

			var sink runtime.EventSink
			var flush func()
			var approver runtime.Approver
			var prompter builtin.QuestionPrompter
			var bridge *tui.Bridge
			var textSink *headlessTextSink
			var streamSink *headlessStreamJSONSink
			var ctxRecorder *observe.ContextRecorder
			var modelInterceptors []runtime.ModelInterceptor

			dumpTarget := strings.TrimSpace(dumpContext)
			if dumpTarget == "" {
				dumpTarget = strings.TrimSpace(os.Getenv("AXLE_DUMP_CONTEXT"))
			}
			if dumpTarget != "" {
				ic, derr := buildDumpContextInterceptorTo(dumpTarget, isOneShot, stderr)
				if derr != nil {
					return usageError(derr.Error(), "")
				}
				modelInterceptors = append(modelInterceptors, ic)
			}

			if !isOneShot {
				bridge = tui.NewBridge()
				sink = bridge.Sink()
				prompter = bridge.Prompter()
				approver = bridge.Approver()
				ctxRecorder = observe.NewContextRecorder()
				modelInterceptors = append(modelInterceptors, ctxRecorder.Interceptor())
			} else {
				switch outFormat {
				case FormatStreamJSON:
					runMeta := map[string]any{
						"model":          model,
						"reasoning":      string(parsedReasoning),
						"permissionMode": modeLabel,
					}
					if resolvedCwd != "" {
						runMeta["cwd"] = resolvedCwd
					}
					streamSink = newHeadlessStreamJSONSink(stdout, noSession, runMeta)
					sink = streamSink
					if wsNotice != "" {
						streamSink.EmitWarning("workspace", wsNotice, nil)
					}
				case FormatJSON:
					if verbosity >= 1 {
						textSink = newHeadlessTextSinkTo(stdout, stderr, verbosity, resolvedCwd)
						textSink.SetSuppressStdout(true)
						sink = textSink
						flush = textSink.Flush
					}
				default:
					textSink = newHeadlessTextSinkTo(stdout, stderr, verbosity, resolvedCwd)
					if len(schemaBytes) > 0 {
						textSink.SetSuppressStdout(true)
					}
					sink = textSink
					flush = textSink.Flush
				}
				approver = headlessApprover()
			}

			if !noSession && (forkFrom != "" || sessionID != "" || continueLast) {
				st, serr := axlecfg.OpenSessionStore(cfg)
				if serr != nil {
					return configError(fmt.Sprintf("open session store: %v", serr), "", serr)
				}
				if svc := host.NewSessionService(st); svc != nil {
					resolved, rerr := svc.ResolveSessionID(cmd.Context(), sessionID, forkFrom, continueLast)
					if rerr != nil {
						return sessionError(rerr.Error(), rerr)
					}
					sessionID = resolved
				}
			}

			h, err := host.Open(cmd.Context(), host.Config{
				Version:           Version,
				Config:            cfg,
				Cwd:               resolvedCwd,
				DisableWorkspace:  noWorkspace,
				DisableSession:    noSession,
				ExtraWritableDirs: extraDirs,
				SkillsDirs:        skillsDirs,
				Model:             model,
				Reasoning:         parsedReasoning,
				Rules:             rules,
				Instructions:      instructions,
				MCPServers:        mcpServers,
				Approver:          approver,
				QuestionPrompter:  prompter,
				Sink:              sink,
				ModelInterceptors: modelInterceptors,
				MaxSteps:          maxSteps,
				MaxTotalTokens:    maxTotalTokens,
				Timeout:           timeout,
				AsyncCompaction:   !isOneShot,
			})
			if err != nil {
				return err
			}
			defer h.Close()

			if sbWarn := h.ShellEnvironmentInfo().SandboxWarning; sbWarn != "" {
				startupNotices = append(startupNotices, sbWarn)
				if isOneShot {
					switch outFormat {
					case FormatStreamJSON:
						streamSink.EmitWarning("sandbox", sbWarn, nil)
					case FormatJSON:
						jsonWarnings = append(jsonWarnings, sbWarn)
					default:
						if verbosity >= 1 {
							fmt.Fprintf(stderr, "· %s\n", sbWarn)
						}
					}
				}
			}

			if bridge != nil {
				persistPath := rules.LoadedPath
				if persistPath == "" {
					persistPath, _ = axlecfg.RulesPath()
				}
				var saveFn func(string) error
				if persistPath != "" {
					saveFn = func(scopeKey string) error {
						return axlecfg.SaveRulesAllow(persistPath, scopeKey)
					}
				}
				eng := h.PermissionEngine()
				bridge.BindPermission(tui.PermissionHooks{
					ConfigPath: rules.LoadedPath,
					AllowSession: func(scopeKey string) {
						host.ApplyScopeToEngine(eng, scopeKey)
					},
					AllowAlways: saveFn,
				})
			}
			if textSink != nil && h.Cwd() != "" {
				textSink.SetCwd(h.Cwd())
			}
			if streamSink != nil && h.Cwd() != "" {
				streamSink.SetCwd(h.Cwd())
			}

			if !isOneShot {
				return tui.Run(tui.Config{
					Agent:                  h.Agent,
					Harness:                h.Harness,
					Models:                 h.ModelCatalog(),
					Sessions:               h.SessionCatalog(),
					MCP:                    h.MCPInspector(),
					Skills:                 h.SkillSources(),
					Bridge:                 bridge,
					ContextRecorder:        ctxRecorder,
					Cwd:                    h.Cwd(),
					NoWorkspace:            noWorkspace,
					IsTempWorkspace:        !noWorkspace && resolvedCwd == "",
					SessionID:              sessionID,
					Model:                  model,
					Reasoning:              parsedReasoning,
					PermissionMode:         modeLabel,
					StartupNotices:         startupNotices,
					OnModelChange:          axlecfg.SaveDefaultModel,
					OnPermissionModeChange: h.SetPermissionMode,
				})
			}

			if h.MCP != nil {
				for _, st := range h.MCP.FailedStatuses() {
					msg := fmt.Sprintf("MCP %s offline: %s", st.Name, st.Error)
					switch outFormat {
					case FormatStreamJSON:
						streamSink.EmitWarning("mcp", msg, map[string]any{"server": st.Name, "error": st.Error})
					case FormatJSON:
						jsonWarnings = append(jsonWarnings, msg)
					default:
						fmt.Fprintf(stderr, "warning: %s\n", msg)
					}
				}
			}

			blocks, err := buildInputBlocks(promptText, imagePaths, resolvedCwd)
			if err != nil {
				return usageError(err.Error(), "")
			}
			if len(blocks) == 0 {
				return usageError("empty prompt", "pass -p <prompt> or pipe input via stdin")
			}
			runCtx := cmd.Context()
			var cancelRun context.CancelFunc
			if timeout > 0 {
				runCtx, cancelRun = context.WithTimeout(runCtx, timeout)
				defer cancelRun()
			}
			runIn := runtime.RunInput{
				SessionID: sessionID,
				Blocks:    blocks,
				Model:     model,
				Reasoning: parsedReasoning,
				NoPersist: noSession,
			}
			if noSession {
				runIn.SessionStore = store.NewEphemeralStore()
			}

			if len(schemaBytes) > 0 {
				typedRes, runErr := runHeadlessWithSchema(runCtx, h.Agent, runIn, schemaBytes, resolvedSchema)
				if flush != nil {
					flush()
				}
				var res *runtime.RunResult
				if typedRes != nil {
					res = typedRes.Result
				}
				ce := classifySchemaRunError(typedRes, runErr)
				switch outFormat {
				case FormatJSON:
					return writeHeadlessJSONResult(stdout, res, typedRes, ce, model, noSession, jsonWarnings)
				case FormatStreamJSON:
					if ce != nil {
						var sr runtime.StopReason
						if res != nil {
							sr = res.StopReason
						}
						streamSink.CloseWithError(ce, sr, res)
						return ce
					}
					return nil
				default:
					if ce != nil {
						return ce
					}
					fmt.Fprintln(stdout, strings.TrimSpace(typedRes.Raw))
					return nil
				}
			}

			res, runErr := h.Run(runCtx, runIn)
			if flush != nil {
				flush()
			}
			var ce *Error
			if runErr != nil {
				ce = classifyError(runErr)
			} else if rerr := headlessRunError(res); rerr != nil {
				ce = classifyError(rerr)
			}

			switch outFormat {
			case FormatJSON:
				return writeHeadlessJSONResult(stdout, res, nil, ce, model, noSession, jsonWarnings)
			case FormatStreamJSON:
				if ce != nil {
					var sr runtime.StopReason
					if res != nil {
						sr = res.StopReason
					}
					streamSink.CloseWithError(ce, sr, res)
					return ce
				}
				return nil
			default:
				if ce != nil {
					return ce
				}
				return nil
			}
		},
	}

	f := cmd.Flags()
	f.StringVarP(&promptText, "prompt", "p", "", "Run a single non-interactive prompt (use '-' for stdin)")
	f.StringVar(&format, "format", "text", "Output format for -p mode: text, json, or stream-json")
	f.StringVarP(&model, "model", "m", "", "Model in llm/model format")
	f.StringVar(&reasoning, "reasoning", string(runtime.DefaultReasoning), "Reasoning effort: none|low|medium|high|max")
	f.StringVar(&cwd, "cwd", "", "Working directory")
	f.BoolVar(&noWorkspace, "no-workspace", false, "Disable workspace tools, bash, and temporary workspace creation")
	f.StringVar(&sessionID, "session-id", "", "Session ID (or unique prefix) to open or create")
	f.BoolVarP(&continueLast, "continue", "c", false, "Continue the most recent saved session")
	f.StringVar(&forkFrom, "fork", "", "Fork a new independent session from an existing session ID (or unique prefix)")
	f.BoolVar(&noSession, "no-session", false, "Do not persist this run to the session store")
	f.StringVar(&permissionMode, "permission-mode", "", "Permission restriction level: readonly|supervised|standard|permissive")
	f.StringVar(&rulesPath, "permission-rules", "", "Path to permission rules JSON (default: .axle/permissions.json, then ~/.config/axle/permissions.json)")
	f.StringVar(&rulesPath, "policy-config", "", "Deprecated alias for --permission-rules")
	_ = f.MarkHidden("policy-config")
	f.StringArrayVar(&extraDirs, "add-dir", nil, "Additional writable directories")
	f.StringArrayVar(&skillsDirs, "skills-dir", nil, "Additional Agent Skills directories")
	f.StringArrayVarP(&imagePaths, "image", "i", nil, "Attach image file(s)")
	f.StringVar(&mcpConfigJSON, "mcp-config", "", "Inline JSON MCP server configuration")
	f.StringVar(&systemPrompt, "system-prompt", "", "Inline static system instructions")
	f.StringVar(&systemPromptFile, "system-prompt-file", "", "Load static system instructions from file")
	f.StringVar(&outputSchema, "output-schema", "", "JSON Schema string or file path for validated structured JSON output (-p mode)")
	f.IntVar(&maxSteps, "max-steps", 0, "Maximum reasoning steps per run (0 uses runtime default 64)")
	f.IntVar(&maxTotalTokens, "max-total-tokens", 0, "Maximum cumulative token budget per run (0 disables cap)")
	f.DurationVar(&timeout, "max-duration", 0, "Wall-clock timeout for a run, e.g. 2m or 30s (0 disables)")
	f.DurationVar(&timeout, "timeout", 0, "Deprecated alias for --max-duration")
	_ = f.MarkHidden("timeout")
	f.StringVar(&dumpContext, "dump-context", "", "Dump each step's assembled LLM context to a directory (or '-' for stderr in -p mode; also AXLE_DUMP_CONTEXT)")
	f.CountVarP(&verbosity, "verbose", "v", "Headless verbosity to stderr: -v progress, -vv detailed tools, -vvv raw thinking & args")
	f.BoolVarP(&showVersion, "version", "V", false, "Print axle version and exit")

	cmd.AddCommand(
		newSetupCmd(),
		newACPCmd(),
		newModelsCmd(),
		newSessionsCmd(),
		newSkillsCmd(),
		newMCPCmd(),
		newConfigCmd(),
	)
	return cmd
}

func buildDumpContextInterceptor(target string, allowStderr bool) (runtime.ModelInterceptor, error) {
	return buildDumpContextInterceptorTo(target, allowStderr, os.Stderr)
}

func buildDumpContextInterceptorTo(target string, allowStderr bool, stderr io.Writer) (runtime.ModelInterceptor, error) {
	target = strings.TrimSpace(target)
	if target == "-" {
		if !allowStderr {
			return nil, fmt.Errorf("--dump-context - is only supported in headless (-p) or acp mode; pass a directory path for TUI")
		}
		return observe.DumpToWriter(stderr, observe.FormatOptions{}), nil
	}
	abs, err := normalizeCLIPath(target)
	if err != nil {
		return nil, fmt.Errorf("invalid --dump-context %q: %w", target, err)
	}
	return observe.DumpToDir(abs, observe.FormatOptions{}), nil
}

func buildInputBlocks(text string, imagePaths []string, cwd string) ([]runtime.ContentBlock, error) {
	var blocks []runtime.ContentBlock
	if strings.TrimSpace(text) != "" {
		blocks = append(blocks, runtime.TextBlock(text))
	}
	images, err := workspace.ImageFileBlocks(imagePaths, workspace.ImageFileOptions{Root: cwd})
	if err != nil {
		return nil, err
	}
	return append(blocks, images...), nil
}

func resolveCLICwd(explicitCwd string) (string, string, error) {
	if explicit := strings.TrimSpace(explicitCwd); explicit != "" {
		abs, err := normalizeCLIPath(explicit)
		if err != nil {
			return "", "", fmt.Errorf("invalid --cwd %q: %w", explicitCwd, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return "", "", fmt.Errorf("invalid --cwd %q: %w", explicitCwd, err)
		}
		if !info.IsDir() {
			return "", "", fmt.Errorf("invalid --cwd %q: not a directory", explicitCwd)
		}
		return abs, "", nil
	}
	wd, err := os.Getwd()
	if err != nil || strings.TrimSpace(wd) == "" {
		return "", "using isolated temp workspace (pass --cwd to mount a directory)", nil
	}
	abs, err := filepath.Abs(wd)
	if err == nil {
		wd = filepath.Clean(abs)
	}
	if host.IsBroadWorkspaceRoot(wd) {
		return "", "using isolated temp workspace (running in home/root; pass --cwd to mount a directory)", nil
	}
	return wd, "", nil
}

func normalizeCLIPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~"+string(filepath.Separator)) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				p = home
			} else {
				p = filepath.Join(home, p[2:])
			}
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func noWorkspaceRules(mode permission.Mode) host.LoadedRules {
	if mode == "" {
		mode = permission.ModeStandard
	}
	preset, ok := permission.Preset(mode)
	if !ok {
		preset, _ = permission.Preset(permission.ModeStandard)
		mode = permission.ModeStandard
	}
	return host.LoadedRules{
		Rules:     &preset,
		ModeLabel: string(mode),
	}
}

func missingProviderHint() string {
	cfgPath := "~/.config/axle/config.toml"
	if p, err := axlecfg.ConfigPath(); err == nil && p != "" {
		cfgPath = tui.ShortenHome(p)
	}
	return fmt.Sprintf("run `axle setup`, set %s, or edit %s", strings.Join(llmprovider.APIKeyEnvNames(), " / "), cfgPath)
}

func missingProviderMessage() string {
	return "no LLM provider configured; " + missingProviderHint()
}

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// suggestUnknownSubcommand catches mistyped or common single-word subcommands
// (such as "axle init" or "axle modles") before positional-prompt fallback silently
// sends them to the LLM.
func suggestUnknownSubcommand(root *cobra.Command, arg string) (string, bool) {
	w := strings.TrimSpace(arg)
	if w == "" || strings.ContainsAny(w, " \t\n") {
		return "", false
	}
	for _, r := range w {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return "", false
		}
	}
	lower := strings.ToLower(w)
	switch lower {
	case "init", "login", "auth", "configure":
		return "`axle setup`", true
	case "version":
		return "`axle --version`", true
	case "model":
		return "`axle models`", true
	}
	if root == nil {
		return "", false
	}
	bestName := ""
	bestDist := 3
	for _, sub := range root.Commands() {
		if sub.Hidden {
			continue
		}
		name := sub.Name()
		if d := levenshteinDistance(lower, name); d > 0 && d < bestDist && d <= max(len(name)/2, 1) {
			bestDist = d
			bestName = name
		}
	}
	if bestName != "" {
		return fmt.Sprintf("`axle %s`", bestName), true
	}
	return "", false
}

func levenshteinDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = min(prev[j]+1, min(curr[j-1]+1, prev[j-1]+cost))
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}
