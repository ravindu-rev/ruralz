// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package celtypes

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"

	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Value is the expr.Value of the CEL implementation: a read-only decoded
// JSON document (a body or JWT claims), a dyn result, or an error value for
// a body that did not decode. A nil *Value and the zero Value are null. A
// Value is immutable and safe for concurrent readers; it must not outlive
// the request memory it views.
type Value struct {
	// v is the CEL value; nil is null. It is never a *types.Err.
	v ref.Val
	// err is the error of an error value. It is kept as a plain error and
	// wrapped in a new *types.Err on every read, because cel-go writes the
	// AST node ID into the error values an evaluation produces
	// (types.LabelErrNode): one *types.Err shared by the readers of a body
	// would be written by concurrent evaluations.
	err error
	// native is the decoded tree of a FromNative Value, which AppendBody and
	// Native write from so numbers keep their literal text at every level.
	native   any
	isNative bool
}

// Document is the Value of a decoded JSON document, such as a body, which gives
// its tree for reading in place (expr.Tree). A Value alone does not say so,
// since a dyn result has no tree and an error value no document.
type Document struct{ Value }

// Compile-time checks that *Value implements expr.Value and expr.Text, and that
// *Document is an expr.Tree beside.
var (
	_ expr.Value = (*Value)(nil)
	_ expr.Text  = (*Value)(nil)
	_ expr.Text  = (*Document)(nil)
	_ expr.Tree  = (*Document)(nil)
)

// NewDocument returns the Document of a decoded JSON tree, which it views as
// FromNative does.
func NewDocument(tree any) *Document { return &Document{treeValue(tree)} }

// Tree returns the decoded tree itself. The caller must not modify it.
func (d *Document) Tree() any { return d.native }

// FromNative returns the Value of a decoded JSON tree: map[string]any,
// []any, string, json.Number, bool or nil (a nil map or slice is null). The
// tree is viewed, never copied, so the caller must not modify it afterwards.
// Objects iterate keys in ascending byte order; a json.Number that is an
// integer literal within int64 reads as CEL int, any other number as double.
// Another Go type reads as an error wrapping ErrUnsupported.
func FromNative(native any) *Value {
	x := treeValue(native)
	return &x
}

// treeValue returns the Value that views a decoded JSON tree.
func treeValue(native any) Value {
	x := *valueOf(nativeVal(native))
	x.native, x.isNative = native, true
	return x
}

// FromVal returns the Value of a CEL value, such as a dyn program result. A
// CEL error value becomes an error Value.
func FromVal(v ref.Val) *Value { return valueOf(v) }

// ErrorValue returns a Value that reads as a runtime error wrapping ErrBody
// and err: the body that did not decode under a JSON content type, so an
// expression that reads it fails safe.
func ErrorValue(err error) *Value {
	return &Value{err: fmt.Errorf("%w: %w", ErrBody, err)}
}

// Null returns JSON null, the body under a non-JSON content type.
func Null() *Value { return &Value{v: types.NullValue} }

// valueOf returns the Value of v, keeping a CEL error value as its plain
// error so that no *types.Err is stored.
func valueOf(v ref.Val) *Value {
	if e, ok := v.(*types.Err); ok {
		return &Value{err: plainError(e)}
	}
	return &Value{v: v}
}

// plainError returns the error a CEL error value wraps, so that
// types.WrapErr builds a new *types.Err from it.
func plainError(e *types.Err) error {
	if err := e.Unwrap(); err != nil {
		return err
	}
	return fmt.Errorf("%w: CEL error value without an error", ErrUnsupported)
}

// Val returns the CEL value. An error value returns a new *types.Err on
// every call, which cel-go may label with a node ID without affecting other
// readers.
func (x *Value) Val() ref.Val {
	switch {
	case x == nil:
		return types.NullValue
	case x.err != nil:
		return types.WrapErr(x.err)
	case x.v == nil:
		return types.NullValue
	}
	return x.v
}

// Err returns the error of an error value, else nil.
func (x *Value) Err() error {
	if x == nil {
		return nil
	}
	return x.err
}

// IsNull reports JSON null.
func (x *Value) IsNull() bool {
	return x == nil || x.err == nil && (x.v == nil || x.v == types.NullValue)
}

// AppendBody appends the transform body form of the value: a top-level
// string as its UTF-8 bytes, top-level bytes raw, and anything else as
// JSON text: maps with keys in ascending byte order (int, uint and bool
// keys written as strings), decoded numbers verbatim at every level, int,
// uint and double as numbers, nested bytes as base64, timestamps as RFC
// 3339 and durations as proto3 JSON strings. NaN, infinities, invalid
// UTF-8 in a JSON string, duplicate keys and values without a JSON form
// wrap ErrNotJSON; an error value returns its error.
func (x *Value) AppendBody(dst []byte) ([]byte, error) {
	w := writer{b: dst, grows: true, n: len(dst), most: math.MaxInt}
	err := w.body(x)
	return w.b, err
}

// PutBody writes what AppendBody appends into dst as far as that reaches and
// returns how long it is in all (expr.Text), with the errors of AppendBody.
func (x *Value) PutBody(dst []byte, most int, b expr.Budget) (int, error) {
	w := writer{b: dst[:0:len(dst)], most: most, budget: b}
	return w.put(w.body(x))
}

// PutJSON does the same for the value as a JSON value nested in a document: a
// string as a JSON string, bytes as their standard base64 form in a JSON string,
// and anything else as AppendBody writes it.
func (x *Value) PutJSON(dst []byte, most int, b expr.Budget) (int, error) {
	w := writer{b: dst[:0:len(dst)], most: most, budget: b}
	return w.put(w.nested(x))
}

// put returns the length of the text that is written, or the error err of
// writing it.
func (w *writer) put(err error) (int, error) {
	w.end()
	if err != nil && !errors.Is(err, errTooLong) {
		return 0, err
	}
	return w.n, nil
}

// Native returns a new tree equal to the value, for code that edits
// documents: map[string]any, []any, string, json.Number, bool or nil. A map
// or list gives the tree that decoding the AppendBody output would give; a
// top-level string or bytes gives its contents as a string. The tree shares
// nothing with the Value.
func (x *Value) Native() (any, error) {
	if x != nil && x.isNative {
		if s, ok := x.native.(string); ok {
			return s, nil
		}
		return cloneNative(x.native, 0)
	}
	if err := x.Err(); err != nil {
		return nil, err
	}
	switch v := x.Val().(type) {
	case types.String:
		return string(v), nil
	case types.Bytes:
		return string(v), nil
	default:
		return toNative(v, 0)
	}
}

// ToVal returns the CEL value of any expr.Value: a *Value or a *Document
// directly, another expr.Tree as a view of its tree in place, and any other through
// its Native tree, which copies it. A nil Value is a body that is not
// available: an error wrapping ErrBody. An error is a new *types.Err on
// every call.
func ToVal(v expr.Value) ref.Val {
	switch x := v.(type) {
	case nil:
		return errVal(errBodyUnavailable())
	case *Value:
		return x.Val()
	case *Document:
		return x.Val()
	case expr.Tree:
		return nativeVal(x.Tree())
	}
	n, err := v.Native()
	if err != nil {
		return errVal(fmt.Errorf("%w: %w", ErrBody, err))
	}
	return nativeVal(n)
}

// nativeVal returns the CEL view of a JSON tree value.
func nativeVal(n any) ref.Val {
	switch x := n.(type) {
	case nil:
		return types.NullValue
	case string:
		return types.String(x)
	case bool:
		return types.Bool(x)
	case json.Number:
		return numberVal(x)
	case map[string]any:
		if x == nil {
			return types.NullValue
		}
		return mapView[*jsonObject]{&jsonObject{x}}
	case []any:
		if x == nil {
			return types.NullValue
		}
		return listView[*jsonArray]{&jsonArray{x}}
	case expr.Unknown:
		// A value validation cannot see: CEL's unknown, which every
		// operation that reads it propagates, so an x-ruralz-validations
		// rule that depends on it decides nothing.
		return types.NewUnknown(0, types.NewAttributeTrail(varSelf))
	}
	return errVal(fmt.Errorf("%w: %T in a JSON tree", ErrUnsupported, n))
}

// shortNumber is the longest number that numberVal gives to strconv, which
// keeps a copy of a text that it refuses in its error.
const shortNumber = 1 << 10

// numberVal is a JSON number as CEL reads it: an integer literal within
// int64 is int, every other number double (an out-of-range magnitude is
// an infinity). It takes no copy of a long literal.
func numberVal(n json.Number) ref.Val {
	s := string(n)
	if !validNumber(s) {
		return errVal(fmt.Errorf("%w: malformed JSON number", ErrUnsupported))
	}
	if len(s) > shortNumber {
		f, ok := jsonval.Double(s)
		switch {
		case ok:
		case s[0] == '-':
			f = math.Inf(-1)
		default:
			f = math.Inf(1)
		}
		return types.Double(f)
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return types.Int(i)
	}
	// The one error that is left is ErrRange, beside an infinity.
	f, _ := strconv.ParseFloat(s, 64)
	return types.Double(f)
}

// validNumber reports an RFC 8259 number:
// -? (0 | [1-9][0-9]*) (.[0-9]+)? ([eE][+-]?[0-9]+)?
func validNumber(s string) bool {
	i := 0
	if i < len(s) && s[i] == '-' {
		i++
	}
	switch {
	case i < len(s) && s[i] == '0':
		i++
	case i < len(s) && '1' <= s[i] && s[i] <= '9':
		for i < len(s) && isDigit(s[i]) {
			i++
		}
	default:
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if i >= len(s) || !isDigit(s[i]) {
			return false
		}
		for i < len(s) && isDigit(s[i]) {
			i++
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i >= len(s) || !isDigit(s[i]) {
			return false
		}
		for i < len(s) && isDigit(s[i]) {
			i++
		}
	}
	return i == len(s)
}

// isDigit reports an ASCII digit.
func isDigit(c byte) bool { return '0' <= c && c <= '9' }
