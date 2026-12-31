// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package expr

// Excerpt is what a policy engine can read of a JSON value: the members that its policies
// name, each with the part of it that they read, or all of it. The zero Excerpt is nothing
// but the type of the value. Once it is made, nobody changes it.
type Excerpt struct {
	whole   bool
	members map[string]*Excerpt
}

// Whole returns the part that is all of a value.
func Whole() *Excerpt { return &Excerpt{whole: true} }

// Add adds the member at path, with all that is in it where whole is set.
func (p *Excerpt) Add(path []string, whole bool) {
	for _, name := range path {
		m := p.members[name]
		if m == nil {
			m = &Excerpt{}
			if p.members == nil {
				p.members = map[string]*Excerpt{}
			}
			p.members[name] = m
		}
		p = m
	}
	p.whole = p.whole || whole
}

// Has reports whether the part holds the member at path, or something in it.
func (p *Excerpt) Has(path ...string) bool {
	for _, name := range path {
		if p = p.member(name); p == nil {
			return false
		}
	}
	return true
}

// member returns the part of the member name, and nil where p holds nothing of it.
func (p *Excerpt) member(name string) *Excerpt {
	if p.whole {
		return p
	}
	return p.members[name]
}

// Of returns the part of the value v, which the policies cannot tell from v: a value
// whose members they name is an object of these, and an array, which has none, is empty.
func (p *Excerpt) Of(v any) any {
	if p.whole {
		return v
	}
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(p.members))
		for name, part := range p.members {
			if e, ok := x[name]; ok {
				m[name] = part.Of(e)
			}
		}
		return m
	case []any:
		return []any{}
	default:
		return v
	}
}

// object makes the part of a JSON object that has the members names: value makes each of
// which p holds something, as far as the part of it goes.
func (p *Excerpt) object(names []string, value func(name string, p *Excerpt) (any, error)) (map[string]any, error) {
	out := make(map[string]any, len(names))
	for _, name := range names {
		part := p.member(name)
		if part == nil {
			continue
		}
		v, err := value(name, part)
		if err != nil {
			return nil, err
		}
		out[name] = v
	}
	return out, nil
}
