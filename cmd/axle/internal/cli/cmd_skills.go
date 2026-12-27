package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/skill"
	"github.com/spf13/cobra"
)

func newSkillsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "skills",
		Aliases: []string{"skill"},
		Short:   "Inspect and validate discovered Agent Skills",
	}
	cmd.AddCommand(newSkillsListCmd(), newSkillsShowCmd(), newSkillsValidateCmd())
	return cmd
}

func newSkillsListCmd() *cobra.Command {
	var (
		cwd        string
		skillsDirs []string
		format     string
		asJSON     bool
		verbose    bool
	)
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List Agent Skills discovered for the current workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			stderr := cmd.ErrOrStderr()
			resolvedCwd, err := resolveSkillsCwd(cwd)
			if err != nil {
				return err
			}
			dirs := axlecfg.DefaultSkillDirs(resolvedCwd, skillsDirs...)
			src := skill.NewDirSource(dirs...)
			list, err := src.List(cmd.Context())
			if err != nil {
				return err
			}
			if outFormat == FormatJSON {
				if list == nil {
					list = []runtime.SkillMeta{}
				}
				return writeJSONDoc(stdout, list)
			}
			if len(list) == 0 {
				fmt.Fprintf(stderr, "No Agent Skills found (searched: %s).\n", formatShortDirList(dirs))
				return nil
			}

			var resByName map[string][]string
			if verbose {
				resByName = make(map[string][]string, len(list))
				for _, sk := range list {
					if res, rerr := src.ListSkillResources(cmd.Context(), sk.Name); rerr == nil && len(res) > 0 {
						resByName[sk.Name] = res
					}
				}
			}

			opts := skillListRenderOpts{
				cwd:       resolvedCwd,
				extraDirs: skillsDirs,
				dirs:      dirs,
				verbose:   verbose,
				styled:    shouldStyleWriter(stdout),
				width:     writerContentWidth(stdout),
				resources: resByName,
			}
			renderSkillsList(stdout, list, opts)
			return nil
		},
	}
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory to scan")
	cmd.Flags().StringArrayVar(&skillsDirs, "skills-dir", nil, "Additional skill directories")
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show full descriptions, paths, metadata, and companion files")
	return cmd
}

func newSkillsShowCmd() *cobra.Command {
	var (
		cwd        string
		skillsDirs []string
		raw        bool
		format     string
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "show <skill-name> [rel-path]",
		Short: "Print SKILL.md or a companion resource file of a discovered skill",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			resolvedCwd, err := resolveSkillsCwd(cwd)
			if err != nil {
				return err
			}
			relPath := ""
			if len(args) == 2 {
				relPath = args[1]
			}
			src := skill.NewDirSource(axlecfg.DefaultSkillDirs(resolvedCwd, skillsDirs...)...)
			content, err := src.ReadSkill(cmd.Context(), args[0], relPath)
			if err != nil {
				return usageError(err.Error(), "")
			}
			meta, _ := src.LookupSkill(args[0])
			resources, _ := src.ListSkillResources(cmd.Context(), args[0])
			if outFormat == FormatJSON {
				return writeJSONDoc(stdout, map[string]any{
					"name":      args[0],
					"path":      meta.Path,
					"relPath":   relPath,
					"content":   content,
					"resources": resources,
				})
			}
			isMainDoc := relPath == "" || relPath == "SKILL.md"
			if raw || !isMainDoc || !shouldStyleWriter(stdout) {
				_, err = io.WriteString(stdout, content)
				return err
			}

			renderSkillShow(stdout, meta, content, resources, writerContentWidth(stdout))
			return nil
		},
	}
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory to scan")
	cmd.Flags().StringArrayVar(&skillsDirs, "skills-dir", nil, "Additional skill directories")
	cmd.Flags().BoolVar(&raw, "raw", false, "Print raw SKILL.md file content without formatting")
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

func newSkillsValidateCmd() *cobra.Command {
	var (
		cwd        string
		skillsDirs []string
		format     string
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate discovered Agent Skills against the Agent Skills specification",
		RunE: func(cmd *cobra.Command, _ []string) error {
			outFormat, err := resolveSubcommandFormat(cmd, format, asJSON)
			if err != nil {
				return err
			}
			stdout := cmd.OutOrStdout()
			stderr := cmd.ErrOrStderr()
			resolvedCwd, err := resolveSkillsCwd(cwd)
			if err != nil {
				return err
			}
			dirs := axlecfg.DefaultSkillDirs(resolvedCwd, skillsDirs...)
			src := skill.NewDirSource(dirs...)
			results := src.Validate(cmd.Context())

			invalid := 0
			for _, r := range results {
				if !r.Valid {
					invalid++
				}
			}

			if outFormat == FormatJSON {
				if results == nil {
					results = []skill.ValidationResult{}
				}
				if err := writeJSONDoc(stdout, results); err != nil {
					return err
				}
				if invalid > 0 {
					return reportedError(ExitRuntime, fmt.Errorf("%d of %d skill(s) failed validation", invalid, len(results)))
				}
				return nil
			}
			if len(results) == 0 {
				fmt.Fprintf(stderr, "No Agent Skills found (searched: %s).\n", formatShortDirList(dirs))
				return nil
			}
			renderSkillsValidation(stdout, results, shouldStyleWriter(stdout))
			if invalid > 0 {
				return reportedError(ExitRuntime, fmt.Errorf("%d of %d skill(s) failed validation", invalid, len(results)))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory to scan")
	cmd.Flags().StringArrayVar(&skillsDirs, "skills-dir", nil, "Additional skill directories")
	bindSubcommandFormatFlags(cmd, &format, &asJSON)
	return cmd
}

type skillListRenderOpts struct {
	cwd       string
	extraDirs []string
	dirs      []string
	verbose   bool
	styled    bool
	width     int
	resources map[string][]string
}

type skillGroup struct {
	label string
	dir   string
	items []runtime.SkillMeta
}

func renderSkillsList(w io.Writer, list []runtime.SkillMeta, opts skillListRenderOpts) {
	width := opts.width
	if width <= 0 {
		width = 88
	}
	groups := groupSkillsBySource(list, opts.cwd, opts.extraDirs, opts.dirs)
	// Print lower-priority groups (e.g. global User) first so higher-priority
	// Project / Custom skills appear at the bottom right above the shell prompt.
	for i, j := 0, len(groups)-1; i < j; i, j = i+1, j-1 {
		groups[i], groups[j] = groups[j], groups[i]
	}

	var th tui.Theme
	if opts.styled {
		th = tui.DefaultTheme()
	}
	render := func(st lipgloss.Style, s string) string {
		if !opts.styled {
			return s
		}
		return st.Render(s)
	}

	maxLines := 2
	if opts.verbose {
		maxLines = 0
	}
	descWidth := max(width-4, 36)

	for gi, g := range groups {
		if gi > 0 {
			fmt.Fprintln(w)
		}
		unit := "skills"
		if len(g.items) == 1 {
			unit = "skill"
		}
		header := fmt.Sprintf("%s (%s) · %d %s", g.label, shortenPathForCLI(g.dir), len(g.items), unit)
		fmt.Fprintln(w, render(th.Muted.Bold(true), header))
		fmt.Fprintln(w)

		for si, sk := range g.items {
			if si > 0 {
				fmt.Fprintln(w)
			}
			nameLine := "  " + render(th.Accent.Bold(true), sk.Name)
			if sk.Compatibility != "" && !opts.verbose {
				nameLine += "  " + render(th.Muted, "["+truncateInline(sk.Compatibility, 32)+"]")
			}
			fmt.Fprintln(w, nameLine)

			for _, line := range wrapWords(sk.Description, descWidth, maxLines) {
				fmt.Fprintln(w, "    "+line)
			}

			if opts.verbose {
				if sk.Path != "" {
					fmt.Fprintf(w, "    %s %s\n", render(th.Muted, "path:"), render(th.Muted, shortenPathForCLI(sk.Path)))
				}
				if sk.Compatibility != "" {
					fmt.Fprintf(w, "    %s %s\n", render(th.Muted, "compatibility:"), sk.Compatibility)
				}
				if len(sk.AllowedTools) > 0 {
					fmt.Fprintf(w, "    %s %s\n", render(th.Muted, "allowed-tools:"), strings.Join(sk.AllowedTools, ", "))
				}
				if sk.License != "" {
					fmt.Fprintf(w, "    %s %s\n", render(th.Muted, "license:"), sk.License)
				}
				if res := opts.resources[sk.Name]; len(res) > 0 {
					fmt.Fprintf(w, "    %s %s\n", render(th.Muted, "resources:"), strings.Join(res, ", "))
				}
			}
		}
	}
}

func renderSkillShow(w io.Writer, meta runtime.SkillMeta, raw string, resources []string, width int) {
	th := tui.DefaultTheme()
	if width <= 0 {
		width = 88
	}
	title := meta.Name
	if title == "" {
		title = "skill"
	}
	fmt.Fprintln(w, th.Heading.Render(title))
	if meta.Path != "" {
		fmt.Fprintln(w, th.Muted.Render(shortenPathForCLI(meta.Path)))
	}
	if meta.Compatibility != "" {
		fmt.Fprintf(w, "%s %s\n", th.Muted.Render("compatibility:"), meta.Compatibility)
	}
	if len(meta.AllowedTools) > 0 {
		fmt.Fprintf(w, "%s %s\n", th.Muted.Render("allowed-tools:"), strings.Join(meta.AllowedTools, ", "))
	}
	if len(resources) > 0 {
		fmt.Fprintf(w, "%s %s\n", th.Muted.Render("resources:"), strings.Join(resources, ", "))
	}
	fmt.Fprintln(w, th.Muted.Render(strings.Repeat("─", min(width, 64))))
	body := skill.StripFrontmatter(raw)
	fmt.Fprintln(w, tui.RenderMarkdown(body, th, width))
}

func renderSkillsValidation(w io.Writer, results []skill.ValidationResult, styled bool) {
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

	okCount, failCount := 0, 0
	nameWidth := 0
	for _, r := range results {
		if n := ansi.StringWidth(r.Name); n > nameWidth {
			nameWidth = n
		}
	}
	if nameWidth > 28 {
		nameWidth = 28
	}

	// Print valid skills first and failing skills at the bottom right above the summary.
	ordered := make([]skill.ValidationResult, 0, len(results))
	for _, r := range results {
		if r.Valid {
			ordered = append(ordered, r)
		}
	}
	for _, r := range results {
		if !r.Valid {
			ordered = append(ordered, r)
		}
	}

	for _, r := range ordered {
		pad := strings.Repeat(" ", max(nameWidth-ansi.StringWidth(r.Name)+2, 2))
		shortPath := shortenPathForCLI(r.Path)
		if r.Valid {
			okCount++
			badge := render(th.Success, "✓")
			if !styled {
				badge = "ok  "
			}
			fmt.Fprintf(w, "%s %s%s%s\n", badge, render(th.Bold, r.Name), pad, render(th.Muted, shortPath))
			continue
		}
		failCount++
		badge := render(th.Danger, "✗")
		if !styled {
			badge = "FAIL"
		}
		fmt.Fprintf(w, "%s %s%s%s\n", badge, render(th.Danger.Bold(true), r.Name), pad, render(th.Muted, shortPath))
		for _, iss := range r.Issues {
			fmt.Fprintf(w, "    %s %s\n", render(th.Danger, "•"), iss.String())
		}
	}

	fmt.Fprintln(w)
	summary := fmt.Sprintf("%d valid, %d failed (%d total)", okCount, failCount, len(results))
	if failCount > 0 {
		fmt.Fprintln(w, render(th.Danger, summary))
	} else {
		fmt.Fprintln(w, render(th.Success, summary))
	}
}

func groupSkillsBySource(list []runtime.SkillMeta, cwd string, extraDirs, allDirs []string) []skillGroup {
	extraSet := make(map[string]bool, len(extraDirs))
	for _, d := range extraDirs {
		if d = strings.TrimSpace(d); d != "" {
			extraSet[filepath.Clean(d)] = true
		}
	}
	cleanCwd := filepath.Clean(cwd)
	home, _ := os.UserHomeDir()
	cleanHome := filepath.Clean(home)

	labelFor := func(dir string) string {
		c := filepath.Clean(dir)
		if extraSet[c] {
			return "Custom"
		}
		if cleanCwd != "" && isSubpath(cleanCwd, c) {
			return "Project"
		}
		if cleanHome != "" && isSubpath(cleanHome, c) {
			return "User"
		}
		return "Skills"
	}

	matchRoot := func(skillPath string) string {
		cleanP := filepath.Clean(skillPath)
		best := ""
		for _, d := range allDirs {
			cd := filepath.Clean(d)
			if isSubpath(cd, cleanP) && len(cd) > len(best) {
				best = cd
			}
		}
		if best != "" {
			return best
		}
		return filepath.Dir(filepath.Dir(cleanP))
	}

	groupIdx := map[string]int{}
	var groups []skillGroup
	for _, sk := range list {
		root := matchRoot(sk.Path)
		idx, ok := groupIdx[root]
		if !ok {
			idx = len(groups)
			groupIdx[root] = idx
			groups = append(groups, skillGroup{
				label: labelFor(root),
				dir:   root,
			})
		}
		groups[idx].items = append(groups[idx].items, sk)
	}
	return groups
}

func resolveSkillsCwd(explicitCwd string) (string, error) {
	if strings.TrimSpace(explicitCwd) != "" {
		abs, _, err := resolveCLICwd(explicitCwd)
		if err != nil {
			return "", usageError(err.Error(), "")
		}
		return abs, nil
	}
	wd, _ := os.Getwd()
	return wd, nil
}

func isSubpath(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func shortenPathForCLI(p string) string {
	if p == "" {
		return ""
	}
	p = filepath.Clean(p)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		if p == cleanHome {
			return "~"
		}
		if strings.HasPrefix(p, cleanHome+string(filepath.Separator)) {
			return "~" + strings.TrimPrefix(p, cleanHome)
		}
	}
	return p
}

func formatShortDirList(dirs []string) string {
	short := make([]string, 0, len(dirs))
	for _, d := range dirs {
		short = append(short, shortenPathForCLI(d))
	}
	return strings.Join(short, ", ")
}

// wrapWords wraps prose on word boundaries to fit maxWidth display cells, optionally
// capping output to maxLines with a clean ellipsis on the final line.
func wrapWords(text string, maxWidth, maxLines int) []string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return nil
	}
	if maxWidth < 16 {
		maxWidth = 16
	}
	words := strings.Fields(text)
	var lines []string
	var cur strings.Builder
	curW := 0

	flush := func() {
		if cur.Len() > 0 {
			lines = append(lines, cur.String())
			cur.Reset()
			curW = 0
		}
	}

	for _, word := range words {
		ww := ansi.StringWidth(word)
		if curW == 0 {
			if ww <= maxWidth {
				cur.WriteString(word)
				curW = ww
				continue
			}
			// Single token wider than maxWidth (e.g. URL or CJK sentence without spaces).
			rem := word
			for rem != "" {
				chunk := takeCells(rem, maxWidth)
				lines = append(lines, chunk)
				rem = rem[len(chunk):]
			}
			continue
		}
		if curW+1+ww <= maxWidth {
			cur.WriteByte(' ')
			cur.WriteString(word)
			curW += 1 + ww
		} else {
			flush()
			if ww <= maxWidth {
				cur.WriteString(word)
				curW = ww
			} else {
				rem := word
				for rem != "" {
					chunk := takeCells(rem, maxWidth)
					lines = append(lines, chunk)
					rem = rem[len(chunk):]
				}
			}
		}
	}
	flush()

	if maxLines > 0 && len(lines) > maxLines {
		last := strings.TrimRight(lines[maxLines-1], " ,;:-")
		if ansi.StringWidth(last)+1 > maxWidth {
			last = strings.TrimRight(takeCells(last, maxWidth-1), " ,;:-")
		}
		lines = append(lines[:maxLines-1], last+"…")
	}
	return lines
}

func takeCells(s string, maxCells int) string {
	if maxCells <= 0 {
		return ""
	}
	cells := 0
	for i, r := range s {
		rw := ansi.StringWidth(string(r))
		if rw <= 0 {
			rw = 1
		}
		if cells+rw > maxCells {
			if i == 0 {
				// Always consume at least one rune to guarantee progress.
				return string(r)
			}
			return s[:i]
		}
		cells += rw
	}
	return s
}
