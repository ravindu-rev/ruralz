// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reach

import (
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
)

// Path is a form of paths: how many segments they have, and which of them are one text.
type Path struct {
	// Segments are what stands between the slashes, each a literal, which may be empty,
	// or an [httprule.One]. There is one at least, an empty one for "/".
	Segments []httprule.Segment
	// Verb is the custom verb behind the last segment, or "".
	Verb string
}

// String returns the path with an asterisk for each wildcard. No literal of an HTTP
// rule holds one, so [httprule.Table.Find] gives it the rule of all paths of the form
// but those with a text that another rule spells out.
func (p Path) String() string {
	var b strings.Builder
	for _, s := range p.Segments {
		b.WriteByte('/')
		if s.Kind == httprule.Literal {
			b.WriteString(s.Text)
		} else {
			b.WriteByte('*')
		}
	}
	if p.Verb != "" {
		b.WriteByte(':')
		b.WriteString(p.Verb)
	}
	return b.String()
}

// Path returns the form of the paths that both the template of b and the path criterion
// of the Route match, for a binding within reach ([Route.Bindings]). Only a "**" with a
// verb matches a path more, the one with nothing in front of the verb: "/v1/:go". ok is
// false when they have no such form:
//
//   - The template ends with "**", which stands for any number of segments, and the
//     criterion is neither an exact path nor a template.
//   - The criterion is a path.regex, which does not say what it lets through in the
//     place of a wildcard. A template without one has its own path.
func (r *Route) Path(b *httprule.Binding) (p Path, ok bool) {
	t := b.Template()
	own, n := t.Segments(), len(t.Segments())
	if r.vague || r.regex != nil {
		wild := slices.ContainsFunc(own, func(s httprule.Segment) bool { return s.Kind != httprule.Literal })
		if r.vague || wild || !r.regex.regex.MatchString((&paths{segments: own, verb: t.Verb()}).only()) {
			return Path{}, false
		}
	}
	switch {
	case n == 0:
		own, n = []httprule.Segment{{}}, 1
	case own[n-1].Kind == httprule.Rest:
		closed := slices.IndexFunc(r.patterns, func(q pattern) bool { return !q.open })
		if closed < 0 {
			return Path{}, false
		}
		own, n = own[:n-1], len(r.patterns[closed].segments)
	}
	p = Path{Segments: make([]httprule.Segment, n), Verb: t.Verb()}
	for i := range p.Segments {
		s := httprule.Segment{Kind: httprule.One}
		if i < len(own) {
			s = own[i]
		}
		for _, q := range r.patterns {
			if i >= len(q.segments) || q.segments[i].kind != fixed {
				continue
			}
			s = httprule.Segment{Text: q.segments[i].text}
			if i == n-1 && p.Verb != "" {
				s.Text = strings.TrimSuffix(s.Text, ":"+p.Verb)
			}
		}
		p.Segments[i] = s
	}
	return p, true
}
