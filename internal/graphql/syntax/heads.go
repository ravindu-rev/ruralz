// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

// Head is the beginning of an operation: its type and its name, empty for an
// anonymous one.
type Head struct {
	Type OperationType
	Name string
}

// Heads returns the heads of the operations that src, the beginning of an
// executable document, shows whole, in their order. It reads tokens and
// braces, not the grammar between them, so it says nothing about whether the
// document is one; ParseExecutable of the whole text does. Its error is an
// *Error for text no document can begin with.
//
// A name that ends where src does may go on, so its operation is not among
// the heads.
func Heads(src string) ([]Head, error) {
	l := lexer{src: src, partial: true}
	var hs []Head
	// open counts the brackets of any kind that are not closed yet.
	open := 0
	t, err := l.next()
	for err == nil && t.kind != kCut {
		if open == 0 {
			switch w := src[t.start:t.end]; {
			case t.kind == kBraceL:
				hs = append(hs, Head{Type: Query})
			case t.kind == kName && (w == string(Query) || w == string(Mutation) || w == string(Subscription)):
				h := Head{Type: OperationType(w)}
				if t, err = l.next(); err != nil || t.kind == kCut {
					return hs, err
				}
				if t.kind == kName {
					h.Name = src[t.start:t.end]
				}
				hs = append(hs, h)
				if t, err = l.toSelections(t); err != nil || t.kind == kCut {
					return hs, err
				}
			case t.kind == kName:
				// A fragment, or no document.
				if t, err = l.toSelections(t); err != nil || t.kind == kCut {
					return hs, err
				}
			default:
			}
		}
		switch t.kind {
		case kBraceL, kBracketL, kParenL:
			open++
		case kBraceR, kBracketR, kParenR:
			open--
		default:
		}
		t, err = l.next()
	}
	return hs, err
}

// toSelections reads from t on to the brace that opens the selection set of
// a definition: the first one outside parentheses, which hold the variables
// of an operation and the arguments of a directive.
func (l *lexer) toSelections(t token) (token, error) {
	parens := 0
	for {
		switch t.kind {
		case kCut:
			return t, nil
		case kParenL:
			parens++
		case kParenR:
			parens--
		case kBraceL:
			if parens == 0 {
				return t, nil
			}
		default:
		}
		var err error
		if t, err = l.next(); err != nil {
			return t, err
		}
	}
}
