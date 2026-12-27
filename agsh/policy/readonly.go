package policy

import (
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// IsReadOnlyScript reports whether script is syntactically valid, side-effect-free,
// does not mutate shell state (cwd, variables, functions, aliases, background jobs),
// and consists exclusively of commands permitted as CategoryReadOnly by engine.
//
// Such scripts are safe to execute concurrently on a cloned/snapshot runner while
// preserving strict sequential ordering for any state-mutating script.
func IsReadOnlyScript(engine Engine, script string, cwd string) bool {
	if engine == nil || strings.TrimSpace(script) == "" {
		return false
	}
	file, err := ParseScript(script)
	if err != nil {
		return false
	}
	return IsReadOnlyFile(engine, file, cwd)
}

// IsReadOnlyFile is the pre-parsed variant of IsReadOnlyScript.
func IsReadOnlyFile(engine Engine, file *syntax.File, cwd string) bool {
	if engine == nil || file == nil || len(file.Stmts) == 0 {
		return false
	}

	ok := true
	hasCommand := false

	syntax.Walk(file, func(n syntax.Node) bool {
		if !ok || n == nil {
			return false
		}
		switch node := n.(type) {
		case *syntax.Stmt:
			if node.Background || node.Coprocess {
				ok = false
				return false
			}

		case *syntax.FuncDecl, *syntax.DeclClause, *syntax.LetClause,
			*syntax.ForClause, *syntax.ProcSubst, *syntax.CoprocClause:
			ok = false
			return false

		case *syntax.ParamExp:
			if node.Exp != nil {
				switch node.Exp.Op {
				case syntax.AssignUnset, syntax.AssignUnsetOrNull:
					ok = false
					return false
				}
			}

		case *syntax.BinaryArithm:
			switch node.Op {
			case syntax.Assgn, syntax.AddAssgn, syntax.SubAssgn, syntax.MulAssgn,
				syntax.QuoAssgn, syntax.RemAssgn, syntax.AndAssgn, syntax.OrAssgn,
				syntax.XorAssgn, syntax.ShlAssgn, syntax.ShrAssgn:
				ok = false
				return false
			}

		case *syntax.UnaryArithm:
			switch node.Op {
			case syntax.Inc, syntax.Dec:
				ok = false
				return false
			}

		case *syntax.Redirect:
			if isWriteRedirOp(node.Op) {
				// Allow harmless redirections to literal /dev/null (e.g. 2>/dev/null).
				target, static := extractStaticWord(node.Word)
				if !static || target != "/dev/null" {
					ok = false
					return false
				}
			}

		case *syntax.CallExpr:
			if len(node.Args) == 0 {
				// Pure variable assignment (e.g. FOO=bar) mutates shell state.
				ok = false
				return false
			}
			hasCommand = true
			argv := make([]string, 0, len(node.Args))
			dynamic := false
			for _, w := range node.Args {
				s, static := extractStaticWord(w)
				if !static {
					dynamic = true
					s = "<dynamic>"
				}
				argv = append(argv, s)
			}
			if argv[0] == "" || argv[0] == "<dynamic>" {
				ok = false
				return false
			}

			base := commandBaseName(argv[0])
			if isStateMutatingBuiltin(base) {
				ok = false
				return false
			}
			if isPureReadOnlyBuiltin(base, argv[1:]) {
				// Verify no dynamic args on flag-sensitive builtins (e.g. command).
				if dynamic && base == "command" {
					ok = false
					return false
				}
				return true
			}

			dec := engine.EvalCommand(CommandRequest{Argv: argv, Cwd: cwd})
			if dec.Action != Allow || dec.Category != CategoryReadOnly {
				ok = false
				return false
			}
			if dynamic && !isAlwaysReadOnlyForEngine(engine, argv[0]) {
				ok = false
				return false
			}
		}
		return true
	})

	return ok && hasCommand
}

func isStateMutatingBuiltin(name string) bool {
	switch name {
	case "cd", "pushd", "popd", "export", "unset", "set", "shopt",
		"alias", "unalias", "source", ".", "eval", "exec", "trap",
		"wait", "kill", "jobs", "fg", "bg", "disown", "read",
		"mapfile", "readarray", "shift", "umask", "hash", "enable",
		"builtin", "ulimit", "fc", "history", "local", "declare",
		"typeset", "readonly", "let", "getopts":
		return true
	default:
		return false
	}
}

func isPureReadOnlyBuiltin(name string, args []string) bool {
	switch name {
	case ":", "true", "false", "echo", "printf", "pwd", "test", "[", "dirs", "type":
		return true
	case "command":
		return isReadOnlyCommandLookup(args)
	default:
		return false
	}
}
