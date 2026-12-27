package cli

import (
	"encoding/json"
	"fmt"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"io"
	"os"
	"sort"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/runtime"
	"github.com/spf13/cobra"
)

func newMCPCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Manage configured MCP servers and inspect their tools, resources, and prompts",
	}
	cmd.AddCommand(
		newMCPListCmd(),
		newMCPAddCmd(),
		newMCPRemoveCmd(),
		newMCPStatusCmd(),
		newMCPToolsCmd(),
		newMCPResourcesCmd(),
		newMCPPromptsCmd(),
	)
	return cmd
}

func newMCPListCmd() *cobra.Command {
	var (
		asJSON  bool
		verbose bool
	)
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List configured MCP servers from config.toml",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := axlecfg.LoadStrict()
			if err != nil {
				return err
			}
			servers := axlecfg.MergeMCPServers(cfg.MCPServers, nil)
			if asJSON {
				if servers == nil {
					servers = []mcpclient.ServerConfig{}
				}
				b, err := json.MarshalIndent(servers, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(b))
				return nil
			}
			if len(servers) == 0 {
				fmt.Fprintln(os.Stderr, "No MCP servers configured. Use `axle mcp add <name> --url <url>` or `axle mcp add <name> -- <cmd...>`.")
				return nil
			}
			renderMCPServerList(os.Stdout, servers, verbose, shouldStyleStdout())
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output MCP servers as JSON")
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
	)
	cmd := &cobra.Command{
		Use:   "add <name> [--url <url> | -- <command> [args...]]",
		Short: "Add or update an MCP server in config.toml",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" {
				return fmt.Errorf("server name is required")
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
					return fmt.Errorf("invalid --type %q for URL server (want auto, http, or sse)", transportType)
				}
				sc.URL = url
				if len(headers) > 0 {
					sc.Headers = parseKVSlice(headers)
				}
			case len(args) >= 2:
				sc.Type = "stdio"
				sc.Command = args[1]
				if len(args) > 2 {
					sc.Args = args[2:]
				}
				if len(envs) > 0 {
					sc.Env = parseKVSlice(envs)
				}
			default:
				return fmt.Errorf("specify --url <url> or -- <command> [args...]")
			}
			if err := axlecfg.SaveMCPServer(sc); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "saved MCP server %s (%s)\n", sc.Name, sc.Type)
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
	return cmd
}

func newMCPRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "remove <name>",
		Aliases: []string{"rm", "delete"},
		Short:   "Remove an MCP server from config.toml",
		Args:    cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			removed, err := axlecfg.RemoveMCPServer(args[0])
			if err != nil {
				return err
			}
			if !removed {
				return fmt.Errorf("MCP server %q not found", args[0])
			}
			fmt.Fprintf(os.Stdout, "removed MCP server %s\n", args[0])
			return nil
		},
	}
}

func newMCPStatusCmd() *cobra.Command {
	var (
		asJSON        bool
		mcpConfigJSON string
	)
	cmd := &cobra.Command{
		Use:     "status [server-name]",
		Aliases: []string{"test", "ping"},
		Short:   "Probe configured MCP server(s) concurrently and report connectivity",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			servers, err := loadFilteredMCPServers(mcpConfigJSON, args)
			if err != nil {
				return err
			}
			if len(servers) == 0 {
				fmt.Fprintln(os.Stderr, "No MCP servers configured.")
				return nil
			}
			mgr, err := mcpclient.Connect(cmd.Context(), Version, servers, mcpclient.ConnectOptions{BestEffort: true})
			if err != nil {
				return err
			}
			defer mgr.Close()

			statuses := mgr.Statuses()
			if asJSON {
				b, err := json.MarshalIndent(statuses, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(b))
			} else {
				renderMCPStatuses(os.Stdout, statuses, shouldStyleStdout())
			}

			failed := mgr.FailedStatuses()
			if len(failed) > 0 {
				return fmt.Errorf("%d of %d MCP server(s) failed to connect", len(failed), len(statuses))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output server statuses as JSON")
	cmd.Flags().StringVar(&mcpConfigJSON, "mcp-config", "", "Inline JSON MCP server configuration")
	return cmd
}

func newMCPToolsCmd() *cobra.Command {
	var (
		asJSON        bool
		verbose       bool
		mcpConfigJSON string
	)
	cmd := &cobra.Command{
		Use:   "tools [server-name]",
		Short: "Connect to configured MCP server(s) and list exposed tools",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			servers, err := loadFilteredMCPServers(mcpConfigJSON, args)
			if err != nil {
				return err
			}
			if len(servers) == 0 {
				fmt.Fprintln(os.Stderr, "No MCP servers configured.")
				return nil
			}
			mgr, err := mcpclient.Connect(cmd.Context(), Version, servers, mcpclient.ConnectOptions{BestEffort: true})
			if err != nil {
				return err
			}
			defer mgr.Close()

			if asJSON {
				tools := mgr.RemoteTools()
				specs := make([]runtime.ToolSpec, 0, len(tools))
				for _, t := range tools {
					specs = append(specs, t.Spec())
				}
				b, err := json.MarshalIndent(specs, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(b))
				return nil
			}
			renderMCPToolsByServer(os.Stdout, mgr, verbose, shouldStyleStdout(), cliContentWidth())
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output tool specs as JSON")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show full tool descriptions and exposed names")
	cmd.Flags().StringVar(&mcpConfigJSON, "mcp-config", "", "Inline JSON MCP server configuration")
	return cmd
}

func newMCPResourcesCmd() *cobra.Command {
	var (
		asJSON        bool
		mcpConfigJSON string
	)
	cmd := &cobra.Command{
		Use:     "resources [server-name]",
		Aliases: []string{"res"},
		Short:   "List resources and URI templates exposed by connected MCP server(s)",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			servers, err := loadFilteredMCPServers(mcpConfigJSON, args)
			if err != nil {
				return err
			}
			if len(servers) == 0 {
				fmt.Fprintln(os.Stderr, "No MCP servers configured.")
				return nil
			}
			mgr, err := mcpclient.Connect(cmd.Context(), Version, servers, mcpclient.ConnectOptions{BestEffort: true})
			if err != nil {
				return err
			}
			defer mgr.Close()

			for _, st := range mgr.FailedStatuses() {
				fmt.Fprintf(os.Stderr, "warning: MCP %s failed to connect: %s\n", st.Name, st.Error)
			}
			resources, _ := mgr.ListResources(cmd.Context())
			templates, _ := mgr.ListResourceTemplates(cmd.Context())

			if asJSON {
				payload := struct {
					Resources []mcpclient.ResourceInfo         `json:"resources"`
					Templates []mcpclient.ResourceTemplateInfo `json:"templates"`
				}{
					Resources: resources,
					Templates: templates,
				}
				if payload.Resources == nil {
					payload.Resources = []mcpclient.ResourceInfo{}
				}
				if payload.Templates == nil {
					payload.Templates = []mcpclient.ResourceTemplateInfo{}
				}
				b, err := json.MarshalIndent(payload, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(b))
				return nil
			}
			if len(resources) == 0 && len(templates) == 0 {
				fmt.Fprintln(os.Stderr, "No MCP resources exposed.")
				return nil
			}
			renderMCPResources(os.Stdout, resources, templates, shouldStyleStdout(), cliContentWidth())
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output resources as JSON")
	cmd.Flags().StringVar(&mcpConfigJSON, "mcp-config", "", "Inline JSON MCP server configuration")
	return cmd
}

func newMCPPromptsCmd() *cobra.Command {
	var (
		asJSON        bool
		mcpConfigJSON string
	)
	cmd := &cobra.Command{
		Use:   "prompts [server-name]",
		Short: "List prompt templates exposed by connected MCP server(s)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			servers, err := loadFilteredMCPServers(mcpConfigJSON, args)
			if err != nil {
				return err
			}
			if len(servers) == 0 {
				fmt.Fprintln(os.Stderr, "No MCP servers configured.")
				return nil
			}
			mgr, err := mcpclient.Connect(cmd.Context(), Version, servers, mcpclient.ConnectOptions{BestEffort: true})
			if err != nil {
				return err
			}
			defer mgr.Close()

			for _, st := range mgr.FailedStatuses() {
				fmt.Fprintf(os.Stderr, "warning: MCP %s failed to connect: %s\n", st.Name, st.Error)
			}
			prompts, _ := mgr.ListPrompts(cmd.Context())
			if asJSON {
				if prompts == nil {
					prompts = []mcpclient.PromptInfo{}
				}
				b, err := json.MarshalIndent(prompts, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(b))
				return nil
			}
			if len(prompts) == 0 {
				fmt.Fprintln(os.Stderr, "No MCP prompts exposed.")
				return nil
			}
			renderMCPPrompts(os.Stdout, prompts, shouldStyleStdout(), cliContentWidth())
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output prompts as JSON")
	cmd.Flags().StringVar(&mcpConfigJSON, "mcp-config", "", "Inline JSON MCP server configuration")
	return cmd
}

func loadFilteredMCPServers(mcpConfigJSON string, args []string) ([]mcpclient.ServerConfig, error) {
	cfg, err := axlecfg.LoadStrict()
	if err != nil {
		return nil, err
	}
	inline, err := axlecfg.ParseMCPConfigJSON(mcpConfigJSON)
	if err != nil {
		return nil, fmt.Errorf("invalid --mcp-config: %w", err)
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
			return nil, fmt.Errorf("MCP server %q not found", args[0])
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
			var meta []string
			if st.Transport != "" {
				meta = append(meta, st.Transport)
			}
			meta = append(meta, fmt.Sprintf("%d tools", st.ToolCount))
			if st.HasResources {
				meta = append(meta, "resources")
			}
			if st.HasPrompts {
				meta = append(meta, "prompts")
			}
			if st.LatencyMs > 0 {
				meta = append(meta, fmt.Sprintf("%dms", st.LatencyMs))
			}
			fmt.Fprintf(w, "%s %s%s%s\n", badge, render(th.Bold, st.Name), pad, render(th.Muted, strings.Join(meta, " · ")))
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

func renderMCPToolsByServer(w io.Writer, mgr *mcpclient.Manager, verbose, styled bool, width int) {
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
	descWidth := max(width-4, 36)
	maxLines := 2
	if verbose {
		maxLines = 0
	}

	statuses := mgr.Statuses()
	for si, st := range statuses {
		if si > 0 {
			fmt.Fprintln(w)
		}
		if !st.Connected {
			badge := render(th.Danger, "✗")
			if !styled {
				badge = "FAIL"
			}
			fmt.Fprintf(w, "%s %s · %s\n", badge, render(th.Danger.Bold(true), st.Name), render(th.Danger, st.Error))
			continue
		}

		tools := mgr.ServerTools(st.Name)
		unit := "tools"
		if len(tools) == 1 {
			unit = "tool"
		}
		header := fmt.Sprintf("%s (%s) · %d %s", st.Name, st.Transport, len(tools), unit)
		fmt.Fprintln(w, render(th.Muted.Bold(true), header))
		if len(tools) == 0 {
			fmt.Fprintln(w, "  "+render(th.Muted, "(no tools exposed)"))
			continue
		}
		fmt.Fprintln(w)
		for ti, tl := range tools {
			if ti > 0 {
				fmt.Fprintln(w)
			}
			sp := tl.Spec()
			displayName := sp.Name
			if remote, _ := sp.Meta["mcp_tool"].(string); remote != "" && !verbose {
				displayName = remote
			}
			line := "  " + render(th.Accent.Bold(true), displayName)
			if sp.ReadOnly {
				line += "  " + render(th.Success, "[readonly]")
			}
			if d, _ := sp.Meta["destructiveHint"].(bool); d {
				line += "  " + render(th.Danger, "[destructive]")
			}
			fmt.Fprintln(w, line)
			if strings.TrimSpace(sp.Description) != "" {
				for _, dl := range wrapWords(sp.Description, descWidth, maxLines) {
					fmt.Fprintln(w, "    "+dl)
				}
			}
		}
	}
}

func renderMCPResources(w io.Writer, resources []mcpclient.ResourceInfo, templates []mcpclient.ResourceTemplateInfo, styled bool, width int) {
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
	descWidth := max(width-4, 36)
	if len(resources) > 0 {
		fmt.Fprintln(w, render(th.Muted.Bold(true), fmt.Sprintf("MCP Resources · %d", len(resources))))
		fmt.Fprintln(w)
		for i, r := range resources {
			if i > 0 {
				fmt.Fprintln(w)
			}
			header := fmt.Sprintf("  %s  %s", render(th.Accent.Bold(true), r.Server+"/"+r.Name), render(th.Muted, r.URI))
			if r.MIMEType != "" {
				header += "  " + render(th.Muted, "["+r.MIMEType+"]")
			}
			fmt.Fprintln(w, header)
			for _, dl := range wrapWords(r.Description, descWidth, 2) {
				fmt.Fprintln(w, "    "+dl)
			}
		}
	}
	if len(templates) > 0 {
		if len(resources) > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, render(th.Muted.Bold(true), fmt.Sprintf("MCP Resource Templates · %d", len(templates))))
		fmt.Fprintln(w)
		for i, rt := range templates {
			if i > 0 {
				fmt.Fprintln(w)
			}
			fmt.Fprintf(w, "  %s  %s\n", render(th.Accent.Bold(true), rt.Server+"/"+rt.Name), render(th.Muted, rt.URITemplate))
			for _, dl := range wrapWords(rt.Description, descWidth, 2) {
				fmt.Fprintln(w, "    "+dl)
			}
		}
	}
}

func renderMCPPrompts(w io.Writer, prompts []mcpclient.PromptInfo, styled bool, width int) {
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
	descWidth := max(width-4, 36)
	fmt.Fprintln(w, render(th.Muted.Bold(true), fmt.Sprintf("MCP Prompts · %d", len(prompts))))
	fmt.Fprintln(w)
	for i, p := range prompts {
		if i > 0 {
			fmt.Fprintln(w)
		}
		var argLabels []string
		for _, a := range p.Arguments {
			if a.Required {
				argLabels = append(argLabels, a.Name+"*")
			} else {
				argLabels = append(argLabels, a.Name)
			}
		}
		line := "  " + render(th.Accent.Bold(true), p.Server+"/"+p.Name)
		if len(argLabels) > 0 {
			line += "  " + render(th.Muted, "("+strings.Join(argLabels, ", ")+")")
		}
		fmt.Fprintln(w, line)
		for _, dl := range wrapWords(p.Description, descWidth, 2) {
			fmt.Fprintln(w, "    "+dl)
		}
	}
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func parseKVSlice(items []string) map[string]string {
	out := make(map[string]string, len(items))
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}
