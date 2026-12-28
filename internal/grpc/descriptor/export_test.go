// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor

import "context"

// Cost is what [Parse] spent on a set, by its own account.
type Cost struct {
	Memory, MaxMemory, Steps, MaxSteps int64
}

// ParseCost is [Parse] and its cost, for the tests outside the package.
func ParseCost(ctx context.Context, data []byte, l Limits) (*Set, Cost, error) {
	set, g, err := parse(ctx, data, l)
	return set, Cost{Memory: g.memory, MaxMemory: g.maxMemory, Steps: g.steps, MaxSteps: g.maxSteps}, err
}

// StepsPerCheck is how many steps go by between two looks at the context.
const StepsPerCheck = stepsPerCheck

// Holds adds up what the set reaches, from the set itself and not from what
// Parse charged for it. A name that two fields of a struct share counts once.
func (s *Set) Holds() int64 {
	const word = 8
	n := sizeOf[Set]() + int64(len(s.services))*word + int64(len(s.messages)+len(s.enums)+len(s.byName))*3*word
	for _, m := range s.messages {
		n += sizeOf[Message]() + int64(len(m.name)) + int64(len(m.fields))*sizeOf[Field]() +
			int64(len(m.byNumber))*4 + int64(len(m.byName)+len(m.hidden))*sizeOf[nameRef]() + int64(len(m.oneofs))*2*word
		for i := range m.fields {
			n += int64(len(m.fields[i].name))
			if m.fields[i].json != m.fields[i].name {
				n += int64(len(m.fields[i].json))
			}
		}
		for _, name := range m.oneofs {
			n += int64(len(name))
		}
	}
	for _, e := range s.enums {
		n += sizeOf[Enum]() + int64(len(e.name)) + int64(len(e.values))*sizeOf[enumValue]() + int64(len(e.byName))*sizeOf[nameRef]()
		for i := range e.byName {
			n += int64(len(e.byName[i].name))
		}
	}
	var rule func(h *HTTPRule)
	rule = func(h *HTTPRule) {
		n += sizeOf[HTTPRule]() + int64(len(h.Path)+len(h.Body)+len(h.ResponseBody))
		for i := range h.Additional {
			rule(&h.Additional[i])
		}
	}
	for _, v := range s.services {
		n += sizeOf[Service]() + int64(len(v.name)) + int64(len(v.methods))*sizeOf[Method]() + int64(len(v.byName))*sizeOf[nameRef]()
		for i := range v.methods {
			n += int64(len(v.methods[i].name))
			if v.methods[i].rule != nil {
				rule(v.methods[i].rule)
			}
		}
	}
	return n
}
