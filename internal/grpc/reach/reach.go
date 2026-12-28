// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reach

import (
	"iter"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// Level says how many of the requests of a method the criteria of a Route let
// through. The weaker of two levels is the smaller one.
type Level uint8

// The levels.
const (
	// None is the proof that they let none through.
	None Level = iota
	// Some is the answer where they let some through and not every one, and where
	// nothing is proved.
	Some
	// All is the proof that they let every one through.
	All
)

// String returns "none", "some" or "all".
func (l Level) String() string {
	switch l {
	case None:
		return "none"
	case Some:
		return "some"
	case All:
		return "all"
	default:
		return "unknown"
	}
}

// Route is what the match criteria of a Route say about the path and the HTTP
// method of its requests. It does not change after [New] and is safe for
// concurrent use.
type Route struct {
	methods []string
	// patterns and regex are the criteria that a path has to fit, every one.
	patterns []pattern
	regex    *automaton
	// vague says that there is a criterion too that proves nothing.
	vague bool
}

// New reads the path, methods and grpc criteria of c. The others, such as the
// hosts, the headers and match.when, say nothing about a method: a [Level] is
// about the requests that they let through. A path or grpc criterion that is not
// valid, which validation reports by itself, proves nothing.
//
// Where a Policy of the Route changes the path before the transcoder reads it,
// the path that the client sent proves nothing, and the caller leaves the path
// criterion out.
func New(c *routematch.Criteria) *Route {
	r := &Route{methods: slices.Clone(c.Methods)}
	if p := c.Path; p != nil {
		// A path criterion has exactly one form.
		switch *p {
		case routematch.PathCriteria{Exact: p.Exact}:
			r.add(ofPath(p.Exact, false))
		case routematch.PathCriteria{Prefix: p.Prefix}:
			r.add(ofPath(p.Prefix, true))
		case routematch.PathCriteria{Template: p.Template}:
			r.add(ofTemplate(p.Template))
		case routematch.PathCriteria{Regex: p.Regex}:
			r.regex = newAutomaton(p.Regex)
			r.vague = r.regex == nil
		default:
			r.vague = true
		}
	}
	if g := c.GRPC; g != nil {
		// It is the path of a method, or the paths under that of a service.
		switch {
		case g.Service == "":
			r.vague = true
		case g.Method == "":
			r.add(ofPath("/"+g.Service+"/", true))
		default:
			r.add(ofPath("/"+g.Service+"/"+g.Method, false))
		}
	}
	return r
}

// add adds the pattern of a criterion, which is not valid when there is an
// error.
func (r *Route) add(p pattern, err error) {
	if err != nil {
		r.vague = true
		return
	}
	r.patterns = append(r.patterns, p)
}

// Binding says how many of the requests that an HTTP rule describes the
// criteria let through. A rule for GET describes the HEAD requests that it
// answers as well ([httprule.Table]), so criteria that let through HEAD and not GET
// let through some.
//
// A path.regex is exact for a template that matches one path only. For one with
// a wildcard it proves None where no path fits both, unless an assertion inside
// the expression, such as \b, is what keeps every path away, and it never proves
// All. An expression with very many states, such as one that repeats a part
// thousands of times, proves nothing.
//
// Another rule may go before this one on some of its paths, or on every one: the
// level does not say that a request comes to this rule.
func (r *Route) Binding(b *httprule.Binding) Level {
	return r.binding(b, r.regex.walk())
}

// binding is [Route.Binding] with the walk of the caller.
func (r *Route) binding(b *httprule.Binding, w *walk) Level {
	level := All
	if len(r.methods) > 0 {
		switch method := b.HTTPMethod(); {
		case method == httprule.AnyMethod:
			level = Some
		case slices.Contains(r.methods, method):
		case method == http.MethodGet && slices.Contains(r.methods, http.MethodHead):
			level = Some
		default:
			return None
		}
	}
	t := b.Template()
	return min(level, r.paths(&paths{segments: t.Segments(), verb: t.Verb()}, w))
}

// Method says how many of the calls of a method the criteria let through: a
// POST on the path of the method, and for a unary method without side effects a
// GET as well, which a Connect client may send
// (https://connectrpc.com/docs/protocol/#unary-get-request).
func (r *Route) Method(m *descriptor.Method) Level {
	return r.method(m, r.regex.walk())
}

// method is [Route.Method] with the walk of the caller.
func (r *Route) method(m *descriptor.Method, w *walk) Level {
	level := All
	if len(r.methods) > 0 {
		post, get := slices.Contains(r.methods, http.MethodPost), slices.Contains(r.methods, http.MethodGet)
		reads := m.Unary() && m.Idempotency() == descriptor.NoSideEffects
		switch {
		case !post && (!get || !reads):
			return None
		case reads && (!post || !get):
			level = Some
		}
	}
	return min(level, r.paths(&paths{segments: []httprule.Segment{{Text: m.Service().Name()}, {Text: m.Name()}}}, w))
}

// paths says how many of the paths p the criteria let through.
func (r *Route) paths(p *paths, w *walk) Level {
	level := All
	if r.vague {
		level = Some
	}
	for i := range r.patterns {
		level = min(level, r.patterns[i].level(p))
	}
	if level != None && r.regex != nil {
		level = min(level, w.level(p))
	}
	return level
}

// Bindings returns the bindings of list that the requests of the Route can
// reach, in their order: all but those that are proved None. The level is None
// when there is no such binding, All when every binding of list is, and Some
// otherwise.
//
// A path.regex is followed through the templates for a bounded number of steps.
// What is left after them, which takes an expression of many states and a set of
// many rules, counts as Some.
func (r *Route) Bindings(list []*httprule.Binding) ([]*httprule.Binding, Level) {
	w := r.regex.walk()
	return sift(slices.Values(list), func(b *httprule.Binding) Level { return r.binding(b, w) })
}

// Methods returns the methods of set that the calls of the Route can reach, in
// their order, and a level as [Route.Bindings] does. A Route that names a
// service lets calls through of methods that set does not list, which no
// descriptor set can speak for.
func (r *Route) Methods(set *descriptor.Set) ([]*descriptor.Method, Level) {
	w := r.regex.walk()
	return sift(set.Methods(), func(m *descriptor.Method) Level { return r.method(m, w) })
}

// sift returns the items whose level is not None, and the level of all.
func sift[T any](items iter.Seq[T], level func(T) Level) ([]T, Level) {
	var reached []T
	all := All
	for item := range items {
		l := level(item)
		if l != None {
			reached = append(reached, item)
		}
		if l != All {
			all = Some
		}
	}
	if reached == nil {
		return nil, None
	}
	return reached, all
}

// paths are the paths that the template of an HTTP rule or the calls of a
// method have.
type paths struct {
	// segments are those of the template. Without one it is the root path.
	segments []httprule.Segment
	// verb is the custom verb after the last segment, or "".
	verb string
}

// suffix returns what stands after the last segment.
func (p *paths) suffix() string {
	if p.verb == "" {
		return ""
	}
	return ":" + p.verb
}

// only returns the one path, for segments without a wildcard.
func (p *paths) only() string {
	var b strings.Builder
	for _, s := range p.segments {
		b.WriteByte('/')
		b.WriteString(s.Text)
	}
	if len(p.segments) == 0 {
		b.WriteByte('/')
	}
	b.WriteString(p.suffix())
	return b.String()
}
