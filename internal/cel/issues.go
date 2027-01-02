// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"slices"
	"strings"
	"unicode/utf8"

	celgo "cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/ast"

	"github.com/ravindu-rev/ruralz/internal/expr"
)

// Codes of the findings this package reports
// (docs/architecture/02-configuration-model.md "Limits").
const (
	// codeInvalid is a syntax, type or unavailable-variable error.
	codeInvalid = "RZ-CFG-014"
	// codeCost is a static cost above the ceiling.
	codeCost = "RZ-CFG-015"
)

// issueAt returns an Issue of code at the 1-based line and 0-based
// code-point column cel-go reports; a line below 1 is not positional.
func issueAt(code string, se siteEnv, src string, line, col int, msg, hint string) expr.Issue {
	is := expr.Issue{
		Code:    code,
		Offset:  -1,
		Message: "CEL " + string(se.place.ID) + ": " + msg,
		Hint:    hint,
	}
	if off, ok := byteOffset(src, line, col); ok {
		is.Offset, is.Line, is.Column = off, line, col+1
	}
	return is
}

// wholeIssue returns an Issue about the whole expression, not positional.
func wholeIssue(code string, se siteEnv, msg, hint string) expr.Issue {
	return issueAt(code, se, "", 0, 0, msg, hint)
}

// byteOffset returns the byte offset in src of the 1-based line and the
// 0-based code-point column within it; false when outside src.
func byteOffset(src string, line, col int) (int, bool) {
	if line < 1 || col < 0 {
		return 0, false
	}
	off := 0
	for l := 1; l < line; l++ {
		i := strings.IndexByte(src[off:], '\n')
		if i < 0 {
			return 0, false
		}
		off += i + 1
	}
	for range col {
		if off >= len(src) || src[off] == '\n' {
			return 0, false
		}
		_, size := utf8.DecodeRuneInString(src[off:])
		off += size
	}
	return off, true
}

// celIssues converts cel-go's parse and check errors, in cel-go's order,
// to RZ-CFG-014 Issues. An undeclared reference to a Ruralz variable gets
// a hint naming the variables the site has, and any other the available
// symbol cel-go suggests, if one is near.
func celIssues(se siteEnv, src string, iss *celgo.Issues) []expr.Issue {
	errs := iss.Errors()
	out := make([]expr.Issue, 0, len(errs))
	for _, e := range errs {
		msg, _, _ := strings.Cut(e.Message, "\n")
		msg, hint := cutSuggestion(msg)
		var declared expr.Var
		if name, ok := undeclaredVar(msg); ok && se.vars&name == 0 {
			declared = se.vars
			hint = expr.DeclaredHint(se.place.ID, declared)
		}
		line, col := -1, -1
		if e.Location != nil {
			line, col = e.Location.Line(), e.Location.Column()
		}
		is := issueAt(codeInvalid, se, src, line, col, msg, hint)
		is.Declared = declared
		is.Undeclared = strings.HasPrefix(msg, undeclaredPrefix)
		out = append(out, is)
	}
	return out
}

// cutSuggestion splits the suggestion off a message cel-go ends with one.
// One of an available symbol, as in "undeclared reference to 'requst' (did
// you mean 'request'?)", is the hint: it depends on what the site declares,
// which the message does not. One that names the option that would enable a
// library, as in "(enable with `cel.OptionalTypes()`)", is dropped: the
// language of every place is fixed
// (docs/architecture/02-configuration-model.md "Limits"), so no such option
// applies.
func cutSuggestion(msg string) (rest, hint string) {
	i := strings.LastIndex(msg, " (")
	if i < 0 || !strings.HasSuffix(msg, ")") {
		return msg, ""
	}
	switch s := msg[i+len(" (") : len(msg)-len(")")]; {
	case strings.Contains(s, "enable with `"):
		return msg[:i], ""
	case strings.HasPrefix(s, "did you mean "):
		return msg[:i], s
	default:
		return msg, ""
	}
}

// undeclaredPrefix begins the message of cel-go about a name that the
// environment does not declare.
const undeclaredPrefix = "undeclared reference to '"

// undeclaredVar returns the Ruralz variable an "undeclared reference"
// message names.
func undeclaredVar(msg string) (expr.Var, bool) {
	rest, ok := strings.CutPrefix(msg, undeclaredPrefix)
	if !ok {
		return 0, false
	}
	name, _, ok := strings.Cut(rest, "'")
	if !ok {
		return 0, false
	}
	return varBit(name)
}

// findingIssues converts the site findings to RZ-CFG-014 Issues ordered by
// position, then message.
func findingIssues(se siteEnv, src string, a *ast.AST, fs []finding) []expr.Issue {
	out := make([]expr.Issue, 0, len(fs))
	for _, f := range fs {
		loc := a.SourceInfo().GetStartLocation(f.id)
		out = append(out, issueAt(codeInvalid, se, src, loc.Line(), loc.Column(), f.msg, f.hint))
	}
	slices.SortStableFunc(out, func(x, y expr.Issue) int {
		if x.Offset != y.Offset {
			return x.Offset - y.Offset
		}
		return strings.Compare(x.Message, y.Message)
	})
	return out
}
