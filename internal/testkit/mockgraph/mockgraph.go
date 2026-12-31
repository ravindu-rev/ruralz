// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package mockgraph has GraphQL services for the tests of federation
// (docs/architecture/07-multi-protocol.md "GraphQL"). A [Service] answers from
// values in memory what a gateway asks of a subgraph, the entities that other
// subgraphs have included. [Library] are the three behind the supergraphs v1-three
// and v2-three of internal/graphql/supergraph/testdata.
//
// A service checks nothing of a request but that it has what is asked: whether a plan
// is right is for the tests of internal/graphql/planner.
package mockgraph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// TypeName is the field of an Object that has the name of its type.
const TypeName = "__typename"

// Object is an object of a service: the values of its fields by their names. A value
// is an Object, a list, which is a []any, a Field, an *Error, or what JSON has.
type Object map[string]any

// Field is the value of a field that depends on the request.
type Field func(Call) any

// Call is what a Field can depend on.
type Call struct {
	// Header are the header fields of the request.
	Header http.Header
	// Arguments are those of the field, as encoding/json has them.
	Arguments map[string]any
}

// Error is the value of a field that has failed: null, with an error beside the data.
type Error struct {
	Message string
	// Extensions are the extensions of the error; nil has none.
	Extensions map[string]any
}

// Service is one GraphQL service. It is safe for concurrent use as far as its Fields
// are.
type Service struct {
	// Query and Mutation are the objects that operations begin with.
	Query, Mutation Object
	// Entities find what the service has of the entity that a representation stands
	// for, by the name of its type; nil is an entity that the service does not know.
	Entities map[string]func(representation map[string]any) Object
	// Kinds are the object types of each interface and union.
	Kinds map[string][]string
}

// Answer returns the result, a JSON text, of a request with the fields header and the
// body, a JSON text too.
func (s *Service) Answer(header http.Header, body []byte) []byte {
	var request struct {
		Query     string
		Variables map[string]any
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&request); err != nil {
		return failed(err)
	}
	document, err := syntax.ParseExecutable(request.Query, 0)
	if err != nil {
		return failed(err)
	}
	x := &execution{service: s, document: document, header: header, variables: request.Variables}
	o := &document.Operations[0]
	x.defaults = o.Variables
	root := s.Query
	if o.Type == syntax.Mutation {
		root = s.Mutation
	}
	result := map[string]any{"data": x.object(root, [][]syntax.Selection{o.Selections}, nil)}
	if len(x.errors) > 0 {
		result["errors"] = x.errors
	}
	return text(result)
}

// failed returns the result of a request that has no operation for err.
func failed(err error) []byte {
	return text(map[string]any{"errors": []any{map[string]any{"message": err.Error()}}})
}

// text returns v as JSON. Whatever a service makes of its values has a form there.
func text(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("mockgraph: %v", err))
	}
	return b
}

// execution is one request on its way through a service.
type execution struct {
	service   *Service
	document  *syntax.Document
	header    http.Header
	variables map[string]any
	defaults  []syntax.VariableDefinition
	errors    []any
}

// object returns what the selection sets ask of o, which stands at a place of the
// data.
func (x *execution) object(o Object, sets [][]syntax.Selection, at []any) map[string]any {
	out := map[string]any{}
	keys, fields := x.collect(o, sets)
	for _, key := range keys {
		out[key] = x.field(o, fields[key], append(slices.Clone(at), key))
	}
	return out
}

// collect returns the fields that the sets select on o, by their response keys, and
// these in their order.
func (x *execution) collect(o Object, sets [][]syntax.Selection) (keys []string, fields map[string][]*syntax.Selection) {
	fields = map[string][]*syntax.Selection{}
	of, _ := o[TypeName].(string)
	var add func(ss []syntax.Selection)
	add = func(ss []syntax.Selection) {
		for i := range ss {
			s := &ss[i]
			on, under := s.Name, s.Selections
			if s.Kind == syntax.Spread {
				f := x.document.Fragment(s.Name)
				on, under = f.On, f.Selections
			}
			switch {
			case s.Kind == syntax.Field:
				key := s.ResponseKey()
				if fields[key] == nil {
					keys = append(keys, key)
				}
				fields[key] = append(fields[key], s)
			case on == "" || on == of || slices.Contains(x.service.Kinds[on], of):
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

// field returns the value of the field of o that the selections ask for.
func (x *execution) field(o Object, of []*syntax.Selection, at []any) any {
	name, arguments := of[0].Name, map[string]any{}
	for i := range of[0].Arguments {
		if v, ok := x.value(&of[0].Arguments[i].Value); ok {
			arguments[of[0].Arguments[i].Name] = v
		}
	}
	sets := make([][]syntax.Selection, len(of))
	for i, s := range of {
		sets[i] = s.Selections
	}
	v, known := o[name]
	switch {
	case name == "_entities" && x.service.Entities != nil:
		v = x.entities(arguments["representations"])
	case !known:
		v = &Error{Message: fmt.Sprintf("%v has no field %s", o[TypeName], name)}
	default:
	}
	if f, ok := v.(Field); ok {
		v = f(Call{Header: x.header, Arguments: arguments})
	}
	return x.complete(v, sets, at)
}

// entities returns what the service has of the entities in the list representations.
func (x *execution) entities(representations any) any {
	list, _ := representations.([]any)
	out := make([]any, len(list))
	for i, r := range list {
		r, _ := r.(map[string]any)
		name, _ := r[TypeName].(string)
		if find := x.service.Entities[name]; find != nil {
			if o := find(r); o != nil {
				out[i] = o
			}
		}
	}
	return out
}

// complete returns the value v of a field with these selection sets.
func (x *execution) complete(v any, sets [][]syntax.Selection, at []any) any {
	switch v := v.(type) {
	case Object:
		if v == nil {
			return nil
		}
		return x.object(v, sets, at)
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = x.complete(v[i], sets, append(slices.Clone(at), i))
		}
		return out
	case *Error:
		e := map[string]any{"message": v.Message, "path": at}
		if v.Extensions != nil {
			e["extensions"] = v.Extensions
		}
		x.errors = append(x.errors, e)
		return nil
	default:
		return v
	}
}

// value returns v as encoding/json has it, and false for a variable without a value.
func (x *execution) value(v *syntax.Value) (any, bool) {
	switch v.Kind {
	case syntax.NullValue:
		return nil, true
	case syntax.VariableValue:
		if value, ok := x.variables[v.Text]; ok {
			return value, true
		}
		for i := range x.defaults {
			if d := &x.defaults[i]; d.Name == v.Text && d.Default != nil {
				return x.value(d.Default)
			}
		}
		return nil, false
	case syntax.BooleanValue:
		return v.Text == "true", true
	case syntax.IntValue, syntax.FloatValue:
		f, _ := json.Number(v.Text).Float64()
		return f, true
	case syntax.ListValue:
		list := make([]any, len(v.List))
		for i := range v.List {
			list[i], _ = x.value(&v.List[i])
		}
		return list, true
	case syntax.ObjectValue:
		out := map[string]any{}
		for i := range v.Fields {
			if value, ok := x.value(&v.Fields[i].Value); ok {
				out[v.Fields[i].Name] = value
			}
		}
		return out, true
	default:
		return v.Text, true
	}
}
