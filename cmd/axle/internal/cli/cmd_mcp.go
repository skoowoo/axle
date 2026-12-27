package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/runtime"
	"github.com/spf13/cobra"
)

func newMCPCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Manage configured MCP servers and check connectivity",
	}
	cmd.AddCommand(
		newMCPListCmd(),
		newMCPAddCmd(),
		newMCPRemoveCmd(),
		newMCPStatusCmd(),
	)
	return cmd
}

func newMCPListCmd() *cobra.Command {
	var (
		format  string
		asJSON  bool
		verbose bool
	)
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List configured MCP servers from config.toml",
		RunE: func(cmd *cobra.Command, _ []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			stderr := cmd.ErrOrStderr()
			cfg, err := axlecfg.LoadStrict()
			if err != nil {
				return configError("failed to load config", "", err)
			}
			servers := axlecfg.MergeMCPServers(cfg.MCPServers, nil)
			if outFormat == FormatJSON {
				if servers == nil {
					servers = []mcpclient.ServerConfig{}
				}
				return writeJSONDoc(stdout, servers)
			}
			if len(servers) == 0 {
				fmt.Fprintln(stderr, "No MCP servers configured. Use `axle mcp add <name> --url <url>` or `axle mcp add <name> -- <cmd...>`.")
				return nil
			}
			renderMCPServerList(stdout, servers, verbose, shouldStyleWriter(stdout))
			return nil
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show headers, env keys, tool filters, and timeout settings")
	return cmd
}

func newMCPAddCmd() *cobra.Command {
	var (
		url           string
		transportType string
		headers       []string
		envs          []string
		allowTools    []string
		denyTools     []string
		timeoutSec    int
		notifications bool
		format        string
		asJSON        bool
	)
	cmd := &cobra.Command{
		Use:   "add <name> [--url <url> | -- <command> [args...]]",
		Short: "Add or update an MCP server in config.toml",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			name := strings.TrimSpace(args[0])
			if name == "" {
				return usageError("server name is required", "")
			}
			if url != "" && len(args) >= 2 {
				return usageError("cannot specify both --url and a stdio command", "use either --url <url> or -- <command> [args...]")
			}
			sc := mcpclient.ServerConfig{
				Name:                name,
				AllowTools:          allowTools,
				DenyTools:           denyTools,
				TimeoutSeconds:      timeoutSec,
				EnableNotifications: notifications,
			}
			switch {
			case url != "":
				kind := strings.ToLower(strings.TrimSpace(transportType))
				if kind == "" {
					kind = "auto"
				}
				switch kind {
				case "auto", "http", "sse":
					sc.Type = kind
				default:
					return usageError(fmt.Sprintf("invalid --type %q for URL server (want auto, http, or sse)", transportType), "")
				}
				sc.URL = url
				if len(headers) > 0 {
					parsed, perr := parseKVSliceStrict("--header", headers)
					if perr != nil {
						return perr
					}
					sc.Headers = parsed
				}
			case len(args) >= 2:
				sc.Type = "stdio"
				sc.Command = args[1]
				if len(args) > 2 {
					sc.Args = args[2:]
				}
				if len(envs) > 0 {
					parsed, perr := parseKVSliceStrict("--env", envs)
					if perr != nil {
						return perr
					}
					sc.Env = parsed
				}
			default:
				return usageError("specify --url <url> or -- <command> [args...]", "")
			}
			if err := axlecfg.SaveMCPServer(sc); err != nil {
				return configError("failed to save MCP server", "", err)
			}
			if outFormat == FormatJSON {
				return writeJSONDoc(stdout, map[string]any{
					"ok":     true,
					"server": sc,
				})
			}
			fmt.Fprintf(stdout, "saved MCP server %s (%s)\n", sc.Name, sc.Type)
			return nil
		},
	}
	cmd.Flags().StringVar(&url, "url", "", "HTTP/SSE MCP server URL")
	cmd.Flags().StringVar(&transportType, "type", "", "Transport for URL servers: auto (default), http, or sse")
	cmd.Flags().StringArrayVar(&headers, "header", nil, "HTTP header in Key=Value format (repeatable)")
	cmd.Flags().StringArrayVar(&envs, "env", nil, "Environment variable in Key=Value format for stdio servers (repeatable)")
	cmd.Flags().StringArrayVar(&allowTools, "allow-tool", nil, "Allowed tool name or glob pattern (repeatable)")
	cmd.Flags().StringArrayVar(&denyTools, "deny-tool", nil, "Denied tool name or glob pattern (repeatable)")
	cmd.Flags().IntVar(&timeoutSec, "timeout", 0, "Per-call/connect timeout in seconds")
	cmd.Flags().BoolVar(&notifications, "notifications", false, "Enable standalone SSE stream for server-initiated notifications")
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

func newMCPRemoveCmd() *cobra.Command {
	var (
		format string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:     "remove <name>",
		Aliases: []string{"rm", "delete"},
		Short:   "Remove an MCP server from config.toml",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			removed, err := axlecfg.RemoveMCPServer(args[0])
			if err != nil {
				return configError("failed to remove MCP server", "", err)
			}
			if !removed {
				return usageError(fmt.Sprintf("MCP server %q not found", args[0]), "")
			}
			if outFormat == FormatJSON {
				return writeJSONDoc(stdout, map[string]any{
					"ok":      true,
					"removed": args[0],
				})
			}
			fmt.Fprintf(stdout, "removed MCP server %s\n", args[0])
			return nil
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

type mcpStatusDetail struct {
	mcpclient.ServerStatus
	Tools []runtime.ToolSpec `json:"tools,omitempty"`
}

func newMCPStatusCmd() *cobra.Command {
	var (
		format        string
		asJSON        bool
		verbose       bool
		mcpConfigJSON string
	)
	cmd := &cobra.Command{
		Use:     "status [server-name]",
		Aliases: []string{"test", "ping", "inspect"},
		Short:   "Probe configured MCP server(s) concurrently (use -v to expand exposed tools)",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			stderr := cmd.ErrOrStderr()
			servers, err := loadFilteredMCPServers(mcpConfigJSON, args)
			if err != nil {
				return err
			}
			if len(servers) == 0 {
				if outFormat == FormatJSON {
					return writeJSONDoc(stdout, []mcpclient.ServerStatus{})
				}
				fmt.Fprintln(stderr, "No MCP servers configured.")
				return nil
			}
			mgr, err := mcpclient.Connect(cmd.Context(), Version, servers, mcpclient.ConnectOptions{BestEffort: true})
			if err != nil {
				return err
			}
			defer mgr.Close()

			statuses := mgr.Statuses()
			failed := mgr.FailedStatuses()

			var details []mcpStatusDetail
			if verbose {
				details = make([]mcpStatusDetail, 0, len(statuses))
				for _, st := range statuses {
					d := mcpStatusDetail{ServerStatus: st}
					if st.Connected {
						for _, tl := range mgr.ServerTools(st.Name) {
							d.Tools = append(d.Tools, tl.Spec())
						}
					}
					details = append(details, d)
				}
			}

			if outFormat == FormatJSON {
				if verbose {
					if err := writeJSONDoc(stdout, details); err != nil {
						return err
					}
				} else {
					if err := writeJSONDoc(stdout, statuses); err != nil {
						return err
					}
				}
				if len(failed) > 0 {
					return reportedError(ExitRuntime, fmt.Errorf("%d of %d MCP server(s) failed to connect", len(failed), len(statuses)))
				}
				return nil
			}
			if verbose {
				renderMCPStatusDetails(stdout, details, shouldStyleWriter(stdout), writerContentWidth(stdout))
			} else {
				renderMCPStatuses(stdout, statuses, shouldStyleWriter(stdout))
			}
			if len(failed) > 0 {
				return reportedError(ExitRuntime, fmt.Errorf("%d of %d MCP server(s) failed to connect", len(failed), len(statuses)))
			}
			return nil
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Expand exposed tools for connected servers")
	cmd.Flags().StringVar(&mcpConfigJSON, "mcp-config", "", "Inline JSON MCP server configuration")
	return cmd
}

func loadFilteredMCPServers(mcpConfigJSON string, args []string) ([]mcpclient.ServerConfig, error) {
	cfg, err := axlecfg.LoadStrict()
	if err != nil {
		return nil, configError("failed to load config", "", err)
	}
	inline, err := axlecfg.ParseMCPConfigJSON(mcpConfigJSON)
	if err != nil {
		return nil, usageError(fmt.Sprintf("invalid --mcp-config: %v", err), "")
	}
	servers := axlecfg.MergeMCPServers(cfg.MCPServers, inline)
	if len(args) == 1 {
		var filtered []mcpclient.ServerConfig
		for _, sc := range servers {
			if sc.Name == args[0] {
				filtered = append(filtered, sc)
			}
		}
		if len(filtered) == 0 {
			return nil, usageError(fmt.Sprintf("MCP server %q not found", args[0]), "")
		}
		servers = filtered
	}
	return servers, nil
}

func renderMCPServerList(w io.Writer, servers []mcpclient.ServerConfig, verbose, styled bool) {
	var th tui.Theme
	if styled {
		th = tui.DefaultTheme()
	}
	render := func(st lipgloss.Style, s string) string {
		if !styled {
			return s
		}
		return st.Render(s)
	}

	unit := "servers"
	if len(servers) == 1 {
		unit = "server"
	}
	fmt.Fprintln(w, render(th.Muted.Bold(true), fmt.Sprintf("MCP Servers · %d %s", len(servers), unit)))
	fmt.Fprintln(w)

	for i, sc := range servers {
		if i > 0 {
			fmt.Fprintln(w)
		}
		kind := strings.ToLower(strings.TrimSpace(sc.Type))
		target := sc.URL
		if target != "" {
			if kind == "" {
				kind = "auto"
			}
		} else {
			kind = "stdio"
			target = strings.TrimSpace(sc.Command + " " + strings.Join(sc.Args, " "))
		}
		fmt.Fprintf(w, "  %s  %s\n", render(th.Accent.Bold(true), sc.Name), render(th.Muted, "["+kind+"]"))
		fmt.Fprintf(w, "    %s\n", render(th.Muted, target))
		if verbose {
			if len(sc.Headers) > 0 {
				fmt.Fprintf(w, "    %s %s\n", render(th.Muted, "headers:"), strings.Join(sortedKeys(sc.Headers), ", "))
			}
			if len(sc.Env) > 0 {
				fmt.Fprintf(w, "    %s %s\n", render(th.Muted, "env:"), strings.Join(sortedKeys(sc.Env), ", "))
			}
			if len(sc.AllowTools) > 0 {
				fmt.Fprintf(w, "    %s %s\n", render(th.Muted, "allow_tools:"), strings.Join(sc.AllowTools, ", "))
			}
			if len(sc.DenyTools) > 0 {
				fmt.Fprintf(w, "    %s %s\n", render(th.Muted, "deny_tools:"), strings.Join(sc.DenyTools, ", "))
			}
			if sc.TimeoutSeconds > 0 {
				fmt.Fprintf(w, "    %s %ds\n", render(th.Muted, "timeout:"), sc.TimeoutSeconds)
			}
		}
	}
}

func renderMCPStatuses(w io.Writer, statuses []mcpclient.ServerStatus, styled bool) {
	var th tui.Theme
	if styled {
		th = tui.DefaultTheme()
	}
	render := func(st lipgloss.Style, s string) string {
		if !styled {
			return s
		}
		return st.Render(s)
	}

	nameW := 0
	for _, st := range statuses {
		if n := ansi.StringWidth(st.Name); n > nameW {
			nameW = n
		}
	}
	if nameW > 24 {
		nameW = 24
	}

	// Print connected servers first and failed/offline servers at the bottom right above the summary.
	ordered := make([]mcpclient.ServerStatus, 0, len(statuses))
	for _, st := range statuses {
		if st.Connected {
			ordered = append(ordered, st)
		}
	}
	for _, st := range statuses {
		if !st.Connected {
			ordered = append(ordered, st)
		}
	}

	okCount, failCount := 0, 0
	for _, st := range ordered {
		pad := strings.Repeat(" ", max(nameW-ansi.StringWidth(st.Name)+2, 2))
		if st.Connected {
			okCount++
			badge := render(th.Success, "✓")
			if !styled {
				badge = "ok  "
			}
			fmt.Fprintf(w, "%s %s%s%s\n", badge, render(th.Bold, st.Name), pad, render(th.Muted, formatMCPStatusMeta(st)))
			continue
		}
		failCount++
		badge := render(th.Danger, "✗")
		if !styled {
			badge = "FAIL"
		}
		fmt.Fprintf(w, "%s %s%s%s\n", badge, render(th.Danger.Bold(true), st.Name), pad, render(th.Danger, st.Error))
	}

	fmt.Fprintln(w)
	summary := fmt.Sprintf("%d connected, %d failed (%d total)", okCount, failCount, len(statuses))
	if failCount > 0 {
		fmt.Fprintln(w, render(th.Danger, summary))
	} else {
		fmt.Fprintln(w, render(th.Success, summary))
	}
}

func renderMCPStatusDetails(w io.Writer, details []mcpStatusDetail, styled bool, width int) {
	var th tui.Theme
	if styled {
		th = tui.DefaultTheme()
	}
	render := func(st lipgloss.Style, s string) string {
		if !styled {
			return s
		}
		return st.Render(s)
	}
	if width <= 0 {
		width = 88
	}
	descWidth := max(width-6, 36)

	okCount, failCount := 0, 0
	for i, d := range details {
		if i > 0 {
			fmt.Fprintln(w)
		}
		if !d.Connected {
			failCount++
			badge := render(th.Danger, "✗")
			if !styled {
				badge = "FAIL"
			}
			fmt.Fprintf(w, "%s %s  %s\n", badge, render(th.Danger.Bold(true), d.Name), render(th.Danger, d.Error))
			continue
		}
		okCount++
		badge := render(th.Success, "✓")
		if !styled {
			badge = "ok  "
		}
		fmt.Fprintf(w, "%s %s  %s\n", badge, render(th.Bold, d.Name), render(th.Muted, formatMCPStatusMeta(d.ServerStatus)))

		if len(d.Tools) > 0 {
			fmt.Fprintf(w, "  %s\n", render(th.Muted.Bold(true), fmt.Sprintf("tools (%d)", len(d.Tools))))
			for _, sp := range d.Tools {
				displayName := sp.Name
				if remote, _ := sp.Meta["mcp_tool"].(string); remote != "" {
					displayName = remote
				}
				line := "    " + render(th.Accent.Bold(true), displayName)
				if sp.ReadOnly {
					line += "  " + render(th.Success, "[readonly]")
				}
				if dest, _ := sp.Meta["destructiveHint"].(bool); dest {
					line += "  " + render(th.Danger, "[destructive]")
				}
				fmt.Fprintln(w, line)
				if strings.TrimSpace(sp.Description) != "" {
					for _, dl := range wrapWords(sp.Description, descWidth, 2) {
						fmt.Fprintln(w, "      "+dl)
					}
				}
			}
		}
	}

	fmt.Fprintln(w)
	summary := fmt.Sprintf("%d connected, %d failed (%d total)", okCount, failCount, len(details))
	if failCount > 0 {
		fmt.Fprintln(w, render(th.Danger, summary))
	} else {
		fmt.Fprintln(w, render(th.Success, summary))
	}
}

func formatMCPStatusMeta(st mcpclient.ServerStatus) string {
	var meta []string
	if st.Transport != "" {
		meta = append(meta, st.Transport)
	}
	meta = append(meta, fmt.Sprintf("%d tools", st.ToolCount))
	if st.LatencyMs > 0 {
		meta = append(meta, fmt.Sprintf("%dms", st.LatencyMs))
	}
	return strings.Join(meta, " · ")
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func parseKVSliceStrict(flagName string, items []string) (map[string]string, error) {
	out := make(map[string]string, len(items))
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, usageError(fmt.Sprintf("invalid %s %q: expected Key=Value format", flagName, item), "")
		}
		out[k] = strings.TrimSpace(v)
	}
	return out, nil
}
