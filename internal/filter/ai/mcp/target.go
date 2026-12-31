// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"slices"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	protomessage "github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// target is what a call asks the Route of its tool for: the escaped path, the raw query,
// and where the request has the arguments that the path does not take.
type target struct {
	path, query string
	rest        place
}

// place says where a request has the arguments that its path does not take.
type place struct {
	// query is set when they are parameters of the query. They are the members of a
	// JSON body otherwise, but for those of tool.queried.
	query bool
	// body names the one among them that is no parameter but the body, "" for none.
	body string
}

// target returns the target of a call with the arguments args. refusal says, to the
// model, which argument the request has no place for; it is "" for none. Building stops
// once the target has more than limit bytes, which the Node refuses as it refuses any
// request that long, so no argument makes it write more. What the target takes stays
// reserved of x until the request ends; an error is that of x, which has no room.
func (t *tool) target(x jsonval.Budget, args map[string]any, limit int) (to target, refusal string, err error) {
	m := memory{x: x}
	if to, refusal, err = t.build(&m, args, limit); refusal != "" || err != nil {
		to, m.kept = target{}, 0
	}
	x.Release(m.held - m.kept)
	return to, refusal, err
}

// build is target in the memory m. The path and the query are each written into an array
// and then become a string.
func (t *tool) build(m *memory, args map[string]any, limit int) (to target, refusal string, err error) {
	if to.path = t.path[0].text; len(t.captures) > 0 {
		n := t.pathSize(args, limit)
		// The segments that are compared are gone by the time that the string is made,
		// each a part of the path.
		if err := m.reserve(2 * jsonval.AllocSize(n, false)); err != nil {
			return to, "", err
		}
		b, refusal := t.appendPath(make([]byte, 0, n), args, limit)
		if refusal != "" {
			return to, refusal, nil
		}
		to.path = m.text(b)
	}
	if to.rest = t.place(to.path, args); !to.rest.query && len(t.queried) == 0 || len(args) == 0 {
		return to, "", nil
	}
	q := query{t: t, rest: to.rest, limit: limit - len(to.path)}
	n, names := q.size(args, 0)
	if err := m.reserve(2*jsonval.AllocSize(n, false) + jsonval.AllocSize(int64(names)*nameBytes, true)); err != nil {
		return to, "", err
	}
	q.b, q.names = make([]byte, 0, n), make([]string, 0, names)
	if refusal := q.members(args, nil); refusal != "" {
		return to, refusal, nil
	}
	to.query = m.text(q.b)
	return to, "", nil
}

// memory is what building one target takes of the budget x: held is reserved, and kept is
// the part of it that the target itself takes.
type memory struct {
	x          jsonval.Budget
	held, kept int64
}

// reserve takes n bytes of the budget.
func (m *memory) reserve(n int64) error {
	if err := m.x.Reserve(n); err != nil {
		return err
	}
	m.held += n
	return nil
}

// text returns b as a string of the target.
func (m *memory) text(b []byte) string {
	m.kept += jsonval.AllocSize(int64(len(b)), false)
	return string(b)
}

// place returns where the request of a call with a path has those of the arguments args
// that the path does not take. For a Route that makes gRPC calls of its requests the
// google.api.http rule says it that the request has, else the HTTP method. The Route itself
// refuses a request without a rule.
func (t *tool) place(path string, args map[string]any) place {
	if t.rules == nil {
		return place{query: t.query}
	}
	b, err := t.rules.Find(t.method, path)
	switch {
	case err != nil:
		return place{query: t.query}
	case httprule.Bodyless(t.method):
		return place{query: true}
	}
	return place{query: b.Body() != httprule.BodyAll, body: t.argument(args, b.BodyField())}
}

// argument returns the name under which the arguments args have the field f, or nil: its
// JSON name or that in the .proto file, as in any JSON text of a message. It is "" where
// they do not have it.
func (t *tool) argument(args map[string]any, f *descriptor.Field) string {
	if f == nil {
		return ""
	}
	for _, name := range [...]string{f.JSONName(), f.Name()} {
		_, taken := t.captures[name]
		if _, ok := args[name]; ok && !taken {
			return name
		}
	}
	return ""
}

// longest returns how many bytes of escaped text are written at most for a part of a
// target that has limit bytes: a byte takes three when it is escaped, and building stops
// at the first past limit.
func longest(limit int) int64 { return 3 * max(int64(limit)+1, 0) }

// pathSize returns how many bytes the path of a call with the arguments args has at most.
func (t *tool) pathSize(args map[string]any, limit int) int64 {
	var text, values int64
	for _, p := range t.path {
		text += int64(len(p.text))
		if v, ok := scalar(args[p.capture]); ok && p.capture != "" {
			values += 3 * int64(len(v))
		}
	}
	return text + min(values, longest(limit))
}

// appendPath appends the escaped path of a call with the arguments args to b.
func (t *tool) appendPath(b []byte, args map[string]any, limit int) (path []byte, refusal string) {
	for _, p := range t.path {
		b = append(b, p.text...)
		if p.capture == "" {
			continue
		}
		v, ok := scalar(args[p.capture])
		if !ok || v == "" {
			return b, "The argument " + p.capture + " is a segment of the path of the request, which takes a string, a number or a boolean that is not empty."
		}
		// The text before a capture ends in the slash that begins its segment.
		start := len(b) - 1
		b = escape(b, v, limit)
		if !whole(string(b[start:])) {
			return b, "The argument " + p.capture + " is a segment of the path of the request, which can neither be a dot segment nor hold a backslash or a control character."
		}
	}
	return b, ""
}

// query writes the raw query of a call: a parameter for each argument that belongs there,
// by name.
//
// A Route that makes gRPC calls of its requests reads the names of fields in that of a
// parameter, separated by points. So an object there is no parameter itself: its members
// are, each under the name of the object, a point and its own. A name that has a point
// itself has no place there: the call would set another field than the one that the input
// schema judged.
type query struct {
	t *tool
	// rest says which arguments belong there.
	rest  place
	limit int
	b     []byte
	// names holds the names of the members of the objects that are being written, one
	// object behind the other.
	names []string
}

// nameBytes is what a list of names holds for each.
const nameBytes = 16

// outer is an object that a parameter is in: its name, and the object that it is in itself,
// nil for an argument.
type outer struct {
	name string
	in   *outer
}

// append appends the names of o and of the objects that it is in to b, each with a point.
func (o *outer) append(b []byte, limit int) []byte {
	if o == nil {
		return b
	}
	return escape(escape(o.in.append(b, limit), o.name, limit), ".", limit)
}

// size returns how many bytes the parameters of the object args take at most, each under
// a name that begins with prefix bytes, and how many names there are to hold at a time.
func (q *query) size(args map[string]any, prefix int64) (bytes int64, names int) {
	// Two bytes set a parameter apart, and those are written past the limit too.
	most, inside := longest(q.limit)+2, 0
	for name, v := range args {
		if prefix == 0 && q.skips(name) {
			continue
		}
		names++
		named := prefix + int64(len(name))
		if o, ok := q.object(v); ok {
			n, held := q.size(o, named+1)
			bytes, inside = min(bytes+n, most), max(inside, held)
			continue
		}
		var one [1]any
		for _, v := range elements(v, &one) {
			if v != nil {
				s, _ := scalar(v)
				bytes = min(bytes+3*(named+int64(len(s)))+2, most)
			}
		}
	}
	return bytes, names + inside
}

// skips reports whether the argument name is no parameter.
func (q *query) skips(name string) bool {
	if !q.rest.query {
		_, in := q.t.queried[name]
		return !in
	}
	_, taken := q.t.captures[name]
	return taken || q.rest.body != "" && name == q.rest.body
}

// object returns v when it is an object whose members are parameters.
func (q *query) object(v any) (o map[string]any, ok bool) {
	if !q.t.transcodes {
		return nil, false
	}
	o, ok = v.(map[string]any)
	return o, ok
}

// members appends the parameters of the object args, whose place is in, until the query
// is past its limit.
func (q *query) members(args map[string]any, in *outer) (refusal string) {
	from := len(q.names)
	for name := range args {
		if in != nil || !q.skips(name) {
			q.names = append(q.names, name)
		}
	}
	names := q.names[from:]
	slices.Sort(names)
	for _, name := range names {
		if refusal = q.member(name, args[name], in); refusal != "" || len(q.b) > q.limit {
			break
		}
	}
	q.names = q.names[:from]
	return refusal
}

// member appends the parameters of v, the member name of the object in.
func (q *query) member(name string, v any, in *outer) (refusal string) {
	if q.t.transcodes && !protomessage.OneField(name) {
		return q.refusal(name, in, "names of fields without a point or a bracket: write a field of an object as a member of that object.")
	}
	if o, ok := q.object(v); ok {
		return q.members(o, &outer{name: name, in: in})
	}
	var one [1]any
	for _, v := range elements(v, &one) {
		if v == nil {
			continue
		}
		s, ok := scalar(v)
		switch {
		case !ok && q.t.transcodes:
			return q.refusal(name, in, "a string, a number, a boolean, a list of them or an object of such values.")
		case !ok:
			return q.refusal(name, in, "a string, a number, a boolean or a list of them.")
		}
		if len(q.b) > 0 {
			q.b = append(q.b, '&')
		}
		q.b = append(escape(in.append(q.b, q.limit), name, q.limit), '=')
		if q.b = escape(q.b, s, q.limit); len(q.b) > q.limit {
			break
		}
	}
	return ""
}

// refusal says of the argument that is or holds the member name of the object in that the
// query has no place for it, and what the query takes.
func (q *query) refusal(name string, in *outer, takes string) string {
	for ; in != nil; in = in.in {
		name = in.name
	}
	return q.t.named(name) + " is a query parameter of the request, which takes " + takes
}

// elements returns the elements of v when it is a list, else v itself, in one.
func elements(v any, one *[1]any) []any {
	if list, ok := v.([]any); ok {
		return list
	}
	one[0] = v
	return one[:]
}

// named names an argument for the model: by its name when the input schema lists
// it, so that no answer repeats a name that only the request gave.
func (t *tool) named(argument string) string {
	if _, ok := t.properties[argument]; !ok {
		return "An argument that the input schema does not list"
	}
	return "The argument " + argument
}

// escape appends s to dst percent-encoded, as a path segment or a query name or
// value. When dst cannot hold it within limit bytes, it appends only as much of
// it as takes dst past them.
func escape(dst []byte, s string, limit int) []byte {
	if room := max(limit+1-len(dst), 0); len(s) > room {
		s = s[:room]
	}
	return httpfield.AppendQueryEscape(dst, s)
}

// whole reports whether the escaped text seg, a slash and what follows it, stands in
// a normalized path as it is, as one segment: normalization drops a dot segment and
// refuses a backslash and a control byte.
func whole(seg string) bool {
	p, err := routematch.NormalizePath(seg)
	return err == nil && p == seg
}

// scalar returns the text of an argument that is a string, a number, which keeps
// the digits the client wrote, or a boolean.
func scalar(v any) (text string, ok bool) {
	switch v := v.(type) {
	case string:
		return v, true
	case json.Number:
		return v.String(), true
	case bool:
		return strconv.FormatBool(v), true
	default:
		return "", false
	}
}
