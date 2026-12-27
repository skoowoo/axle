package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
	"github.com/spf13/cobra"
)

func newPromptCmd() *cobra.Command {
	var (
		cwd              string
		noWorkspace      bool
		extraDirs        []string
		skillsDirs       []string
		permissionMode   string
		shellConfigPath  string
		systemPrompt     string
		systemPromptFile string
		includeSchemas   bool
		asJSON           bool
	)

	cmd := &cobra.Command{
		Use:   "prompt",
		Short: "Preview the assembled static system prompt and tools without calling an LLM",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if noWorkspace && strings.TrimSpace(cwd) != "" {
				return errors.New("--cwd and --no-workspace cannot be used together")
			}
			if strings.TrimSpace(systemPrompt) != "" && strings.TrimSpace(systemPromptFile) != "" {
				return errors.New("--system-prompt and --system-prompt-file cannot be used together")
			}
			var parsedPermMode permission.Mode
			if strings.TrimSpace(permissionMode) != "" {
				pm, ok := permission.ParseMode(permissionMode)
				if !ok {
					return fmt.Errorf("invalid --permission-mode %q (want readonly|supervised|standard|permissive)", permissionMode)
				}
				parsedPermMode = pm
			}

			var resolvedCwd, modeLabel, projectCtx string
			if !noWorkspace {
				var wsNotice string
				var err error
				resolvedCwd, wsNotice, err = resolveCLICwd(cwd)
				if err != nil {
					return err
				}
				if wsNotice != "" && !asJSON {
					fmt.Fprintf(os.Stderr, "· %s\n", wsNotice)
				}

				_, modeLabel, _, err = resolveShellConfig(shellConfigPath, resolvedCwd)
				if err != nil {
					return err
				}
				if parsedPermMode != "" {
					modeLabel = string(parsedPermMode)
				}
				if resolvedCwd != "" {
					projectCtx = workspace.DefaultProjectContext(cmd.Context(), resolvedCwd)
				}
			}

			instructions := prompt.DefaultBaseInstructions
			if strings.TrimSpace(systemPrompt) != "" {
				instructions = strings.TrimSpace(systemPrompt)
			} else if systemPromptFile != "" {
				b, err := os.ReadFile(systemPromptFile)
				if err != nil {
					return err
				}
				instructions = strings.TrimSpace(string(b))
			}

			allSkillDirs := axlecfg.DefaultSkillDirs(resolvedCwd, skillsDirs...)
			skillSrc := skill.NewDirSource(allSkillDirs...)
			skills, _ := skillSrc.List(cmd.Context())

			var specs []runtime.ToolSpec
			if !noWorkspace {
				// Collect specs for built-in tools (including bash and load_skill when skills are present).
				builtins := tool.DefaultBuiltins(nil, nil)
				builtins = append(builtins, &tool.BashTool{})
				for _, tl := range builtins {
					specs = append(specs, tl.Spec())
				}
			}
			if len(skills) > 0 {
				if extra, err := skill.NewToolSource(skillSrc).Tools(cmd.Context(), 1, map[string]any{
					runtime.MetaKeyHasSkills: true,
				}); err == nil {
					for _, tl := range extra {
						specs = append(specs, tl.Spec())
					}
				}
			}
			if noWorkspace && len(specs) > 0 {
				if parsedPermMode != "" {
					modeLabel = string(parsedPermMode)
				} else {
					modeLabel = string(permission.ModeStandard)
				}
			}

			state := runtime.PromptState{
				Cwd:                resolvedCwd,
				ExtraWritableDirs:  extraDirs,
				PermissionModeHint: modeLabel,
				Instructions:       instructions,
				ProjectContext:     projectCtx,
				Skills:             skills,
				Tools:              specs,
			}
			sec := prompt.DefaultSections(state)
			req := runtime.ModelRequest{
				System: runtime.SystemPrompt{StaticPrefix: sec.Join()},
				Tools:  specs,
			}

			if asJSON {
				fmt.Fprint(os.Stdout, prompt.FormatRequest(req, prompt.DebugOptions{
					Full: true,
					JSON: true,
				}))
				return nil
			}

			// Show per-section character breakdown before the full prompt preview.
			fmt.Fprintf(os.Stdout, "sections: instructions=%d · discipline=%d · environment=%d · project=%d · skills=%d chars\n\n",
				len(sec.Instructions), len(sec.Discipline), len(sec.Environment), len(sec.Project), len(sec.Skills))
			fmt.Fprint(os.Stdout, prompt.FormatRequest(req, prompt.DebugOptions{
				Full:               true,
				IncludeToolSchemas: includeSchemas,
			}))
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&cwd, "cwd", "", "Working directory to inspect")
	f.BoolVar(&noWorkspace, "no-workspace", false, "Preview without workspace tools or project context")
	f.StringArrayVar(&extraDirs, "add-dir", nil, "Additional allowed directories")
	f.StringArrayVar(&skillsDirs, "skills-dir", nil, "Additional Agent Skills directories")
	f.StringVar(&permissionMode, "permission-mode", "", "Permission restriction level: readonly|supervised|standard|permissive")
	f.StringVar(&shellConfigPath, "shell-config", "", "Path to agsh JSON security config")
	f.StringVar(&systemPrompt, "system-prompt", "", "Inline static system instructions")
	f.StringVar(&systemPromptFile, "system-prompt-file", "", "Load static system instructions from file")
	f.BoolVar(&includeSchemas, "schemas", false, "Include full JSON input schemas for tools")
	f.BoolVar(&asJSON, "json", false, "Output assembled prompt and tool specs as JSON")
	return cmd
}
