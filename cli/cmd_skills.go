package cli

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/skills"
	"github.com/spf13/cobra"
)

func newSkillsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "skills",
		Aliases: []string{"skill"},
		Short:   "Inspect discovered Agent Skills",
	}
	cmd.AddCommand(newSkillsListCmd(), newSkillsShowCmd())
	return cmd
}

func newSkillsListCmd() *cobra.Command {
	var (
		cwd        string
		skillsDirs []string
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List Agent Skills discovered for the current workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cwd == "" {
				cwd, _ = os.Getwd()
			}
			src := skills.NewDirSource(DefaultSkillDirs(cwd, skillsDirs...)...)
			list, err := src.List(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				if list == nil {
					list = []runtime.SkillMeta{}
				}
				b, err := json.MarshalIndent(list, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(b))
				return nil
			}
			if len(list) == 0 {
				fmt.Fprintln(os.Stderr, "No Agent Skills found (searched .agents/skills and .claude/skills).")
				return nil
			}
			for _, sk := range list {
				fmt.Fprintf(os.Stdout, "%-24s  %s\n  %s\n", sk.Name, sk.Description, sk.Path)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory to scan")
	cmd.Flags().StringArrayVar(&skillsDirs, "skills-dir", nil, "Additional skill directories")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output skills as JSON")
	return cmd
}

func newSkillsShowCmd() *cobra.Command {
	var (
		cwd        string
		skillsDirs []string
	)
	cmd := &cobra.Command{
		Use:   "show <skill-name>",
		Short: "Print the full SKILL.md content of a discovered skill",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cwd == "" {
				cwd, _ = os.Getwd()
			}
			src := skills.NewDirSource(DefaultSkillDirs(cwd, skillsDirs...)...)
			list, err := src.List(cmd.Context())
			if err != nil {
				return err
			}
			for _, sk := range list {
				if sk.Name == args[0] {
					data, err := os.ReadFile(sk.Path)
					if err != nil {
						return err
					}
					_, err = os.Stdout.Write(data)
					return err
				}
			}
			return fmt.Errorf("skill %q not found", args[0])
		},
	}
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory to scan")
	cmd.Flags().StringArrayVar(&skillsDirs, "skills-dir", nil, "Additional skill directories")
	return cmd
}
