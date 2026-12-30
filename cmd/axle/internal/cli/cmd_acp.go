package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/skoowoo/axle/cmd/axle/internal/acp"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/host"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/skill"
	"github.com/spf13/cobra"
)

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
			factory := func(ctx context.Context, sc acp.SessionParams) (*runtime.Agent, func(), error) {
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
						EnableNotifications: ms.EnableNotifications,
						Timeout:             time.Duration(ms.TimeoutSeconds) * time.Second,
					})
				}
				approver := sc.Approver
				if sc.ApprovalMode == "suspend" {
					approver = runtime.SuspendApprover()
				}
				rules, serr := host.LoadRules("", sc.Cwd, sc.PermissionMode)
				if serr != nil {
					return nil, nil, fmt.Errorf("load permission rules: %w", serr)
				}
				model := sc.Model
				if model == "" {
					model = cfg.DefaultModel
				}
				h, err := host.Open(ctx, host.Config{
					Version:           Version,
					Config:            cfg,
					Cwd:               sc.Cwd,
					ExtraWritableDirs: sc.ExtraWritableDirs,
					SkillsDirs:        sc.SkillsDirs,
					Model:             model,
					Reasoning:         sc.Reasoning,
					Rules:             rules,
					Instructions:      sc.Instructions,
					MCPServers:        mcpList,
					Approver:          approver,
					Sink:              sc.Sink,
					ModelInterceptors: acpInterceptors,
					AsyncCompaction:   true,
				})
				if err != nil {
					return nil, nil, err
				}
				if sc.RegisterMCP != nil && h.MCP != nil {
					mgr := h.MCP
					sc.RegisterMCP(func() []acp.MCPServerInfo {
						return host.SnapshotMCP(mgr)
					})
				}
				if sc.RegisterModeSetter != nil {
					sc.RegisterModeSetter(h.SetPermissionMode)
				}
				if sc.RegisterSkillLister != nil {
					sc.RegisterSkillLister(func(ctx context.Context) []skill.Meta {
						list, err := h.Skills(ctx)
						if err != nil {
							return nil
						}
						return list
					})
				}
				return h.Agent, func() { _ = h.Close() }, nil
			}
			srv := acp.NewServer(Version, factory, os.Stdin, os.Stdout)
			srv.SetDefaultModel(cfg.DefaultModel)
			if store, err := axlecfg.OpenSessionStore(cfg); err == nil {
				srv.SetSessionAdmin(host.NewSessionService(store))
			}
			router := host.BuildRouter(cfg, Version)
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
