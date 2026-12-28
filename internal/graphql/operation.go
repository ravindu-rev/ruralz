// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"strings"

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

	// request is what the operation was read from, which has the memory of both.
	request    *Request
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
//
// The Operation takes its memory from that of the Request, whose error is returned
// as it is, and Request.Free gives it back.
func (r *Request) Operation() (_ *Operation, err error) {
	if r.Query == "" {
		return nil, refuse(messageNoDocument)
	}
	held := r.mem.held
	defer func() {
		if err != nil {
			r.mem.backTo(held)
		}
	}()
	d, _, err := syntax.ParseWithin(r.Query, MaxTokens, &r.mem)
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
	z, err := newSizerWithin(d, &r.mem)
	if err != nil {
		return nil, err
	}
	o, err := newOperation(z, def)
	if err != nil {
		return nil, err
	}
	o.request, o.variables, o.extensions = r, r.Variables, r.Extensions
	return o, nil
}

// Free gives back what is reserved for the Operation of a Request and for that, as
// Request.Free does.
func (o *Operation) Free() { o.request.Free() }

// Detach has the Operation and its Request forget the variables and the extensions,
// which are parts of the body that they were read from, before somebody lets go of
// that. The normalized request, which Body and QueryString write, is without them from
// then on.
func (o *Operation) Detach() {
	o.variables, o.extensions = nil, nil
	o.request.Variables, o.request.Extensions = nil, nil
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
	// messageSubscription refuses an operation that has a result for each
	// event.
	messageSubscription = "the operation is a subscription, which takes a WebSocket session or a request that accepts text/event-stream"
)

// newOperation returns the operation def of the document z measures, with
// the fragments it uses, its size and its canonical text, with memory from that of
// z. Its error is an *Error, or that of the memory.
func newOperation(z *sizer, def *syntax.Operation) (*Operation, error) {
	size, err := z.selections(def.Selections)
	if err != nil {
		return nil, err
	}
	o := &Operation{Document: z.document, Definition: def, Size: size, sizer: z}
	if n := len(z.fragments); n > 0 {
		list, seen := jsonval.AllocSize(int64(n)*8, true), jsonval.AllocSize(int64(n), false)
		if err := z.mem.Reserve(list + seen); err != nil {
			return nil, err
		}
		o.Fragments = make([]*syntax.Fragment, 0, n)
		o.use(def.Selections, make([]bool, n))
		z.mem.Release(seen)
	}
	n := syntax.OperationLen(def, o.Fragments)
	text, written := jsonval.StringSize(int64(n)), jsonval.AllocSize(int64(n), false)
	if err := z.mem.Reserve(text + written); err != nil {
		return nil, err
	}
	o.text = string(syntax.AppendOperation(make([]byte, 0, n), def, o.Fragments))
	z.mem.Release(written)
	return o, nil
}

// use adds the fragments that ss spreads to those the operation uses, unless
// they are among them, which seen says of each in the order of the document.
func (o *Operation) use(ss []syntax.Selection, seen []bool) {
	for i := range ss {
		s := &ss[i]
		if s.Kind != syntax.Spread {
			o.use(s.Selections, seen)
			continue
		}
		at := o.sizer.index[s.Name]
		if seen[at] {
			continue
		}
		seen[at] = true
		f := &o.Document.Fragments[at]
		o.Fragments = append(o.Fragments, f)
		o.use(f.Selections, seen)
	}
}

// Fragment returns the fragment of the document called name, or nil.
func (o *Operation) Fragment(name string) *syntax.Fragment {
	f, _ := o.sizer.fragment(name)
	return f
}

// Type returns what the operation does.
func (o *Operation) Type() syntax.OperationType { return o.Definition.Type }

// Name returns the operation's name, empty for an anonymous one.
func (o *Operation) Name() string { return o.Definition.Name }

// CheckSingle refuses a subscription, for a Route that answers each request
// with one result. Its error is an *Error.
func (o *Operation) CheckSingle() error {
	if o.Type() == syntax.Subscription {
		return refusal(o.Document.Source, o.Definition.Offset, messageSubscription)
	}
	return nil
}

// Text returns the canonical text of the operation: the operation and the
// fragments it uses, as syntax.AppendOperation writes them. It is what
// Policies read and what goes to the Upstream.
func (o *Operation) Text() string { return o.text }

// Variables returns the JSON object of the request's variables as the client
// sent it, or nil.
func (o *Operation) Variables() []byte { return o.variables }

// Body returns the normalized request, the JSON object that Policies read as the
// request's body and that a POST to the Upstream carries: query with the canonical
// text, operationName for an operation that has a name, variables and extensions
// if the client sent any. extensions holds no persistedQuery, which speaks of the
// text the client sent, and members a GraphQL request does not have are gone. The
// result is at most twice as long as the body the client sent, and 64 bytes.
//
// Its memory is reserved in m first, whose error is returned as it is; a nil m
// reserves nothing. What stays reserved is held, which goes on with the body to
// whoever gives both back.
func (o *Operation) Body(m Memory) (body []byte, held int64, err error) {
	most := len(`{"query":"","operationName":"","variables":,"extensions":}`) +
		jsonval.EscapedLen(o.text) + len(o.Definition.Name) + len(o.variables) + len(o.extensions)
	var t jsonval.Buffer
	t.Reset(m, 0)
	defer t.Drop()
	t.Extend(most, func(dst []byte) ([]byte, error) { return o.appendBody(dst), nil })
	return t.Take()
}

// appendBody appends the normalized request.
func (o *Operation) appendBody(dst []byte) []byte {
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
	if o.extensions != nil {
		before := len(dst)
		dst = append(dst, `,"extensions":`...)
		if with := appendExtensions(dst, o.extensions); len(with) > len(dst) {
			dst = with
		} else {
			dst = dst[:before]
		}
	}
	return append(dst, '}')
}

// QueryString returns the normalized request as the query string of a GET, the
// parameters in the order Body has the members, and after them those in beside,
// unless that is empty. But for these, the result is at most six times as long as
// the query string the client sent, and 64 bytes. Its memory is reserved as that of
// Body is.
func (o *Operation) QueryString(beside string, m Memory) (query string, held int64, err error) {
	// The JSON texts lose their spaces before they are escaped.
	var texts jsonval.Buffer
	texts.Reset(m, 0)
	defer texts.Drop()
	variables := 0
	texts.Extend(len(o.variables)+len(o.extensions), func(dst []byte) ([]byte, error) {
		if o.variables != nil {
			dst = appendCompact(dst, o.variables)
			variables = len(dst)
		}
		if o.extensions != nil {
			dst = appendExtensions(dst, o.extensions)
		}
		return dst, nil
	})
	if err := texts.Err(); err != nil {
		return "", 0, err
	}
	write := func(w *queryWriter) {
		w.add(memberQuery + "=")
		escapeTo(w, o.text)
		if o.Definition.Name != "" {
			w.add("&" + memberOperationName + "=")
			w.add(o.Definition.Name)
		}
		if text := texts.Bytes()[:variables]; len(text) > 0 {
			w.add("&" + memberVariables + "=")
			escapeTo(w, text)
		}
		if text := texts.Bytes()[variables:]; len(text) > 0 {
			w.add("&" + memberExtensions + "=")
			escapeTo(w, text)
		}
		if beside != "" {
			w.add("&")
			w.add(beside)
		}
	}
	var w queryWriter
	write(&w)
	if held = jsonval.StringSize(int64(w.size)); m != nil {
		if err := m.Reserve(held); err != nil {
			return "", 0, err
		}
	}
	w.text = new(strings.Builder)
	w.text.Grow(w.size)
	write(&w)
	return w.text.String(), held, nil
}

// queryWriter writes a query string to text, and counts its bytes in size as long as
// there is none.
type queryWriter struct {
	text *strings.Builder
	size int
}

// add writes s as it is.
func (w *queryWriter) add(s string) {
	if w.text == nil {
		w.size += len(s)
		return
	}
	w.text.WriteString(s)
}

// escapeTo writes s as url.QueryEscape does.
func escapeTo[T ~string | ~[]byte](w *queryWriter, s T) {
	const hex = "0123456789ABCDEF"
	for i := range len(s) {
		c := s[i]
		plain := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~'
		if c == ' ' {
			c, plain = '+', true
		}
		switch {
		case w.text == nil && plain:
			w.size++
		case w.text == nil:
			w.size += len("%00")
		case plain:
			w.text.WriteByte(c)
		default:
			w.text.WriteByte('%')
			w.text.WriteByte(hex[c>>4])
			w.text.WriteByte(hex[c&0xF])
		}
	}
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

// readBefore are the options with which a JSON text is read again, whose member names
// were seen to differ the first time. A Scanner that need not compare them keeps
// none of them in mind.
func readBefore() jsonval.ScanOptions { return jsonval.ScanOptions{AllowDuplicateNames: true} }

// appendCompact appends the JSON text raw, which was read before, without
// its spaces.
func appendCompact(dst, raw []byte) []byte {
	c := jsonval.Compactor{Options: readBefore()}
	out, err := c.Append(dst, raw)
	if err != nil {
		return append(dst, "null"...)
	}
	return out
}

// appendExtensions appends the JSON object raw, which was read before,
// without its member persistedQuery, or nothing when it has no other.
func appendExtensions(dst, raw []byte) []byte {
	before := len(dst)
	s := jsonval.NewScanner(raw, readBefore())
	if _, err := s.Next(); err != nil {
		return dst
	}
	dst = append(dst, '{')
	members := len(dst)
	for {
		name, err := s.Next()
		if err != nil {
			return dst[:before]
		}
		if name.Kind == jsonval.KindObjectEnd {
			break
		}
		v, err := s.Next()
		if err != nil || skipValue(s, v) != nil {
			return dst[:before]
		}
		if jsonval.TextIs(raw[name.Offset+1:name.End-1], memberPersisted) {
			continue
		}
		if len(dst) > members {
			dst = append(dst, ',')
		}
		// A name is a JSON text itself.
		dst = appendCompact(dst, raw[name.Offset:name.End])
		dst = append(dst, ':')
		dst = appendCompact(dst, raw[v.Offset:s.Offset()])
	}
	if len(dst) == members {
		return dst[:before]
	}
	return append(dst, '}')
}
