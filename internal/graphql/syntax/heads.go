// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import "iter"

// Head is the beginning of an operation: its type and its name, empty for an
// anonymous one.
type Head struct {
	Type OperationType
	Name string
}

// Heads yields the heads of the operations that src, the beginning of an
// executable document, shows whole, in their order. It reads tokens and
// braces, not the grammar between them, so it says nothing about whether the
// document is one; ParseExecutable of the whole text does. For text no document
// can begin with, the last thing that it yields is an *Error. It keeps none of
// the heads, of which a text may have one for every two of its bytes.
//
// A name that ends where src does may go on, so its operation is not among
// the heads.
func Heads(src string) iter.Seq2[Head, error] {
	return func(yield func(Head, error) bool) {
		l := lexer{src: src, partial: true}
		if err := l.heads(func(h Head) bool { return yield(h, nil) }); err != nil {
			yield(Head{}, err)
		}
	}
}

// heads calls found with each head of the text, until that returns false.
func (l *lexer) heads(found func(Head) bool) error {
	// open counts the brackets of any kind that are not closed yet.
	open := 0
	t, err := l.next()
	for err == nil && t.kind != kCut {
		if open == 0 {
			h := Head{Type: operationType(l.src[t.start:t.end])}
			switch {
			case t.kind == kBraceL:
				if !found(Head{Type: Query}) {
					return nil
				}
			case t.kind == kName && h.Type != "":
				if t, err = l.next(); err != nil || t.kind == kCut {
					return err
				}
				if t.kind == kName {
					h.Name = l.src[t.start:t.end]
				}
				if !found(h) {
					return nil
				}
				if t, err = l.toSelections(t); err != nil || t.kind == kCut {
					return err
				}
			case t.kind == kName:
				// A fragment, or no document.
				if t, err = l.toSelections(t); err != nil || t.kind == kCut {
					return err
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
	return err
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
