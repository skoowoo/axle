package permission

import (
	"path/filepath"
	"slices"
	"strings"
)

var trustedBinDirs = map[string]bool{
	"/bin":              true,
	"/usr/bin":          true,
	"/usr/local/bin":    true,
	"/opt/homebrew/bin": true,
	"/sbin":             true,
	"/usr/sbin":         true,
	"/usr/local/go/bin": true,
}

func normalizeTrustedCommand(name string) (base string, trusted bool) {
	if name == "" {
		return "", false
	}
	if !strings.ContainsRune(name, '/') {
		return name, true
	}
	clean := filepath.Clean(name)
	if !filepath.IsAbs(clean) {
		return filepath.Base(clean), false
	}
	dir := filepath.Dir(clean)
	if trustedBinDirs[dir] {
		return filepath.Base(clean), true
	}
	return filepath.Base(clean), false
}

// Always-read-only commands with no file-writing, system-mutating, or command-execution flags.
var unconditionallyReadOnlyCommands = map[string]bool{
	"pwd":         true,
	"whoami":      true,
	"id":          true,
	"uname":       true,
	"uptime":      true,
	"arch":        true,
	"nproc":       true,
	"tty":         true,
	"true":        true,
	"false":       true,
	"basename":    true,
	"dirname":     true,
	"realpath":    true,
	"readlink":    true,
	"stat":        true,
	"wc":          true,
	"du":          true,
	"df":          true,
	"which":       true,
	"type":        true,
	"ls":          true,
	"cat":         true,
	"head":        true,
	"nl":          true,
	"tac":         true,
	"rev":         true,
	"cut":         true,
	"tr":          true,
	"paste":       true,
	"join":        true,
	"comm":        true,
	"diff":        true,
	"cmp":         true,
	"fold":        true,
	"fmt":         true,
	"column":      true,
	"strings":     true,
	"hexdump":     true,
	"od":          true,
	"md5":         true,
	"md5sum":      true,
	"sha1sum":     true,
	"sha256sum":   true,
	"shasum":      true,
	"cksum":       true,
	"echo":        true,
	"seq":         true,
	"ps":          true,
	"free":        true,
	"vm_stat":     true,
	"sw_vers":     true,
	"lsb_release": true,
	"cal":         true,
	"expr":        true,
	"grep":        true,
	"egrep":       true,
	"fgrep":       true,
	"ag":          true,
	"jq":          true,
	"printenv":    true,
	"test":        true,
	"[":           true,
	"cd":          true,
}

// Per-tool exact flags that strictly print version info and exit.
var versionQueryFlags = map[string][]string{
	"node":      {"--version", "-v"},
	"npm":       {"--version", "-v"},
	"pnpm":      {"--version", "-v"},
	"yarn":      {"--version", "-v"},
	"bun":       {"--version", "-v"},
	"ruby":      {"--version", "-v"},
	"php":       {"--version", "-v"},
	"brew":      {"--version", "-v"},
	"redis-cli": {"--version", "-v"},
	"python":    {"--version", "-V"},
	"python3":   {"--version", "-V"},
	"rustc":     {"--version", "-V"},
	"cargo":     {"--version", "-V"},
	"java":      {"--version", "-version"},
	"javac":     {"--version", "-version"},
	"gcc":       {"--version"},
	"clang":     {"--version"},
	"make":      {"--version", "-v"},
	"cmake":     {"--version"},
	"gh":        {"--version"},
	"sqlite3":   {"--version", "-version"},
	"psql":      {"--version", "-V"},
}

var (
	uniqValueFlags = map[string]bool{
		"-f": true, "-s": true, "-w": true,
		"--skip-fields": true, "--skip-chars": true, "--check-chars": true,
	}
	dateValueFlags = map[string]bool{
		"-d": true, "--date": true, "-f": true, "--file": true, "-r": true, "--reference": true,
	}
	gitBranchValueFlags = map[string]bool{
		"--contains": true, "--no-contains": true, "--merged": true, "--no-merged": true,
		"--points-at": true, "--format": true, "--sort": true, "--color": true, "--abbrev": true,
		"--column": true,
	}
	gitTagValueFlags = map[string]bool{
		"--contains": true, "--no-contains": true, "--merged": true, "--no-merged": true,
		"--points-at": true, "--format": true, "--sort": true, "--color": true, "-n": true,
	}
)

func classifyParsedCommand(argv []string) ParsedCommand {
	base, readOnly, reason := classifyCommandReadOnly(argv)
	return ParsedCommand{
		Name:     argv[0],
		BaseName: base,
		Args:     argv,
		ReadOnly: readOnly,
		Reason:   reason,
	}
}

// classifyCommandReadOnly classifies argv without retaining any reference to argv,
// allowing stack-allocated argv buffers on the fast path to stay on the stack (0 allocs).
func classifyCommandReadOnly(argv []string) (base string, readOnly bool, reason string) {
	name := argv[0]
	base, trusted := normalizeTrustedCommand(name)
	if !trusted {
		return base, false, "bash command requires approval: " + name
	}

	args := argv[1:]
	if unconditionallyReadOnlyCommands[base] {
		return base, true, ""
	}

	switch base {
	case "git":
		ok, r := isReadOnlyGit(args)
		return base, ok, r
	case "go":
		ok, r := isReadOnlyGo(args)
		return base, ok, r
	case "docker":
		ok, r := isReadOnlyDocker(args)
		return base, ok, r
	case "kubectl":
		ok, r := isReadOnlyKubectl(args)
		return base, ok, r
	case "hostname":
		if !hasShortFlagChar(args, 'F') && !hasAnyFlag(args, "--file") && countPositionalArgs(args, nil) == 0 {
			return base, true, ""
		}
		return base, false, "hostname mutation requires approval"
	case "file":
		if hasShortFlagChar(args, 'C') || hasAnyFlag(args, "--compile") {
			return base, false, "file --compile requires approval"
		}
		return base, true, ""
	case "env":
		if len(args) == 0 {
			return base, true, ""
		}
		return base, false, "env with command arguments requires approval"
	case "command":
		if len(args) >= 2 && (args[0] == "-v" || args[0] == "-V") {
			return base, true, ""
		}
		return base, false, "command requires approval"
	case "printf":
		if hasShortFlagChar(args, 'v') {
			return base, false, "printf -v requires approval"
		}
		return base, true, ""
	case "tail":
		if hasShortFlagChar(args, 'f') || hasShortFlagChar(args, 'F') || hasAnyFlag(args, "--follow") {
			return base, false, "tail --follow requires approval"
		}
		return base, true, ""
	case "date":
		if isReadOnlyDate(args) {
			return base, true, ""
		}
		return base, false, "date with mutation flags requires approval"
	case "sort":
		if hasAnyFlag(args, "-o", "--output", "--compress-program") || hasShortFlagChar(args, 'o') {
			return base, false, "sort with output/program flags requires approval"
		}
		return base, true, ""
	case "uniq":
		if countPositionalArgs(args, uniqValueFlags) <= 1 {
			return base, true, ""
		}
		return base, false, "uniq with output file requires approval"
	case "base64":
		if hasAnyFlag(args, "-o", "--output") || hasShortFlagChar(args, 'o') {
			return base, false, "base64 with output file requires approval"
		}
		return base, true, ""
	case "tree":
		if hasAnyFlag(args, "-o") || hasShortFlagChar(args, 'o') {
			return base, false, "tree with output file requires approval"
		}
		return base, true, ""
	case "rg":
		if hasAnyFlag(args, "--pre", "--pre-glob") {
			return base, false, "rg --pre requires approval"
		}
		return base, true, ""
	case "fd", "fdfind":
		if hasAnyFlag(args, "-x", "-X", "--exec", "--exec-batch") || hasShortFlagChar(args, 'x') || hasShortFlagChar(args, 'X') {
			return base, false, "fd --exec requires approval"
		}
		return base, true, ""
	case "find":
		if isReadOnlyFind(args) {
			return base, true, ""
		}
		return base, false, "find with exec/delete/output predicates requires approval"
	}

	if flags, ok := versionQueryFlags[base]; ok && len(args) == 1 && slices.Contains(flags, args[0]) {
		return base, true, ""
	}

	return base, false, "bash command requires approval: " + base
}

func isReadOnlyDate(args []string) bool {
	if hasShortFlagChar(args, 's') || hasAnyFlag(args, "--set") {
		return false
	}
	skipNext := false
	for _, arg := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "-") {
			if dateValueFlags[arg] {
				skipNext = true
			}
			continue
		}
		// Only +FORMAT positional arguments are guaranteed read-only across GNU and BSD date.
		if !strings.HasPrefix(arg, "+") {
			return false
		}
	}
	return true
}

func isReadOnlyFind(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fprintf", "-fls":
			return false
		}
	}
	return true
}

func isReadOnlyGit(args []string) (bool, string) {
	subcmd, subArgs, ok, reason := parseGitSubcommand(args)
	if !ok {
		return false, reason
	}
	if subcmd == "" {
		// e.g. `git --version` or `git --help`
		return true, ""
	}
	if hasDangerousGitFlag(subArgs) {
		return false, "git " + subcmd + " with pager/output/filter flags requires approval"
	}

	switch subcmd {
	case "status", "log", "show", "diff", "diff-tree", "diff-files", "diff-index",
		"blame", "annotate", "shortlog", "describe", "rev-parse", "rev-list",
		"merge-base", "cat-file", "ls-files", "ls-tree", "for-each-ref", "show-ref",
		"name-rev", "check-ignore", "check-attr", "count-objects", "grep",
		"help", "version", "whatchanged", "cherry", "range-diff":
		return true, ""

	case "branch":
		if isReadOnlyGitBranch(subArgs) {
			return true, ""
		}
		return false, "git branch mutation requires approval"

	case "tag":
		if isReadOnlyGitTag(subArgs) {
			return true, ""
		}
		return false, "git tag mutation requires approval"

	case "remote":
		if len(subArgs) == 0 || (len(subArgs) == 1 && (subArgs[0] == "-v" || subArgs[0] == "--verbose")) {
			return true, ""
		}
		if subArgs[0] == "show" || subArgs[0] == "get-url" {
			return true, ""
		}
		return false, "git remote " + subArgs[0] + " requires approval"

	case "stash":
		if len(subArgs) > 0 && (subArgs[0] == "list" || subArgs[0] == "show") {
			return true, ""
		}
		return false, "git stash mutation requires approval"

	case "config":
		if isReadOnlyGitConfig(subArgs) {
			return true, ""
		}
		return false, "git config write requires approval"

	case "reflog":
		if len(subArgs) == 0 || strings.HasPrefix(subArgs[0], "-") || subArgs[0] == "show" {
			return true, ""
		}
		return false, "git reflog " + subArgs[0] + " requires approval"

	case "symbolic-ref":
		if hasAnyFlag(subArgs, "-d", "--delete") {
			return false, "git symbolic-ref delete requires approval"
		}
		if countPositionalArgs(subArgs, nil) <= 1 {
			return true, ""
		}
		return false, "git symbolic-ref write requires approval"

	case "worktree":
		if len(subArgs) > 0 && subArgs[0] == "list" {
			return true, ""
		}
		return false, "git worktree mutation requires approval"

	case "submodule":
		if len(subArgs) > 0 && subArgs[0] == "status" {
			return true, ""
		}
		return false, "git submodule mutation requires approval"

	default:
		return false, "git " + subcmd + " requires approval"
	}
}

func hasDangerousGitFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if len(arg) < 2 || arg[0] != '-' {
			continue
		}
		if arg[1] != '-' {
			if strings.IndexByte(arg[1:], 'O') >= 0 {
				return true
			}
			continue
		}
		switch arg {
		case "--output", "--ext-diff", "--open-files-in-pager", "--textconv", "--filters":
			return true
		}
		if strings.HasPrefix(arg, "--output=") ||
			strings.HasPrefix(arg, "--ext-diff=") ||
			strings.HasPrefix(arg, "--open-files-in-pager=") ||
			strings.HasPrefix(arg, "--textconv=") ||
			strings.HasPrefix(arg, "--filters=") {
			return true
		}
	}
	return false
}

func parseGitSubcommand(args []string) (subcmd string, subArgs []string, ok bool, reason string) {
	i := 0
	sawVersionOrHelp := false
	for i < len(args) {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			return arg, args[i+1:], true, ""
		}
		switch {
		case arg == "-c" || strings.HasPrefix(arg, "-c") ||
			arg == "--config-env" || strings.HasPrefix(arg, "--config-env=") ||
			arg == "--exec-path" || strings.HasPrefix(arg, "--exec-path="):
			return "", nil, false, "git " + arg + " requires approval"
		case arg == "-C" || arg == "--git-dir" || arg == "--work-tree":
			if i+1 >= len(args) {
				return "", nil, false, "incomplete git flag " + arg
			}
			i += 2
		case strings.HasPrefix(arg, "--git-dir=") || strings.HasPrefix(arg, "--work-tree="):
			i++
		case arg == "--no-pager" || arg == "-P" || arg == "--bare" ||
			arg == "--no-replace-objects" || arg == "--literal-pathspecs" ||
			arg == "--glob-pathspecs" || arg == "--noglob-pathspecs" ||
			arg == "--icase-pathspecs" || arg == "--no-optional-locks":
			i++
		case arg == "--version" || arg == "-v" || arg == "--help" || arg == "-h":
			sawVersionOrHelp = true
			i++
		default:
			return "", nil, false, "unknown git global flag " + arg + " requires approval"
		}
	}
	if sawVersionOrHelp {
		return "", nil, true, ""
	}
	return "", nil, false, "git requires subcommand"
}

func isReadOnlyGitBranch(args []string) bool {
	if hasAnyFlag(args, "-d", "-D", "--delete", "-m", "-M", "--move", "-c", "-C", "--copy",
		"-f", "--force", "-u", "--set-upstream-to", "--unset-upstream", "--edit-description", "--create-reflog") {
		return false
	}
	if hasShortFlagChar(args, 'd') || hasShortFlagChar(args, 'D') || hasShortFlagChar(args, 'm') ||
		hasShortFlagChar(args, 'M') || hasShortFlagChar(args, 'c') || hasShortFlagChar(args, 'C') ||
		hasShortFlagChar(args, 'f') || hasShortFlagChar(args, 'u') {
		return false
	}
	hasList := hasAnyFlag(args, "-l", "--list")
	pos := countPositionalArgs(args, gitBranchValueFlags)
	if pos == 0 {
		return true
	}
	return hasList
}

func isReadOnlyGitTag(args []string) bool {
	if hasAnyFlag(args, "-a", "--annotate", "-s", "--sign", "-u", "--local-user", "-m", "--message",
		"-F", "--file", "-d", "--delete", "-f", "--force", "-e", "--edit") {
		return false
	}
	if hasShortFlagChar(args, 'a') || hasShortFlagChar(args, 's') || hasShortFlagChar(args, 'u') ||
		hasShortFlagChar(args, 'm') || hasShortFlagChar(args, 'F') || hasShortFlagChar(args, 'd') ||
		hasShortFlagChar(args, 'f') || hasShortFlagChar(args, 'e') {
		return false
	}
	pos := countPositionalArgs(args, gitTagValueFlags)
	if pos == 0 {
		return true
	}
	return hasAnyFlag(args, "-l", "--list")
}

func isReadOnlyGitConfig(args []string) bool {
	if hasAnyFlag(args, "--unset", "--unset-all", "--add", "--replace-all",
		"--remove-section", "--rename-section", "-e", "--edit") {
		return false
	}
	return hasAnyFlag(args, "-l", "--list", "--get", "--get-all", "--get-regexp", "--get-urlmatch")
}

func isReadOnlyGo(args []string) (bool, string) {
	if len(args) == 0 {
		return false, "go requires subcommand"
	}
	switch args[0] {
	case "version", "doc", "help":
		return true, ""
	case "env":
		if hasAnyFlag(args[1:], "-w", "-u") {
			return false, "go env write requires approval"
		}
		return true, ""
	default:
		return false, "go " + args[0] + " requires approval"
	}
}

func isReadOnlyDocker(args []string) (bool, string) {
	if len(args) == 0 {
		return false, "docker requires subcommand"
	}
	switch args[0] {
	case "ps", "images", "version", "info", "inspect":
		return true, ""
	case "logs":
		if hasAnyFlag(args[1:], "-f", "--follow") || hasShortFlagChar(args[1:], 'f') {
			return false, "docker logs --follow requires approval"
		}
		return true, ""
	default:
		return false, "docker " + args[0] + " requires approval"
	}
}

func isReadOnlyKubectl(args []string) (bool, string) {
	if len(args) == 0 {
		return false, "kubectl requires subcommand"
	}
	switch args[0] {
	case "get", "describe", "version", "cluster-info", "api-resources", "api-versions", "explain":
		if hasAnyFlag(args[1:], "-w", "--watch", "--watch-only") || hasShortFlagChar(args[1:], 'w') {
			return false, "kubectl --watch requires approval"
		}
		return true, ""
	case "logs":
		if hasAnyFlag(args[1:], "-f", "--follow") || hasShortFlagChar(args[1:], 'f') {
			return false, "kubectl logs --follow requires approval"
		}
		return true, ""
	default:
		return false, "kubectl " + args[0] + " requires approval"
	}
}

func hasAnyFlag(args []string, flags ...string) bool {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		for _, f := range flags {
			if arg == f || (strings.HasPrefix(f, "--") && strings.HasPrefix(arg, f+"=")) {
				return true
			}
		}
	}
	return false
}

func hasShortFlagChar(args []string, ch byte) bool {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if len(arg) >= 2 && arg[0] == '-' && arg[1] != '-' {
			if strings.IndexByte(arg[1:], ch) >= 0 {
				return true
			}
		}
	}
	return false
}

func countPositionalArgs(args []string, valueFlags map[string]bool) int {
	count := 0
	skipNext := false
	afterDashDash := false
	for _, arg := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if afterDashDash {
			count++
			continue
		}
		if arg == "--" {
			afterDashDash = true
			continue
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			if valueFlags != nil && valueFlags[arg] {
				skipNext = true
			}
			continue
		}
		count++
	}
	return count
}
