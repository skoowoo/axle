package policy

import (
	"fmt"
	"strings"
	"sync"

	"mvdan.cc/sh/v3/syntax"
)

// parserPool and readerPool eliminate per-call syntax.Parser / strings.Reader allocations.
var (
	parserPool = sync.Pool{
		New: func() any {
			return syntax.NewParser(syntax.Variant(syntax.LangBash))
		},
	}
	readerPool = sync.Pool{
		New: func() any {
			return new(strings.Reader)
		},
	}
)

// ParseScript parses a bash script using pooled parser/reader instances.
func ParseScript(script string) (*syntax.File, error) {
	p := parserPool.Get().(*syntax.Parser)
	r := readerPool.Get().(*strings.Reader)
	r.Reset(script)
	file, err := p.Parse(r, "")
	r.Reset("")
	readerPool.Put(r)
	parserPool.Put(p)
	return file, err
}

// ExplainedCommand holds the static pre-analysis verdict for one command in a script.
type ExplainedCommand struct {
	Argv     []string `json:"argv"`
	Dynamic  bool     `json:"dynamic,omitempty"`
	Decision Decision `json:"decision"`
}

// ExplainedRedirect holds a static redirection target detected in the AST.
type ExplainedRedirect struct {
	Op       string    `json:"op"`
	Target   string    `json:"target"`
	Write    bool      `json:"write"`
	Dynamic  bool      `json:"dynamic,omitempty"`
	Decision *Decision `json:"decision,omitempty"`
}

// Explanation is the structured result of static AST analysis (used by `agsh explain`).
type Explanation struct {
	Script         string              `json:"script"`
	ParseError     string              `json:"parse_error,omitempty"`
	Overall        Action              `json:"overall"`
	Commands       []ExplainedCommand  `json:"commands"`
	Redirects      []ExplainedRedirect `json:"redirects,omitempty"`
	HasDynamicCode bool                `json:"has_dynamic_code,omitempty"`
	FastPath       bool                `json:"fast_path,omitempty"`
}

// Explain statically parses script and evaluates every extracted command and write
// redirection against engine. Note that dynamic expansions ($VAR, $(...)) cannot be
// resolved statically and are still enforced at runtime by interp handlers.
func Explain(engine Engine, script string, cwd string) Explanation {
	exp := Explanation{
		Script:  script,
		Overall: Allow,
	}

	// Fast path: plain ASCII simple command with no shell metacharacters.
	var stackArgv [16]string
	if argv, ok := tryFastSimpleCommand(script, stackArgv[:0]); ok {
		exp.FastPath = true
		if len(argv) == 0 {
			return exp
		}
		argvCopy := append([]string(nil), argv...)
		dec := engine.EvalCommand(CommandRequest{Argv: argvCopy, Cwd: cwd})
		exp.Commands = []ExplainedCommand{{Argv: argvCopy, Decision: dec}}
		exp.Overall = dec.Action
		return exp
	}

	file, err := ParseScript(script)
	if err != nil {
		exp.ParseError = err.Error()
		exp.Overall = Deny
		return exp
	}

	syntax.Walk(file, func(n syntax.Node) bool {
		switch node := n.(type) {
		case *syntax.CallExpr:
			if len(node.Args) == 0 {
				return true
			}
			argv := make([]string, 0, len(node.Args))
			dynamic := false
			for _, w := range node.Args {
				s, static := extractStaticWord(w)
				if !static {
					dynamic = true
					exp.HasDynamicCode = true
					s = "<dynamic>"
				}
				argv = append(argv, s)
			}
			var dec Decision
			if dynamic && argv[0] == "<dynamic>" {
				dec = Decision{
					Action:   Ask,
					Category: CategoryUnknown,
					Reason:   "dynamic command name; will be enforced after runtime expansion",
				}
			} else {
				dec = engine.EvalCommand(CommandRequest{Argv: argv, Cwd: cwd})
				if dynamic && dec.Action == Allow && !isAlwaysReadOnlyForEngine(engine, argv[0]) {
					dec.Action = Ask
					dec.Reason = "dynamic arguments on flag-sensitive command; will be enforced after runtime expansion"
				}
			}
			exp.Commands = append(exp.Commands, ExplainedCommand{
				Argv:     argv,
				Dynamic:  dynamic,
				Decision: dec,
			})
			exp.Overall = combineAction(exp.Overall, dec.Action)

		case *syntax.Redirect:
			isWrite := isWriteRedirOp(node.Op)
			target := ""
			dynamic := false
			if node.Word != nil {
				s, static := extractStaticWord(node.Word)
				if !static {
					dynamic = true
					exp.HasDynamicCode = true
					s = "<dynamic>"
				}
				target = s
			}
			redir := ExplainedRedirect{
				Op:      node.Op.String(),
				Target:  target,
				Write:   isWrite,
				Dynamic: dynamic,
			}
			if isWrite {
				if dynamic {
					d := Decision{Action: Ask, Reason: "dynamic write redirect; will be enforced at runtime"}
					redir.Decision = &d
					exp.Overall = combineAction(exp.Overall, Ask)
				} else {
					fdec := engine.EvalFile(FileRequest{Path: target, Op: FileWrite, Cwd: cwd})
					redir.Decision = &fdec
					exp.Overall = combineAction(exp.Overall, fdec.Action)
				}
			}
			exp.Redirects = append(exp.Redirects, redir)
		}
		return true
	})

	return exp
}

// FormatExplanation renders an Explanation into a readable multi-line summary.
func FormatExplanation(exp Explanation) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "overall: %s\n", exp.Overall)
	if exp.ParseError != "" {
		fmt.Fprintf(&sb, "parse_error: %s\n", exp.ParseError)
		return sb.String()
	}
	for i, c := range exp.Commands {
		fmt.Fprintf(&sb, "cmd[%d]: %-5s (%s) %s", i, c.Decision.Action, c.Decision.Category, strings.Join(c.Argv, " "))
		if c.Decision.Reason != "" {
			fmt.Fprintf(&sb, "  -- %s", c.Decision.Reason)
		}
		sb.WriteByte('\n')
	}
	for i, r := range exp.Redirects {
		kind := "read"
		if r.Write {
			kind = "write"
		}
		if r.Decision != nil {
			fmt.Fprintf(&sb, "redir[%d]: %-5s %s %s (%s)", i, r.Decision.Action, r.Op, r.Target, kind)
			if r.Decision.Reason != "" {
				fmt.Fprintf(&sb, "  -- %s", r.Decision.Reason)
			}
			sb.WriteByte('\n')
		} else {
			fmt.Fprintf(&sb, "redir[%d]: %s %s (%s)\n", i, r.Op, r.Target, kind)
		}
	}
	if exp.HasDynamicCode {
		sb.WriteString("note: dynamic expressions detected; exact values will be enforced at runtime after expansion\n")
	}
	return sb.String()
}

func combineAction(a, b Action) Action {
	if a == Deny || b == Deny {
		return Deny
	}
	if a == Ask || b == Ask {
		return Ask
	}
	return Allow
}

func isAlwaysReadOnlyForEngine(engine Engine, cmd string) bool {
	if eng, ok := engine.(*DefaultEngine); ok {
		return eng.classifier.isAlwaysReadOnly(cmd)
	}
	return isAlwaysReadOnlyBase(cmd)
}

func isWriteRedirOp(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll, syntax.ClbOut, syntax.RdrInOut:
		return true
	default:
		return false
	}
}

// extractStaticWord extracts a static string from a syntax.Word with zero allocations
// for single-literal words. Returns ("", false) if any dynamic expansion is present.
func extractStaticWord(w *syntax.Word) (string, bool) {
	if w == nil || len(w.Parts) == 0 {
		return "", true
	}
	if len(w.Parts) == 1 {
		switch p := w.Parts[0].(type) {
		case *syntax.Lit:
			return p.Value, true
		case *syntax.SglQuoted:
			return p.Value, true
		case *syntax.DblQuoted:
			if len(p.Parts) == 0 {
				return "", true
			}
			if len(p.Parts) == 1 {
				if lit, ok := p.Parts[0].(*syntax.Lit); ok {
					return lit.Value, true
				}
			}
		}
	}

	var sb strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			sb.WriteString(p.Value)
		case *syntax.SglQuoted:
			sb.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, dp := range p.Parts {
				lit, ok := dp.(*syntax.Lit)
				if !ok {
					return "", false
				}
				sb.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return sb.String(), true
}

// tryFastSimpleCommand splits a plain ASCII simple command (no quotes, escapes,
// variables, pipes, redirections, globs, assignments, keywords, or comments)
// directly into dst without invoking the full shell parser.
func tryFastSimpleCommand(s string, dst []string) ([]string, bool) {
	n := len(s)
	i := 0
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && s[i] != ' ' && s[i] != '\t' {
			c := s[i]
			if c < 0x20 || c >= 0x7f || isShellMeta(c) {
				return nil, false
			}
			i++
		}
		tok := s[start:i]
		if len(dst) == 0 {
			if isShellKeyword(tok) || strings.IndexByte(tok, '=') >= 0 {
				return nil, false
			}
		}
		dst = append(dst, tok)
	}
	return dst, true
}

func isShellMeta(c byte) bool {
	switch c {
	case '|', '&', ';', '<', '>', '(', ')', '{', '}', '[', ']',
		'$', '`', '\\', '"', '\'', '#', '~', '*', '?', '!', '\n', '\r':
		return true
	default:
		return false
	}
}

func isShellKeyword(tok string) bool {
	switch tok {
	case "if", "then", "else", "elif", "fi", "for", "while", "until",
		"do", "done", "case", "esac", "in", "function", "select", "time", "coproc":
		return true
	default:
		return false
	}
}
