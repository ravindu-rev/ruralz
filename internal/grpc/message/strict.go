// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"bytes"
	"cmp"
	"errors"
	"hash/maphash"
	"io"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// typed is an object of the text that has a member @type, whose value stands
// from value to end.
type typed struct {
	object, value, end uint32
	escaped            bool
}

// object is an object or an array of the text that is open: where it stands,
// where its names begin in the hash tables, and how many they are.
type object struct {
	offset    uint32
	names, of int
}

// strict reads the text once by the rules of strict JSON, and notes the
// objects that have a member @type: such an object says by it how its other
// members read, wherever it stands among them.
//
// It looks for a name that an object has twice itself, in place of the scanner,
// so that what the names take counts against the limit.
func (r *reader) strict() error {
	if len(r.text) > maxMessage {
		return r.fail(TooLarge, 0, "has a JSON form of more bytes than a message may have")
	}
	r.scan.Reset(r.text, jsonval.ScanOptions{MaxDepth: maxDepth, AllowDuplicateNames: true})
	r.seed = maphash.MakeSeed()
	var open [maxDepth + 1]object
	owner := -1
	for {
		t, err := r.scan.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return notStrict(err)
		}
		r.steps++
		if owner >= 0 {
			var ok bool
			o := typed{object: open[owner].offset, value: position(t.Offset), end: position(t.End), escaped: t.Escaped} //nolint:gosec // G602: owner is a level that open has, set below.
			if r.typed, ok = push(&r.conversion, r.typed, o, alone); !ok {
				return r.tooLarge(t.Offset)
			}
			owner = -1
		}
		switch level := r.scan.Depth(); t.Kind {
		case jsonval.KindObjectStart, jsonval.KindArrayStart:
			open[level] = object{offset: position(t.Offset), names: len(r.names)}
		case jsonval.KindObjectEnd, jsonval.KindArrayEnd:
			r.names = r.names[:open[level+1].names]
		case jsonval.KindName:
			name, err := r.string(t)
			if err != nil {
				return err
			}
			if err := r.once(&open[level], name, t.Offset); err != nil {
				return err
			}
			if string(name) == typeMember {
				owner = level
			}
		default:
		}
	}
	// An object ends after those inside it, and so its member may stand after
	// theirs.
	slices.SortFunc(r.typed, func(a, b typed) int { return cmp.Compare(a.object, b.object) })
	return nil
}

// notStrict returns the error of a text that the strict reader refuses.
func notStrict(err error) error {
	e := &Error{Kind: NotJSON, Msg: "is not strict JSON", Offset: -1}
	var at *jsonval.Error
	if errors.As(err, &at) {
		e.Msg, e.Offset = "is not strict JSON: "+at.Msg, at.Offset
	}
	return e
}

// once notes the name of a member of o, the innermost object, which stands at
// offset. It is an error when o has a member of the name.
func (r *reader) once(o *object, name []byte, offset int) error {
	if size := len(r.names) - o.names; 4*(o.of+1) > 3*size && !r.double(o, size) {
		return r.tooLarge(offset)
	}
	table := r.names[o.names:]
	tag := wire.Uint32(maphash.Bytes(r.seed, name))
	i := int(tag) & (len(table) - 1)
	for ; table[i].at != 0; i = (i + 1) & (len(table) - 1) {
		if table[i].tag == tag && r.isNamed(int(table[i].at)-1, name) {
			return &Error{Kind: NotJSON, Msg: "is not strict JSON: duplicate object member name", Offset: offset}
		}
	}
	table[i] = slot{at: position(offset) + 1, tag: tag}
	o.of++
	return nil
}

// double doubles the hash table of o, which has size places. It is the last one
// of them all, for an object gets members only while those inside it are
// closed. It reports whether that is within the limit and there is memory for it.
func (r *reader) double(o *object, size int) bool {
	next := max(8, 2*size)
	var ok bool
	if r.names, ok = extend(&r.conversion, r.names, next, alone); !ok {
		return false
	}
	table := r.names[o.names+size:]
	for _, s := range r.names[o.names : o.names+size] {
		if s.at == 0 {
			continue
		}
		i := int(s.tag) & (next - 1)
		for table[i].at != 0 {
			i = (i + 1) & (next - 1)
		}
		table[i] = s
	}
	copy(r.names[o.names:], table)
	r.names = r.names[:o.names+next]
	return true
}

// isNamed reports whether the name that stands at offset of the text, which was
// read before, is name.
func (r *reader) isNamed(offset int, name []byte) bool {
	end := offset + 1
	for ; r.text[end] != '"'; end++ {
		if r.text[end] == '\\' {
			end++
		}
	}
	u := jsonval.Unescaper{Raw: r.text[offset+1 : end]}
	for piece := u.Next(); piece != nil; piece = u.Next() {
		var ok bool
		if name, ok = bytes.CutPrefix(name, piece); !ok {
			return false
		}
	}
	return len(name) == 0
}
