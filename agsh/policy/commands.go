package policy

import (
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ClassifyFunc classifies a command's arguments (argv[1:]).
// Return ok=true to claim the classification, or ok=false to fall through to
// static category tables and built-in rules.
type ClassifyFunc func(args []string) (cat CommandCategory, reason string, ok bool)

// Classifier maps resolved command argv slices to semantic CommandCategory values.
// Use DefaultClassifier() to start from agsh's built-in tables, or NewClassifier()
// to build a classification table from scratch.
//
// A Classifier is safe for concurrent Classify calls once configured; do not call
// Set/SetFunc concurrently with Classify. NewEngine clones the provided Classifier
// so subsequent caller mutations never race with evaluation.
type Classifier struct {
	useBuiltins bool
	categories  map[string]CommandCategory
	funcs       map[string]ClassifyFunc
}

var builtinClassifier = &Classifier{useBuiltins: true}

// DefaultClassifier returns a new Classifier pre-populated with agsh's built-in
// command classification tables. Call Set or SetFunc to extend or override entries.
func DefaultClassifier() *Classifier {
	return &Classifier{useBuiltins: true}
}

// NewClassifier returns an empty Classifier with no built-in command tables.
func NewClassifier() *Classifier {
	return &Classifier{useBuiltins: false}
}

// Clone returns an independent copy of c that can be customized without affecting c.
func (c *Classifier) Clone() *Classifier {
	if c == nil {
		return DefaultClassifier()
	}
	cp := &Classifier{useBuiltins: c.useBuiltins}
	if len(c.categories) > 0 {
		cp.categories = make(map[string]CommandCategory, len(c.categories))
		for k, v := range c.categories {
			cp.categories[k] = v
		}
	}
	if len(c.funcs) > 0 {
		cp.funcs = make(map[string]ClassifyFunc, len(c.funcs))
		for k, v := range c.funcs {
			cp.funcs[k] = v
		}
	}
	return cp
}

// Set assigns a static CommandCategory to cmd (matched by command basename),
// overriding any built-in classification for cmd.
func (c *Classifier) Set(cmd string, cat CommandCategory) *Classifier {
	if c == nil || cmd == "" {
		return c
	}
	if c.categories == nil {
		c.categories = make(map[string]CommandCategory)
	}
	c.categories[commandBaseName(cmd)] = cat
	return c
}

// SetFunc registers an argument-aware classifier for cmd (matched by command basename).
// Custom functions take precedence over static Set mappings and built-in tables.
func (c *Classifier) SetFunc(cmd string, fn ClassifyFunc) *Classifier {
	if c == nil || cmd == "" {
		return c
	}
	name := commandBaseName(cmd)
	if fn == nil {
		delete(c.funcs, name)
		return c
	}
	if c.funcs == nil {
		c.funcs = make(map[string]ClassifyFunc)
	}
	c.funcs[name] = fn
	return c
}

// NormalizeCommandArgv strips leading global/group flags before subcommands for
// common CLI tools (git, docker, npm, cargo, kubectl) so prefix matchers cannot
// be bypassed by flags like `git -C repo push` or `docker --context x exec`.
// Returns nil when argv needs no normalization.
func NormalizeCommandArgv(argv []string) []string {
	if len(argv) < 2 {
		return nil
	}
	base := commandBaseName(argv[0])
	switch base {
	case "git":
		idx := firstSubcommandIndex("git", argv[1:])
		if idx <= 0 {
			return nil
		}
		out := make([]string, 0, 1+len(argv[1+idx:]))
		out = append(out, argv[0])
		out = append(out, argv[1+idx:]...)
		return out
	case "docker":
		sub, rest := dockerSubcommand(argv[1:])
		if sub == "" {
			return nil
		}
		out := []string{argv[0], sub}
		switch sub {
		case "compose", "container", "image", "volume", "network", "system", "builder", "buildx", "context", "manifest", "plugin", "secret", "config", "service", "stack", "swarm", "node":
			act, actRest := dockerActionWithArgs(rest)
			if act != "" {
				out = append(out, act)
				out = append(out, actRest...)
				return out
			}
		}
		out = append(out, rest...)
		return out
	case "npm", "pnpm", "yarn", "cargo", "kubectl":
		args := argv[1:]
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				return nil
			}
			if strings.HasPrefix(a, "-") {
				switch a {
				case "--prefix", "-C", "--manifest-path", "--context", "-n", "--namespace", "--kubeconfig", "--cluster", "--user":
					i++
				}
				continue
			}
			if i == 0 {
				return nil
			}
			out := make([]string, 0, 1+len(args[i:]))
			out = append(out, argv[0])
			out = append(out, args[i:]...)
			return out
		}
	}
	return nil
}

// CommandBaseName extracts the lowercased basename of an executable path/name.
func CommandBaseName(arg string) string {
	return commandBaseName(arg)
}

// IsAlwaysReadOnly reports whether cmd (by basename) is unconditionally read-only
// regardless of dynamic arguments under c.
func (c *Classifier) IsAlwaysReadOnly(cmd string) bool {
	base := commandBaseName(cmd)
	if c != nil {
		if _, hasFn := c.funcs[base]; hasFn {
			return false
		}
		if cat, ok := c.categories[base]; ok {
			return cat == CategoryReadOnly
		}
		if !c.useBuiltins {
			return false
		}
	}
	_, ok := alwaysReadOnlyCommands[base]
	return ok
}

// Classify performs a semantic classification of an already-expanded argv slice.
func (c *Classifier) Classify(argv []string) (CommandCategory, string) {
	if len(argv) == 0 || argv[0] == "" {
		return CategoryUnknown, "empty command"
	}
	if c == nil {
		c = builtinClassifier
	}

	name := commandBaseName(argv[0])
	args := argv[1:]

	if len(c.funcs) > 0 {
		if fn, ok := c.funcs[name]; ok {
			if cat, reason, matched := fn(args); matched {
				if reason == "" {
					reason = defaultCategoryReason(cat)
				}
				return cat, reason
			}
		}
	}

	if len(c.categories) > 0 {
		if cat, ok := c.categories[name]; ok {
			return cat, defaultCategoryReason(cat)
		}
	}

	if c.useBuiltins {
		return classifyBuiltin(name, args)
	}
	return CategoryUnknown, "unclassified command"
}

func (c *Classifier) isAlwaysReadOnly(cmd string) bool {
	if c == nil {
		c = builtinClassifier
	}
	name := commandBaseName(cmd)
	if len(c.funcs) > 0 {
		if _, ok := c.funcs[name]; ok {
			return false
		}
	}
	if len(c.categories) > 0 {
		if cat, ok := c.categories[name]; ok {
			return cat == CategoryReadOnly
		}
	}
	if c.useBuiltins {
		_, ok := alwaysReadOnlyCommands[name]
		return ok
	}
	return false
}

func defaultCategoryReason(cat CommandCategory) string {
	switch cat {
	case CategoryReadOnly:
		return "read-only command"
	case CategoryMutating:
		return "mutating command"
	case CategoryDestructive:
		return "destructive command"
	case CategoryNetwork:
		return "network command"
	case CategoryExecWrapper:
		return "command wrapper or interpreter"
	default:
		return "unclassified command"
	}
}

func classifyBuiltin(name string, args []string) (CommandCategory, string) {
	if _, ok := destructiveCommands[name]; ok {
		return CategoryDestructive, "destructive command"
	}
	if reason, ok := destructiveSubcommandReason(name, args); ok {
		return CategoryDestructive, reason
	}
	if _, ok := networkCommands[name]; ok {
		return CategoryNetwork, "network command"
	}
	if _, ok := execWrapperCommands[name]; ok {
		return CategoryExecWrapper, "command wrapper or interpreter"
	}
	// `env` with arguments can execute arbitrary binaries (`env rm -rf /`);
	// only bare `env` (no args) is read-only.
	if name == "env" && len(args) > 0 {
		return CategoryExecWrapper, "command wrapper or interpreter"
	}
	// `command` without -v/-V executes another command.
	if name == "command" && !isReadOnlyCommandLookup(args) {
		return CategoryExecWrapper, "command wrapper or interpreter"
	}

	if isReadOnlyCommand(name, args) {
		return CategoryReadOnly, "read-only command"
	}

	if _, ok := knownMutatingCommands[name]; ok {
		return CategoryMutating, "mutating command"
	}

	return CategoryUnknown, "unclassified command"
}

// IsCatastrophicRM reports whether argv is a recursive rm command targeting a
// catastrophic root, home, system directory, or workspace-anchor path (/, /*, ~,
// ~/*, ., ./, .., ../, *, ./*, /etc, /Users, etc.), regardless of flag ordering
// or spelling (-r -f, -rf, -fr, --recursive --force, --).
func IsCatastrophicRM(argv []string) bool {
	if len(argv) < 2 || commandBaseName(argv[0]) != "rm" {
		return false
	}
	recursive := false
	var targets []string
	afterDoubleDash := false
	for _, a := range argv[1:] {
		if !afterDoubleDash {
			if a == "--" {
				afterDoubleDash = true
				continue
			}
			if a == "--recursive" || a == "-r" || a == "-R" {
				recursive = true
				continue
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
				if strings.ContainsAny(a[1:], "rR") {
					recursive = true
				}
				continue
			}
			if strings.HasPrefix(a, "--") {
				continue
			}
		}
		targets = append(targets, a)
	}
	if !recursive {
		return false
	}
	home, _ := os.UserHomeDir()
	homeClean := ""
	if home != "" {
		homeClean = filepath.Clean(home)
	}
	for _, t := range targets {
		if isCatastrophicRMTarget(t, homeClean) {
			return true
		}
	}
	return false
}

var catastrophicRMSystemDirs = map[string]struct{}{
	"/etc": {}, "/usr": {}, "/bin": {}, "/sbin": {}, "/lib": {}, "/lib64": {},
	"/var": {}, "/boot": {}, "/dev": {}, "/proc": {}, "/sys": {}, "/root": {},
	"/home": {}, "/Users": {}, "/System": {}, "/Library": {}, "/Applications": {},
}

func isCatastrophicRMTarget(raw, homeClean string) bool {
	t := strings.TrimSpace(raw)
	if t == "" {
		return false
	}
	// Unexpanded tilde or $HOME anchors.
	switch t {
	case "~", "~/", "~/*", "~*", "$HOME", "${HOME}", "$HOME/", "${HOME}/", "$HOME/*", "${HOME}/*", "*", "./*":
		return true
	}
	if strings.HasPrefix(t, "~/") {
		rest := strings.TrimLeft(t[2:], "/")
		if rest == "" || rest == "*" || rest == "." || rest == "./" {
			return true
		}
	}
	// Strip trailing glob wildcard to check if removing everything directly under a critical root.
	base := t
	if strings.HasSuffix(base, "/*") {
		base = strings.TrimSuffix(base, "/*")
		if base == "" {
			return true // "/*" or "//*"
		}
	}
	c := filepath.Clean(base)
	if c == "/" || c == "." || c == ".." || strings.HasPrefix(c, "../") || c == "*" {
		return true
	}
	if homeClean != "" && c == homeClean {
		return true
	}
	if _, ok := catastrophicRMSystemDirs[c]; ok {
		return true
	}
	return false
}

func destructiveSubcommandReason(name string, args []string) (string, bool) {
	if name == "rm" {
		for _, a := range args {
			if a == "--" {
				break
			}
			if a == "--recursive" || a == "-r" || a == "-R" {
				return "destructive recursive deletion (rm " + a + ")", true
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "rR") {
				return "destructive recursive deletion (rm " + a + ")", true
			}
		}
		return "", false
	}
	if name == "docker" {
		return destructiveDockerReason(args)
	}
	if name != "git" {
		return "", false
	}
	subIdx := firstSubcommandIndex(name, args)
	if subIdx < 0 {
		return "", false
	}
	sub := args[subIdx]
	subArgs := args[subIdx+1:]

	switch sub {
	case "reset":
		for _, a := range subArgs {
			if a == "--" {
				break
			}
			if a == "--hard" || a == "--merge" {
				return "destructive git reset (" + a + " discards uncommitted changes)", true
			}
		}
	case "clean":
		for _, a := range subArgs {
			if a == "--" {
				break
			}
			if a == "--force" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'f')) {
				return "destructive git clean (deletes untracked files)", true
			}
		}
	case "push":
		for _, a := range subArgs {
			if a == "--" {
				break
			}
			if a == "-f" || a == "--force" || a == "--force-with-lease" || strings.HasPrefix(a, "--force-with-lease=") ||
				a == "--delete" || a == "-d" || a == "--mirror" || a == "--prune" {
				return "destructive git push (" + a + " rewrites or deletes remote refs)", true
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
				if strings.ContainsAny(a[1:], "fd") {
					return "destructive git push (" + a + " rewrites or deletes remote refs)", true
				}
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			if strings.HasPrefix(a, "+") || strings.HasPrefix(a, ":") {
				return "destructive git push (refspec " + a + " force-updates or deletes remote ref)", true
			}
		}
	case "rm":
		for _, a := range subArgs {
			if a == "--" {
				break
			}
			if a == "-n" || a == "--dry-run" {
				return "", false
			}
		}
		return "destructive git rm (deletes tracked files)", true
	case "rebase":
		for _, a := range subArgs {
			if a == "--" {
				break
			}
			if a == "-x" || a == "--exec" || strings.HasPrefix(a, "--exec=") ||
				a == "-i" || a == "--interactive" {
				return "destructive git rebase (" + a + " executes commands or rewrites history interactively)", true
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "xi") {
				return "destructive git rebase (" + a + " executes commands or rewrites history interactively)", true
			}
		}
	case "branch":
		hasDelete, hasForce := false, false
		for _, a := range subArgs {
			if a == "--" {
				break
			}
			switch a {
			case "-D":
				return "destructive git branch deletion (-D)", true
			case "-d", "--delete":
				hasDelete = true
			case "-f", "--force":
				hasForce = true
			default:
				if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
					if strings.ContainsRune(a[1:], 'D') {
						return "destructive git branch deletion (" + a + ")", true
					}
					if strings.ContainsRune(a[1:], 'd') {
						hasDelete = true
					}
					if strings.ContainsRune(a[1:], 'f') {
						hasForce = true
					}
				}
			}
		}
		if hasDelete && hasForce {
			return "destructive git branch deletion (--delete --force)", true
		}
	case "tag":
		for _, a := range subArgs {
			if a == "--" {
				break
			}
			if a == "-d" || a == "--delete" {
				return "destructive git tag deletion (" + a + ")", true
			}
		}
	case "stash":
		if len(subArgs) > 0 && (subArgs[0] == "drop" || subArgs[0] == "clear") {
			return "destructive git stash " + subArgs[0], true
		}
	case "restore":
		hasStaged, hasWorktree := false, false
		for _, a := range subArgs {
			if a == "--" {
				break
			}
			if a == "--staged" || a == "-S" {
				hasStaged = true
			} else if a == "--worktree" || a == "-W" {
				hasWorktree = true
			} else if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
				if strings.ContainsRune(a[1:], 'S') {
					hasStaged = true
				}
				if strings.ContainsRune(a[1:], 'W') {
					hasWorktree = true
				}
			}
		}
		// git restore overwrites working tree files unless restricted solely to --staged.
		if hasWorktree || !hasStaged {
			return "destructive git restore (overwrites working tree files)", true
		}
	case "reflog":
		if len(subArgs) > 0 && (subArgs[0] == "expire" || subArgs[0] == "delete") {
			return "destructive git reflog " + subArgs[0], true
		}
	case "filter-branch":
		return "destructive git filter-branch (rewrites repository history)", true
	case "switch":
		for _, a := range subArgs {
			if a == "--" {
				break
			}
			if a == "-f" || a == "--force" || a == "--discard-changes" {
				return "destructive git switch (" + a + " discards local changes)", true
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'f') {
				return "destructive git switch (" + a + " discards local changes)", true
			}
		}
	case "checkout":
		for i, a := range subArgs {
			if a == "--" && i+1 < len(subArgs) {
				return "destructive git checkout (overwrites working tree files)", true
			}
			if a == "." {
				return "destructive git checkout . (overwrites working tree files)", true
			}
			if a == "-f" || a == "--force" {
				return "destructive git checkout (" + a + " discards local changes)", true
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'f') {
				return "destructive git checkout (" + a + " discards local changes)", true
			}
		}
	}
	return "", false
}

// ClassifyCommand performs a zero-allocation semantic classification of an already-expanded
// argv slice using the built-in command tables.
func ClassifyCommand(argv []string) (CommandCategory, string) {
	return builtinClassifier.Classify(argv)
}

// ApprovalScope returns a coarse session-level approval key (e.g. "git commit", "go test")
// for commands where session-wide approval is safe. It returns "" for shells, interpreters,
// destructive tools, and high-risk subcommands so they always require per-invocation approval.
func ApprovalScope(argv []string) string {
	if len(argv) == 0 || argv[0] == "" {
		return ""
	}
	name := commandBaseName(argv[0])
	args := argv[1:]
	if _, ok := destructiveCommands[name]; ok {
		return ""
	}
	if _, ok := destructiveSubcommandReason(name, args); ok {
		return ""
	}

	if _, ok := safeSessionCommands[name]; ok {
		return name
	}
	if allowed, ok := safeSessionSubcommands[name]; ok {
		subIdx := firstSubcommandIndex(name, args)
		if subIdx >= 0 {
			sub := args[subIdx]
			if name == "git" && sub == "commit" && hasGitAmendFlag(args[subIdx+1:]) {
				return ""
			}
			if scope, ok := allowed[sub]; ok {
				return scope
			}
		}
	}
	return ""
}

func hasGitAmendFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--amend" {
			return true
		}
	}
	return false
}

func commandBaseName(cmd string) string {
	// Fast path: common commands contain no '/'.
	if strings.IndexByte(cmd, '/') < 0 {
		return cmd
	}
	return path.Base(cmd)
}

func isAlwaysReadOnlyBase(cmd string) bool {
	_, ok := alwaysReadOnlyCommands[commandBaseName(cmd)]
	return ok
}

func isReadOnlyCommand(name string, args []string) bool {
	if _, ok := alwaysReadOnlyCommands[name]; ok {
		return true
	}

	switch name {
	case "git":
		return isReadOnlyGit(args)
	case "find":
		return isReadOnlyFind(args)
	case "sort":
		return isReadOnlySort(args)
	case "rg", "ag", "fd", "fdfind":
		return isReadOnlySearch(name, args)
	case "date":
		return isReadOnlyDate(args)
	case "hostname":
		return len(args) == 0 || (len(args) == 1 && (args[0] == "-s" || args[0] == "-f" || args[0] == "-i" || args[0] == "--short" || args[0] == "--fqdn"))
	case "file":
		return isReadOnlyFile(args)
	case "tail":
		return isReadOnlyTail(args)
	case "env":
		return len(args) == 0
	case "command":
		return isReadOnlyCommandLookup(args)
	case "sysctl":
		return isReadOnlySysctl(args)
	case "sed":
		return isReadOnlySed(args)
	case "gofmt":
		return isReadOnlyGofmt(args)
	case "go":
		return isReadOnlyGo(args)
	case "cargo":
		return isReadOnlyCargo(args)
	case "npm", "pnpm", "yarn", "bun":
		return isReadOnlyNodePM(name, args)
	case "docker", "kubectl":
		return isReadOnlyContainerCLI(name, args)
	}

	if vflags, ok := versionOnlyToolFlags[name]; ok {
		return len(args) == 1 && vflags[args[0]]
	}
	return false
}

// --- Per-tool read-only validators (zero-allocation, strict flag checking) ---

func isReadOnlyGit(args []string) bool {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			return false
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
		// Reject config overrides and aliases that could execute arbitrary hooks/commands.
		if a == "-c" || strings.HasPrefix(a, "-c") || a == "--config-env" || strings.HasPrefix(a, "--config-env=") {
			return false
		}
		if a == "--exec-path" || strings.HasPrefix(a, "--exec-path=") || a == "--git-dir" || strings.HasPrefix(a, "--git-dir=") {
			if a == "--exec-path" || a == "--git-dir" {
				i += 2
			} else {
				i++
			}
			continue
		}
		if a == "-C" || a == "--work-tree" || a == "--namespace" {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-C") || strings.HasPrefix(a, "--work-tree=") || strings.HasPrefix(a, "--namespace=") ||
			a == "--no-pager" || a == "-P" || a == "--paginate" || a == "-p" ||
			a == "--bare" || a == "--no-replace-objects" || a == "--literal-pathspecs" ||
			a == "--version" || a == "-v" || a == "--help" || a == "-h" {
			if a == "--version" || a == "-v" || a == "--help" || a == "-h" {
				return true
			}
			i++
			continue
		}
		return false
	}

	if i >= len(args) {
		return false
	}
	sub := args[i]
	subArgs := args[i+1:]

	switch sub {
	case "status", "rev-parse", "rev-list", "merge-base", "cat-file",
		"ls-files", "ls-tree", "describe", "shortlog", "count-objects",
		"name-rev", "for-each-ref", "show-ref", "symbolic-ref", "check-ignore",
		"check-attr", "var", "version", "help":
		return !hasGitExecFlags(subArgs)
	case "log", "show", "diff", "diff-tree", "diff-index", "diff-files", "blame", "annotate", "grep":
		return !hasGitExecFlags(subArgs)
	case "branch":
		return isReadOnlyGitBranch(subArgs)
	case "tag":
		return isReadOnlyGitTag(subArgs)
	case "remote":
		return isReadOnlyGitRemote(subArgs)
	case "stash":
		return len(subArgs) > 0 && (subArgs[0] == "list" || subArgs[0] == "show") && !hasGitExecFlags(subArgs[1:])
	case "config":
		return isReadOnlyGitConfig(subArgs)
	case "reflog":
		return len(subArgs) == 0 || subArgs[0] == "show"
	}
	return false
}

func hasGitExecFlags(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-O" || strings.HasPrefix(a, "-O") ||
			a == "--open-files-in-pager" || strings.HasPrefix(a, "--open-files-in-pager=") ||
			a == "--textconv" || a == "--ext-diff" || a == "--filters" ||
			a == "--output" || strings.HasPrefix(a, "--output=") {
			return true
		}
	}
	return false
}

func isReadOnlyGitBranch(args []string) bool {
	for _, a := range args {
		switch a {
		case "-a", "--all", "-r", "--remotes", "-v", "-vv", "--verbose",
			"--list", "-l", "--show-current", "--merged", "--no-merged",
			"--contains", "--no-contains", "--points-at", "--sort", "--format",
			"--color", "--no-color", "--abbrev", "--no-abbrev":
			continue
		default:
			if strings.HasPrefix(a, "--format=") || strings.HasPrefix(a, "--sort=") ||
				strings.HasPrefix(a, "--color=") || strings.HasPrefix(a, "--contains=") ||
				strings.HasPrefix(a, "--merged=") || strings.HasPrefix(a, "--no-merged=") ||
				strings.HasPrefix(a, "--points-at=") {
				continue
			}
			// Positional args without --list create a branch.
			return false
		}
	}
	return true
}

func isReadOnlyGitTag(args []string) bool {
	if len(args) == 0 {
		return true
	}
	for _, a := range args {
		if a == "-d" || a == "--delete" || a == "-a" || a == "--annotate" ||
			a == "-s" || a == "--sign" || a == "-u" || a == "--local-user" ||
			a == "-f" || a == "--force" || a == "-m" || strings.HasPrefix(a, "-m") ||
			a == "-F" || strings.HasPrefix(a, "-F") || a == "--file" || strings.HasPrefix(a, "--file=") {
			return false
		}
		if a == "-l" || a == "--list" || a == "-v" || a == "--verify" {
			return true
		}
	}
	return false
}

func isReadOnlyGitRemote(args []string) bool {
	if len(args) == 0 {
		return true
	}
	switch args[0] {
	case "-v", "--verbose", "show", "get-url":
		return true
	}
	return false
}

func isReadOnlyGitConfig(args []string) bool {
	for _, a := range args {
		switch a {
		case "-l", "--list", "--get", "--get-all", "--get-regexp", "--get-urlmatch", "--show-origin", "--show-scope":
			return true
		case "--unset", "--unset-all", "--add", "--replace-all", "--rename-section", "--remove-section", "-e", "--edit":
			return false
		}
	}
	return false
}

func isReadOnlyFind(args []string) bool {
	for _, a := range args {
		switch a {
		case "-exec", "-execdir", "-ok", "-okdir", "-delete", "-fls", "-fprint", "-fprint0", "-fprintf":
			return false
		}
	}
	return true
}

func isReadOnlySort(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-o" || strings.HasPrefix(a, "-o") || a == "--output" || strings.HasPrefix(a, "--output=") ||
			a == "--compress-program" || strings.HasPrefix(a, "--compress-program=") {
			return false
		}
	}
	return true
}

func isReadOnlySearch(name string, args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--pre" || strings.HasPrefix(a, "--pre=") {
			return false
		}
		if (name == "fd" || name == "fdfind") &&
			(a == "-x" || a == "--exec" || a == "-X" || a == "--exec-batch") {
			return false
		}
	}
	return true
}

func isReadOnlyDate(args []string) bool {
	for _, a := range args {
		if a == "-s" || strings.HasPrefix(a, "-s") || a == "--set" || strings.HasPrefix(a, "--set=") {
			return false
		}
	}
	return true
}

func isReadOnlyFile(args []string) bool {
	for _, a := range args {
		if a == "-C" || a == "--compile" {
			return false
		}
	}
	return true
}

func isReadOnlyTail(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-f" || a == "-F" || a == "--follow" || strings.HasPrefix(a, "--follow=") {
			// Follow mode hangs non-interactive agents indefinitely.
			return false
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 {
			if strings.ContainsAny(a[1:], "fF") {
				return false
			}
		}
	}
	return true
}

func isReadOnlySed(args []string) bool {
	hasExplicitExpr := false
	seenPositionalScript := false

	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
			return false
		}
		if a == "-f" || strings.HasPrefix(a, "-f") || a == "--file" || strings.HasPrefix(a, "--file=") {
			// External sed script file could contain w/e commands.
			return false
		}
		if a == "-e" || a == "--expression" {
			hasExplicitExpr = true
			if i+1 >= len(args) {
				return false
			}
			i++
			if !isSafeSedScript(args[i]) {
				return false
			}
			continue
		}
		if strings.HasPrefix(a, "--expression=") {
			hasExplicitExpr = true
			if !isSafeSedScript(strings.TrimPrefix(a, "--expression=")) {
				return false
			}
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		// First non-flag argument is the sed script unless -e was supplied;
		// subsequent arguments are input file paths.
		if !hasExplicitExpr && !seenPositionalScript {
			seenPositionalScript = true
			if !isSafeSedScript(a) {
				return false
			}
		}
	}
	return true
}

func isSafeSedScript(expr string) bool {
	if expr == "" {
		return false
	}
	if isSimpleSedPrint(expr) {
		return true
	}
	// Disallow sed write (w/W) and GNU execute (e) commands.
	for i := 0; i < len(expr); i++ {
		if expr[i] == 'w' || expr[i] == 'W' || expr[i] == 'e' {
			return false
		}
	}
	return true
}

func isSimpleSedPrint(expr string) bool {
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if (c >= '0' && c <= '9') || c == ',' || c == '$' || c == 'p' || c == 'q' || c == ';' || c == ' ' {
			continue
		}
		return false
	}
	return expr != ""
}

func isReadOnlyCommandLookup(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-v" || a == "-V" {
			return true
		}
	}
	return false
}

func isReadOnlySysctl(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-w" || strings.HasPrefix(a, "-w") || a == "-p" || strings.HasPrefix(a, "-p") || a == "--load" || strings.HasPrefix(a, "--load=") {
			return false
		}
		if !strings.HasPrefix(a, "-") && strings.Contains(a, "=") {
			return false
		}
	}
	return true
}

func isReadOnlyGofmt(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-w" || strings.HasPrefix(a, "-w") {
			return false
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 && strings.ContainsRune(a[1:], 'w') {
			return false
		}
	}
	return true
}

func isReadOnlyGo(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "version", "env", "doc", "list", "bug":
		if args[0] == "env" {
			for _, a := range args[1:] {
				if a == "-w" || a == "-u" {
					return false
				}
			}
		}
		if args[0] == "list" {
			for _, a := range args[1:] {
				if a == "-e" || a == "-json" || a == "-m" || a == "-f" || strings.HasPrefix(a, "-f=") || !strings.HasPrefix(a, "-") {
					continue
				}
			}
		}
		return true
	case "mod":
		if len(args) >= 2 {
			switch args[1] {
			case "graph", "why", "verify":
				return true
			}
		}
	}
	return false
}

func isReadOnlyCargo(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "--version", "-V", "version", "metadata", "tree", "pkgid", "locate-project", "verify-project":
		return true
	}
	return false
}

func isReadOnlyNodePM(_ string, args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "--version", "-v", "ls", "list", "outdated", "why", "view", "info":
		return true
	}
	return false
}

func destructiveDockerReason(args []string) (string, bool) {
	sub, rest := dockerSubcommand(args)
	if sub == "" {
		return "", false
	}
	switch sub {
	case "rm", "rmi", "kill":
		return "destructive docker " + sub, true
	case "system":
		if action := firstNonFlagToken(rest); action == "prune" {
			return "destructive docker system prune", true
		}
	case "volume":
		switch firstNonFlagToken(rest) {
		case "rm", "remove", "prune":
			return "destructive docker volume " + firstNonFlagToken(rest), true
		}
	case "image":
		switch firstNonFlagToken(rest) {
		case "rm", "remove", "prune":
			return "destructive docker image " + firstNonFlagToken(rest), true
		}
	case "container":
		switch firstNonFlagToken(rest) {
		case "rm", "remove", "prune", "kill":
			return "destructive docker container " + firstNonFlagToken(rest), true
		}
	case "network":
		switch firstNonFlagToken(rest) {
		case "rm", "remove", "prune":
			return "destructive docker network " + firstNonFlagToken(rest), true
		}
	case "builder":
		if action := firstNonFlagToken(rest); action == "prune" {
			return "destructive docker builder prune", true
		}
	case "buildx":
		switch firstNonFlagToken(rest) {
		case "prune", "rm":
			return "destructive docker buildx " + firstNonFlagToken(rest), true
		}
	case "compose":
		action, actionArgs := dockerActionWithArgs(rest)
		switch action {
		case "rm":
			return "destructive docker compose rm", true
		case "down":
			for _, a := range actionArgs {
				if a == "--" {
					break
				}
				if a == "-v" || a == "--volumes" || a == "--rmi" || strings.HasPrefix(a, "--rmi=") {
					return "destructive docker compose down (" + a + ")", true
				}
				if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'v') {
					return "destructive docker compose down (" + a + ")", true
				}
			}
		}
	case "swarm":
		action, actionArgs := dockerActionWithArgs(rest)
		if action == "leave" {
			for _, a := range actionArgs {
				if a == "--" {
					break
				}
				if a == "-f" || a == "--force" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'f')) {
					return "destructive docker swarm leave (" + a + ")", true
				}
			}
		}
	}
	return "", false
}

// dockerSubcommand extracts the Docker subcommand and remaining arguments,
// skipping Docker's global flags (e.g. -H, --context, --config, -D).
func dockerSubcommand(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return "", nil
		}
		if a == "--version" || a == "-v" {
			return a, args[i+1:]
		}
		if strings.HasPrefix(a, "-") {
			switch a {
			case "-H", "--host", "-c", "--context", "--config", "-l", "--log-level",
				"--tlscacert", "--tlscert", "--tlskey":
				i++
			}
			continue
		}
		return a, args[i+1:]
	}
	return "", nil
}

func firstNonFlagToken(args []string) string {
	tok, _ := dockerActionWithArgs(args)
	return tok
}

func dockerActionWithArgs(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return "", nil
		}
		if strings.HasPrefix(a, "-") {
			// Skip common value-taking flags on group subcommands (e.g. docker compose -f file.yml -p proj ps).
			switch a {
			case "-f", "--file", "-p", "--project-name", "--project-directory", "--env-file", "--profile", "--builder":
				i++
			}
			continue
		}
		return a, args[i+1:]
	}
	return "", nil
}

func hasFollowFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-f" || a == "--follow" {
			return true
		}
		if v, ok := strings.CutPrefix(a, "--follow="); ok {
			v = strings.ToLower(strings.TrimSpace(v))
			if v != "false" && v != "0" {
				return true
			}
			continue
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'f') {
			return true
		}
	}
	return false
}

func isReadOnlyContainerCLI(name string, args []string) bool {
	if len(args) == 0 {
		return false
	}
	if name == "docker" {
		sub, rest := dockerSubcommand(args)
		switch sub {
		case "--version", "-v", "version", "info", "ps", "images", "inspect", "stats", "top", "port", "diff", "history", "search":
			return true
		case "logs":
			return !hasFollowFlag(rest)
		case "system":
			switch firstNonFlagToken(rest) {
			case "df", "info", "version":
				return true
			}
		case "volume":
			switch firstNonFlagToken(rest) {
			case "ls", "list", "inspect":
				return true
			}
		case "image":
			switch firstNonFlagToken(rest) {
			case "ls", "list", "inspect", "history":
				return true
			}
		case "container":
			action, actionArgs := dockerActionWithArgs(rest)
			switch action {
			case "ls", "list", "inspect", "top", "port", "diff", "stats":
				return true
			case "logs":
				return !hasFollowFlag(actionArgs)
			}
		case "network":
			switch firstNonFlagToken(rest) {
			case "ls", "list", "inspect":
				return true
			}
		case "buildx":
			switch firstNonFlagToken(rest) {
			case "du", "ls", "inspect", "version":
				return true
			}
		case "builder":
			if firstNonFlagToken(rest) == "du" {
				return true
			}
		case "context":
			switch firstNonFlagToken(rest) {
			case "ls", "list", "inspect", "show":
				return true
			}
		case "compose":
			action, actionArgs := dockerActionWithArgs(rest)
			switch action {
			case "ps", "ls", "images", "config", "version", "top", "port":
				return true
			case "logs":
				return !hasFollowFlag(actionArgs)
			}
		}
		return false
	}
	sub := args[0]
	if name == "kubectl" {
		switch sub {
		case "get", "describe", "logs", "version", "cluster-info", "api-resources", "api-versions", "explain", "top":
			for _, a := range args[1:] {
				if a == "-w" || a == "--watch" || a == "-f" || a == "--follow" {
					return false
				}
			}
			return true
		}
	}
	return false
}

func firstSubcommandIndex(name string, args []string) int {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return -1
		}
		if strings.HasPrefix(a, "-") {
			if name == "git" && (a == "-C" || a == "--git-dir" || a == "--work-tree" || a == "-c") {
				i++
			}
			continue
		}
		return i
	}
	return -1
}

func firstSubcommand(name string, args []string) string {
	idx := firstSubcommandIndex(name, args)
	if idx < 0 {
		return ""
	}
	return args[idx]
}

// --- Static lookup tables (allocated once at init, O(1) lookup) ---

var alwaysReadOnlyCommands = map[string]struct{}{
	"ls": {}, "ll": {}, "la": {}, "dir": {}, "tree": {},
	"cat": {}, "head": {}, "nl": {}, "tac": {}, "rev": {},
	"wc": {}, "cut": {}, "tr": {}, "uniq": {}, "comm": {}, "join": {}, "paste": {}, "fold": {}, "fmt": {}, "column": {},
	"grep": {}, "egrep": {}, "fgrep": {}, "zgrep": {}, "bzgrep": {},
	"diff": {}, "cmp": {}, "sdiff": {}, "colordiff": {},
	"stat": {}, "readlink": {}, "realpath": {}, "basename": {}, "dirname": {},
	"pwd": {}, "cd": {}, "pushd": {}, "popd": {}, "whoami": {}, "id": {}, "groups": {}, "uname": {}, "arch": {}, "uptime": {}, "nproc": {}, "getconf": {},
	"which": {}, "whereis": {}, "type": {},
	"du": {}, "df": {}, "free": {}, "lsblk": {}, "lscpu": {}, "vm_stat": {},
	"ps": {}, "pgrep": {}, "lsof": {}, "jobs": {}, "wait": {},
	"echo": {}, "printf": {}, "true": {}, "false": {}, "test": {}, "[": {}, "expr": {}, "seq": {}, "yes": {},
	"jq": {}, "yq": {}, "xq": {},
	"md5": {}, "md5sum": {}, "sha1sum": {}, "sha256sum": {}, "sha512sum": {}, "shasum": {}, "cksum": {}, "b2sum": {},
	"xxd": {}, "hexdump": {}, "od": {}, "strings": {}, "base64": {},
	"printenv": {}, "locale": {}, "cal": {}, "tzselect": {},
	"bat": {}, "eza": {}, "exa": {}, "lsd": {}, "tokei": {}, "cloc": {}, "scc": {},
}

var destructiveCommands = map[string]struct{}{
	"rmdir": {}, "shred": {}, "srm": {}, "unlink": {},
	"mkfs": {}, "fdisk": {}, "parted": {}, "diskutil": {}, "dd": {},
	"shutdown": {}, "reboot": {}, "halt": {}, "poweroff": {},
	"kill": {}, "killall": {}, "pkill": {},
	"chmod": {}, "chown": {}, "chgrp": {}, "chattr": {},
}

var networkCommands = map[string]struct{}{
	"curl": {}, "wget": {}, "http": {}, "xh": {},
	"ssh": {}, "scp": {}, "sftp": {}, "rsync": {},
	"nc": {}, "ncat": {}, "netcat": {}, "socat": {}, "telnet": {},
	"ping": {}, "traceroute": {}, "dig": {}, "nslookup": {}, "host": {}, "nmap": {},
}

var execWrapperCommands = map[string]struct{}{
	"sh": {}, "bash": {}, "zsh": {}, "dash": {}, "fish": {}, "ksh": {}, "csh": {}, "tcsh": {}, "agsh": {},
	"sudo": {}, "su": {}, "doas": {}, "runuser": {},
	"xargs": {}, "parallel": {}, "nohup": {}, "timeout": {}, "nice": {}, "ionice": {}, "stdbuf": {}, "script": {}, "watch": {},
	"python": {}, "python3": {}, "pypy": {}, "node": {}, "deno": {}, "bun": {},
	"ruby": {}, "perl": {}, "php": {}, "lua": {}, "awk": {}, "gawk": {}, "mawk": {}, "nawk": {},
	"osascript": {}, "expect": {},
}

var knownMutatingCommands = map[string]struct{}{
	"cp": {}, "mv": {}, "rm": {}, "mkdir": {}, "touch": {}, "ln": {}, "install": {}, "tee": {}, "truncate": {},
	"tar": {}, "zip": {}, "unzip": {}, "gzip": {}, "gunzip": {}, "bzip2": {}, "xz": {}, "patch": {},
	"git": {}, "go": {}, "cargo": {}, "rustc": {}, "npm": {}, "pnpm": {}, "yarn": {}, "pip": {}, "pip3": {}, "uv": {},
	"make": {}, "cmake": {}, "ninja": {}, "just": {}, "bazel": {},
	"docker": {}, "kubectl": {}, "helm": {}, "terraform": {}, "brew": {}, "apt": {}, "apt-get": {},
}

var versionOnlyToolFlags = map[string]map[string]bool{
	"go":      {"version": true},
	"rustc":   {"--version": true, "-V": true},
	"node":    {"--version": true, "-v": true},
	"python":  {"--version": true, "-V": true},
	"python3": {"--version": true, "-V": true},
	"ruby":    {"--version": true, "-v": true},
	"java":    {"-version": true, "--version": true},
	"gcc":     {"--version": true},
	"clang":   {"--version": true},
	"make":    {"--version": true, "-v": true},
	"cmake":   {"--version": true},
	"gh":      {"--version": true},
}

var safeSessionCommands = map[string]struct{}{
	"mkdir": {}, "touch": {}, "cp": {}, "mv": {},
	"make": {}, "cmake": {}, "ninja": {}, "just": {},
	"gofmt": {}, "goimports": {}, "golangci-lint": {},
	"prettier": {}, "eslint": {}, "tsc": {}, "vitest": {}, "jest": {}, "pytest": {}, "ruff": {}, "black": {},
}

var safeSessionSubcommands = map[string]map[string]string{
	"git": {
		"add": "git add", "commit": "git commit",
		"switch": "git switch", "restore": "git restore", "stash": "git stash",
		"fetch": "git fetch", "pull": "git pull", "merge": "git merge",
		"rebase": "git rebase", "cherry-pick": "git cherry-pick",
	},
	"go": {
		"build": "go build", "test": "go test", "vet": "go vet",
		"fmt": "go fmt", "mod": "go mod", "run": "go run", "generate": "go generate",
	},
	"cargo": {
		"build": "cargo build", "test": "cargo test", "check": "cargo check",
		"clippy": "cargo clippy", "fmt": "cargo fmt", "run": "cargo run", "doc": "cargo doc",
	},
	"npm":  {"test": "npm test", "run": "npm run", "ci": "npm ci", "install": "npm install", "build": "npm build"},
	"pnpm": {"test": "pnpm test", "run": "pnpm run", "install": "pnpm install", "build": "pnpm build"},
	"yarn": {"test": "yarn test", "run": "yarn run", "install": "yarn install", "build": "yarn build"},
	"bun":  {"test": "bun test", "run": "bun run", "install": "bun install", "build": "bun build"},
}
