package cli

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"charm.land/lipgloss/v2"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	sessionstore "github.com/skoowoo/axle/session/store"
	"github.com/spf13/cobra"
)

func newSessionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "sessions",
		Aliases: []string{"session"},
		Short:   "Inspect and manage saved conversation sessions",
	}
	cmd.AddCommand(
		newSessionsListCmd(),
		newSessionsShowCmd(),
		newSessionsForkCmd(),
		newSessionsRenameCmd(),
		newSessionsDeleteCmd(),
	)
	return cmd
}

func newSessionsListCmd() *cobra.Command {
	var (
		format    string
		asJSON    bool
		limit     int
		cwdFilter string
	)
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List saved sessions (oldest first, most recent at bottom)",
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
			store, err := axlecfg.OpenSessionStore(cfg)
			if err != nil {
				return configError("open session store", "", err)
			}
			if store == nil {
				if outFormat == FormatJSON {
					return writeJSONDoc(stdout, []sessionstore.SessionInfo{})
				}
				return nil
			}
			list, err := store.List()
			if err != nil {
				return err
			}
			if cwdFilter != "" {
				wantCwd, nerr := normalizeCLIPath(cwdFilter)
				if nerr != nil {
					wantCwd = filepath.Clean(cwdFilter)
				}
				var filtered []sessionstore.SessionInfo
				for _, s := range list {
					if s.Cwd != "" && filepath.Clean(s.Cwd) == wantCwd {
						filtered = append(filtered, s)
					}
				}
				list = filtered
			}
			if limit > 0 && len(list) > limit {
				list = list[:limit]
			}
			if outFormat == FormatJSON {
				if list == nil {
					list = []sessionstore.SessionInfo{}
				}
				return writeJSONDoc(stdout, list)
			}
			if len(list) == 0 {
				fmt.Fprintln(stderr, "No saved sessions.")
				return nil
			}
			renderSessionsList(stdout, list, shouldStyleWriter(stdout), writerContentWidth(stdout))
			return nil
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	cmd.Flags().IntVarP(&limit, "limit", "n", 30, "Maximum number of sessions to list (0 for all)")
	cmd.Flags().StringVar(&cwdFilter, "cwd", "", "Filter sessions by working directory")
	return cmd
}

func newSessionsShowCmd() *cobra.Command {
	var (
		format  string
		asJSON  bool
		verbose bool
	)
	cmd := &cobra.Command{
		Use:   "show <session-id>",
		Short: "Print records of a saved session (supports unique ID prefix)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			cfg, err := axlecfg.LoadStrict()
			if err != nil {
				return configError("failed to load config", "", err)
			}
			store, err := axlecfg.OpenSessionStore(cfg)
			if err != nil {
				return configError("open session store", "", err)
			}
			id, err := store.ResolveID(args[0])
			if err != nil {
				return sessionError(err.Error(), err)
			}
			recs, err := session.History(cmd.Context(), store, id)
			if err != nil {
				return err
			}
			if len(recs) == 0 {
				return sessionError(fmt.Sprintf("session %q not found", args[0]), sessionstore.ErrSessionNotFound)
			}
			if outFormat == FormatJSON {
				return writeJSONDoc(stdout, recs)
			}
			renderSessionShow(stdout, id, recs, verbose, shouldStyleWriter(stdout), writerContentWidth(stdout))
			return nil
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Include tool results and thinking blocks")
	return cmd
}

func newSessionsForkCmd() *cobra.Command {
	var (
		atRecord string
		format   string
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "fork <session-id>",
		Short: "Fork a session into a new independent linear session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			cfg, err := axlecfg.LoadStrict()
			if err != nil {
				return configError("failed to load config", "", err)
			}
			store, err := axlecfg.OpenSessionStore(cfg)
			if err != nil {
				return configError("open session store", "", err)
			}
			srcID, err := store.ResolveID(args[0])
			if err != nil {
				return sessionError(err.Error(), err)
			}
			newID, err := session.Fork(cmd.Context(), session.ForkOptions{
				Store:           store,
				SourceSessionID: srcID,
				AtRecordID:      atRecord,
			})
			if err != nil {
				return err
			}
			if outFormat == FormatJSON {
				return writeJSONDoc(stdout, map[string]any{
					"ok":              true,
					"sourceSessionId": srcID,
					"sessionId":       newID,
				})
			}
			fmt.Fprintf(stdout, "forked %s -> %s\n", srcID, newID)
			return nil
		},
	}
	cmd.Flags().StringVar(&atRecord, "at", "", "Optional record ID to fork at (defaults to latest active record)")
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

func newSessionsRenameCmd() *cobra.Command {
	var (
		format string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "rename <session-id> <title>",
		Short: "Set a human-friendly title for a saved session",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			cfg, err := axlecfg.LoadStrict()
			if err != nil {
				return configError("failed to load config", "", err)
			}
			store, err := axlecfg.OpenSessionStore(cfg)
			if err != nil {
				return configError("open session store", "", err)
			}
			id, err := store.ResolveID(args[0])
			if err != nil {
				return sessionError(err.Error(), err)
			}
			title := strings.TrimSpace(strings.Join(args[1:], " "))
			if err := store.Rename(cmd.Context(), id, title); err != nil {
				return err
			}
			if outFormat == FormatJSON {
				return writeJSONDoc(stdout, map[string]any{
					"ok":        true,
					"sessionId": id,
					"title":     title,
				})
			}
			fmt.Fprintf(stdout, "renamed %s -> %s\n", shortID(id), title)
			return nil
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

func newSessionsDeleteCmd() *cobra.Command {
	var (
		format string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:     "delete <session-id> [session-id...]",
		Aliases: []string{"rm"},
		Short:   "Delete one or more saved sessions (supports unique ID prefixes)",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			cfg, err := axlecfg.LoadStrict()
			if err != nil {
				return configError("failed to load config", "", err)
			}
			store, err := axlecfg.OpenSessionStore(cfg)
			if err != nil {
				return configError("open session store", "", err)
			}
			// Resolve all IDs up front so invalid/ambiguous arguments fail cleanly before deleting.
			ids := make([]string, 0, len(args))
			seen := make(map[string]struct{}, len(args))
			for _, raw := range args {
				id, err := store.ResolveID(raw)
				if err != nil {
					return sessionError(err.Error(), err)
				}
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
			for _, id := range ids {
				if err := store.Delete(id); err != nil {
					return err
				}
			}
			if outFormat == FormatJSON {
				payload := map[string]any{
					"ok":      true,
					"deleted": ids,
				}
				if len(ids) == 1 {
					payload["sessionId"] = ids[0]
				}
				return writeJSONDoc(stdout, payload)
			}
			for _, id := range ids {
				fmt.Fprintf(stdout, "deleted session %s\n", id)
			}
			return nil
		},
	}
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

func renderSessionShow(w io.Writer, id string, recs []runtime.Record, verbose, styled bool, width int) {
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

	var metaParts []string
	metaParts = append(metaParts, shortID(id))
	for _, r := range recs {
		if r.Kind == runtime.RecordMeta {
			if m, _ := r.Meta["model"].(string); m != "" {
				metaParts = append(metaParts, m)
			}
			if c, _ := r.Meta["cwd"].(string); c != "" {
				metaParts = append(metaParts, tui.ShortenHome(c))
			}
			break
		}
	}
	fmt.Fprintln(w, render(th.Muted.Bold(true), "Session · "+strings.Join(metaParts, " · ")))
	fmt.Fprintln(w)

	for _, r := range recs {
		switch r.Kind {
		case runtime.RecordMeta:
			if r.ForkedFrom != nil {
				fmt.Fprintf(w, "%s\n\n", render(th.Muted, fmt.Sprintf("[forked from %s @ %s]", shortID(r.ForkedFrom.SessionID), shortID(r.ForkedFrom.RecordID))))
			}
			if title, _ := r.Meta["title"].(string); title != "" {
				fmt.Fprintf(w, "%s %s\n\n", render(th.Muted, "[title]"), render(th.Bold, title))
			}
		case runtime.RecordCompact:
			fmt.Fprintf(w, "%s\n%s\n\n", render(th.Muted, fmt.Sprintf("[checkpoint seq=%d id=%s]", r.Seq, shortID(r.ID))), strings.TrimSpace(r.Summary))
		case runtime.RecordMessage:
			if r.Message == nil {
				continue
			}
			if verbose {
				for _, b := range r.Message.Blocks {
					if b.Type == runtime.BlockThought && strings.TrimSpace(b.Thought) != "" {
						fmt.Fprintf(w, "%s %s\n", render(th.Muted, "[thought]"), truncateInline(b.Thought, 240))
					}
				}
			}
			if txt := strings.TrimSpace(r.Message.Text()); txt != "" {
				header := fmt.Sprintf("[%s seq=%d id=%s]", r.Message.Role, r.Seq, shortID(r.ID))
				fmt.Fprintln(w, render(th.Accent.Bold(true), header))
				if styled && r.Message.Role == runtime.RoleAssistant {
					fmt.Fprintln(w, tui.RenderMarkdown(txt, th, width))
				} else {
					fmt.Fprintln(w, txt)
				}
				fmt.Fprintln(w)
			}
			for _, tc := range r.Message.ToolCalls() {
				fmt.Fprintf(w, "%s %s %s\n", render(th.Muted, "[tool_call]"), tc.Name, truncateInline(string(tc.Input), 120))
			}
			if verbose {
				for _, b := range r.Message.Blocks {
					if b.Type == runtime.BlockToolResult && b.ToolResult != nil {
						tr := b.ToolResult
						status := "ok"
						if tr.IsError {
							status = "error"
						}
						fmt.Fprintf(w, "%s %s (%s): %s\n", render(th.Muted, "[tool_result]"), tr.Name, status, truncateInline(tr.TextContent(), 180))
					}
				}
			}
		}
	}
}

func renderSessionsList(w io.Writer, list []sessionstore.SessionInfo, styled bool, width int) {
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
	titleWidth := max(width-6, 36)

	// Display oldest-to-newest so the most recent sessions stay right above the shell prompt.
	ordered := make([]sessionstore.SessionInfo, len(list))
	for i := range list {
		ordered[i] = list[len(list)-1-i]
	}

	displayIDs := displaySessionIDs(ordered)
	for i, s := range ordered {
		if i > 0 {
			fmt.Fprintln(w)
		}
		idBadge := render(th.Accent.Bold(true), displayIDs[i])
		title := truncateInline(s.DisplayTitle(), titleWidth)
		line := fmt.Sprintf("  %s  %s", idBadge, render(th.Bold, title))
		if s.ForkedFrom != nil {
			line += "  " + render(th.Muted, "[fork]")
		}
		fmt.Fprintln(w, line)

		var meta []string
		meta = append(meta, s.UpdatedAt.Format("2006-01-02 15:04"))
		if s.TurnCount > 0 {
			tUnit := "turns"
			if s.TurnCount == 1 {
				tUnit = "turn"
			}
			meta = append(meta, fmt.Sprintf("%d %s", s.TurnCount, tUnit))
		}
		meta = append(meta, formatByteSize(s.Bytes))
		if s.Cwd != "" {
			meta = append(meta, tui.ShortenHome(s.Cwd))
		}
		fmt.Fprintln(w, "    "+render(th.Muted, strings.Join(meta, " · ")))
	}

	unit := "sessions"
	if len(ordered) == 1 {
		unit = "session"
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, render(th.Muted.Bold(true), fmt.Sprintf("Sessions · %d %s (newest at bottom)", len(ordered), unit)))
}

func shortID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// displaySessionIDs returns compact 12-char IDs for list rendering, expanding
// any colliding entries to their full ID so two distinct sessions never render identically.
func displaySessionIDs(list []sessionstore.SessionInfo) []string {
	counts := make(map[string]int, len(list))
	for _, s := range list {
		counts[shortID(s.ID)]++
	}
	out := make([]string, len(list))
	for i, s := range list {
		sh := shortID(s.ID)
		if counts[sh] > 1 {
			out[i] = strings.TrimSpace(s.ID)
		} else {
			out[i] = sh
		}
	}
	return out
}

func formatByteSize(b int64) string {
	switch {
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
	case b >= 1024:
		return fmt.Sprintf("%.1f KiB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}
