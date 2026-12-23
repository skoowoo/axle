package cli

import (
	"fmt"
	"os"
	"strings"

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
			p, err := ConfigPath()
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
			cfg := LoadConfig()
			p, _ := ConfigPath()
			fmt.Fprintf(os.Stdout, "config_file:   %s\n", p)
			fmt.Fprintf(os.Stdout, "data_dir:      %s\n", cfg.DataDir)
			fmt.Fprintf(os.Stdout, "default_model: %s\n", cfg.DefaultModel)
			fmt.Fprintln(os.Stdout, "\nproviders:")
			printProviderLine("deepseek", cfg.DeepSeek.APIKey, cfg.DeepSeek.BaseURL, os.Getenv("DEEPSEEK_API_KEY") != "")
			printProviderLine("anthropic", cfg.Anthropic.APIKey, cfg.Anthropic.BaseURL, os.Getenv("ANTHROPIC_API_KEY") != "")
			printProviderLine("openai", cfg.OpenAI.APIKey, cfg.OpenAI.BaseURL, os.Getenv("OPENAI_API_KEY") != "")
			printProviderLine("google", cfg.Google.APIKey, cfg.Google.BaseURL, os.Getenv("GEMINI_API_KEY") != "")
			if cfg.Compat.BaseURL != "" {
				printProviderLine("compat", cfg.Compat.APIKey, cfg.Compat.BaseURL, os.Getenv("AXLE_COMPAT_API_KEY") != "")
			}
			servers := MergeMCPServers(cfg.MCPServers, nil)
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
			if err := SaveDefaultModel(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "default_model = %s\n", args[0])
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
