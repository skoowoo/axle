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

// InspectedCommand holds the static AST facts and semantic classification for one command.
type InspectedCommand struct {
	Argv     []string        `json:"argv"`
	Dynamic  bool            `json:"dynamic,omitempty"`
	Category CommandCategory `json:"category"`
	Reason   string          `json:"reason,omitempty"`
	Scope    string          `json:"scope,omitempty"`
}

// InspectedRedirect holds a static redirection target detected in the AST.
type InspectedRedirect struct {
	Op      string `json:"op"`
	Target  string `json:"target"`
	Write   bool   `json:"write"`
	Dynamic bool   `json:"dynamic,omitempty"`
}

// Inspection is the structured result of pure static AST inspection (facts only,
// no business policy verdict).
type Inspection struct {
	Script         string              `json:"script"`
	ParseError     string              `json:"parse_error,omitempty"`
	Commands       []InspectedCommand  `json:"commands"`
	Redirects      []InspectedRedirect `json:"redirects,omitempty"`
	HasDynamicCode bool                `json:"has_dynamic_code,omitempty"`
	FastPath       bool                `json:"fast_path,omitempty"`
}

// Inspect statically parses script and extracts every command (classified via cls)
// and redirection without executing anything.
func Inspect(cls *Classifier, script string) Inspection {
	if cls == nil {
		cls = DefaultClassifier()
	}
	ins := Inspection{Script: script}

	// Fast path: plain ASCII simple command with no shell metacharacters.
	var stackArgv [16]string
	if argv, ok := tryFastSimpleCommand(script, stackArgv[:0]); ok {
		ins.FastPath = true
		if len(argv) == 0 {
			return ins
		}
		argvCopy := append([]string(nil), argv...)
		cat, reason := cls.Classify(argvCopy)
		ins.Commands = []InspectedCommand{{
			Argv:     argvCopy,
			Category: cat,
			Reason:   reason,
			Scope:    ApprovalScope(argvCopy),
		}}
		return ins
	}

	file, err := ParseScript(script)
	if err != nil {
		ins.ParseError = err.Error()
		return ins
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
					ins.HasDynamicCode = true
					s = "<dynamic>"
				}
				argv = append(argv, s)
			}
			var (
				cat    CommandCategory
				reason string
				scope  string
			)
			if dynamic && argv[0] == "<dynamic>" {
				cat = CategoryUnknown
				reason = "dynamic command name; exact argv resolved at runtime"
			} else {
				cat, reason = cls.Classify(argv)
				scope = ApprovalScope(argv)
			}
			ins.Commands = append(ins.Commands, InspectedCommand{
				Argv:     argv,
				Dynamic:  dynamic,
				Category: cat,
				Reason:   reason,
				Scope:    scope,
			})

		case *syntax.Redirect:
			isWrite := isWriteRedirOp(node.Op)
			target := ""
			dynamic := false
			if node.Word != nil {
				s, static := extractStaticWord(node.Word)
				if !static {
					dynamic = true
					ins.HasDynamicCode = true
					s = "<dynamic>"
				}
				target = s
			}
			ins.Redirects = append(ins.Redirects, InspectedRedirect{
				Op:      node.Op.String(),
				Target:  target,
				Write:   isWrite,
				Dynamic: dynamic,
			})
		}
		return true
	})

	return ins
}

// FormatInspection renders an Inspection into a readable multi-line summary.
func FormatInspection(ins Inspection) string {
	var sb strings.Builder
	if ins.ParseError != "" {
		fmt.Fprintf(&sb, "parse_error: %s\n", ins.ParseError)
		return sb.String()
	}
	for i, c := range ins.Commands {
		fmt.Fprintf(&sb, "cmd[%d]: (%s) %s", i, c.Category, strings.Join(c.Argv, " "))
		if c.Reason != "" {
			fmt.Fprintf(&sb, "  -- %s", c.Reason)
		}
		sb.WriteByte('\n')
	}
	for i, r := range ins.Redirects {
		kind := "read"
		if r.Write {
			kind = "write"
		}
		fmt.Fprintf(&sb, "redir[%d]: %s %s (%s)\n", i, r.Op, r.Target, kind)
	}
	if ins.HasDynamicCode {
		sb.WriteString("note: dynamic expressions detected; exact values will be enforced at runtime after expansion\n")
	}
	return sb.String()
}

// tryFastSimpleCommand splits a simple whitespace-separated ASCII command
// containing no shell metacharacters, quotes, expansions, redirections, or comments.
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
			switch c {
			case '\n', '\r', ';', '&', '|', '<', '>', '(', ')', '{', '}', '[', ']',
				'$', '`', '"', '\'', '\\', '*', '?', '~', '#', '!', '=':
				return nil, false
			}
			if c < 0x20 || c >= 0x7f {
				return nil, false
			}
			i++
		}
		dst = append(dst, s[start:i])
	}
	if len(dst) > 0 {
		switch dst[0] {
		case "if", "then", "else", "elif", "fi", "for", "while", "until", "do", "done",
			"case", "esac", "select", "function", "time", "coproc", "!":
			return nil, false
		}
	}
	return dst, true
}

func extractStaticWord(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", true
	}
	var sb strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsAny(p.Value, "*?[") {
				return "", false
			}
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

func isWriteRedirOp(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrInOut, syntax.ClbOut,
		syntax.RdrAll, syntax.AppAll:
		return true
	default:
		return false
	}
}
