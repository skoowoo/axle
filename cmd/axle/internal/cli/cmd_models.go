package cli

import (
	"fmt"
	"sort"
	"strings"

	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/host"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/runtime"
	"github.com/spf13/cobra"
)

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
			router := host.BuildRouter(cfg, Version)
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
				fmt.Fprintf(stderr, "No configured providers found. Set %s, or ~/.config/axle/config.toml.\n", strings.Join(llmprovider.APIKeyEnvNames(), ", "))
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
