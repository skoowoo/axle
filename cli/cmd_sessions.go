package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/spf13/cobra"
)

func newSessionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "sessions",
		Aliases: []string{"session"},
		Short:   "Inspect and manage saved conversation sessions",
	}
	cmd.AddCommand(newSessionsListCmd(), newSessionsShowCmd(), newSessionsDeleteCmd())
	return cmd
}

func newSessionsListCmd() *cobra.Command {
	var asJSON bool
	var limit int
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List saved sessions (most recent first)",
		RunE: func(_ *cobra.Command, _ []string) error {
			store, err := OpenSessionStore(LoadConfig())
			if err != nil {
				return err
			}
			if store == nil {
				return nil
			}
			list, err := store.ListSessions()
			if err != nil {
				return err
			}
			if limit > 0 && len(list) > limit {
				list = list[:limit]
			}
			if asJSON {
				if list == nil {
					list = []session.SessionSummary{}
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
			for _, s := range list {
				preview := s.Preview
				if preview == "" {
					preview = "(empty)"
				}
				fmt.Fprintf(os.Stdout, "%-36s  %s  %7dB  %s\n",
					s.ID, s.UpdatedAt.Format("2006-01-02 15:04"), s.Bytes, preview)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output sessions as JSON")
	cmd.Flags().IntVarP(&limit, "limit", "n", 30, "Maximum number of sessions to list (0 for all)")
	return cmd
}

func newSessionsShowCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show <session-id>",
		Short: "Print records of a saved session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := OpenSessionStore(LoadConfig())
			if err != nil {
				return err
			}
			recs, err := store.Load(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if len(recs) == 0 {
				return fmt.Errorf("session %q not found", args[0])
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
				case runtime.RecordCompact:
					fmt.Fprintf(os.Stdout, "[compact] %s\n\n", strings.TrimSpace(r.Summary))
				case runtime.RecordMessage:
					if r.Message == nil {
						continue
					}
					if txt := strings.TrimSpace(r.Message.Text()); txt != "" {
						fmt.Fprintf(os.Stdout, "[%s] %s\n\n", r.Message.Role, txt)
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
	return cmd
}

func newSessionsDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "delete <session-id>",
		Aliases: []string{"rm"},
		Short:   "Delete a saved session",
		Args:    cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			store, err := OpenSessionStore(LoadConfig())
			if err != nil {
				return err
			}
			if err := store.Delete(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "deleted session %s\n", args[0])
			return nil
		},
	}
}
