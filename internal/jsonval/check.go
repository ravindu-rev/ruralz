// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"errors"
	"io"
)

// ObjectChecker checks that texts are the JSON of an object, under the strict
// defaults of a Scanner. It takes NameBytes for each member name in the objects
// that are open at one time, and beside that less than a KiB, so a caller knows
// the memory of a check before it: Grow takes it all at once. The zero
// ObjectChecker is ready to use, and is owned by one goroutine at a time.
type ObjectChecker struct {
	scan Scanner
}

// Grow makes room for a text of so many member names, which the ObjectChecker
// then keeps from one text to the next.
func (c *ObjectChecker) Grow(names int) {
	set := &c.scan.names
	if names > cap(set.store) {
		set.store = make([]nameKey, 0, names)
	}
	set.keep = max(set.keep, names)
}

// MemberNames returns the number of member names that a JSON text can have at
// most, for ObjectChecker.Grow. raw is that text as a string holds it, between
// its quotes. It counts the quotes with a colon behind them, of which the
// strings of the text may have some too, and one more for a text that breaks
// off behind a name.
func MemberNames(raw []byte) int {
	n, quote := 1, false
	u := Unescaper{Raw: raw}
	for piece := u.Next(); piece != nil; piece = u.Next() {
		for _, c := range piece {
			switch c {
			case ' ', '\t', '\n', '\r':
			case ':':
				if quote {
					n++
				}
				quote = false
			default:
				quote = c == '"'
			}
		}
	}
	return n
}

// Check returns nil when text is the JSON of an object that a Scanner takes
// with its default options, and the *Error of a failure otherwise.
func (c *ObjectChecker) Check(text []byte) error {
	c.scan.Reset(text, ScanOptions{})
	defer c.scan.Reset(nil, ScanOptions{})
	t, err := c.scan.Next()
	if err == nil && t.Kind != KindObjectStart {
		return &Error{Kind: ErrSyntax, Msg: msgObject, Offset: t.Offset, Other: -1}
	}
	for err == nil {
		_, err = c.scan.Next()
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
