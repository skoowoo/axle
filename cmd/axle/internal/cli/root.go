package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/cmd/axle/internal/acp"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/tool"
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
		shellConfigPath  string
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
		Short:         "Lightweight, integrable, code-extensible AI agent harness",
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
			if cmd.Flags().Changed("prompt") && len(args) > 0 {
				return usageError("cannot pass positional prompt arguments together with -p/--prompt", "")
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
			if !cfg.HasProvider() {
				if isOneShot {
					return authError("no model provider configured", missingProviderHint())
				}
				startupNotices = append(startupNotices, missingProviderMessage())
			}

			var (
				resolvedCwd     string
				wsNotice        string
				shellCfg        *workspace.AgshConfig
				modeLabel       string
				loadedShellPath string
			)
			if noWorkspace {
				if parsedPermMode != "" {
					modeLabel = string(parsedPermMode)
				} else {
					modeLabel = string(permission.ModeStandard)
				}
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

				var shellFC agsh.FileConfig
				shellFC, modeLabel, loadedShellPath, err = resolveShellConfig(shellConfigPath, resolvedCwd)
				if err != nil {
					return configError(fmt.Sprintf("invalid shell config: %v", err), "", err)
				}
				if loadedShellPath == "" && parsedPermMode != "" {
					if preset, ok := permission.FileConfig(parsedPermMode); ok {
						shellFC = preset
						modeLabel = string(parsedPermMode)
					}
				}
				var shellPathRules []agsh.PathRule
				if loadedShellPath != "" {
					shellPathRules = append(shellPathRules, agsh.PathRule{
						Name:   "deny:write:active-agsh-config",
						Action: agsh.Deny,
						Op:     agsh.FileWrite,
						Path:   loadedShellPath,
						Reason: "modifying active agsh policy config is denied",
					})
				}
				shellCfg = &workspace.AgshConfig{FileConfig: &shellFC, PathRules: shellPathRules}
			}

			var sink runtime.EventSink
			var flush func()
			var approver runtime.Approver
			var prompter tool.QuestionPrompter
			var bridge *tui.Bridge
			var textSink *headlessTextSink
			var streamSink *headlessStreamJSONSink
			var ctxRecorder *prompt.ContextRecorder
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
				ctxRecorder = prompt.NewContextRecorder()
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
				approver = headlessPolicyApprover()
			}

			if !noSession && (forkFrom != "" || sessionID != "" || continueLast) {
				st, serr := axlecfg.OpenSessionStore(cfg)
				if serr != nil {
					return configError(fmt.Sprintf("open session store: %v", serr), "", serr)
				}
				if st != nil {
					resolved, rerr := resolveCLISessionID(cmd.Context(), st, sessionID, forkFrom, continueLast)
					if rerr != nil {
						return sessionError(rerr.Error(), rerr)
					}
					sessionID = resolved
				}
			}

			h, err := BuildHarness(cmd.Context(), HarnessParams{
				Version:           Version,
				Config:            cfg,
				Cwd:               resolvedCwd,
				DisableWorkspace:  noWorkspace,
				DisableSession:    noSession,
				ExtraDirs:         extraDirs,
				SkillsDirs:        skillsDirs,
				Model:             model,
				Reasoning:         parsedReasoning,
				PermissionMode:    parsedPermMode,
				Shell:             shellCfg,
				Instructions:      instructions,
				MCPServers:        mcpServers,
				Approver:          approver,
				QuestionPrompter:  prompter,
				Sink:              sink,
				ModelInterceptors: modelInterceptors,
				MaxSteps:          maxSteps,
				MaxTotalTokens:    maxTotalTokens,
				Timeout:           timeout,
			})
			if err != nil {
				return err
			}
			rt := h
			defer rt.Close()

			if !noWorkspace && loadedShellPath != "" && parsedPermMode != "" {
				if merr := rt.SetPermissionMode(parsedPermMode); merr != nil {
					return merr
				}
				modeLabel = string(parsedPermMode)
			}

			if bridge != nil {
				persistPath := loadedShellPath
				if persistPath == "" {
					persistPath, _ = axlecfg.AgshConfigPath()
				}
				var saveFn func(string) error
				if persistPath != "" {
					saveFn = func(scopeKey string) error {
						return axlecfg.SaveAgshAllow(persistPath, scopeKey)
					}
				}
				eng := rt.AgshEngine()
				bridge.BindPolicy(tui.PolicyHooks{
					ConfigPath: loadedShellPath,
					AllowSession: func(scopeKey string) {
						applyScopeToAgsh(eng, scopeKey)
					},
					AllowAlways: saveFn,
					IsReadOnlyTool: func(name string, raw json.RawMessage) bool {
						return permission.IsReadOnlyToolCallWithEngine(eng, name, raw)
					},
				})
			}
			if textSink != nil {
				textSink.SetPolicyEngine(rt.AgshEngine())
			}

			if !isOneShot {
				jsonl, _ := rt.Store.(*session.JSONLStore)
				return tui.Run(tui.Config{
					Agent:           rt.Agent,
					Router:          rt.Router,
					Store:           jsonl,
					MCP:             rt.MCP,
					Bridge:          bridge,
					ContextRecorder: ctxRecorder,
					Cwd:             resolvedCwd,
					SessionID:       sessionID,
					Model:           model,
					Reasoning:       parsedReasoning,
					PermissionMode:  modeLabel,
					StartupNotices:  startupNotices,
					OnModelChange:   axlecfg.SaveDefaultModel,
				})
			}

			if rt.MCP != nil {
				for _, st := range rt.MCP.FailedStatuses() {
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

			blocks, err := buildInputBlocks(promptText, imagePaths)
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

			if len(schemaBytes) > 0 {
				typedRes, runErr := runHeadlessWithSchema(runCtx, rt.Agent, runIn, schemaBytes, resolvedSchema)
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
						sr := ""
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

			res, runErr := rt.Agent.Run(runCtx, runIn)
			if flush != nil {
				flush()
			}
			var ce *CLIError
			if runErr != nil {
				ce = classifyCLIError(runErr)
			} else if rerr := headlessRunError(res); rerr != nil {
				ce = classifyCLIError(rerr)
			}

			switch outFormat {
			case FormatJSON:
				return writeHeadlessJSONResult(stdout, res, nil, ce, model, noSession, jsonWarnings)
			case FormatStreamJSON:
				if ce != nil {
					sr := ""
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
	f.StringVarP(&model, "model", "m", "", "Model in provider/model format")
	f.StringVar(&reasoning, "reasoning", string(runtime.DefaultReasoning), "Reasoning effort: none|low|medium|high|max")
	f.StringVar(&cwd, "cwd", "", "Working directory")
	f.BoolVar(&noWorkspace, "no-workspace", false, "Disable workspace tools, bash, and temporary workspace creation")
	f.StringVar(&sessionID, "session-id", "", "Session ID (or unique prefix) to open or create")
	f.BoolVarP(&continueLast, "continue", "c", false, "Continue the most recent saved session")
	f.StringVar(&forkFrom, "fork", "", "Fork a new independent session from an existing session ID (or unique prefix)")
	f.BoolVar(&noSession, "no-session", false, "Do not persist this run to the session store")
	f.StringVar(&permissionMode, "permission-mode", "", "Permission restriction level: readonly|supervised|standard|permissive")
	f.StringVar(&shellConfigPath, "shell-config", "", "Path to agsh JSON security config (default: .axle/agsh.json, then ~/.config/axle/agsh.json)")
	f.StringArrayVar(&extraDirs, "add-dir", nil, "Additional allowed directories")
	f.StringArrayVar(&skillsDirs, "skills-dir", nil, "Additional Agent Skills directories")
	f.StringArrayVarP(&imagePaths, "image", "i", nil, "Attach image file(s)")
	f.StringVar(&mcpConfigJSON, "mcp-config", "", "Inline JSON MCP server configuration")
	f.StringVar(&systemPrompt, "system-prompt", "", "Inline static system instructions")
	f.StringVar(&systemPromptFile, "system-prompt-file", "", "Load static system instructions from file")
	f.StringVar(&outputSchema, "output-schema", "", "JSON Schema string or file path for validated structured JSON output (-p mode)")
	f.IntVar(&maxSteps, "max-steps", 0, "Maximum reasoning steps per run (0 uses runtime default 64)")
	f.IntVar(&maxTotalTokens, "max-total-tokens", 0, "Maximum cumulative token budget per run (0 disables cap)")
	f.DurationVar(&timeout, "timeout", 0, "Wall-clock timeout for headless runs, e.g. 2m or 30s (0 disables)")
	f.StringVar(&dumpContext, "dump-context", "", "Dump each step's assembled LLM context to a directory (or '-' for stderr in -p mode; also AXLE_DUMP_CONTEXT)")
	f.CountVarP(&verbosity, "verbose", "v", "Headless verbosity to stderr: -v progress, -vv detailed tools, -vvv raw thinking & args")
	f.BoolVarP(&showVersion, "version", "V", false, "Print axle version and exit")

	cmd.AddCommand(
		newACPCmd(),
		newModelsCmd(),
		newSessionsCmd(),
		newSkillsCmd(),
		newMCPCmd(),
		newConfigCmd(),
	)
	return cmd
}

func newACPCmd() *cobra.Command {
	var dumpContext string
	cmd := &cobra.Command{
		Use:   "acp",
		Short: "Run as an ACP (Agent Client Protocol) JSON-RPC 2.0 server over stdio",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := axlecfg.LoadStrict()
			if err != nil {
				return err
			}
			var acpInterceptors []runtime.ModelInterceptor
			dumpTarget := strings.TrimSpace(dumpContext)
			if dumpTarget == "" {
				dumpTarget = strings.TrimSpace(os.Getenv("AXLE_DUMP_CONTEXT"))
			}
			if dumpTarget != "" {
				ic, derr := buildDumpContextInterceptor(dumpTarget, true)
				if derr != nil {
					return derr
				}
				acpInterceptors = append(acpInterceptors, ic)
			}
			factory := func(ctx context.Context, sc acp.SessionConfig) (*runtime.Agent, func(), error) {
				mcpList := make([]mcpclient.ServerConfig, 0, len(sc.MCPServers))
				for _, ms := range sc.MCPServers {
					envMap := map[string]string{}
					for _, kv := range ms.Env {
						envMap[kv.Name] = kv.Value
					}
					mcpList = append(mcpList, mcpclient.ServerConfig{
						Name:                ms.Name,
						Type:                ms.Type,
						URL:                 ms.URL,
						Headers:             ms.Headers,
						Command:             ms.Command,
						Args:                ms.Args,
						Env:                 envMap,
						AllowTools:          ms.AllowTools,
						DenyTools:           ms.DenyTools,
						EnableNotifications: ms.EnableNotifications,
						TimeoutSeconds:      ms.TimeoutSeconds,
					})
				}
				approver := sc.Approver
				if sc.ApprovalMode == "suspend" {
					approver = runtime.SuspendApprover()
				}
				var shellCfg *workspace.AgshConfig
				var loadedPath string
				if fc, _, lp, serr := resolveShellConfig("", sc.Cwd); serr == nil {
					loadedPath = lp
					if loadedPath == "" && sc.PermissionMode != "" {
						if preset, ok := permission.FileConfig(sc.PermissionMode); ok {
							fc = preset
						}
					}
					shellCfg = &workspace.AgshConfig{
						FileConfig: &fc,
					}
					if loadedPath != "" {
						shellCfg.PathRules = []agsh.PathRule{{
							Name:   "deny:write:active-agsh-config",
							Action: agsh.Deny,
							Op:     agsh.FileWrite,
							Path:   loadedPath,
							Reason: "modifying active agsh policy config is denied",
						}}
					}
				}
				model := sc.Model
				if model == "" {
					model = cfg.DefaultModel
				}
				rt, err := BuildHarness(ctx, HarnessParams{
					Version:           Version,
					Config:            cfg,
					Cwd:               sc.Cwd,
					ExtraDirs:         sc.ExtraWritableDirs,
					SkillsDirs:        sc.SkillsDirs,
					Model:             model,
					Reasoning:         sc.Reasoning,
					PermissionMode:    sc.PermissionMode,
					Shell:             shellCfg,
					Instructions:      sc.Instructions,
					MCPServers:        mcpList,
					Approver:          approver,
					Sink:              sc.Sink,
					ModelInterceptors: acpInterceptors,
				})
				if err != nil {
					return nil, nil, err
				}
				if loadedPath != "" && sc.PermissionMode != "" && sc.PermissionMode != permission.ModeStandard {
					if merr := rt.SetPermissionMode(sc.PermissionMode); merr != nil {
						_ = rt.Close()
						return nil, nil, merr
					}
				}
				if sc.RegisterMCP != nil && rt.MCP != nil {
					mgr := rt.MCP
					sc.RegisterMCP(func() []acp.MCPServerInfo {
						statuses := mgr.Statuses()
						out := make([]acp.MCPServerInfo, 0, len(statuses))
						for _, st := range statuses {
							var toolNames []string
							for _, tl := range mgr.ServerTools(st.Name) {
								toolNames = append(toolNames, tl.Spec().Name)
							}
							out = append(out, acp.MCPServerInfo{
								Name:      st.Name,
								Transport: st.Transport,
								Connected: st.Connected,
								ToolCount: st.ToolCount,
								LatencyMs: st.LatencyMs,
								Error:     st.Error,
								Tools:     toolNames,
							})
						}
						return out
					})
				}
				if sc.RegisterModeSetter != nil {
					sc.RegisterModeSetter(rt.SetPermissionMode)
				}
				return rt.Agent, func() { _ = rt.Close() }, nil
			}
			srv := acp.NewServer(Version, factory, os.Stdin, os.Stdout)
			srv.SetDefaultModel(cfg.DefaultModel)
			if store, err := axlecfg.OpenSessionStore(cfg); err == nil {
				srv.SetSessionAdmin(acpSessionAdmin{store: store})
			}
			router := BuildRouter(cfg)
			srv.SetModelLister(func(ctx context.Context) ([]runtime.ModelInfo, error) {
				listCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				return router.ListModels(listCtx)
			})
			return srv.Serve(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&dumpContext, "dump-context", "", "Dump each step's assembled LLM context to a directory (or '-' for stderr; also AXLE_DUMP_CONTEXT)")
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
		return prompt.DumpToWriter(stderr, prompt.DebugOptions{}), nil
	}
	abs, err := normalizeCLIPath(target)
	if err != nil {
		return nil, fmt.Errorf("invalid --dump-context %q: %w", target, err)
	}
	return prompt.DumpToDir(abs, prompt.DebugOptions{}), nil
}

func newModelsCmd() *cobra.Command {
	var (
		format string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "models",
		Short: "List available models across configured providers",
		RunE: func(cmd *cobra.Command, _ []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			cfg, err := axlecfg.LoadStrict()
			if err != nil {
				return configError("failed to load config", "", err)
			}
			stdout := cmd.OutOrStdout()
			stderr := cmd.ErrOrStderr()
			router := BuildRouter(cfg)
			list, fetchErrs := router.ListModelsReport(cmd.Context())
			if outFormat == FormatJSON {
				if list == nil {
					list = []runtime.ModelInfo{}
				}
				return writeJSONDoc(stdout, list)
			}
			if len(fetchErrs) > 0 {
				ids := make([]string, 0, len(fetchErrs))
				for id := range fetchErrs {
					ids = append(ids, id)
				}
				sort.Strings(ids)
				for _, id := range ids {
					fmt.Fprintf(stderr, "warning: failed to fetch live models from %s (%v); showing static presets\n", id, fetchErrs[id])
				}
			}
			if len(list) == 0 {
				fmt.Fprintf(stderr, "No configured providers found. Set %s, or ~/.config/axle/config.toml.\n", strings.Join(provider.APIKeyEnvNames(), ", "))
				return nil
			}
			for _, m := range list {
				marker := ""
				if m.ID == cfg.DefaultModel {
					marker = " (default)"
				}
				fmt.Fprintf(stdout, "%-36s %s%s\n", m.ID, m.Label, marker)
			}
			return nil
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

func buildInputBlocks(text string, imagePaths []string) ([]runtime.ContentBlock, error) {
	var blocks []runtime.ContentBlock
	if strings.TrimSpace(text) != "" {
		blocks = append(blocks, runtime.TextBlock(text))
	}
	images, err := workspace.ImageFileBlocks(imagePaths, workspace.ImageFileOptions{})
	if err != nil {
		return nil, err
	}
	return append(blocks, images...), nil
}

func resolveCLISessionID(ctx context.Context, st *session.JSONLStore, sessionID, forkFrom string, continueLast bool) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	forkFrom = strings.TrimSpace(forkFrom)
	if forkFrom != "" {
		srcID, err := st.ResolveID(forkFrom)
		if err != nil {
			return "", err
		}
		return st.Fork(ctx, srcID, "", sessionID)
	}
	if sessionID != "" {
		resolved, err := st.ResolveID(sessionID)
		if err == nil {
			return resolved, nil
		}
		if errors.Is(err, session.ErrSessionNotFound) {
			return sessionID, nil
		}
		return "", err
	}
	if continueLast {
		if latest, err := st.LatestID(); err == nil && latest != "" {
			return latest, nil
		}
	}
	return "", nil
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
	if isBroadWorkspaceRoot(wd) {
		return "", "using isolated temp workspace (running in home/root; pass --cwd to mount a directory)", nil
	}
	return wd, "", nil
}

func isBroadWorkspaceRoot(dir string) bool {
	clean := filepath.Clean(dir)
	if filepath.Dir(clean) == clean {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if clean == filepath.Clean(home) {
			return true
		}
	}
	return false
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

func missingProviderHint() string {
	cfgPath := "~/.config/axle/config.toml"
	if p, err := axlecfg.ConfigPath(); err == nil && p != "" {
		cfgPath = shortenPathForCLI(p)
	}
	return fmt.Sprintf("set %s or edit %s", strings.Join(provider.APIKeyEnvNames(), " / "), cfgPath)
}

func missingProviderMessage() string {
	return "no model provider configured; " + missingProviderHint()
}

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}
