// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// world answers for the subgraphs of a supergraph with made-up data. Every
// value is worked out from the place it stands at, and so is the object type
// behind an interface or a union, so all subgraphs agree on both. Each answers
// for what it can know alone: a field that another subgraph resolves, an
// entity without a key of the subgraph and a field without what its @requires
// names are faults of the plan that asks for them.
type world struct {
	s      *supergraph.Supergraph
	whole  schema
	graphs []schema

	mu sync.Mutex
	// asked are the requests, ran the keys of the mutations in the order they
	// ran in, and faults what no plan may do.
	asked  []string
	ran    []string
	faults []string
}

// schema holds the types of a graph by their names.
type schema map[string]*syntax.Definition

// newWorld returns the world behind s.
func newWorld(t testing.TB, s *supergraph.Supergraph) *world {
	t.Helper()
	read := func(sdl string) schema {
		if sdl == "" {
			return nil
		}
		parsed, err := syntax.ParseSchema(sdl)
		if err != nil {
			t.Fatalf("ParseSchema(%s): %v", sdl, err)
		}
		out := schema{}
		for i := range parsed.Definitions {
			out[parsed.Definitions[i].Name] = &parsed.Definitions[i]
		}
		return out
	}
	w := &world{s: s, whole: read(s.Definition)}
	for i := range s.Subgraphs {
		w.graphs = append(w.graphs, read(s.Subgraphs[i].SDL))
	}
	return w
}

// field returns the field of the type on, or nil.
func (s schema) field(on, name string) *syntax.FieldDefinition {
	if d := s[on]; d != nil {
		for i := range d.Fields {
			if d.Fields[i].Name == name {
				return &d.Fields[i]
			}
		}
	}
	return nil
}

// objects returns the object types that a value of the type name can have.
func (s schema) objects(name string) []string {
	d := s[name]
	if d == nil {
		return nil
	}
	var out []string
	switch d.Kind {
	case syntax.ObjectDefinition:
		return []string{name}
	case syntax.UnionDefinition:
		for _, m := range d.Members {
			out = append(out, m.Name)
		}
	case syntax.InterfaceDefinition:
		for of, d := range s {
			if d.Kind == syntax.ObjectDefinition && slices.ContainsFunc(d.Interfaces, func(n syntax.NamedType) bool { return n.Name == name }) {
				out = append(out, of)
			}
		}
	default:
	}
	slices.Sort(out)
	return out
}

// node returns what the subgraph g has of the type on.
func node(g *supergraph.Subgraph, on string) *supergraph.Node {
	for _, ns := range [...][]supergraph.Node{g.Roots, g.Children} {
		for i := range ns {
			if ns[i].Type == on {
				return &ns[i]
			}
		}
	}
	return nil
}

// local returns the type that the subgraph g has for objects of the type of:
// the same, or the object type that stands for an interface of it.
func (w *world) local(g int, of string) string {
	for _, a := range w.s.Subgraphs[g].InterfaceObjects {
		if slices.Contains(a.Objects, of) {
			return a.Interface
		}
	}
	if d := w.graphs[g][of]; d != nil && d.Kind == syntax.ObjectDefinition {
		return of
	}
	return ""
}

// behind returns the object types that a field of an object can be of: those
// that every subgraph knows which resolves the field, since a field that more
// than one resolves has one value in all of them.
func (w *world) behind(of, field string) []string {
	var out []string
	first := true
	for i := range w.s.Subgraphs {
		local := w.local(i, of)
		n := node(&w.s.Subgraphs[i], local)
		if n == nil || !slices.Contains(n.Fields, field) {
			continue
		}
		to := w.graphs[i].field(local, field).Type.Named()
		can := w.graphs[i].objects(to)
		for _, a := range w.s.Subgraphs[i].InterfaceObjects {
			if a.Interface == to {
				can = a.Objects
			}
		}
		if first {
			out = slices.Clone(can)
		}
		first = false
		out = slices.DeleteFunc(out, func(name string) bool { return !slices.Contains(can, name) })
	}
	return out
}

// object is an object of the type of. at is where it stands, which tells it
// from all others.
type object struct{ of, at string }

// value returns the value of the type t at a place: nil, an object, a list of
// values, or what JSON writes. objects are the types that an object can have.
func (w *world) value(t *syntax.Type, at string, objects []string) any {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(at))
	h := int(hash.Sum32())
	switch {
	case !t.NonNull && h%8 == 0:
		return nil
	case t.Elem != nil:
		list := make([]any, h>>3%4)
		if d := w.whole[t.Named()]; d != nil && d.Kind != syntax.ScalarDefinition && d.Kind != syntax.EnumDefinition && len(objects) == 0 {
			list = nil
		}
		if list == nil {
			return []any{}
		}
		for i := range list {
			list[i] = w.value(t.Elem, at+"["+strconv.Itoa(i)+"]", objects)
		}
		return list
	default:
	}
	switch t.Name {
	case "Int":
		return h % 1000
	case "Float":
		return float64(h%1000) + 0.5
	case "Boolean":
		return h>>3%2 == 0
	case "ID", "String":
		return at
	default:
	}
	switch d := w.whole[t.Name]; d.Kind {
	case syntax.ScalarDefinition:
		return at
	case syntax.EnumDefinition:
		return d.Values[h>>3%len(d.Values)].Name
	default:
		if len(objects) == 0 {
			return nil
		}
		of := objects[h>>5%len(objects)]
		if of == "Query" {
			// There is one, wherever it stands.
			return object{of: of}
		}
		return object{of, at + "<" + of + ">"}
	}
}

// RoundTrip implements http.RoundTripper: it answers for the subgraph that
// the host names.
func (w *world) RoundTrip(r *http.Request) (*http.Response, error) {
	i, err := strconv.Atoi(strings.TrimSuffix(r.URL.Host, hostEnd))
	if err != nil {
		return nil, fmt.Errorf("no subgraph has the host %q", r.URL.Host)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	return respond(r, w.answer(i, body)), nil
}

// respond returns a response to r with the JSON text body.
func respond(r *http.Request, body []byte) *http.Response {
	return &http.Response{
		Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Request: r,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)),
	}
}

// answers is a function that answers requests.
type answers func(r *http.Request) (*http.Response, error)

// RoundTrip implements http.RoundTripper.
func (f answers) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// answer returns the response of the subgraph i to the request in body.
func (w *world) answer(i int, body []byte) []byte {
	var request struct {
		Query     string
		Variables map[string]any
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	err := strict(body)
	if err == nil {
		err = d.Decode(&request)
	}
	if err != nil {
		w.fault("the subgraph %s is sent %s: %v", w.s.Subgraphs[i].Name, body, err)
		return []byte(`{"errors":[{"message":"no JSON"}]}`)
	}
	w.mu.Lock()
	w.asked = append(w.asked, w.s.Subgraphs[i].Name+": "+request.Query)
	w.mu.Unlock()
	document, err := syntax.ParseExecutable(request.Query, 0)
	if err != nil {
		w.fault("the subgraph %s is sent %s: %v", w.s.Subgraphs[i].Name, request.Query, err)
		return []byte(`{"errors":[{"message":"no operation"}]}`)
	}
	r := &run{w: w, graph: i, types: w.graphs[i], document: document, variables: request.Variables}
	return append(append([]byte(`{"data":`), r.operation(&document.Operations[0])...), '}')
}

// strict returns why data is no JSON text in which each object has each name
// once.
func strict(data []byte) error {
	s := jsonval.NewScanner(data, jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit})
	for {
		if _, err := s.Next(); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// fault notes something that no plan may do.
func (w *world) fault(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.faults = append(w.faults, fmt.Sprintf(format, args...))
}

// result returns the data that the document's only operation has by the
// algorithms of the GraphQL specification, September 2025, "Executing
// Requests", run by one service that has the whole graph.
func (w *world) result(t testing.TB, document, variables string) []byte {
	t.Helper()
	parsed, err := syntax.ParseExecutable(document, 0)
	if err != nil {
		t.Fatalf("ParseExecutable(%s): %v", document, err)
	}
	r := &run{w: w, graph: -1, types: w.whole, document: parsed}
	if variables != "" {
		d := json.NewDecoder(strings.NewReader(variables))
		d.UseNumber()
		if err := d.Decode(&r.variables); err != nil {
			t.Fatalf("variables %s: %v", variables, err)
		}
	}
	return r.operation(&parsed.Operations[0])
}

// run is the evaluation of one operation, by the subgraph graph or, for -1,
// by the whole graph.
type run struct {
	w         *world
	graph     int
	types     schema
	document  *syntax.Document
	variables map[string]any
	defaults  map[string]*syntax.Value
}

// operation returns the data of o.
func (r *run) operation(o *syntax.Operation) []byte {
	r.defaults = map[string]*syntax.Value{}
	for i := range o.Variables {
		if v := &o.Variables[i]; v.Default != nil {
			r.defaults[v.Name] = v.Default
		}
	}
	root := map[syntax.OperationType]string{syntax.Query: "Query", syntax.Mutation: "Mutation", syntax.Subscription: "Subscription"}[o.Type]
	return r.object(nil, object{of: root}, root, [][]syntax.Selection{o.Selections}, nil, nil)
}

// object appends the value of the selection sets on o, which the graph has as
// the type local. known are the fields that the graph knows of o without
// resolving them, and given is the representation that o was asked for by.
func (r *run) object(dst []byte, o object, local string, sets, known [][]syntax.Selection, given map[string]any) []byte {
	if r.graph >= 0 {
		for _, k := range r.w.s.Subgraphs[r.graph].Keys {
			if k.Type == local && !k.Conditional {
				known = append(known, mustSet(k.Set))
			}
		}
	}
	keys, fields := r.collect(local, sets)
	dst = append(dst, '{')
	for i, key := range keys {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = append(append(strconv.AppendQuote(dst, key), ':'), r.field(o, local, fields[key], known, given)...)
	}
	return append(dst, '}')
}

// collect returns the fields that the sets select on an object of the type
// local, by their response keys, and the keys in their order.
func (r *run) collect(local string, sets [][]syntax.Selection) (keys []string, fields map[string][]*syntax.Selection) {
	fields = map[string][]*syntax.Selection{}
	var add func(ss []syntax.Selection)
	add = func(ss []syntax.Selection) {
		for i := range ss {
			s := &ss[i]
			on, under := s.Name, s.Selections
			if s.Kind == syntax.Spread {
				f := r.document.Fragment(s.Name)
				on, under = f.On, f.Selections
			}
			switch {
			case !r.included(s.Directives):
			case s.Kind == syntax.Field:
				key := s.ResponseKey()
				if fields[key] == nil {
					keys = append(keys, key)
				}
				fields[key] = append(fields[key], s)
			case on == "" || on == local || slices.Contains(r.types.objects(on), local):
				add(under)
			default:
			}
		}
	}
	for _, ss := range sets {
		add(ss)
	}
	return keys, fields
}

// included reports whether @skip and @include leave a selection in.
func (r *run) included(ds []syntax.Directive) bool {
	for i := range ds {
		if v := ds[i].Argument("if"); v != nil && (ds[i].Name == "skip" || ds[i].Name == "include") {
			value, _ := r.literal(v)
			if value == (ds[i].Name == "skip") {
				return false
			}
		}
	}
	return true
}

// field returns the value of the field that the selections fs ask for.
func (r *run) field(o object, local string, fs []*syntax.Selection, known [][]syntax.Selection, given map[string]any) []byte {
	name := fs[0].Name
	if name == "__typename" {
		return strconv.AppendQuote(nil, local)
	}
	if r.graph >= 0 && name == "_entities" {
		return r.entities(fs[0])
	}
	f := r.types.field(local, name)
	if f == nil {
		r.w.fault("%s has no field %s.%s", r.name(), local, name)
		return []byte("null")
	}
	if r.graph >= 0 && local == "Mutation" {
		r.w.mu.Lock()
		r.w.ran = append(r.w.ran, fs[0].ResponseKey())
		r.w.mu.Unlock()
	}
	at := o.at + "/" + name + r.arguments(local, f, fs[0].Arguments)
	if r.graph >= 0 {
		g := &r.w.s.Subgraphs[r.graph]
		n := node(g, local)
		if n == nil || !slices.Contains(n.Fields, name) && !slices.ContainsFunc(known, func(ss []syntax.Selection) bool { return lookUp(ss, name, o.of) != nil }) {
			r.w.fault("%s is asked for %s.%s, which it does not resolve", r.name(), local, name)
			return []byte("null")
		}
	}
	at += r.needs(o, name, known, given)
	var sets [][]syntax.Selection
	for _, s := range fs {
		sets = append(sets, s.Selections)
	}
	var below [][]syntax.Selection
	for _, ss := range known {
		if s := lookUp(ss, name, o.of); s != nil && s.Selections != nil {
			below = append(below, s.Selections)
		}
	}
	if r.graph >= 0 {
		for _, p := range r.w.s.Subgraphs[r.graph].Provides {
			if p.Type == local && p.Field == name {
				below = append(below, mustSet(p.Set))
			}
		}
	}
	return r.complete(nil, r.w.value(r.w.whole.field(o.of, name).Type, at, r.w.behind(o.of, name)), sets, below)
}

// lookUp returns the selection of the field name for an object of the type of
// in ss, or nil.
func lookUp(ss []syntax.Selection, name, of string) *syntax.Selection {
	for i := range ss {
		switch s := &ss[i]; {
		case s.Kind == syntax.Field && s.Name == name:
			return s
		case s.Kind == syntax.Inline && s.Name == of:
			if s := lookUp(s.Selections, name, of); s != nil {
				return s
			}
		default:
		}
	}
	return nil
}

// complete appends the value v with the selection sets of its field.
func (r *run) complete(dst []byte, v any, sets, known [][]syntax.Selection) []byte {
	switch v := v.(type) {
	case []any:
		dst = append(dst, '[')
		for i, v := range v {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = r.complete(dst, v, sets, known)
		}
		return append(dst, ']')
	case object:
		local := v.of
		if r.graph >= 0 {
			local = r.w.local(r.graph, v.of)
		}
		return r.object(dst, v, local, sets, known, nil)
	default:
		text, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		return append(dst, text...)
	}
}

// arguments returns the arguments of the field f of the type local in one
// form, with their defaults.
func (r *run) arguments(local string, f *syntax.FieldDefinition, as []syntax.Argument) string {
	values := map[string]any{}
	for i := range f.Arguments {
		if d := f.Arguments[i].Default; d != nil {
			values[f.Arguments[i].Name], _ = r.literal(d)
		}
	}
	for i := range as {
		if !slices.ContainsFunc(f.Arguments, func(a syntax.FieldDefinition) bool { return a.Name == as[i].Name }) {
			r.w.fault("%s has no argument %s.%s(%s:)", r.name(), local, f.Name, as[i].Name)
		}
		if v, ok := r.literal(&as[i].Value); ok {
			values[as[i].Name] = v
		}
	}
	for i := range f.Arguments {
		a := &f.Arguments[i]
		if v, ok := values[a.Name]; ok {
			values[a.Name] = r.coerce(a.Type, v)
		} else if a.Type.NonNull {
			r.w.fault("%s is asked for %s.%s without its argument %s", r.name(), local, f.Name, a.Name)
		}
	}
	if len(values) == 0 {
		return ""
	}
	text, err := json.Marshal(values)
	if err != nil {
		panic(err)
	}
	return string(text)
}

// literal returns the value v, and false for a variable without one.
func (r *run) literal(v *syntax.Value) (any, bool) {
	switch v.Kind {
	case syntax.NullValue:
		return nil, true
	case syntax.VariableValue:
		if value, ok := r.variables[v.Text]; ok {
			return value, true
		}
		if d := r.defaults[v.Text]; d != nil {
			return r.literal(d)
		}
		return nil, false
	case syntax.BooleanValue:
		return v.Text == "true", true
	case syntax.IntValue, syntax.FloatValue:
		return json.Number(v.Text), true
	case syntax.ListValue:
		list := []any{}
		for i := range v.List {
			value, _ := r.literal(&v.List[i])
			list = append(list, value)
		}
		return list, true
	case syntax.ObjectValue:
		out := map[string]any{}
		for i := range v.Fields {
			if value, ok := r.literal(&v.Fields[i].Value); ok {
				out[v.Fields[i].Name] = value
			}
		}
		return out, true
	default:
		return v.Text, true
	}
}

// coerce returns the input value v as one of the type t, in one form for all
// ways to write it.
func (r *run) coerce(t *syntax.Type, v any) any {
	if v == nil {
		return nil
	}
	if t.Elem != nil {
		list, ok := v.([]any)
		if !ok {
			list = []any{v}
		}
		out := make([]any, len(list))
		for i := range list {
			out[i] = r.coerce(t.Elem, list[i])
		}
		return out
	}
	switch v := v.(type) {
	case json.Number:
		if t.Name == "ID" {
			return v.String()
		}
		n, _ := v.Float64()
		return n
	case map[string]any:
		out := map[string]any{}
		if d := r.types[t.Name]; d != nil {
			for i := range d.Fields {
				f := &d.Fields[i]
				if value, ok := v[f.Name]; ok {
					out[f.Name] = r.coerce(f.Type, value)
				} else if f.Default != nil {
					value, _ := r.literal(f.Default)
					out[f.Name] = r.coerce(f.Type, value)
				}
			}
		}
		return out
	default:
		return v
	}
}

// needs returns the values that the @requires of a field of o names, in one
// form: those that the representation given has, or, for the whole graph,
// those of the data. A subgraph that provides them where o stands has them
// too.
func (r *run) needs(o object, field string, known [][]syntax.Selection, given map[string]any) string {
	for i := range r.w.s.Subgraphs {
		if r.graph >= 0 && r.graph != i {
			continue
		}
		g := &r.w.s.Subgraphs[i]
		local := r.w.local(i, o.of)
		for _, set := range g.Requires {
			if set.Type != local || set.Field != field {
				continue
			}
			if r.graph < 0 || given == nil && suffice(known, mustSet(set.Set), o.of) {
				whole := &run{w: r.w, graph: -1, types: r.w.whole}
				return "@" + string(whole.object(nil, o, o.of, [][]syntax.Selection{mustSet(set.Set)}, nil, nil))
			}
			text, missing := pickSet(given, mustSet(set.Set), o.of)
			if missing != "" {
				r.w.fault("%s is asked for %s.%s without %s, which it requires", r.name(), local, field, missing)
			}
			return "@" + text
		}
	}
	return ""
}

// suffice reports whether the sets known have all that ss names.
func suffice(known [][]syntax.Selection, ss []syntax.Selection, of string) bool {
	for i := range ss {
		var below [][]syntax.Selection
		found := false
		for _, set := range known {
			if s := lookUp(set, ss[i].Name, of); s != nil {
				found = true
				below = append(below, s.Selections)
			}
		}
		if !found || !suffice(below, ss[i].Selections, of) {
			return false
		}
	}
	return true
}

// pickSet returns what the set ss selects of the JSON object v, and the first
// field that v has not.
func pickSet(v map[string]any, ss []syntax.Selection, of string) (text, missing string) {
	var b strings.Builder
	first := true
	var add func(ss []syntax.Selection)
	add = func(ss []syntax.Selection) {
		for i := range ss {
			s := &ss[i]
			if s.Kind == syntax.Inline {
				if s.Name == of || s.Name == v["__typename"] {
					add(s.Selections)
				}
				continue
			}
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(strconv.Quote(s.Name) + ":")
			got, ok := v[s.Name]
			if !ok && missing == "" {
				missing = s.Name
			}
			b.WriteString(pickValue(got, s.Selections, &missing))
		}
	}
	add(ss)
	return "{" + b.String() + "}", missing
}

func pickValue(v any, ss []syntax.Selection, missing *string) string {
	switch v := v.(type) {
	case []any:
		var out []string
		for _, v := range v {
			out = append(out, pickValue(v, ss, missing))
		}
		return "[" + strings.Join(out, ",") + "]"
	case map[string]any:
		of, _ := v["__typename"].(string)
		text, not := pickSet(v, ss, of)
		if not != "" && *missing == "" {
			*missing = not
		}
		return text
	default:
		text, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		return string(text)
	}
}

// entities returns the value of the field _entities.
func (r *run) entities(s *syntax.Selection) []byte {
	g := &r.w.s.Subgraphs[r.graph]
	var list []any
	for i := range s.Arguments {
		v, _ := r.literal(&s.Arguments[i].Value)
		list, _ = v.([]any)
	}
	dst := []byte("[")
	for i, v := range list {
		if i > 0 {
			dst = append(dst, ',')
		}
		given, _ := v.(map[string]any)
		of, _ := given["__typename"].(string)
		at := ""
		for _, k := range g.Keys {
			if k.Type == of && !k.SourceOnly && at == "" {
				at = owner(given, mustSet(k.Set))
			}
		}
		if at == "" {
			text, _ := json.Marshal(given)
			r.w.fault("%s is asked for an entity by %s, which has no key of it", r.name(), text)
			dst = append(dst, "null"...)
			continue
		}
		o := object{at[strings.LastIndexByte(at, '<')+1 : len(at)-1], at}
		local := r.w.local(r.graph, o.of)
		if of != local && !slices.ContainsFunc(g.EntityInterfaces, func(a supergraph.Abstract) bool { return a.Interface == of }) {
			r.w.fault("%s is asked for an entity of the type %s that is one of %s", r.name(), of, local)
		}
		dst = r.object(dst, o, local, [][]syntax.Selection{s.Selections}, nil, given)
	}
	return append(dst, ']')
}

// owner returns the place of the object whose key set given has whole, or "".
func owner(given map[string]any, set []syntax.Selection) string {
	at := ""
	var walk func(v map[string]any, ss []syntax.Selection, path []string) bool
	walk = func(v map[string]any, ss []syntax.Selection, path []string) bool {
		for i := range ss {
			s := &ss[i]
			below := slices.Concat(path, []string{s.Name})
			switch got := v[s.Name].(type) {
			case string:
				text := strings.TrimSuffix(got, "/"+s.Name)
				for j := len(path) - 1; j >= 0; j-- {
					text = text[:max(0, strings.LastIndex(text, "/"+path[j]+"<"))]
				}
				at = text
			case map[string]any:
				if !walk(got, s.Selections, below) {
					return false
				}
			case nil:
				return false
			default:
			}
		}
		return true
	}
	if !walk(given, set, nil) || !strings.HasSuffix(at, ">") {
		return ""
	}
	return at
}

// name names the graph of r in a message.
func (r *run) name() string {
	if r.graph < 0 {
		return "the graph"
	}
	return "the subgraph " + r.w.s.Subgraphs[r.graph].Name
}

// mustSet returns the selections of a field set, which the reader of the
// supergraph has checked.
func mustSet(set string) []syntax.Selection {
	d, err := syntax.ParseExecutable("{"+set+"}", 0)
	if err != nil {
		panic(err)
	}
	return d.Operations[0].Selections
}
