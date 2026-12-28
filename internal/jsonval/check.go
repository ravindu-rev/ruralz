// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"errors"
	"hash/maphash"
	"io"
	"math"
	"slices"
)

// nameKey is a member name in the search for one that another repeats: a hash
// that nobody can foresee, and in the lower half where the name is.
type nameKey uint64

func newNameKey(hash uint64, at int32) nameKey {
	return nameKey(hash<<32 | uint64(uint32(at))) //nolint:gosec // where a name is, is not below 0
}

// at returns where the name is.
func (k nameKey) at() int32 { return int32(uint32(k)) } //nolint:gosec // the lower half is what newNameKey put there

// repeated returns where the first name is that repeats another one, and where
// that is. same reports whether the names at two places read the same. It sorts
// the keys, so the time it takes does not depend on who chose the names.
func repeated(keys []nameKey, same func(a, b int32) bool) (first, second int32, ok bool) {
	slices.Sort(keys)
	for i, k := range keys {
		// Names with one hash stand together, in the order of the text.
		for j := i - 1; j >= 0 && keys[j]>>32 == k>>32; j-- {
			if same(keys[j].at(), k.at()) {
				if !ok || k.at() < second {
					first, second, ok = keys[j].at(), k.at(), true
				}
				break
			}
		}
	}
	return first, second, ok
}

// ObjectChecker checks that texts are the JSON of an object, under the strict
// defaults of a Scanner. It takes NameBytes for each member name in the objects
// that are open at one time, and beside that less than a KiB, so a caller knows
// the memory of a check before it: Grow takes it all at once. The zero
// ObjectChecker is ready to use, and is owned by one goroutine at a time.
type ObjectChecker struct {
	scan Scanner
	// names are those of the open objects, by their offsets.
	names []nameKey
	// first says for each open object where its names start in there, and is -1
	// for an array.
	first  [DefaultMaxDepth]int32
	seed   maphash.Seed
	seeded bool
}

// NameBytes is what an ObjectChecker takes for each member name.
const NameBytes = 8

// Grow makes room for a text of so many member names.
func (c *ObjectChecker) Grow(names int) {
	if names > cap(c.names) {
		c.names = make([]nameKey, 0, names)
	}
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
// with its default options, and the *Error of a failure otherwise. A name that
// repeats another one counts at the end of its object.
func (c *ObjectChecker) Check(text []byte) error {
	if len(text) > math.MaxInt32 {
		return tooLarge(0)
	}
	if !c.seeded {
		c.seed, c.seeded = maphash.MakeSeed(), true
	}
	c.names = c.names[:0]
	c.scan.Reset(text, ScanOptions{AllowDuplicateNames: true})
	defer c.scan.Reset(nil, ScanOptions{})
	for {
		t, err := c.scan.Next()
		open := c.scan.Depth()
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		}
		switch t.Kind {
		case KindObjectStart:
			c.first[open-1] = int32(len(c.names)) //nolint:gosec // a name takes more than one byte of the text
		case KindArrayStart:
			c.first[open-1] = -1
		case KindName:
			c.names = append(c.names, newNameKey(c.hash(t), int32(t.Offset))) //nolint:gosec // the text has at most MaxInt32 bytes
		case KindObjectEnd:
			from := c.first[open]
			if first, second, ok := repeated(c.names[from:], c.same); ok {
				return &Error{Kind: ErrDuplicateName, Msg: msgDuplicate, Offset: int(second), Other: int(first)}
			}
			c.names = c.names[:from]
			continue
		default:
		}
		if open == 0 || c.first[0] < 0 {
			return &Error{Kind: ErrSyntax, Msg: msgObject, Offset: t.Offset, Other: -1}
		}
	}
}

// hash returns the hash of what the name t reads as.
func (c *ObjectChecker) hash(t Token) uint64 {
	raw := c.scan.data[t.Offset+1 : t.End-1]
	if !t.Escaped {
		return maphash.Bytes(c.seed, raw)
	}
	return hashUnescaped(c.seed, raw)
}

// same reports whether the names that start at the offsets a and b read the
// same.
func (c *ObjectChecker) same(a, b int32) bool { return sameText(c.name(a), c.name(b)) }

// name returns the text between the quotes of the name that starts at the
// offset at.
func (c *ObjectChecker) name(at int32) []byte {
	raw := c.scan.data[at+1:]
	n := 0
	for raw[n] != '"' {
		if raw[n] == '\\' {
			n++
		}
		n++
	}
	return raw[:n]
}
