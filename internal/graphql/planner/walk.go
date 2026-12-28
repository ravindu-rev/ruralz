// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strconv"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// lookout is behind the requests of a plan, where the engine has the data of the
// result whole and goes through it next. For each value that is not one of its field,
// and for none where there has to be one, the engine then writes an error, which can take
// a hundred times the memory of the value, and it knows no bound for them. So Ruralz goes
// through the data first and holds the memory for these errors.
//
// The engine also panics where such an error makes a list null that is the item of
// another. Ruralz has put null there before, and has an error of its own for it.
type lookout struct{ data *resolve.Object }

// behind returns the requests with a lookout after all of them. The engine takes it for
// one more request, for the object that is the data.
func behind(requests *resolve.FetchTreeNode, data *resolve.Object) *resolve.FetchTreeNode {
	f := &resolve.EntityFetch{}
	f.Input.Item.Segments = []resolve.TemplateSegment{{
		SegmentType: resolve.VariableSegmentType, VariableKind: resolve.ResolvableObjectVariableKind, Renderer: &lookout{data},
	}}
	if requests == nil {
		return resolve.Single(f)
	}
	return resolve.Sequence(requests, resolve.Single(f))
}

// GetKind implements resolve.VariableRenderer.
func (*lookout) GetKind() string { return "lookout" }

// RenderVariable implements resolve.VariableRenderer. It writes null, for which the engine
// sends no request. With an error, that of an operation that has ended, the engine does
// not go through the data.
func (l *lookout) RenderVariable(ctx context.Context, data *astjson.Value, out io.Writer) (err error) {
	of := runningIn(ctx)
	defer of.guard(&err)
	if err := ctx.Err(); err != nil {
		return err
	}
	w := &walk{of: of}
	w.lists.Reset(share{of, of.values}, 0)
	w.object(l.data, data)
	if err := of.expect(w); err != nil {
		return err
	}
	_, err = out.Write([]byte("null"))
	return err
}

// expect holds the memory for the errors that w has found, and keeps those of its own. The
// operation ends where there is not as much, and where the errors alone are more than its
// result may have.
func (r *running) expect(w *walk) error {
	const around = len(`{"message":"","extensions":{"code":"` + graphql.CodeResult + `"}}`)
	least := w.found.wrong * (around + len(messageValue))
	if !r.event && !slices.ContainsFunc(r.answers, answer.bad) {
		// No other error says why these are missing.
		least += w.found.missing * (around + len(messageNull))
	}
	if err := r.result.Room(int64(least)); err != nil {
		return r.end(err)
	}
	var err error
	if r.lists, err = w.noted(); err != nil {
		return r.end(err)
	}
	return r.take(r.values, 0, w.found.takes())
}

// What the engine takes for an error in memory, in bytes, beside its message.
const (
	// errorBytes is for the values that it is made of, pathBytes for each step of the path
	// among them, and codeBytes for a code.
	errorBytes = 352
	pathBytes  = 112
	codeBytes  = 256
	// The others are for the text of it, in which the names in the path come on top.
	errorText = int64(len(`{"message":"","path":[]},`))
	pathText  = 12
	codeText  = int64(len(`,"extensions":{"code":"INTERNAL_SERVER_ERROR"}`))
	// wordsBytes is as long as the longest message is without what it names and quotes.
	wordsBytes = int64(len("Unable to resolve field '' of abstract type '': no runtime types are able to provide the requested fields."))
)

// The messages of the errors for a list that is null in another, which engine words for a
// client as those that it has from the engine.
const (
	listNull  = engineNull + "in a list of a list"
	listValue = "a value does not fit in a list of a list"
)

// walk goes through the data of a result, by what the plan says of each value, in the way
// that the engine does, and counts the errors that the engine writes then.
type walk struct {
	// of is what the data is of, nil in tests.
	of *running
	// path is where the walk is, and types are the names that the objects around give of
	// their types, nil for one that gives none.
	path  []segment
	types [][]byte

	found found
	// last is where the last error is, and null is set where it is for no value.
	last []segment
	null bool
	// inner is set by a list that is the item of another and has to be null, for the list
	// around it, and lists has the errors for all of these.
	inner bool
	lists jsonval.Buffer
	// numbers is set once the memory for the text of a number is there.
	numbers bool
}

// segment is a step of a path in the data: the name of a field, or where an item is in
// its list with no name.
type segment struct {
	field string
	item  int
}

// found is what the engine writes for the data that a walk has been through.
type found struct {
	// missing is how many errors there are for no value, and wrong for one that is
	// not one of its field.
	missing, wrong int
	// errors is what these take, texts how long the text of them is, and quoted that of
	// the longest value in a message.
	errors, texts, quoted int64
}

// takes returns how many bytes the engine takes for the errors. It writes the text of all of
// them into an array that grows, which takes a quarter more than twice as much at most. It does
// so with a value for a message too, and then has that twice more.
func (f *found) takes() int64 { return f.errors + max(f.texts*9/4, 5*f.quoted) }

// enter goes on to path from where w is.
func (w *walk) enter(path []string) {
	for _, name := range path {
		w.path = append(w.path, segment{field: name})
	}
}

// none counts the error for no value at path, unless there may be none. It reports whether
// what is around it cannot be then.
func (w *walk) none(path []string, nullable bool) bool {
	if nullable {
		return false
	}
	w.found.missing++
	steps, names := w.fault(path, true)
	w.found.add(steps, names, int64(len(engineNull)+len("'Subscription'."))+steps+names)
	return true
}

// other counts the error for a value at path that is not one of its field. The message has
// own bytes of the plan, and the text of a value, which is quoted bytes long.
func (w *walk) other(path []string, own int, quoted int64) {
	w.found.wrong++
	steps, names := w.fault(path, false)
	w.found.add(steps, names, wordsBytes+int64(own)+quoted)
	// The quotes in the text of a value are quoted once more.
	w.found.texts += quoted
	w.found.quoted = max(w.found.quoted, quoted)
}

// unlike is other for what is no object, or no list. The engine then has path twice.
func (w *walk) unlike(path []string) {
	w.other(path, 0, 0)
	for _, name := range path {
		w.found.errors += pathBytes
		w.found.texts += pathText + int64(len(name))
	}
}

// coded is other for an error that has a code.
func (w *walk) coded(path []string, own int, quoted int64) {
	w.other(path, own, quoted)
	w.found.errors += codeBytes
	w.found.texts += codeText
}

// fault notes that there is an error at path, for no value where null is set. It returns how
// many steps that is from the data, and how many bytes the names among them have.
func (w *walk) fault(path []string, null bool) (steps, names int64) {
	before := len(w.path)
	w.enter(path)
	w.last, w.null = append(w.last[:0], w.path...), null
	w.path = w.path[:before]
	for _, p := range w.last {
		names += int64(len(p.field))
	}
	return int64(len(w.last)), names
}

// add counts an error by its path and its message.
func (f *found) add(steps, names, message int64) {
	f.errors += errorBytes + steps*pathBytes + jsonval.StringSize(message)
	f.texts += errorText + steps*pathText + names + message
}

// value goes through the value n, which is in around, and reports whether what is around it
// cannot be, for an error that the engine has written.
func (w *walk) value(n resolve.Node, around *astjson.Value) bool {
	switch n := n.(type) {
	case *resolve.Object:
		return w.object(n, around)
	case *resolve.Array:
		return w.array(n, around)
	case *resolve.String:
		return w.scalar(n.Path, n.Nullable, around, astjson.TypeString, astjson.TypeString)
	case *resolve.Boolean:
		return w.scalar(n.Path, n.Nullable, around, astjson.TypeTrue, astjson.TypeFalse)
	case *resolve.Integer:
		return w.scalar(n.Path, n.Nullable, around, astjson.TypeNumber, astjson.TypeNumber)
	case *resolve.Float:
		return w.scalar(n.Path, n.Nullable, around, astjson.TypeNumber, astjson.TypeNumber)
	case *resolve.Enum:
		return w.enum(n, around)
	case *resolve.StaticString, *resolve.EmptyObject, *resolve.EmptyArray, *resolve.Null:
		return false
	default:
		// Any value is one of a scalar that the graph defines.
		return astjson.ValueIsNull(around.Get(n.NodePath()...)) && w.none(n.NodePath(), n.NodeNullable())
	}
}

// scalar goes through a value that has one of two types.
func (w *walk) scalar(path []string, nullable bool, around *astjson.Value, one, or astjson.Type) bool {
	v := around.Get(path...)
	if astjson.ValueIsNull(v) {
		return w.none(path, nullable)
	}
	if t := v.Type(); t == one || t == or {
		return false
	}
	w.other(path, 0, w.length(v))
	return true
}

// enum goes through a value of an enum. One that clients do not know becomes null, and
// so there can be many errors in one object.
func (w *walk) enum(e *resolve.Enum, around *astjson.Value) bool {
	v := around.Get(e.Path...)
	if astjson.ValueIsNull(v) {
		return w.none(e.Path, e.Nullable)
	}
	if v.Type() != astjson.TypeString {
		w.coded(e.Path, len(e.TypeName), w.length(v))
		return true
	}
	name := v.GetStringBytes()
	is := func(value string) bool { return string(name) == value }
	if slices.ContainsFunc(e.Values, is) && !slices.ContainsFunc(e.InaccessibleValues, is) {
		return false
	}
	w.coded(e.Path, len(e.TypeName), w.length(v))
	return !e.Nullable
}

// array goes through a list.
func (w *walk) array(a *resolve.Array, around *astjson.Value) bool {
	v := around.Get(a.Path...)
	if astjson.ValueIsNull(v) {
		return w.none(a.Path, a.Nullable)
	}
	if v.Type() != astjson.TypeArray {
		w.unlike(a.Path)
		return true
	}
	before := len(w.path)
	w.enter(a.Path)
	w.path = append(w.path, segment{})
	bad := w.items(a, v)
	w.path = w.path[:before]
	if bad && a.Nullable && len(a.Path) == 0 {
		w.inner = true
		return true
	}
	return bad && !a.Nullable
}

// items goes through the items of the list v, up to the first for which it cannot be.
func (w *walk) items(a *resolve.Array, v *astjson.Value) bool {
	object, _ := a.Item.(*resolve.Object)
	at := len(w.path) - 1
	for i, item := range v.GetArray() {
		w.path[at].item = i
		before := w.found
		switch {
		case !w.value(a.Item, item):
		case w.inner:
			// The engine sees no error in this item any more.
			w.inner, w.found = false, before
			v.SetArrayItem(nil, i, astjson.NullValue)
			w.note()
		case object != nil && object.Nullable:
			// The engine puts null in the place of an object that cannot be.
		default:
			return true
		}
	}
	return false
}

// note writes the last error into lists, in the form that the engine has for its own.
func (w *walk) note() {
	message, n := listValue, errorText
	if w.null {
		message = listNull
	}
	for _, p := range w.last {
		n += pathText + int64(len(p.field))
	}
	if n += int64(len(message)); w.of != nil && w.of.take(w.of.values, n, 0) != nil {
		return
	}
	next := `,{"message":"`
	if len(w.lists.Bytes()) == 0 {
		next = `[{"message":"`
	}
	w.lists.AppendText(next)
	w.lists.AppendText(message)
	next = `","path":[`
	for _, p := range w.last {
		w.lists.AppendText(next)
		if next = ","; p.field != "" {
			w.lists.AppendText(`"`)
			w.lists.AppendText(p.field)
			w.lists.AppendText(`"`)
			continue
		}
		w.lists.Extend(pathText, func(dst []byte) ([]byte, error) { return strconv.AppendInt(dst, int64(p.item), 10), nil })
	}
	w.lists.AppendText("]}")
}

// noted returns the JSON list of the errors in lists, nil for none, or why it is not whole.
func (w *walk) noted() ([]byte, error) {
	if len(w.lists.Bytes()) > 0 {
		w.lists.AppendText("]")
	}
	return w.lists.Bytes(), w.lists.Err()
}

// object goes through an object, up to the first of its fields for which it cannot be.
func (w *walk) object(o *resolve.Object, around *astjson.Value) bool {
	if o.Unresolvable {
		w.other(o.Path, len(o.TypeName), 0)
		return true
	}
	v := around.Get(o.Path...)
	if astjson.ValueIsNull(v) {
		return w.none(o.Path, o.Nullable)
	}
	if v.Type() != astjson.TypeObject {
		w.unlike(o.Path)
		return true
	}
	of := v.GetStringBytes("__typename")
	if !known(o, of) {
		w.coded(o.Path, len(o.SourceName), int64(jsonval.EscapedLen(of)))
		return !o.Nullable
	}
	before := len(w.path)
	w.enter(o.Path)
	w.types = append(w.types, of)
	bad := false
	for _, f := range o.Fields {
		if w.has(f) && w.value(f.Value, v) {
			bad = true
			break
		}
	}
	w.path, w.types = w.path[:before], w.types[:len(w.types)-1]
	return bad && (!o.Nullable || len(o.Path) == 0)
}

// known reports whether an object of the type that it says it has, nil for none, may
// stand for o. One without a type may where there is but one.
func known(o *resolve.Object, of []byte) bool {
	if of == nil {
		_, own := o.PossibleTypes[o.TypeName]
		return len(o.PossibleTypes) == 0 || len(o.PossibleTypes) == 1 && own
	}
	_, ok := o.PossibleTypes[string(of)]
	return ok || len(o.PossibleTypes) == 0
}

// has reports whether the object that w is in has the field f, by the types of it and of
// those around it.
func (w *walk) has(f *resolve.Field) bool {
	is := func(above int, types [][]byte) bool {
		of := w.types[len(w.types)-1-above]
		return of != nil && slices.ContainsFunc(types, func(name []byte) bool { return bytes.Equal(name, of) })
	}
	if len(f.ParentOnTypeNames) > 0 && !slices.ContainsFunc(f.ParentOnTypeNames, func(all []resolve.ParentOnTypeNames) bool {
		return !slices.ContainsFunc(all, func(on resolve.ParentOnTypeNames) bool { return !is(on.Depth, on.Names) })
	}) {
		return false
	}
	return f.OnTypeNames == nil || is(0, f.OnTypeNames)
}

// length returns how long the JSON text of v is.
func (w *walk) length(v *astjson.Value) int64 {
	switch v.Type() {
	case astjson.TypeObject:
		n := int64(len("{}"))
		v.GetObject().Visit(func(name []byte, of *astjson.Value) {
			n += int64(jsonval.EscapedLen(name)+len(`"":,`)) + w.length(of)
		})
		return n
	case astjson.TypeArray:
		n := int64(len("[]"))
		for _, item := range v.GetArray() {
			n += w.length(item) + int64(len(","))
		}
		return n
	case astjson.TypeString:
		return int64(jsonval.EscapedLen(v.GetStringBytes()) + len(`""`))
	case astjson.TypeNumber:
		return w.number(v)
	default:
		return int64(len("false"))
	}
}

// number returns how long the text of a number is. The only way to see that is a copy of it,
// whose memory has to be there before, and no number is longer than the answer that it came
// in.
func (w *walk) number(v *astjson.Value) int64 {
	if w.of != nil && !w.numbers {
		w.numbers = true
		if w.of.take(w.of.values, 0, jsonval.AllocSize(w.of.longest, false)) != nil {
			return 0
		}
	}
	return int64(len(v.MarshalTo(nil)))
}
