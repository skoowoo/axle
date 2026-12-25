package cli

import (
	"encoding/json"
	"fmt"
	axlecfg "github.com/skoowoo/axle/config"
	"io"
	"os"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/tui"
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
		newSessionsRewindCmd(),
		newSessionsRepairCmd(),
		newSessionsDeleteCmd(),
	)
	return cmd
}

func newSessionsListCmd() *cobra.Command {
	var (
		asJSON    bool
		limit     int
		cwdFilter string
	)
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List saved sessions (oldest first, most recent at bottom)",
		RunE: func(_ *cobra.Command, _ []string) error {
			store, err := axlecfg.OpenSessionStore(axlecfg.Load())
			if err != nil {
				return err
			}
			if store == nil {
				return nil
			}
			list, err := store.List()
			if err != nil {
				return err
			}
			if cwdFilter != "" {
				var filtered []session.Summary
				for _, s := range list {
					if s.Cwd == cwdFilter {
						filtered = append(filtered, s)
					}
				}
				list = filtered
			}
			if limit > 0 && len(list) > limit {
				list = list[:limit]
			}
			if asJSON {
				if list == nil {
					list = []session.Summary{}
				}
				b, err := json.MarshalIndent(list, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(b))
				return nil
			}
			if len(list) == 0 {
				fmt.Fprintln(os.Stderr, "No saved sessions.")
				return nil
			}
			renderSessionsList(os.Stdout, list, shouldStyleStdout(), cliContentWidth())
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output sessions as JSON")
	cmd.Flags().IntVarP(&limit, "limit", "n", 30, "Maximum number of sessions to list (0 for all)")
	cmd.Flags().StringVar(&cwdFilter, "cwd", "", "Filter sessions by working directory")
	return cmd
}

func newSessionsShowCmd() *cobra.Command {
	var (
		asJSON bool
		all    bool
	)
	cmd := &cobra.Command{
		Use:   "show <session-id>",
		Short: "Print records of a saved session (supports unique ID prefix)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := axlecfg.OpenSessionStore(axlecfg.Load())
			if err != nil {
				return err
			}
			id, err := store.ResolveID(args[0])
			if err != nil {
				return err
			}
			recs, err := store.Load(cmd.Context(), id)
			if err != nil {
				return err
			}
			if len(recs) == 0 {
				return fmt.Errorf("session %q not found", args[0])
			}
			if !all {
				recs = runtime.EffectiveRecords(recs)
			}
			if asJSON {
				b, err := json.MarshalIndent(recs, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(b))
				return nil
			}
			for _, r := range recs {
				switch r.Kind {
				case runtime.RecordMeta:
					if r.ForkedFrom != nil {
						fmt.Fprintf(os.Stdout, "[forked from %s @ %s]\n\n", shortID(r.ForkedFrom.SessionID), shortID(r.ForkedFrom.RecordID))
					}
					if title, _ := r.Meta["title"].(string); title != "" {
						fmt.Fprintf(os.Stdout, "[title] %s\n\n", title)
					}
				case runtime.RecordCompact:
					fmt.Fprintf(os.Stdout, "[checkpoint seq=%d id=%s]\n%s\n\n", r.Seq, shortID(r.ID), strings.TrimSpace(r.Summary))
				case runtime.RecordPrune:
					fmt.Fprintf(os.Stdout, "[prune seq=%d up_to=%s]\n\n", r.Seq, shortID(r.PruneUpTo))
				case runtime.RecordRewind:
					fmt.Fprintf(os.Stdout, "[rewind seq=%d to=%s]\n\n", r.Seq, shortID(r.RewindTo))
				case runtime.RecordMessage:
					if r.Message == nil {
						continue
					}
					if txt := strings.TrimSpace(r.Message.Text()); txt != "" {
						fmt.Fprintf(os.Stdout, "[%s seq=%d id=%s]\n%s\n\n", r.Message.Role, r.Seq, shortID(r.ID), txt)
					}
					for _, tc := range r.Message.ToolCalls() {
						fmt.Fprintf(os.Stdout, "[tool_call] %s %s\n", tc.Name, truncateInline(string(tc.Input), 120))
					}
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output raw session records as JSON")
	cmd.Flags().BoolVar(&all, "all", false, "Include rewound records (raw append-only log)")
	return cmd
}

func newSessionsForkCmd() *cobra.Command {
	var atRecord string
	cmd := &cobra.Command{
		Use:   "fork <session-id>",
		Short: "Fork a session into a new independent linear session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := axlecfg.OpenSessionStore(axlecfg.Load())
			if err != nil {
				return err
			}
			srcID, err := store.ResolveID(args[0])
			if err != nil {
				return err
			}
			newID, err := store.Fork(cmd.Context(), srcID, atRecord, "")
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "forked %s -> %s\n", srcID, newID)
			return nil
		},
	}
	cmd.Flags().StringVar(&atRecord, "at", "", "Optional record ID to fork at (defaults to latest active record)")
	return cmd
}

func newSessionsRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rename <session-id> <title>",
		Short: "Set a human-friendly title for a saved session",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := axlecfg.OpenSessionStore(axlecfg.Load())
			if err != nil {
				return err
			}
			id, err := store.ResolveID(args[0])
			if err != nil {
				return err
			}
			title := strings.TrimSpace(strings.Join(args[1:], " "))
			if err := store.Rename(cmd.Context(), id, title); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "renamed %s -> %s\n", shortID(id), title)
			return nil
		},
	}
}

func newSessionsRewindCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rewind <session-id> <record-id>",
		Short: "Append a rewind marker rolling the session's active timeline back to a record",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := axlecfg.OpenSessionStore(axlecfg.Load())
			if err != nil {
				return err
			}
			id, err := store.ResolveID(args[0])
			if err != nil {
				return err
			}
			if err := store.Rewind(cmd.Context(), id, args[1]); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "rewound %s to record %s\n", shortID(id), args[1])
			return nil
		},
	}
}

func newSessionsRepairCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "repair <session-id>",
		Short: "Drop corrupted JSONL lines from a saved session file",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			store, err := axlecfg.OpenSessionStore(axlecfg.Load())
			if err != nil {
				return err
			}
			id, err := store.ResolveID(args[0])
			if err != nil {
				return err
			}
			dropped, err := store.Repair(id)
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "repaired %s (dropped %d corrupt line(s))\n", shortID(id), dropped)
			return nil
		},
	}
}

func newSessionsDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "delete <session-id>",
		Aliases: []string{"rm"},
		Short:   "Delete a saved session (supports unique ID prefix)",
		Args:    cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			store, err := axlecfg.OpenSessionStore(axlecfg.Load())
			if err != nil {
				return err
			}
			id, err := store.ResolveID(args[0])
			if err != nil {
				return err
			}
			if err := store.Delete(id); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "deleted session %s\n", id)
			return nil
		},
	}
}

func renderSessionsList(w io.Writer, list []session.Summary, styled bool, width int) {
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
	ordered := make([]session.Summary, len(list))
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
			meta = append(meta, shortenPathForCLI(s.Cwd))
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
func displaySessionIDs(list []session.Summary) []string {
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
