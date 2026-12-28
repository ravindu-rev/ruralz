// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
)

// Shape says which part of an HTTP request holds which field of a message: the
// fields that the path binds, those that the body holds, and the rest, which
// are parameters of the query. It is safe for concurrent use.
type Shape struct {
	message *descriptor.Message
	paths   [][]*descriptor.Field
	plan    *plan
	body    *descriptor.Field
	whole   bool
}

// NewShape returns the Shape of a request for a message of type m. Each of
// paths are the fields that lead from m to a field that the path binds, the
// last one no message and none of them a list. No two paths bind one field.
//
// With whole, the body holds every field that the path does not bind. Without
// it, the body is the value of the field body, or there is none when that is
// nil. The path binds nothing of a body that is a google.api.HttpBody, which
// has no parts.
//
// The error says what breaks these rules.
func NewShape(m *descriptor.Message, paths [][]*descriptor.Field, whole bool, body *descriptor.Field) (*Shape, error) {
	s := &Shape{message: m, paths: paths, whole: whole, body: body}
	if body != nil && !has(m, body) {
		return nil, fmt.Errorf("the body %s is no field of message %s", descriptor.Quote(body.Name()), descriptor.Quote(m.Name()))
	}
	if len(paths) > 0 {
		s.plan = &plan{}
		for _, i := range byField(paths) {
			if err := s.plan.bind(m, paths[i], i+1); err != nil {
				return nil, err
			}
		}
		s.plan.sort()
	}
	p := s.plan
	if !whole {
		p = p.child(body)
	}
	switch {
	case !whole && p.leaf():
		return nil, fmt.Errorf("the field %s is both in the path and the body", descriptor.Quote(body.Name()))
	case p != nil && s.HTTPBody():
		return nil, errors.New("the body is a google.api.HttpBody, and has fields in the path")
	}
	return s, nil
}

// byField returns the indexes of paths in the order of the fields that they lead
// through. A plan takes in each of them behind those before it then, and so in a
// time that grows with their number, however many are fields of one message.
func byField(paths [][]*descriptor.Field) []int {
	order := make([]int, len(paths))
	for i := range order {
		order[i] = i
	}
	byIndex := func(a, b *descriptor.Field) int { return cmp.Compare(a.Index(), b.Index()) }
	slices.SortStableFunc(order, func(a, b int) int { return slices.CompareFunc(paths[a], paths[b], byIndex) })
	return order
}

// has reports whether f is a field of m.
func has(m *descriptor.Message, f *descriptor.Field) bool {
	return f.Index() < m.Len() && m.Field(f.Index()) == f
}

// plan are the fields inside a message that the path of a request binds.
type plan struct {
	// children are the fields of the message, in the order of the type, and
	// oneofs are the oneofs of the message that they lie in, in order.
	children []child
	oneofs   []int
	// variable is which path the field is, from 1, or 0 for a message that
	// holds such a field.
	variable int
}

// child is a field of a message and its plan.
type child struct {
	field *descriptor.Field
	plan  *plan
}

// bind adds the field that fields lead to from a message of type m, as path
// variable.
func (p *plan) bind(m *descriptor.Message, fields []*descriptor.Field, variable int) error {
	if len(fields) == 0 {
		return fmt.Errorf("path %d leads to no field", variable)
	}
	for i, f := range fields {
		last := i == len(fields)-1
		switch {
		case m == nil || !has(m, f):
			return fmt.Errorf("path %d leads to no field at %s", variable, descriptor.Quote(f.Name()))
		case f.Repeated() || f.IsMessage() == last:
			return fmt.Errorf("path %d leads to %s, which is no single value", variable, descriptor.Quote(f.Name()))
		}
		p, m = p.add(f), f.Message()
	}
	if p.variable != 0 {
		return fmt.Errorf("the paths %d and %d lead to one field", p.variable, variable)
	}
	p.variable = variable
	return nil
}

// add returns the plan of field f, a new one when p has none.
func (p *plan) add(f *descriptor.Field) *plan {
	at, found := p.find(f)
	if !found {
		p.children = slices.Insert(p.children, at, child{field: f, plan: &plan{}})
		if f.Oneof() >= 0 {
			p.oneofs = append(p.oneofs, f.Oneof())
		}
	}
	return p.children[at].plan
}

// sort puts the oneofs of p and of the plans inside it in order, once every
// field is added.
func (p *plan) sort() {
	slices.Sort(p.oneofs)
	p.oneofs = slices.Compact(p.oneofs)
	for _, c := range p.children {
		c.plan.sort()
	}
}

// planOf returns the plan of a walk that reads field f of a message alone.
func planOf(f *descriptor.Field) *plan {
	p := &plan{}
	p.add(f)
	return p
}

// needs reports whether a walk that reads the fields of p has to see field f:
// it is one of them, or it lies in a oneof with one of them, which it unsets
// when it comes later.
func (p *plan) needs(f *descriptor.Field) bool {
	if _, found := p.find(f); found || f.Oneof() < 0 {
		return found
	}
	_, found := slices.BinarySearch(p.oneofs, f.Oneof())
	return found
}

// find returns the place of field f among the children, and whether it is one.
func (p *plan) find(f *descriptor.Field) (int, bool) {
	return slices.BinarySearchFunc(p.children, f.Index(), func(c child, index int) int { return cmp.Compare(c.field.Index(), index) })
}

// child returns the plan of field f, or nil when the path binds nothing of it.
func (p *plan) child(f *descriptor.Field) *plan {
	if p == nil || f == nil {
		return nil
	}
	if at, found := p.find(f); found {
		return p.children[at].plan
	}
	return nil
}

// leaf reports whether p is a field that the path binds.
func (p *plan) leaf() bool { return p != nil && p.variable > 0 }
