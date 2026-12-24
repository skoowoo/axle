package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/runtime"
	"github.com/spf13/cobra"
)

func newMCPCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Manage configured MCP servers and inspect their tools",
	}
	cmd.AddCommand(newMCPListCmd(), newMCPAddCmd(), newMCPRemoveCmd(), newMCPToolsCmd())
	return cmd
}

func newMCPListCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List configured MCP servers from config.toml",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg := LoadConfig()
			servers := MergeMCPServers(cfg.MCPServers, nil)
			if asJSON {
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
			for _, sc := range servers {
				target := sc.URL
				kind := "http"
				if target == "" {
					kind = "stdio"
					target = strings.TrimSpace(sc.Command + " " + strings.Join(sc.Args, " "))
				}
				fmt.Fprintf(os.Stdout, "%-20s  %-6s  %s\n", sc.Name, kind, target)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output MCP servers as JSON")
	return cmd
}

func newMCPAddCmd() *cobra.Command {
	var (
		url     string
		headers []string
		envs    []string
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
			sc := mcpclient.ServerConfig{Name: name}
			switch {
			case url != "":
				sc.Type = "http"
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
			if err := SaveMCPServer(sc); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "saved MCP server %s (%s)\n", sc.Name, sc.Type)
			return nil
		},
	}
	cmd.Flags().StringVar(&url, "url", "", "HTTP/SSE MCP server URL")
	cmd.Flags().StringArrayVar(&headers, "header", nil, "HTTP header in Key=Value format (repeatable)")
	cmd.Flags().StringArrayVar(&envs, "env", nil, "Environment variable in Key=Value format for stdio servers (repeatable)")
	return cmd
}

func newMCPRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "remove <name>",
		Aliases: []string{"rm", "delete"},
		Short:   "Remove an MCP server from config.toml",
		Args:    cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			removed, err := RemoveMCPServer(args[0])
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

func newMCPToolsCmd() *cobra.Command {
	var (
		asJSON        bool
		mcpConfigJSON string
	)
	cmd := &cobra.Command{
		Use:   "tools [server-name]",
		Short: "Connect to configured MCP server(s) and list exposed tools",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := LoadConfig()
			inline, err := ParseMCPConfigJSON(mcpConfigJSON)
			if err != nil {
				return fmt.Errorf("invalid --mcp-config: %w", err)
			}
			servers := MergeMCPServers(cfg.MCPServers, inline)
			if len(args) == 1 {
				var filtered []mcpclient.ServerConfig
				for _, sc := range servers {
					if sc.Name == args[0] {
						filtered = append(filtered, sc)
					}
				}
				if len(filtered) == 0 {
					return fmt.Errorf("MCP server %q not found", args[0])
				}
				servers = filtered
			}
			if len(servers) == 0 {
				fmt.Fprintln(os.Stderr, "No MCP servers configured.")
				return nil
			}
			mgr, err := mcpclient.Connect(cmd.Context(), Version, servers)
			if err != nil {
				return err
			}
			defer mgr.Close()

			tools, err := mgr.Tools(cmd.Context(), 1, nil)
			if err != nil {
				return err
			}
			specs := make([]runtime.ToolSpec, 0, len(tools))
			for _, t := range tools {
				specs = append(specs, t.Spec())
			}
			if asJSON {
				b, err := json.MarshalIndent(specs, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(b))
				return nil
			}
			if len(specs) == 0 {
				fmt.Fprintln(os.Stderr, "No tools exposed.")
				return nil
			}
			for _, sp := range specs {
				ro := ""
				if sp.ReadOnly {
					ro = " [readonly]"
				}
				fmt.Fprintf(os.Stdout, "%-32s%s  %s\n", sp.Name, ro, truncateInline(sp.Description, 80))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output tool specs as JSON")
	cmd.Flags().StringVar(&mcpConfigJSON, "mcp-config", "", "Inline JSON MCP server configuration")
	return cmd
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
