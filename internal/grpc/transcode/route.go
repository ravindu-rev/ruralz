// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode

import (
	"errors"
	"fmt"
	"iter"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// The errors of a request that is no call, beside [ErrStreams]. A client reads
// them, so they say nothing of the descriptors.
var (
	// ErrNoPath is the error of a path that no rule within reach matches.
	ErrNoPath = errors.New("no method of the API has the path of the request")
	// ErrNoMethod is the error of a path that rules within reach match for other
	// HTTP methods only.
	ErrNoMethod = errors.New("no method of the API has the path of the request for its HTTP method")
	// ErrNotShared is the error of a method that some Upstream of the Route does not
	// have, or has as one that streams.
	ErrNotShared = errors.New("not every Upstream of the Route has the method as a unary one")
)

// ErrVaries is the error of [Forward.FindAll] for a path that no one rule stands for.
var ErrVaries = errors.New("the rule depends on the path of the request")

// Forward says which call a request of one Route makes: a Route that matches
// requests of an HTTP API and sends them to grpc Upstreams. It does not change
// after [NewForward] and is safe for concurrent use.
type Forward struct {
	t     *Transcoder
	table *httprule.Table
	// reached holds the rules within reach, or all of them.
	reached []*httprule.Binding
	// shared holds the methods with a rule within reach that every Upstream has as a
	// unary one.
	shared map[*descriptor.Method]struct{}
}

// NewForward returns the Forward of a Route with the criteria r whose Upstreams
// have the descriptors of ts, in their order and one or more. The rules are those of
// the first Upstream, as are the types of the messages, and the others say with it
// which methods there are. The Route may change the path of a request before the
// rules read it, and then r has no path criterion ([reach.New]).
//
// Rules that say no one method for a request are an [*httprule.Error] under
// [descriptor.CodeUnusable], as is a Route that reaches no unary method by a rule:
// no request could be served.
func NewForward(r *reach.Route, ts ...*Transcoder) (*Forward, error) {
	first := ts[0]
	reached, level := r.Bindings(first.bindings)
	f := &Forward{t: first.With(setsOf(ts)...), reached: reached, shared: map[*descriptor.Method]struct{}{}}
	var err error
	if level == reach.All {
		// Many Routes tell hosts apart and not paths. They share one table.
		f.reached = first.bindings
		f.table, err = first.whole()
	} else {
		f.table, err = httprule.NewTable(reached)
	}
	if err != nil {
		return nil, err
	}
	for i, b := range reached {
		m := b.Method()
		if i > 0 && reached[i-1].Method() == m {
			continue
		}
		if everywhere(m, ts, func(_ *Transcoder, o *descriptor.Method) bool { return o.Unary() }) {
			f.shared[m] = struct{}{}
		}
	}
	if len(f.shared) == 0 {
		return nil, unreached(first, reached)
	}
	return f, nil
}

// Transcoder returns the Transcoder of the messages of the Route: that of the first
// Upstream, with the types of them all for a google.protobuf.Any.
func (f *Forward) Transcoder() *Transcoder { return f.t }

// Find returns the rule of a request with an HTTP method and a normalized path. The
// error is [ErrNoPath], [ErrNoMethod], [ErrStreams] or [ErrNotShared] for one that is
// no call, and with the last two comes the rule as well, for who names its method. The
// rules of the methods that stream are looked at with the others, so a request that is
// one of theirs is not that of a rule behind it.
func (f *Forward) Find(method, path string) (*httprule.Binding, error) {
	b, answer := f.table.Find(method, path)
	switch answer {
	case httprule.NoPath:
		return nil, ErrNoPath
	case httprule.NoMethod:
		return nil, ErrNoMethod
	case httprule.Found:
	}
	return b, f.callable(b.Method())
}

// Rules yields the rules within reach whose method can be called, in the order of
// [httprule.CompileAll]. The requests of one may all have another rule, which goes before
// it: [Forward.Find] says which rule a request has.
func (f *Forward) Rules() iter.Seq[*httprule.Binding] {
	return func(yield func(*httprule.Binding) bool) {
		for _, b := range f.reached {
			if f.callable(b.Method()) == nil && !yield(b) {
				return
			}
		}
	}
}

// callable returns why no request is a call of m, or nil.
func (f *Forward) callable(m *descriptor.Method) error {
	if !m.Unary() {
		return ErrStreams
	}
	if _, ok := f.shared[m]; !ok {
		return ErrNotShared
	}
	return nil
}

// FindAll returns the rule of the requests with an HTTP method that the criterion p
// lets through, an exact path or a template, whatever text stands for the parameters of
// the template, its colons escaped. Only a value that another rule spells out leads a
// request to that one.
//
// The error is [ErrVaries] when the value of a parameter says which rule a request
// has, if any, and for a criterion that is neither or not valid. Any other error is that
// of [Forward.Find] for every one of the requests.
func (f *Forward) FindAll(method string, p *routematch.PathCriteria) (*httprule.Binding, error) {
	switch *p {
	case routematch.PathCriteria{Exact: p.Exact}:
		path, err := routematch.NormalizePath(p.Exact)
		if err != nil || p.Exact == "" {
			return nil, ErrVaries
		}
		return f.Find(method, path)
	case routematch.PathCriteria{Template: p.Template}:
	default:
		return nil, ErrVaries
	}
	t, err := routematch.ParseTemplate(p.Template)
	if err != nil {
		return nil, ErrVaries
	}
	b, err := f.Find(method, stand(&t, nil))
	if err == nil || t.Params() == 0 {
		return b, err
	}
	for other := range f.Rules() {
		// Of all paths of the template this one leads to other first.
		if found, _ := f.table.Find(method, stand(&t, other.Template().Segments())); found == other {
			return nil, ErrVaries
		}
	}
	return b, err
}

// stand returns a path of t. In the place of a parameter it has the literal that a rule
// with the segments rule wants there, or an asterisk, which only a wildcard matches: no
// literal of a rule holds one.
func stand(t *routematch.Template, rule []httprule.Segment) string {
	var b strings.Builder
	for i, s := range t.Segments {
		b.WriteByte('/')
		switch {
		case s.Param == "":
			b.WriteString(s.Literal)
		case i < len(rule) && rule[i].Kind == httprule.Literal:
			b.WriteString(rule[i].Text)
		default:
			b.WriteByte('*')
		}
	}
	if t.TrailingSlash || len(t.Segments) == 0 {
		b.WriteByte('/')
	}
	return b.String()
}

// unreached returns the error of a Route with HTTP criteria that reaches the
// bindings of t in reached, none of which is of a method that can be called.
func unreached(t *Transcoder, reached []*httprule.Binding) error {
	switch {
	case len(t.bindings) == 0:
		return unserved("", "annotate a unary method with option (google.api.http)", "the descriptors have no google.api.http rule")
	case len(reached) == 0:
		b := t.bindings[0]
		return unserved("", fmt.Sprintf("match the requests of a rule, such as %s %s of method %s", kind(b), b.Template(), descriptor.Quote(b.Method().FullName())),
			"no google.api.http rule of the descriptors takes a request that the Route matches")
	}
	m := reached[0].Method()
	for _, b := range reached {
		if b.Method().Unary() {
			return unserved(b.Method().FullName(), "", "the google.api.http rules that take the requests of the Route are those of methods that not every Upstream has as a unary one, such as %s",
				descriptor.Quote(b.Method().FullName()))
		}
	}
	return unserved(m.FullName(), "", "the google.api.http rules that take the requests of the Route are those of methods that stream, such as %s", descriptor.Quote(m.FullName()))
}

// kind returns the HTTP method of a rule as a reader knows it.
func kind(b *httprule.Binding) string {
	if m := b.HTTPMethod(); m != httprule.AnyMethod {
		return m
	}
	return "any HTTP method on"
}

// Reverse says which request a call of one Route makes: a Route with match.grpc that
// sends the calls to http Upstreams. It does not change after [NewReverse] and is
// safe for concurrent use.
type Reverse struct {
	ts []*Transcoder
	// methods holds the methods that every Upstream can be asked for, by their
	// paths, each as the set of each Upstream has it.
	methods map[string][]*descriptor.Method
}

// NewReverse returns the Reverse of a Route with the criteria r whose Upstreams have
// the descriptors of ts, in their order and one or more. Each Upstream gets the
// requests that its own rules say, and a call can be sent when every one of them has
// its method as a unary one with a rule that says a request.
//
// The error is that of [NewForward] for rules within reach that are equal, and for a
// Route of which no call can be sent.
func NewReverse(r *reach.Route, ts ...*Transcoder) (*Reverse, error) {
	sets := setsOf(ts)
	v := &Reverse{ts: make([]*Transcoder, len(ts)), methods: map[string][]*descriptor.Method{}}
	for i, t := range ts {
		v.ts[i] = t.With(sets...)
		if err := t.distinct(r); err != nil {
			return nil, err
		}
	}
	reached, _ := r.Methods(ts[0].set)
	for _, m := range reached {
		if everywhere(m, ts, func(t *Transcoder, o *descriptor.Method) bool { return t.CheckSend(o) == nil }) {
			all := make([]*descriptor.Method, len(ts))
			for i, t := range ts {
				all[i] = t.set.MethodAt(m.Path())
			}
			v.methods[m.Path()] = all
		}
	}
	if len(v.methods) == 0 {
		return nil, unsent(ts[0], reached)
	}
	return v, nil
}

// Sends reports whether the call with a path, "/<service>/<method>", can be sent.
func (v *Reverse) Sends(path string) bool { return v.methods[path] != nil }

// Upstream returns how the calls with a path that [Reverse.Sends] knows go to the
// Upstream with number i: the Transcoder of its messages, and the method as its
// descriptors have it.
func (v *Reverse) Upstream(i int, path string) (*Transcoder, *descriptor.Method) {
	return v.ts[i], v.methods[path][i]
}

// distinct returns the error of two equal rules among those of the methods that r
// reaches: an HTTP API could not tell their calls apart.
func (t *Transcoder) distinct(r *reach.Route) error {
	methods, level := r.Methods(t.set)
	if level == reach.All {
		_, err := t.whole()
		return err
	}
	reached := make(map[*descriptor.Method]bool, len(methods))
	for _, m := range methods {
		reached[m] = true
	}
	var bindings []*httprule.Binding
	for _, b := range t.bindings {
		if reached[b.Method()] {
			bindings = append(bindings, b)
		}
	}
	_, err := httprule.NewTable(bindings)
	return err
}

// unsent returns the error of a Route with match.grpc that reaches the methods of t
// in reached, none of which can be sent.
func unsent(t *Transcoder, reached []*descriptor.Method) error {
	if len(reached) == 0 {
		return unserved("", "", "the descriptors have no method that the Route matches")
	}
	m := reached[0]
	why := "which not every Upstream has with a rule to be sent by"
	switch err := t.CheckSend(m); {
	case errors.Is(err, ErrStreams):
		why = "which streams"
	case errors.Is(err, ErrNoRule):
		why = "which has no google.api.http rule that says a whole path"
	}
	return unserved(m.FullName(), "", "no method that the Route matches has an HTTP request, such as %s, %s", descriptor.Quote(m.FullName()), why)
}

// unserved returns the error of a Route that the descriptors serve nothing of.
func unserved(method, hint, format string, args ...any) error {
	return errcode.Wrap(descriptor.CodeUnusable, &httprule.Error{Method: method, Msg: fmt.Sprintf(format, args...), Hint: hint})
}

// everywhere reports whether the set of each of ts has the method m, and ok is true
// for it.
func everywhere(m *descriptor.Method, ts []*Transcoder, ok func(*Transcoder, *descriptor.Method) bool) bool {
	for _, t := range ts {
		if o := t.set.MethodAt(m.Path()); o == nil || !ok(t, o) {
			return false
		}
	}
	return true
}

// setsOf returns the descriptor sets of ts.
func setsOf(ts []*Transcoder) []*descriptor.Set {
	sets := make([]*descriptor.Set, len(ts))
	for i, t := range ts {
		sets[i] = t.set
	}
	return sets
}
