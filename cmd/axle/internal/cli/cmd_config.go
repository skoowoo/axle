package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/host"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/provider"
	"github.com/spf13/cobra"
)

func newConfigCmd() *cobra.Command {
	var (
		format string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect or update axle configuration (defaults to show)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			return runConfigShow(cmd.OutOrStdout(), cmd.ErrOrStderr(), outFormat)
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	cmd.AddCommand(newConfigShowCmd(), newConfigPathCmd(), newConfigSetModelCmd())
	return cmd
}

func newConfigPathCmd() *cobra.Command {
	var (
		format string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "path",
		Short: "Print config.toml file path",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			p, err := axlecfg.ConfigPath()
			if err != nil {
				return configError("resolve config path", "", err)
			}
			if outFormat == FormatJSON {
				return writeJSONDoc(cmd.OutOrStdout(), map[string]string{"path": p})
			}
			fmt.Fprintln(cmd.OutOrStdout(), p)
			return nil
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

type configProviderView struct {
	ID         string `json:"id"`
	Configured bool   `json:"configured"`
	APIKey     string `json:"apiKey,omitempty"`
	Source     string `json:"source,omitempty"`
	BaseURL    string `json:"baseUrl,omitempty"`
}

type configMCPView struct {
	Name   string `json:"name"`
	Target string `json:"target"`
}

type configShowView struct {
	ConfigFile       string               `json:"configFile"`
	ConfigFileExists bool                 `json:"configFileExists"`
	DataDir          string               `json:"dataDir"`
	DefaultModel     string               `json:"defaultModel"`
	Policy           string               `json:"policy,omitempty"`
	Providers        []configProviderView `json:"providers"`
	MCPServers       []configMCPView      `json:"mcpServers,omitempty"`
	Warning          string               `json:"warning,omitempty"`
}

func newConfigShowCmd() *cobra.Command {
	var (
		format string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Show effective configuration (with API keys masked)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			return runConfigShow(cmd.OutOrStdout(), cmd.ErrOrStderr(), outFormat)
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

func runConfigShow(stdout, stderr io.Writer, outFormat OutputFormat) error {
	cfg, loadErr := axlecfg.LoadStrict()
	p, _ := axlecfg.ConfigPath()
	fileExists := false
	if p != "" {
		if _, err := os.Stat(p); err == nil {
			fileExists = true
		}
	}

	var policyDesc string
	wd, _ := os.Getwd()
	if _, modeLabel, loadedShellPath, serr := host.ResolvePolicyFile("", wd); serr == nil {
		policyDesc = modeLabel + " (built-in default)"
		if loadedShellPath != "" {
			policyDesc = fmt.Sprintf("%s (%s)", modeLabel, tui.ShortenHome(loadedShellPath))
		}
	}

	rc := cfg.RouterConfig(nil)
	providers := make([]configProviderView, 0)
	for _, bp := range provider.BuiltinProviders() {
		ep, _ := rc.Endpoint(bp.ID)
		if bp.NeedsBaseURL && ep.BaseURL == "" {
			continue
		}
		fromEnv := bp.APIKeyEnv != "" && os.Getenv(bp.APIKeyEnv) != ""
		configured := ep.APIKey != "" || (bp.NeedsBaseURL && ep.BaseURL != "")
		pv := configProviderView{
			ID:         bp.ID,
			Configured: configured,
			BaseURL:    ep.BaseURL,
		}
		if ep.APIKey != "" {
			pv.APIKey = maskKey(ep.APIKey)
			if fromEnv {
				pv.Source = "env"
			} else {
				pv.Source = "config"
			}
		} else if configured {
			if bp.ID == "compat" && os.Getenv("AXLE_COMPAT_BASE_URL") != "" {
				pv.Source = "env"
			} else {
				pv.Source = "config"
			}
		}
		providers = append(providers, pv)
	}

	servers := axlecfg.MergeMCPServers(cfg.MCPServers, nil)
	mcpViews := make([]configMCPView, 0, len(servers))
	for _, sc := range servers {
		target := sc.URL
		if target == "" {
			target = strings.TrimSpace(sc.Command + " " + strings.Join(sc.Args, " "))
		}
		mcpViews = append(mcpViews, configMCPView{Name: sc.Name, Target: target})
	}

	if outFormat == FormatJSON {
		view := configShowView{
			ConfigFile:       p,
			ConfigFileExists: fileExists,
			DataDir:          cfg.DataDir,
			DefaultModel:     cfg.DefaultModel,
			Policy:           policyDesc,
			Providers:        providers,
			MCPServers:       mcpViews,
		}
		if loadErr != nil {
			view.Warning = loadErr.Error()
		}
		return writeJSONDoc(stdout, view)
	}

	if loadErr != nil {
		fmt.Fprintf(stderr, "warning: %v\n", loadErr)
	}
	cfgStatus := p
	if p != "" && !fileExists {
		cfgStatus += " (not created yet)"
	}
	fmt.Fprintf(stdout, "config_file:   %s\n", cfgStatus)
	fmt.Fprintf(stdout, "data_dir:      %s\n", cfg.DataDir)
	fmt.Fprintf(stdout, "default_model: %s\n", cfg.DefaultModel)
	if policyDesc != "" {
		fmt.Fprintf(stdout, "shell_policy:  %s\n", policyDesc)
	}
	fmt.Fprintln(stdout, "\nproviders:")
	for _, pv := range providers {
		printProviderLine(stdout, pv)
	}
	if len(mcpViews) > 0 {
		fmt.Fprintln(stdout, "\nmcp_servers:")
		for _, mv := range mcpViews {
			fmt.Fprintf(stdout, "  %-16s %s\n", mv.Name, mv.Target)
		}
	}
	return nil
}

func newConfigSetModelCmd() *cobra.Command {
	var (
		format string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "set-model <provider/model>",
		Short: "Persist default_model in config.toml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			model := strings.TrimSpace(args[0])
			prov, name, ok := strings.Cut(model, "/")
			if !ok || strings.TrimSpace(prov) == "" || strings.TrimSpace(name) == "" {
				return usageError(
					fmt.Sprintf("invalid model %q (expected provider/model format)", model),
					"run `axle models` to list available model IDs",
				)
			}
			if err := axlecfg.SaveDefaultModel(model); err != nil {
				return configError("failed to save default model", "", err)
			}
			if outFormat == FormatJSON {
				return writeJSONDoc(cmd.OutOrStdout(), map[string]any{
					"ok":           true,
					"defaultModel": model,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "default_model = %s\n", model)
			return nil
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

func printProviderLine(w io.Writer, pv configProviderView) {
	status := "not configured"
	if pv.Configured {
		src := pv.Source
		if src == "" {
			src = "config"
		}
		if pv.APIKey != "" {
			status = fmt.Sprintf("%s (%s)", pv.APIKey, src)
		} else {
			status = fmt.Sprintf("configured, no key (%s)", src)
		}
	}
	if pv.BaseURL != "" {
		status += "  base=" + pv.BaseURL
	}
	fmt.Fprintf(w, "  %-12s %s\n", pv.ID, status)
}

func maskKey(k string) string {
	if len(k) <= 8 {
		return "****"
	}
	return k[:4] + "…" + k[len(k)-4:]
}
