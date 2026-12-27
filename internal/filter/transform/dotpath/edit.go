// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dotpath

import (
	"errors"
	"io"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Reason is why a path cannot be followed through a document.
type Reason uint8

// Path error reasons (docs/architecture/03-data-plane.md "Transform
// Policies": a path through a scalar, * on a value that is not an array, a
// set index past an array's end and a replace path at a value that is not
// a string are path errors; a write cannot create a member of an array, and
// an append needs an array; docs/architecture/08-security-and-identity.md
// "JWT signing": a signed path needs an object).
const (
	// ThroughScalar is a segment applied to a string, number, boolean or
	// null.
	ThroughScalar Reason = iota + 1
	// StarOnNonArray is a Star segment applied to an object.
	StarOnNonArray
	// IndexPastEnd is a written path whose index is past its array's end.
	IndexPastEnd
	// NameOnArray is a written path whose Name segment meets an array.
	NameOnArray
	// NotString is a replace path at a value that is not a string.
	NotString
	// NotArray is an append path at a value that is not an array.
	NotArray
	// NotObject is a RewriteObjects path at a value that is not an object.
	NotObject
)

// String describes the reason.
func (r Reason) String() string {
	switch r {
	case ThroughScalar:
		return "path through a scalar"
	case StarOnNonArray:
		return "* on a value that is not an array"
	case IndexPastEnd:
		return "index past the array's end"
	case NameOnArray:
		return "member name on an array"
	case NotString:
		return "value is not a string"
	case NotArray:
		return "value is not an array"
	case NotObject:
		return "value is not an object"
	default:
		return "reason " + strconv.Itoa(int(r))
	}
}

// Sentinel errors of the Editor.
var (
	// ErrPath matches every *PathError.
	ErrPath = errors.New("dotpath: path error")
	// ErrNotJSON reports a body that is not JSON for Normalize.
	ErrNotJSON = errors.New("dotpath: body is not JSON")
)

// PathError is a path an operation cannot follow through its document.
// Its text names the reason and the segment, never document data.
type PathError struct {
	// Reason is why the path stops.
	Reason Reason
	// Segment is the zero-based segment the path stops at.
	Segment int
}

// Error returns "dotpath: <reason> at segment <n>".
func (e *PathError) Error() string {
	return "dotpath: " + e.Reason.String() + " at segment " + strconv.Itoa(e.Segment)
}

// Is reports whether target is ErrPath.
func (e *PathError) Is(target error) bool { return target == ErrPath }

// Replacer rewrites the decoded text of one string.
type Replacer interface {
	// Replace appends the rewritten s to dst, escaped as inside of a JSON
	// string (jsonval.Buffer.AppendEscaped) or as it is, and reports whether a
	// match rewrote anything; it appends nothing when none did. What it takes
	// beside dst it reserves with dst.Reserve before it takes it, and a failure
	// is that of dst.
	Replace(dst *jsonval.Buffer, s []byte, escaped bool) bool
}

// Rewriter rewrites one object a path matches.
type Rewriter interface {
	// Rewrite appends to dst the JSON value, in the transform form, that
	// replaces obj, one object in the transform form. obj is valid only
	// during the call. An error stops the operation and is returned as it
	// is.
	Rewrite(dst *jsonval.Buffer, obj []byte) error
}

// passOptions scan a normalized document: Normalize has checked it, so
// the passes neither repeat the duplicate check nor stop at the depth a
// write may have grown it to.
func passOptions() jsonval.ScanOptions {
	return jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true}
}

// Editor applies body operations to JSON documents in the transform form
// that Normalize writes. Each operation reads a document and appends the
// edited document to dst, so a caller alternating two buffers edits a
// document without building a tree. An Editor reuses its scanners and
// scratch buffer, so after warm-up its operations allocate nothing beyond
// the growth of the buffers they are given and what a Replacer allocates.
// An Editor is used by one goroutine at a time; the zero Editor is ready.
//
// All the memory of an operation comes from the budget of dst, which is
// reserved before it is taken, and the error of a budget that refuses is
// returned as it is. An output that is longer than dst may get is
// jsonval.ErrOutputTooLarge, as soon as a written value passes that.
type Editor struct {
	c jsonval.Compactor
	s jsonval.Scanner
	// text is what a string with escapes reads as, for a Replacer.
	text jsonval.Buffer
}

// Normalize appends src in the transform form (jsonval.Compactor): no
// insignificant whitespace, members in their order, strings minimally
// escaped and numbers verbatim. src must be strict JSON, as CEL decodes a
// body: one value of valid UTF-8 without duplicate member names, nested at
// most jsonval.DefaultMaxDepth deep; any other src is ErrNotJSON, and dst
// then holds a partial value.
func (e *Editor) Normalize(dst *jsonval.Buffer, src []byte) error {
	e.c.Options.Budget = dst
	dst.Extend(len(src), func(b []byte) ([]byte, error) { return e.c.Append(b, src) })
	e.c.Options.Budget = nil
	return notJSON(dst.Err())
}

// notJSON returns ErrNotJSON for what a Scanner refuses, and any other err as it
// is.
func notJSON(err error) error {
	if _, ok := errors.AsType[*jsonval.Error](err); ok {
		return ErrNotJSON
	}
	return err
}

// Valid returns nil when src is strict JSON as Normalize requires, and
// ErrNotJSON when it is not. The memory of the check for repeated names comes
// from b.
func (e *Editor) Valid(src []byte, b jsonval.Budget) error {
	e.s.Reset(src, jsonval.ScanOptions{Budget: b})
	defer e.s.Reset(nil, jsonval.ScanOptions{})
	for {
		_, err := e.s.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return notJSON(err)
		}
	}
}

// Remove appends doc without the members and elements p matches: removed
// array elements let later ones move up, and a missing path removes
// nothing. It returns the number of values removed.
func (e *Editor) Remove(dst *jsonval.Buffer, doc []byte, p Path) (int, error) {
	w := walk{e: e, src: doc, out: dst, p: p, op: opRemove}
	return w.run(len(doc))
}

// Extract appends doc without the values p matches, as Remove does, and
// appends each value it removes to capture, comma-separated as the
// elements of an array are written. It returns the number of values.
func (e *Editor) Extract(dst *jsonval.Buffer, doc []byte, p Path, capture *jsonval.Buffer) (int, error) {
	w := walk{e: e, src: doc, out: dst, p: p, op: opExtract, capt: capture}
	return w.run(len(doc))
}

// Collect appends each value p matches in doc to capture, comma-separated
// as the elements of an array are written, and leaves doc as it is. It
// returns the number of values.
func (e *Editor) Collect(doc []byte, p Path, capture *jsonval.Buffer) (int, error) {
	w := walk{e: e, src: doc, p: p, op: opCollect, capt: capture}
	return w.run(0)
}

// Set appends doc with value, one JSON value in the transform form,
// written at every match of p, replacing what it held. Missing objects
// on the way are created, a new member going to the end of its object;
// nothing is created below a Star segment, which matches nothing in a
// missing array. A Name segment that meets an array and an index past its
// array's end are path errors. It returns the number of values written,
// also beside an error.
func (e *Editor) Set(dst *jsonval.Buffer, doc []byte, p Path, value []byte) (int, error) {
	w := walk{e: e, src: doc, out: dst, p: p, op: opSet, payload: value}
	return w.run(len(doc) + len(value) + created(p))
}

// Append appends doc with elems, JSON values in the transform form
// separated by commas, added to the end of the array at p, which must hold
// no Star segment. A missing array is created as Set creates a value; a
// value that is not an array is a path error.
func (e *Editor) Append(dst *jsonval.Buffer, doc []byte, p Path, elems []byte) error {
	w := walk{e: e, src: doc, out: dst, p: p, op: opAppend, payload: elems}
	_, err := w.run(len(doc) + len(elems) + created(p))
	return err
}

// created returns how many bytes Set and Append write at most for the objects
// down to the value at p, without that.
func created(p Path) int {
	n := len(`,[]`)
	for i := range p.Len() {
		n += jsonval.EscapedLen(p.Seg(i).Name) + len(`{"":}`)
	}
	return n
}

// Replace appends doc with every string p matches rewritten by r; a match
// that is not a string is a path error. It returns the number of strings
// r rewrote.
func (e *Editor) Replace(dst *jsonval.Buffer, doc []byte, p Path, r Replacer) (int, error) {
	w := walk{e: e, src: doc, out: dst, p: p, op: opReplace, r: r}
	return w.run(len(doc))
}

// RewriteObjects appends doc with every object p matches replaced by what
// rw writes for it, in document order; a match that is not an object is a
// path error (NotObject), and so are a path through a scalar and "*" on an
// object, as for Replace. Over a missing path, a member name on an array,
// an index past an array's end and a missing or empty array for "*", it
// rewrites nothing. It returns the number of objects rewritten; an error
// of rw stops the operation and is returned as it is.
func (e *Editor) RewriteObjects(dst *jsonval.Buffer, doc []byte, p Path, rw Rewriter) (int, error) {
	w := walk{e: e, src: doc, out: dst, p: p, op: opRewrite, rw: rw}
	return w.run(len(doc))
}

// opKind is what one walk does at the values its path matches.
type opKind uint8

const (
	opRemove opKind = iota + 1
	opExtract
	opCollect
	opSet
	opAppend
	opReplace
	opRewrite
)

// walk is one operation's pass over a document: it writes the document
// again, token by token, and acts where the path matches. The document is
// in the transform form, so every value it copies is already written as
// the output needs it.
type walk struct {
	e   *Editor
	src []byte
	// out takes the document from base on, or nil when the operation writes
	// none.
	out     *jsonval.Buffer
	base    int
	p       Path
	op      opKind
	payload []byte
	r       Replacer
	rw      Rewriter
	// capt takes the values that the operation captures.
	capt *jsonval.Buffer
	n    int
}

// run walks the whole document. The output has size bytes at most, or about as
// many where only the values that are written tell.
func (w *walk) run(size int) (int, error) {
	s := &w.e.s
	s.Reset(w.src, passOptions())
	defer s.Reset(nil, jsonval.ScanOptions{})
	if w.out != nil {
		w.base = len(w.out.Bytes())
		w.out.Grow(size)
	}
	if w.op == opReplace {
		w.e.text.Reset(w.out, 0)
		defer w.e.text.Reset(nil, 0)
	}
	t, err := s.Next()
	if err != nil {
		return 0, ErrNotJSON
	}
	if err := w.value(t, 0, true); err != nil {
		return w.n, err
	}
	if _, err := s.Next(); !errors.Is(err, io.EOF) {
		return w.n, ErrNotJSON
	}
	return w.n, w.check()
}

// next returns the next token of a document the walk scans.
func (w *walk) next() (jsonval.Token, error) {
	t, err := w.e.s.Next()
	if err != nil {
		return t, ErrNotJSON
	}
	return t, nil
}

// value acts on the value whose first token is t. The value's path has d
// segments, which match the first d of p when ok.
func (w *walk) value(t jsonval.Token, d int, ok bool) error {
	switch {
	case !ok:
		return w.copy(t)
	case d == w.p.Len():
		return w.target(t, d)
	}
	switch t.Kind {
	case jsonval.KindObjectStart:
		return w.object(d)
	case jsonval.KindArrayStart:
		return w.array(d)
	default:
		return &PathError{Reason: ThroughScalar, Segment: d}
	}
}

// object walks the members of an object whose path matches p's first d
// segments, d below its length: segment d selects members by name.
func (w *walk) object(d int) error {
	seg := w.p.Seg(d)
	if seg.Kind == Star {
		return &PathError{Reason: StarOnNonArray, Segment: d}
	}
	last := d+1 == w.p.Len()
	w.byte('{')
	matched := false
	for {
		nt, err := w.next()
		if err != nil {
			return err
		}
		if nt.Kind == jsonval.KindObjectEnd {
			break
		}
		vt, err := w.next()
		if err != nil {
			return err
		}
		hit := w.nameIs(nt, seg.Name)
		matched = matched || hit
		if hit && last && w.drops() {
			if err := w.drop(vt); err != nil {
				return err
			}
			continue
		}
		w.sep()
		w.bytes(w.src[nt.Offset:nt.End])
		w.byte(':')
		if err := w.value(vt, d+1, hit); err != nil {
			return err
		}
	}
	if !matched && w.creates() {
		if err := w.create(d); err != nil {
			return err
		}
	}
	w.byte('}')
	return nil
}

// array walks the elements of an array whose path matches p's first d
// segments, d below its length: segment d selects elements by index, or
// all of them for Star.
func (w *walk) array(d int) error {
	seg := w.p.Seg(d)
	last := d+1 == w.p.Len()
	w.byte('[')
	i := 0
	for {
		vt, err := w.next()
		if err != nil {
			return err
		}
		if vt.Kind == jsonval.KindArrayEnd {
			break
		}
		hit := seg.Kind == Star || (seg.Kind == Index && seg.Index == i)
		i++
		if hit && last && w.drops() {
			if err := w.drop(vt); err != nil {
				return err
			}
			continue
		}
		w.sep()
		if err := w.value(vt, d+1, hit); err != nil {
			return err
		}
	}
	if w.creates() {
		switch {
		case seg.Kind == Name:
			return &PathError{Reason: NameOnArray, Segment: d}
		case seg.Kind == Index && seg.Index >= i:
			return &PathError{Reason: IndexPastEnd, Segment: d}
		}
	}
	w.byte(']')
	return nil
}

// target acts on a value p matches whole: a member or element Remove and
// Extract drop never reaches it, since their container drops it.
func (w *walk) target(t jsonval.Token, d int) error {
	switch w.op {
	case opSet:
		// The container has written the member name or the separator.
		if _, err := w.skip(t); err != nil {
			return err
		}
		w.bytes(w.payload)
		w.n++
		return w.check()
	case opReplace:
		if t.Kind != jsonval.KindString {
			return &PathError{Reason: NotString, Segment: d - 1}
		}
		text, err := w.text(t)
		if err != nil {
			return err
		}
		w.byte('"')
		if !w.r.Replace(w.out, text, true) {
			w.bytes(w.src[t.Offset+1 : t.End])
			return w.check()
		}
		w.byte('"')
		w.n++
		return w.check()
	case opCollect:
		end, err := w.skip(t)
		if err != nil {
			return err
		}
		w.capture(w.src[t.Offset:end])
		return nil
	case opRewrite:
		if t.Kind != jsonval.KindObjectStart {
			return &PathError{Reason: NotObject, Segment: d - 1}
		}
		end, err := w.skip(t)
		if err != nil {
			return err
		}
		// The container has written the member name or the separator.
		if err := w.rw.Rewrite(w.out, w.src[t.Offset:end]); err != nil {
			return err
		}
		w.n++
		return w.check()
	case opAppend:
		if t.Kind != jsonval.KindArrayStart {
			return &PathError{Reason: NotArray, Segment: d - 1}
		}
		end, err := w.skip(t)
		if err != nil {
			return err
		}
		// The array is in the transform form: "[" elements "]".
		w.bytes(w.src[t.Offset : end-1])
		w.sep()
		w.bytes(w.payload)
		w.byte(']')
		w.n++
		return w.check()
	default:
		return w.copy(t)
	}
}

// create writes the member that segment d of p names, missing from an
// object whose path matches p's first d segments, holding the objects
// down to the written value. Nothing is created below a Star segment.
func (w *walk) create(d int) error {
	k := w.p.Len()
	for j := d + 1; j < k; j++ {
		if w.p.Seg(j).Kind == Star {
			return nil
		}
	}
	w.sep()
	for j := d; j < k; j++ {
		if j > d {
			w.byte('{')
		}
		// Parse admits only UTF-8, so a segment name always encodes.
		name := w.p.Seg(j).Name
		w.out.Extend(jsonval.EscapedLen(name)+len(`""`), func(b []byte) ([]byte, error) { return jsonval.AppendString(b, name) })
		w.byte(':')
	}
	if w.op == opAppend {
		w.byte('[')
		w.bytes(w.payload)
		w.byte(']')
	} else {
		w.bytes(w.payload)
	}
	for j := d + 1; j < k; j++ {
		w.byte('}')
	}
	w.n++
	return w.check()
}

// drops reports whether the operation drops the values it matches.
func (w *walk) drops() bool { return w.op == opRemove || w.op == opExtract }

// creates reports whether the operation writes missing values.
func (w *walk) creates() bool { return w.op == opSet || w.op == opAppend }

// drop skips the value starting with t, a member or element the operation
// removes, capturing it for Extract.
func (w *walk) drop(t jsonval.Token) error {
	end, err := w.skip(t)
	if err != nil {
		return err
	}
	if w.op == opExtract {
		w.capture(w.src[t.Offset:end])
	} else {
		w.n++
	}
	return nil
}

// capture appends one matched value to the captured list.
func (w *walk) capture(v []byte) {
	if w.n > 0 {
		w.capt.AppendByte(',')
	}
	w.capt.Append(v)
	w.n++
}

// text returns what the string token t reads as, valid until the next call.
func (w *walk) text(t jsonval.Token) ([]byte, error) {
	raw := w.src[t.Offset+1 : t.End-1]
	if !t.Escaped {
		return raw, nil
	}
	text := &w.e.text
	text.Drop()
	text.Extend(jsonval.UnescapedLen(raw), func(b []byte) ([]byte, error) { return jsonval.AppendUnescaped(b, raw), nil })
	return text.Bytes(), text.Err()
}

// copy writes the value starting with t unchanged.
func (w *walk) copy(t jsonval.Token) error {
	end, err := w.skip(t)
	if err != nil {
		return err
	}
	w.bytes(w.src[t.Offset:end])
	return nil
}

// skip consumes the rest of the value starting with t and returns the
// offset just past it.
func (w *walk) skip(t jsonval.Token) (int, error) {
	if t.Kind != jsonval.KindObjectStart && t.Kind != jsonval.KindArrayStart {
		return t.End, nil
	}
	depth := w.e.s.Depth() - 1
	for {
		nt, err := w.next()
		if err != nil {
			return 0, err
		}
		if (nt.Kind == jsonval.KindObjectEnd || nt.Kind == jsonval.KindArrayEnd) && w.e.s.Depth() == depth {
			return nt.End, nil
		}
	}
}

// nameIs reports whether the member name token nt decodes to name.
func (w *walk) nameIs(nt jsonval.Token, name string) bool {
	raw := w.src[nt.Offset+1 : nt.End-1]
	if !nt.Escaped {
		return string(raw) == name
	}
	return jsonval.TextIs(raw, name)
}

// sep writes the comma a member or element needs after another one: the
// output is in the transform form, so the byte written last tells.
func (w *walk) sep() {
	if w.out == nil {
		return
	}
	b := w.out.Bytes()
	if len(b) == w.base {
		return
	}
	switch b[len(b)-1] {
	case '{', '[', ':':
	default:
		w.out.AppendByte(',')
	}
}

// byte writes one byte.
func (w *walk) byte(c byte) {
	if w.out != nil {
		w.out.AppendByte(c)
	}
}

// bytes writes b.
func (w *walk) bytes(b []byte) {
	if w.out != nil {
		w.out.Append(b)
	}
}

// check returns why the output or what is captured is not whole, if it is not.
func (w *walk) check() error {
	if w.out != nil && w.out.Err() != nil {
		return w.out.Err()
	}
	if w.capt != nil {
		return w.capt.Err()
	}
	return nil
}
