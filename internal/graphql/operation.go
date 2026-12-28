// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"net/url"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// MaxTokens is how many tokens the document of a request may hold, comments
// and commas aside (target)
// (docs/architecture/07-multi-protocol.md "Reading a document").
const MaxTokens = 15_000

// Operation is the one operation a request runs.
type Operation struct {
	// Document is what the request's text says, and Definition the operation
	// of it that runs.
	Document   *syntax.Document
	Definition *syntax.Operation
	// Fragments are the fragments the operation uses, in the order of their
	// first use, each before those that it alone uses.
	Fragments []*syntax.Fragment
	// Size is what the limits of an operation count.
	Size Size

	sizer      *sizer
	text       string
	variables  []byte
	extensions []byte
}

// Operation reads the document of the request and returns the operation it
// runs: the one operationName names, or the only one. Its error is an *Error
// for a document that is not GraphQL, that has no such operation, or whose
// operation spreads a fragment that is missing or spreads itself, and for a
// mutation in a GET, which changes nothing.
func (r *Request) Operation() (*Operation, error) {
	if r.Query == "" {
		return nil, refuse(messageNoDocument)
	}
	d, err := syntax.ParseExecutable(r.Query, MaxTokens)
	if err != nil {
		return nil, syntaxError(r.Query, err)
	}
	def, err := selectOperation(d, r.OperationName)
	if err != nil {
		return nil, err
	}
	if r.get && def.Type == syntax.Mutation {
		return nil, refusal(r.Query, def.Offset, messageGetMutation)
	}
	o, err := newOperation(newSizer(d), def)
	if err != nil {
		return nil, err
	}
	o.variables, o.extensions = r.Variables, r.Extensions
	return o, nil
}

// selectOperation returns the operation of d called name, or the only one
// for an empty name. Its error is an *Error.
func selectOperation(d *syntax.Document, name string) (*syntax.Operation, error) {
	if len(d.Operations) == 0 {
		return nil, refuse("the document has no operation")
	}
	if name == "" {
		if len(d.Operations) > 1 {
			return nil, refuse(messageUnnamed)
		}
		return &d.Operations[0], nil
	}
	for i := range d.Operations {
		if d.Operations[i].Name == name {
			return &d.Operations[i], nil
		}
	}
	return nil, refuse("the document has no operation of the name that operationName gives")
}

const (
	// messageUnnamed refuses a request that leaves open which operation runs.
	messageUnnamed = "the document has several operations, and operationName names none of them"
	// messageGetMutation refuses to change something for a request whose
	// method says that it does not.
	messageGetMutation = "a GET runs no mutation"
)

// newOperation returns the operation def of the document z measures, with
// the fragments it uses, its size and its canonical text. Its error is an
// *Error.
func newOperation(z *sizer, def *syntax.Operation) (*Operation, error) {
	size, err := z.selections(def.Selections)
	if err != nil {
		return nil, err
	}
	o := &Operation{Document: z.document, Definition: def, Size: size, sizer: z}
	o.use(def.Selections, map[string]bool{})
	o.text = string(syntax.AppendOperation(nil, def, o.Fragments))
	return o, nil
}

// use adds the fragments that ss spreads to those the operation uses, unless
// they are among them, which seen says.
func (o *Operation) use(ss []syntax.Selection, seen map[string]bool) {
	for i := range ss {
		s := &ss[i]
		if s.Kind != syntax.Spread {
			o.use(s.Selections, seen)
			continue
		}
		if seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		f := o.Fragment(s.Name)
		o.Fragments = append(o.Fragments, f)
		o.use(f.Selections, seen)
	}
}

// Fragment returns the fragment of the document called name, or nil.
func (o *Operation) Fragment(name string) *syntax.Fragment {
	if f := o.sizer.fragments[name]; f != nil {
		return f.fragment
	}
	return nil
}

// Type returns what the operation does.
func (o *Operation) Type() syntax.OperationType { return o.Definition.Type }

// Name returns the operation's name, empty for an anonymous one.
func (o *Operation) Name() string { return o.Definition.Name }

// Text returns the canonical text of the operation: the operation and the
// fragments it uses, as syntax.AppendOperation writes them. It is what
// Policies read and what goes to the Upstream.
func (o *Operation) Text() string { return o.text }

// Variables returns the JSON object of the request's variables as the client
// sent it, or nil.
func (o *Operation) Variables() []byte { return o.variables }

// AppendBody appends the normalized request, the JSON object that Policies
// read as the request's body and that a POST to the Upstream carries: query
// with the canonical text, operationName for an operation that has a name,
// variables and extensions if the client sent any. extensions holds no
// persistedQuery, which speaks of the text the client sent, and members a
// GraphQL request does not have are gone. The result is at most twice as long
// as the body the client sent, and 64 bytes.
func (o *Operation) AppendBody(dst []byte) []byte {
	dst = append(dst, `{"query":`...)
	dst = appendJSON(dst, o.text)
	if o.Definition.Name != "" {
		dst = append(dst, `,"operationName":`...)
		dst = appendJSON(dst, o.Definition.Name)
	}
	if o.variables != nil {
		dst = append(dst, `,"variables":`...)
		dst = appendCompact(dst, o.variables)
	}
	if e := appendExtensions(nil, o.extensions); e != nil {
		dst = append(dst, `,"extensions":`...)
		dst = append(dst, e...)
	}
	return append(dst, '}')
}

// AppendQuery appends the normalized request as the query string of a GET,
// the parameters in the order AppendBody has the members. The result is at
// most six times as long as the query string the client sent, and 64 bytes.
func (o *Operation) AppendQuery(dst []byte) []byte {
	dst = append(dst, memberQuery+"="...)
	dst = append(dst, url.QueryEscape(o.text)...)
	param := func(name, value string) {
		dst = append(dst, '&')
		dst = append(dst, name...)
		dst = append(dst, '=')
		dst = append(dst, url.QueryEscape(value)...)
	}
	if o.Definition.Name != "" {
		param(memberOperationName, o.Definition.Name)
	}
	if o.variables != nil {
		param(memberVariables, string(appendCompact(nil, o.variables)))
	}
	if e := appendExtensions(nil, o.extensions); e != nil {
		param(memberExtensions, string(e))
	}
	return dst
}

// appendJSON appends s as a JSON string; s is valid UTF-8, as every text of
// a request is once it was read.
func appendJSON(dst []byte, s string) []byte {
	out, err := jsonval.AppendString(dst, s)
	if err != nil {
		return append(dst, `""`...)
	}
	return out
}

// appendCompact appends the JSON text raw, which was read before, without
// its spaces.
func appendCompact(dst, raw []byte) []byte {
	var c jsonval.Compactor
	out, err := c.Append(dst, raw)
	if err != nil {
		return append(dst, "null"...)
	}
	return out
}

// appendExtensions appends the JSON object raw, which was read before,
// without its member persistedQuery, or returns nil when it has no other.
func appendExtensions(dst, raw []byte) []byte {
	if raw == nil {
		return nil
	}
	s := jsonval.NewScanner(raw, jsonval.ScanOptions{})
	if _, err := s.Next(); err != nil {
		return nil
	}
	some := false
	dst = append(dst, '{')
	for {
		name, err := s.Next()
		if err != nil {
			return nil
		}
		if name.Kind == jsonval.KindObjectEnd {
			break
		}
		text := s.Text(name)
		v, err := s.Next()
		if err != nil || skipValue(s, v) != nil {
			return nil
		}
		if text == memberPersisted {
			continue
		}
		if some {
			dst = append(dst, ',')
		}
		some = true
		dst = appendJSON(dst, text)
		dst = append(dst, ':')
		dst = appendCompact(dst, raw[v.Offset:s.Offset()])
	}
	if !some {
		return nil
	}
	return append(dst, '}')
}
