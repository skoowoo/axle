package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/acp"
	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/tui"
	"github.com/spf13/cobra"
)

const Version = "0.1.0-dev"

var imageExtMIME = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
}

func NewRootCmd() *cobra.Command {
	var (
		promptText       string
		format           string
		model            string
		reasoning        string
		cwd              string
		sessionID        string
		continueLast     bool
		noSession        bool
		permMode         string
		extraDirs        []string
		skillsDirs       []string
		imagePaths       []string
		mcpConfigJSON    string
		appendPromptFile string
		systemPromptFile string
		showThinking     bool
	)

	cmd := &cobra.Command{
		Use:           "axle",
		Short:         "Lightweight, integrable, code-extensible AI agent harness",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := LoadConfig()
			if model == "" {
				model = cfg.DefaultModel
			}

			var hostInstr string
			replaceBase := false
			if systemPromptFile != "" {
				b, err := os.ReadFile(systemPromptFile)
				if err != nil {
					return err
				}
				hostInstr = string(b)
				replaceBase = true
			} else if appendPromptFile != "" {
				b, err := os.ReadFile(appendPromptFile)
				if err != nil {
					return err
				}
				hostInstr = string(b)
			}

			mcpServers, err := ParseMCPConfigJSON(mcpConfigJSON)
			if err != nil {
				return fmt.Errorf("invalid --mcp-config: %w", err)
			}

			isOneShot := cmd.Flags().Changed("prompt") || len(args) > 0 || !isTerminal(os.Stdin)
			if isOneShot && promptText == "" {
				if len(args) > 0 {
					promptText = strings.Join(args, " ")
				} else if !isTerminal(os.Stdin) {
					b, err := io.ReadAll(os.Stdin)
					if err != nil {
						return err
					}
					promptText = strings.TrimSpace(string(b))
				}
			}

			mode := defaultPermissionMode(isOneShot, permMode)

			var sink agent.EventSink
			var flush func()
			var approver agent.Approver
			var bridge *tui.Bridge
			if !isOneShot {
				bridge = tui.NewBridge()
				sink = bridge.Sink()
				if mode == permission.ModeSafe {
					approver = bridge.Approver()
				}
			} else if format == "json" {
				js := newHeadlessJSONSink(os.Stdout, noSession)
				sink = js
				flush = js.Flush
			} else {
				sink = newHeadlessTextSink(showThinking)
			}
			if isOneShot && mode == permission.ModeSafe {
				approver = headlessSafeApprover()
			}

			if continueLast && sessionID == "" && !noSession {
				if st, serr := OpenSessionStore(cfg); serr == nil && st != nil {
					if latest, lerr := st.LatestSessionID(); lerr == nil && latest != "" {
						sessionID = latest
					}
				}
			}

			resolvedCwd := cwd
			if resolvedCwd == "" {
				resolvedCwd, _ = os.Getwd()
			}

			ag, router, store, cleanup, err := BuildAgent(cmd.Context(), BuildAgentParams{
				Version:          Version,
				Config:           cfg,
				Cwd:              resolvedCwd,
				ExtraDirs:        extraDirs,
				SkillsDirs:       skillsDirs,
				Model:            model,
				Reasoning:        agent.ReasoningEffort(reasoning),
				PermissionMode:   mode,
				HostInstructions: hostInstr,
				ReplaceBase:      replaceBase,
				MCPServers:       mcpServers,
				Approver:         approver,
				Sink:             sink,
			})
			if err != nil {
				return err
			}
			defer cleanup()

			if !isOneShot {
				return tui.Run(tui.Config{
					Agent:          ag,
					Router:         router,
					Store:          store,
					Bridge:         bridge,
					Cwd:            resolvedCwd,
					SessionID:      sessionID,
					Model:          model,
					Reasoning:      agent.ReasoningEffort(reasoning),
					PermissionMode: string(mode),
					OnModelChange:  SaveDefaultModel,
				})
			}

			blocks, err := buildInputBlocks(promptText, imagePaths)
			if err != nil {
				return err
			}
			if len(blocks) == 0 {
				return fmt.Errorf("empty prompt")
			}
			res, err := ag.Run(cmd.Context(), agent.RunInput{
				SessionID: sessionID,
				Blocks:    blocks,
				Model:     model,
				Reasoning: agent.ReasoningEffort(reasoning),
				NoPersist: noSession,
			})
			if flush != nil {
				flush()
			}
			if err == nil && format != "json" {
				fmt.Fprintln(os.Stdout)
			}
			if err != nil {
				return err
			}
			return headlessRunError(res)
		},
	}

	f := cmd.Flags()
	f.StringVarP(&promptText, "prompt", "p", "", "Run a single non-interactive prompt")
	f.StringVar(&format, "format", "text", "Output format for -p mode: text or json")
	f.StringVarP(&model, "model", "m", "", "Model in provider/model format")
	f.StringVar(&reasoning, "reasoning", "default", "Reasoning effort: default|off|minimal|low|medium|high|xhigh|max")
	f.StringVar(&cwd, "cwd", "", "Working directory")
	f.StringVar(&sessionID, "session-id", "", "Session ID to open or create")
	f.BoolVarP(&continueLast, "continue", "c", false, "Continue the most recent saved session")
	f.BoolVar(&noSession, "no-session", false, "Do not persist this run to the session store")
	f.StringVar(&permMode, "permission-mode", "", "Tool permission mode: safe|bypass|readonly (headless default: readonly)")
	f.StringArrayVar(&extraDirs, "add-dir", nil, "Additional allowed directories")
	f.StringArrayVar(&skillsDirs, "skills-dir", nil, "Additional Agent Skills directories")
	f.StringArrayVarP(&imagePaths, "image", "i", nil, "Attach image file(s)")
	f.StringVar(&mcpConfigJSON, "mcp-config", "", "Inline JSON MCP server configuration")
	f.StringVar(&appendPromptFile, "append-system-prompt-file", "", "Append host instructions from file")
	f.StringVar(&systemPromptFile, "system-prompt-file", "", "Replace base system prompt from file")
	f.BoolVar(&showThinking, "show-thinking", false, "Print model thinking to stderr in -p text mode")

	cmd.AddCommand(
		newACPCmd(),
		newModelsCmd(),
		newSessionsCmd(),
		newSkillsCmd(),
		newMCPCmd(),
		newConfigCmd(),
		newVersionCmd(),
	)
	return cmd
}

func newACPCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "acp",
		Short: "Run as an ACP (Agent Client Protocol) JSON-RPC 2.0 server over stdio",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := LoadConfig()
			factory := func(ctx context.Context, sc acp.SessionConfig) (*agent.Agent, func(), error) {
				mcpList := make([]mcpclient.ServerConfig, 0, len(sc.MCPServers))
				for _, ms := range sc.MCPServers {
					envMap := map[string]string{}
					for _, kv := range ms.Env {
						envMap[kv.Name] = kv.Value
					}
					mcpList = append(mcpList, mcpclient.ServerConfig{
						Name:    ms.Name,
						Type:    ms.Type,
						URL:     ms.URL,
						Headers: ms.Headers,
						Command: ms.Command,
						Args:    ms.Args,
						Env:     envMap,
					})
				}
				ag, _, _, cleanup, err := BuildAgent(ctx, BuildAgentParams{
					Version:          Version,
					Config:           cfg,
					Cwd:              sc.Cwd,
					ExtraDirs:        sc.ExtraAllowedDirs,
					SkillsDirs:       sc.SkillsDirs,
					Model:            sc.Model,
					Reasoning:        sc.Reasoning,
					PermissionMode:   sc.PermissionMode,
					HostInstructions: sc.HostInstructions,
					ReplaceBase:      sc.ReplaceBase,
					MCPServers:       mcpList,
					Approver:         sc.Approver,
					Sink:             sc.Sink,
				})
				return ag, cleanup, err
			}
			srv := acp.NewServer(Version, factory, os.Stdin, os.Stdout)
			return srv.Serve(cmd.Context())
		},
	}
}

func newModelsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "models",
		Short: "List available models across configured providers",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := LoadConfig()
			router := BuildRouter(cfg)
			list, err := router.ListModels(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				if list == nil {
					list = []agent.ModelInfo{}
				}
				b, err := json.MarshalIndent(list, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(b))
				return nil
			}
			if len(list) == 0 {
				fmt.Fprintln(os.Stderr, "No configured providers found. Set DEEPSEEK_API_KEY, ANTHROPIC_API_KEY, OPENAI_API_KEY, GEMINI_API_KEY, or ~/.config/axle/config.toml.")
				return nil
			}
			for _, m := range list {
				fmt.Fprintf(os.Stdout, "%-36s %s\n", m.ID, m.Label)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output models as JSON")
	return cmd
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print axle version",
		Run: func(_ *cobra.Command, _ []string) {
			fmt.Fprintln(os.Stdout, Version)
		},
	}
}

const maxImageBytes = 10 << 20

func buildInputBlocks(text string, imagePaths []string) ([]agent.ContentBlock, error) {
	var blocks []agent.ContentBlock
	if strings.TrimSpace(text) != "" {
		blocks = append(blocks, agent.TextBlock(text))
	}
	for _, p := range imagePaths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		if len(data) > maxImageBytes {
			return nil, fmt.Errorf("image %s exceeds %d bytes", p, maxImageBytes)
		}
		mime := sniffImageMIME(data)
		if mime == "" {
			ext := strings.ToLower(filepath.Ext(p))
			mime = imageExtMIME[ext]
		}
		if mime == "" {
			return nil, fmt.Errorf("unsupported image format: %s", p)
		}
		blocks = append(blocks, agent.ImageBase64Block(mime, base64.StdEncoding.EncodeToString(data)))
	}
	return blocks, nil
}

func sniffImageMIME(data []byte) string {
	if len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n" {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg"
	}
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return "image/gif"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	return ""
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return (st.Mode() & os.ModeCharDevice) != 0
}
