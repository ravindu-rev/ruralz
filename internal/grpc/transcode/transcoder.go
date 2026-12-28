// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// Transcoder converts between HTTP messages and those of unary gRPC calls by
// the google.api.http rules of one descriptor set. It keeps nothing of a call,
// does not change after [New] and is safe for concurrent use, so all Routes and
// Upstreams with one set, which its digest names, share one. Beside the set it
// takes at most 1 KiB for each rule and 160 bytes for each path segment and
// field name of the rules, of which [httprule.CompileAll] limits the number.
type Transcoder struct {
	set      *descriptor.Set
	codec    *message.Codec
	bindings []*httprule.Binding
	// whole returns the table of all bindings, which the first Route that reaches
	// every one of them makes for all such Routes.
	whole    func() (*httprule.Table, error)
	methods  map[*descriptor.Method]*rules
	statuses *statuses
}

// New returns the Transcoder of set. A google.api.http rule that breaks the
// specification is an [*httprule.Error] under [descriptor.CodeUnusable] that
// names its method. The end of ctx is an error too.
func New(ctx context.Context, set *descriptor.Set) (*Transcoder, error) {
	bindings, err := httprule.CompileAll(ctx, set)
	if err != nil {
		return nil, err
	}
	statuses, err := newStatuses(ctx, set)
	if err != nil {
		return nil, err
	}
	t := &Transcoder{
		set: set, codec: message.NewCodec(set), bindings: bindings, methods: map[*descriptor.Method]*rules{}, statuses: statuses,
		whole: sync.OnceValues(func() (*httprule.Table, error) { return httprule.NewTable(bindings) }),
	}
	for rest := bindings; len(rest) > 0; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// The bindings of a method follow one another.
		m := rest[0].Method()
		n := 1
		for n < len(rest) && rest[n].Method() == m {
			n++
		}
		if m.Unary() {
			if t.methods[m], err = newRules(rest[:n:n]); err != nil {
				return nil, err
			}
		}
		rest = rest[n:]
	}
	return t, nil
}

// With returns a Transcoder with the rules and the types of t that knows the types
// which a google.protobuf.Any holds from others as well: for a Route to several
// Upstreams, each with a set of its own, any of which may give the reply. Of a type
// that several sets declare, the first one counts, that of t before the others. The
// two share all but a few pointers.
func (t *Transcoder) With(others ...*descriptor.Set) *Transcoder {
	sets := []*descriptor.Set{t.set}
	for _, set := range others {
		if !slices.Contains(sets, set) {
			sets = append(sets, set)
		}
	}
	if len(sets) == 1 {
		return t
	}
	with := *t
	with.codec, with.statuses = message.NewCodec(sets...), t.statuses.of(sets)
	return &with
}

// Bindings returns the rules of every method of the set, those of methods that
// stream included, in the order of the set. The caller does not change them.
func (t *Transcoder) Bindings() []*httprule.Binding { return t.bindings }

// Codec returns the codec of the messages of the set, for calls whose messages
// are JSON and for the form that a message has for Policies.
func (t *Transcoder) Codec() *message.Codec { return t.codec }

// CheckSend returns nil when [Transcoder.WriteRequest] can make a request from
// a message of m, and else [ErrStreams] or [ErrNoRule]. A rule whose path holds
// a wildcard outside a variable says no path to send to.
func (t *Transcoder) CheckSend(m *descriptor.Method) error {
	_, err := t.sender(m)
	return err
}

// sender returns the rules of m, of which one or more can be sent by.
func (t *Transcoder) sender(m *descriptor.Method) (*rules, error) {
	r := t.methods[m]
	switch {
	case !m.Unary():
		return nil, ErrStreams
	case r == nil || len(r.sends) == 0:
		return nil, ErrNoRule
	default:
		return r, nil
	}
}

// shape returns the shape of the requests of b.
func (t *Transcoder) shape(b *httprule.Binding) (*message.Shape, error) {
	r := t.methods[b.Method()]
	switch {
	case !b.Method().Unary():
		return nil, ErrStreams
	case r == nil || b.Index() >= len(r.bindings) || r.bindings[b.Index()] != b:
		return nil, ErrNoRule
	default:
		return r.shapes[b.Index()], nil
	}
}

// maxSends is how many rules of one method a message can be sent by at the
// most, the first ones that say a whole path.
const maxSends = 256

// rules are the rules of a unary method.
type rules struct {
	bindings []*httprule.Binding
	// shapes are the shapes of their requests.
	shapes []*message.Shape
	// sends are the indexes of the rules that say the whole path of a request.
	sends []int
	// Of a method with several of them, paths binds each field that their paths
	// hold once, and fields has for each of sends the index in paths of each
	// variable.
	paths  *message.Shape
	fields [][]int
}

// newRules returns the rules of the method that has bindings.
func newRules(bindings []*httprule.Binding) (*rules, error) {
	r := &rules{bindings: bindings, shapes: make([]*message.Shape, len(bindings))}
	m := bindings[0].Method()
	var fields [][]*descriptor.Field
	index := map[string]int{}
	for i, b := range bindings {
		variables := b.Template().Variables()
		paths := make([][]*descriptor.Field, len(variables))
		for v := range variables {
			paths[v] = b.Fields(v)
		}
		var err error
		if r.shapes[i], err = message.NewShape(m.Input(), paths, b.Body() == httprule.BodyAll, b.BodyField()); err != nil {
			return nil, unusable(m, err)
		}
		if len(r.sends) == maxSends || !b.Template().Expandable() {
			continue
		}
		at := make([]int, len(variables))
		for v := range variables {
			name := strings.Join(variables[v].Path(), ".")
			n, known := index[name]
			if !known {
				n = len(fields)
				index[name] = n
				fields = append(fields, paths[v])
			}
			at[v] = n
		}
		r.sends, r.fields = append(r.sends, i), append(r.fields, at)
	}
	if len(r.sends) < 2 {
		r.fields = nil
		return r, nil
	}
	r.sends, r.fields = slices.Clip(r.sends), slices.Clip(r.fields)
	var err error
	if r.paths, err = message.NewShape(m.Input(), fields, false, nil); err != nil {
		return nil, unusable(m, err)
	}
	return r, nil
}

// unusable returns the error of a rule that says no request.
func unusable(m *descriptor.Method, err error) error {
	return errcode.Wrap(descriptor.CodeUnusable, &httprule.Error{
		Method: m.FullName(),
		Msg:    "the google.api.http rule of method " + descriptor.Quote(m.FullName()) + " says no request: " + err.Error(),
	})
}

// jsonType is the media type of the JSON that a Transcoder writes.
const jsonType = "application/json"
