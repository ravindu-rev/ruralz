// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package celtypes

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"

	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// writer writes the text of a Value. It counts every byte, and puts them into b
// as far as there is room, so that the text is never moved to a larger array: the
// caller learns how large one has to be. A writer that grows appends to b like the
// built-in append does instead.
type writer struct {
	b     []byte
	grows bool
	// n is how long the text is so far, and most how long it may get.
	n, most int

	// budget is what the lists are reserved from that put the members of the open
	// objects in order, lists is what they take, and reserved what is reserved.
	budget          expr.Budget
	lists, reserved int64
}

// freeLists is how many bytes of lists of names a writer has before it reserves
// any, which is all that most values need.
const freeLists = 4 << 10

// errTooLong ends the writing of a text past writer.most.
var errTooLong = errors.New("celtypes: text over its limit")

// room counts n bytes that come next, and reports whether they are to be written.
func (w *writer) room(n int) bool {
	w.n += n
	return w.grows || w.n <= cap(w.b)
}

func (w *writer) byte(c byte) {
	if w.room(1) {
		w.b = append(w.b, c)
	}
}

func (w *writer) bytes(p []byte) {
	if w.room(len(p)) {
		w.b = append(w.b, p...)
	}
}

func (w *writer) string(s string) {
	if w.room(len(s)) {
		w.b = append(w.b, s...)
	}
}

// open counts a list of n entries of size bytes that is about to be made, and
// reserves it. close counts one that is gone.
func (w *writer) open(n int, size int64) error {
	w.lists += jsonval.AllocSize(int64(n)*size, true)
	lack := w.lists - freeLists - w.reserved
	if w.budget == nil || lack <= 0 {
		return nil
	}
	lack = max(lack, freeLists)
	if err := w.budget.Reserve(lack); err != nil {
		return err
	}
	w.reserved += lack
	return nil
}

func (w *writer) close(n int, size int64) { w.lists -= jsonval.AllocSize(int64(n)*size, true) }

// end gives back what is reserved.
func (w *writer) end() {
	if w.reserved > 0 {
		w.budget.Release(w.reserved)
	}
}

// check returns an error for a text that is too long already, and for a value
// that is nested too deep.
func (w *writer) check(depth int) error {
	switch {
	case w.n > w.most:
		return errTooLong
	case depth > maxDepth:
		return errDepth()
	}
	return nil
}

// body writes the transform body form of x: a top-level string or bytes as they
// are, and anything else as JSON.
func (w *writer) body(x *Value) error {
	if x != nil && x.isNative {
		if s, ok := x.native.(string); ok {
			w.string(s)
			return nil
		}
		return w.native(x.native, 0)
	}
	if err := x.Err(); err != nil {
		return err
	}
	switch v := x.Val().(type) {
	case types.String:
		w.string(string(v))
		return nil
	case types.Bytes:
		w.bytes(v)
		return nil
	default:
		return w.json(v, 0)
	}
}

// nested writes x as a JSON value inside of a document.
func (w *writer) nested(x *Value) error {
	if x != nil && x.isNative {
		return w.native(x.native, 0)
	}
	if err := x.Err(); err != nil {
		return err
	}
	return w.json(x.Val(), 0)
}

// json writes the JSON text of v, which is nested depth deep.
func (w *writer) json(v ref.Val, depth int) error {
	if err := w.check(depth); err != nil {
		return err
	}
	var short [64]byte
	switch x := v.(type) {
	case types.Null:
		w.string("null")
	case types.Bool:
		w.bytes(strconv.AppendBool(short[:0], bool(x)))
	case types.Int:
		w.bytes(strconv.AppendInt(short[:0], int64(x), 10))
	case types.Uint:
		w.bytes(strconv.AppendUint(short[:0], uint64(x), 10))
	case types.Double:
		text, err := appendDouble(short[:0], float64(x))
		if err != nil {
			return err
		}
		w.bytes(text)
	case types.String:
		return w.quoted(string(x))
	case types.Bytes:
		w.base64(x)
	case types.Timestamp:
		w.byte('"')
		w.bytes(appendTimestamp(short[:0], x.Time))
		w.byte('"')
	case types.Duration:
		w.byte('"')
		w.bytes(appendDuration(short[:0], x.Duration))
		w.byte('"')
	case mapView[*jsonObject]:
		return w.nativeMap(x.s.tree(), depth)
	case listView[*jsonArray]:
		return w.nativeList(x.s.l, depth)
	case traits.Mapper:
		return w.mapper(x, depth)
	case traits.Lister:
		return w.lister(x, depth)
	case *types.Err:
		return x
	case nil:
		return fmt.Errorf("%w: missing value", ErrNotJSON)
	default:
		return fmt.Errorf("%w: %s", ErrNotJSON, v.Type().TypeName())
	}
	return nil
}

// mapper writes a CEL map as a JSON object with sorted member names.
func (w *writer) mapper(m traits.Mapper, depth int) error {
	n := lengthOf(m)
	if err := w.open(n, entryBytes); err != nil {
		return err
	}
	entries, err := sortedEntries(m)
	if err != nil {
		return err
	}
	w.byte('{')
	for i, e := range entries {
		if i > 0 {
			w.byte(',')
		}
		if err := w.quoted(e.name); err != nil {
			return err
		}
		w.byte(':')
		if err := w.json(m.Get(e.key), depth+1); err != nil {
			return err
		}
	}
	w.byte('}')
	w.close(n, entryBytes)
	return nil
}

// lister writes a CEL list as a JSON array.
func (w *writer) lister(l traits.Lister, depth int) error {
	w.byte('[')
	for i := range lengthOf(l) {
		if i > 0 {
			w.byte(',')
		}
		if err := w.json(l.Get(types.Int(i)), depth+1); err != nil {
			return err
		}
	}
	w.byte(']')
	return nil
}

// native writes a JSON tree value; numbers are written verbatim.
func (w *writer) native(n any, depth int) error {
	if err := w.check(depth); err != nil {
		return err
	}
	switch x := n.(type) {
	case nil:
		w.string("null")
	case bool:
		w.string(strconv.FormatBool(x))
	case string:
		return w.quoted(x)
	case json.Number:
		if !validNumber(string(x)) {
			return fmt.Errorf("%w: malformed JSON number", ErrUnsupported)
		}
		w.string(string(x))
	case map[string]any:
		if x == nil {
			w.string("null")
			return nil
		}
		return w.nativeMap(x, depth)
	case []any:
		if x == nil {
			w.string("null")
			return nil
		}
		return w.nativeList(x, depth)
	default:
		return fmt.Errorf("%w: %T in a JSON tree", ErrUnsupported, n)
	}
	return nil
}

// nameBytes is the size of a name in a list of names.
const nameBytes = 16

// nativeMap writes a JSON object with members in ascending byte order of their
// names.
func (w *writer) nativeMap(m map[string]any, depth int) error {
	if err := w.open(len(m), nameBytes); err != nil {
		return err
	}
	w.byte('{')
	for i, k := range sortedMapKeys(m) {
		if i > 0 {
			w.byte(',')
		}
		if err := w.quoted(k); err != nil {
			return err
		}
		w.byte(':')
		if err := w.native(m[k], depth+1); err != nil {
			return err
		}
	}
	w.byte('}')
	w.close(len(m), nameBytes)
	return nil
}

// nativeList writes a JSON array.
func (w *writer) nativeList(l []any, depth int) error {
	w.byte('[')
	for i, e := range l {
		if i > 0 {
			w.byte(',')
		}
		if err := w.native(e, depth+1); err != nil {
			return err
		}
	}
	w.byte(']')
	return nil
}

// hexDigits are the lowercase hex digits of \u00xx escapes.
const hexDigits = "0123456789abcdef"

// quoted writes s as a JSON string with the escaping of jsonval.AppendString:
// '"' and '\\' escaped, the short escapes for U+0008, U+0009, U+000A, U+000C
// and U+000D, \u00xx for the other control characters, everything else as it is.
// Invalid UTF-8 wraps ErrNotJSON.
func (w *writer) quoted(s string) error {
	w.byte('"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				return fmt.Errorf("%w: invalid UTF-8 in a string", ErrNotJSON)
			}
			i += size
			continue
		}
		if c >= 0x20 && c != '"' && c != '\\' {
			i++
			continue
		}
		w.string(s[start:i])
		switch c {
		case '"', '\\':
			w.bytes([]byte{'\\', c})
		case '\b':
			w.string(`\b`)
		case '\t':
			w.string(`\t`)
		case '\n':
			w.string(`\n`)
		case '\f':
			w.string(`\f`)
		case '\r':
			w.string(`\r`)
		default:
			w.bytes([]byte{'\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xF]})
		}
		i++
		start = i
	}
	w.string(s[start:])
	w.byte('"')
	return nil
}

// base64 writes b as a JSON string of its standard base64 form (the proto3 JSON
// bytes form).
func (w *writer) base64(b []byte) {
	w.byte('"')
	if w.room(base64.StdEncoding.EncodedLen(len(b))) {
		w.b = base64.StdEncoding.AppendEncode(w.b, b)
	}
	w.byte('"')
}
