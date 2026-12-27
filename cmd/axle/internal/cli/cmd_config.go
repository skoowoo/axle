package cli

import (
	"fmt"
	"os"
	"strings"

	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/provider"
	"github.com/spf13/cobra"
)

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect or update axle configuration",
	}
	cmd.AddCommand(newConfigPathCmd(), newConfigShowCmd(), newConfigSetModelCmd())
	return cmd
}

func newConfigPathCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "path",
		Short: "Print config.toml file path",
		RunE: func(_ *cobra.Command, _ []string) error {
			p, err := axlecfg.ConfigPath()
			if err != nil {
				return err
			}
			fmt.Fprintln(os.Stdout, p)
			return nil
		},
	}
}

func newConfigShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show effective configuration (with API keys masked)",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, loadErr := axlecfg.LoadStrict()
			if loadErr != nil {
				fmt.Fprintf(os.Stderr, "warning: %v\n", loadErr)
			}
			p, _ := axlecfg.ConfigPath()
			fmt.Fprintf(os.Stdout, "config_file:   %s\n", p)
			fmt.Fprintf(os.Stdout, "data_dir:      %s\n", cfg.DataDir)
			fmt.Fprintf(os.Stdout, "default_model: %s\n", cfg.DefaultModel)
			wd, _ := os.Getwd()
			if _, modeLabel, loadedShellPath, serr := resolveShellConfig("", wd); serr == nil {
				policyDesc := modeLabel + " (built-in default)"
				if loadedShellPath != "" {
					policyDesc = fmt.Sprintf("%s (%s)", modeLabel, shortenPathForCLI(loadedShellPath))
				}
				fmt.Fprintf(os.Stdout, "shell_policy:  %s\n", policyDesc)
			}
			fmt.Fprintln(os.Stdout, "\nproviders:")
			rc := cfg.RouterConfig(nil)
			for _, bp := range provider.BuiltinProviders() {
				ep, _ := rc.Endpoint(bp.ID)
				if bp.NeedsBaseURL && ep.BaseURL == "" {
					continue
				}
				fromEnv := bp.APIKeyEnv != "" && os.Getenv(bp.APIKeyEnv) != ""
				printProviderLine(bp.ID, ep.APIKey, ep.BaseURL, fromEnv)
			}
			servers := axlecfg.MergeMCPServers(cfg.MCPServers, nil)
			if len(servers) > 0 {
				fmt.Fprintln(os.Stdout, "\nmcp_servers:")
				for _, sc := range servers {
					target := sc.URL
					if target == "" {
						target = strings.TrimSpace(sc.Command + " " + strings.Join(sc.Args, " "))
					}
					fmt.Fprintf(os.Stdout, "  %-16s %s\n", sc.Name, target)
				}
			}
			return nil
		},
	}
}

func newConfigSetModelCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set-model <provider/model>",
		Short: "Persist default_model in config.toml",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			model := strings.TrimSpace(args[0])
			if model == "" {
				return fmt.Errorf("model must not be empty")
			}
			if err := axlecfg.SaveDefaultModel(model); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "default_model = %s\n", model)
			return nil
		},
	}
}

func printProviderLine(name, key, baseURL string, fromEnv bool) {
	status := "not configured"
	if key != "" {
		src := "config"
		if fromEnv {
			src = "env"
		}
		status = fmt.Sprintf("%s (%s)", maskKey(key), src)
	}
	if baseURL != "" {
		status += "  base=" + baseURL
	}
	fmt.Fprintf(os.Stdout, "  %-12s %s\n", name, status)
}

func maskKey(k string) string {
	if len(k) <= 8 {
		return "****"
	}
	return k[:4] + "…" + k[len(k)-4:]
}
