package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/host"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/runtime"
	"github.com/spf13/cobra"
)

func newSetupCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "setup",
		Short: "Interactive setup wizard to connect an AI provider",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			stdin, _ := cmd.InOrStdin().(*os.File)
			stdout, _ := cmd.OutOrStdout().(*os.File)
			if !isTerminal(stdin) || !isTerminal(stdout) {
				return usageError(
					"axle setup requires an interactive terminal",
					missingProviderHint(),
				)
			}

			cfg, err := axlecfg.LoadStrict()
			if err != nil {
				return configError("failed to load config", "", err)
			}

			res, err := runInteractiveSetup(cfg, false)
			if err != nil {
				return configError("setup failed", "", err)
			}
			if res.Cancelled || !res.Completed {
				fmt.Fprintln(cmd.OutOrStdout(), "Setup cancelled.")
				return nil
			}
			printSetupSuccess(cmd.OutOrStdout(), res, false)
			return nil
		},
	}
}

func runInteractiveSetup(cfg axlecfg.Config, autoTriggered bool) (tui.SetupResult, error) {
	cfgPath, _ := axlecfg.ConfigPath()
	configured := configuredProviderSet(cfg)

	return tui.RunSetup(tui.SetupConfig{
		Providers:     llmprovider.BuiltinProviders(),
		Configured:    configured,
		ConfigPath:    cfgPath,
		AutoTriggered: autoTriggered,
		Probe: func(ctx context.Context, setup tui.ProviderSetup) ([]runtime.ModelInfo, error) {
			return probeSetupProvider(ctx, setup)
		},
		Save: func(setup tui.ProviderSetup) error {
			return axlecfg.SaveProvider(axlecfg.ProviderSetup{
				ProviderID:   setup.ProviderID,
				APIKey:       setup.APIKey,
				BaseURL:      setup.BaseURL,
				Model:        setup.Model,
				DefaultModel: setup.DefaultModel,
			})
		},
	})
}

func configuredProviderSet(cfg axlecfg.Config) map[string]bool {
	rc := cfg.RouterConfig(nil)
	out := make(map[string]bool)
	for _, bp := range llmprovider.BuiltinProviders() {
		ep, _ := rc.Endpoint(bp.ID)
		if bp.NeedsBaseURL {
			if strings.TrimSpace(ep.BaseURL) != "" {
				out[bp.ID] = true
			}
		} else if strings.TrimSpace(ep.APIKey) != "" {
			out[bp.ID] = true
		}
	}
	return out
}

func probeSetupProvider(ctx context.Context, setup tui.ProviderSetup) ([]runtime.ModelInfo, error) {
	var probeCfg axlecfg.Config
	switch setup.ProviderID {
	case "deepseek":
		probeCfg.DeepSeek.APIKey = setup.APIKey
	case "anthropic":
		probeCfg.Anthropic.APIKey = setup.APIKey
	case "openai":
		probeCfg.OpenAI.APIKey = setup.APIKey
	case "gemini":
		probeCfg.Gemini.APIKey = setup.APIKey
	case "opencode-go":
		probeCfg.OpenCodeGo.APIKey = setup.APIKey
	case "compat":
		probeCfg.Compat.BaseURL = setup.BaseURL
		probeCfg.Compat.APIKey = setup.APIKey
		probeCfg.Compat.Model = setup.Model
	default:
		return nil, fmt.Errorf("unknown provider %q", setup.ProviderID)
	}
	router := host.BuildRouter(probeCfg, Version)
	models, fetchErrs := router.ListModelsReport(ctx)
	if perr := fetchErrs[setup.ProviderID]; perr != nil {
		return nil, perr
	}
	prefix := setup.ProviderID + "/"
	filtered := make([]runtime.ModelInfo, 0, len(models))
	for _, m := range models {
		if strings.HasPrefix(m.ID, prefix) {
			filtered = append(filtered, m)
		}
	}
	if len(filtered) == 0 {
		return nil, fmt.Errorf("provider returned no available models")
	}
	return filtered, nil
}

func printSetupSuccess(w io.Writer, res tui.SetupResult, enteringTUI bool) {
	cfgPath := "~/.config/axle/config.toml"
	if p, err := axlecfg.ConfigPath(); err == nil && p != "" {
		cfgPath = tui.ShortenHome(p)
	}
	note := ""
	if res.SavedAnyway {
		note = " (saved without live verification)"
	}
	fmt.Fprintf(w, "✓ Saved to %s · default model: %s%s\n", cfgPath, res.DefaultModel, note)
	if !enteringTUI {
		fmt.Fprintln(w, "Next: run `axle` to open your workbench, or `axle -p \"...\"` for quick tasks.")
	}
}
