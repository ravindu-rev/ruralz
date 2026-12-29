// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Limits are what one operation may be
// (docs/architecture/07-multi-protocol.md "Depth, complexity and persisted
// queries").
type Limits struct {
	// MaxDepth bounds Size.Depth, MaxAliases Size.Aliases and MaxFields
	// Size.Fields, the last one in pass-through mode alone.
	MaxDepth   int
	MaxAliases int
	MaxFields  int
	// MaxComplexity bounds the points of an operation in federation mode,
	// where a list without a size counts DefaultListSize elements.
	MaxComplexity   int
	DefaultListSize int
	// Introspection lets an operation select __schema and __type.
	Introspection bool
}

// maxLists bounds Size.Lists in every operation. No field of a config sets it.
const maxLists = 2

// The fields of a validation.graphql config that set Limits, as Error.Limit
// names them.
const (
	fieldDepth         = "maxDepth"
	fieldAliases       = "maxAliases"
	fieldFields        = "maxFields"
	fieldComplexity    = "maxComplexity"
	fieldIntrospection = "introspection"
)

// DefaultLimits returns the limits of a Route without a validation.graphql
// Policy.
func DefaultLimits() Limits { return LimitsOf(nil) }

// LimitsOf returns the limits that a validation.graphql Policy with the config
// c sets. A field that c leaves out has its default, and with nil all have.
func LimitsOf(c *v1alpha1.ValidationGraphQLConfig) Limits {
	l := Limits{MaxDepth: 12, MaxAliases: 30, MaxFields: 1000, MaxComplexity: 5000, DefaultListSize: 10, Introspection: true}
	if c == nil {
		return l
	}
	for _, f := range [...]struct {
		to  *int
		set *int32
	}{
		{&l.MaxDepth, c.MaxDepth},
		{&l.MaxAliases, c.MaxAliases},
		{&l.MaxFields, c.MaxFields},
		{&l.MaxComplexity, c.MaxComplexity},
		{&l.DefaultListSize, c.DefaultListSize},
	} {
		if f.set != nil {
			*f.to = int(*f.set)
		}
	}
	if c.Introspection != nil {
		l.Introspection = *c.Introspection
	}
	return l
}

// Check refuses an operation past a limit that holds in both modes: its
// depth, its aliases, introspection, and how deep the lists of that nest. Its
// error is an *Error.
func (l Limits) Check(o *Operation) error { return l.check(o.sizer, o.Definition, o.Size) }

// CheckFields refuses an operation with more fields than a Route in
// pass-through mode takes, which has no schema to price a field by. Its error
// is an *Error.
func (l Limits) CheckFields(o *Operation) error {
	return l.checkFields(o.Document.Source, o.Definition, o.Size)
}

// CheckComplexity refuses an operation of more points than a Route in
// federation mode takes. Its error is an *Error.
func (l Limits) CheckComplexity(o *Operation, points int) error {
	if points <= l.MaxComplexity {
		return nil
	}
	return past(fieldComplexity, o.Document.Source, o.Definition.Offset, over("the operation costs", points, "points", l.MaxComplexity))
}

// past refuses an operation for the limit that the config's field sets.
func past(field, src string, off int, message string) *Error {
	e := refusal(src, off, message)
	e.Limit = field
	return e
}

// check is Check of the operation def, whose size is size.
func (l Limits) check(z *sizer, def *syntax.Operation, size Size) error {
	src := z.document.Source
	if size.Introspection && !l.Introspection {
		return past(fieldIntrospection, src, z.introspects(def.Selections, make([]bool, len(z.fragments))), "the operation selects __schema or __type, and introspection is off")
	}
	if size.Lists > maxLists {
		return refusal(src, z.beyondLists(def.Selections, false, maxLists), over("the operation nests fields, inputFields, interfaces and possibleTypes below __schema or __type", size.Lists, "deep", maxLists))
	}
	if size.Depth > l.MaxDepth {
		return past(fieldDepth, src, z.beyond(def.Selections, l.MaxDepth), over("the operation nests its fields", size.Depth, "levels deep", l.MaxDepth))
	}
	if size.Aliases > l.MaxAliases {
		unit := "aliases"
		if size.Aliases == 1 {
			unit = "alias"
		}
		return past(fieldAliases, src, def.Offset, over("the operation has", size.Aliases, unit, l.MaxAliases))
	}
	return nil
}

// checkFields is CheckFields of the operation def, whose size is size.
func (l Limits) checkFields(src string, def *syntax.Operation, size Size) error {
	if size.Fields <= l.MaxFields {
		return nil
	}
	return past(fieldFields, src, def.Offset, over("the operation has", size.Fields, "fields", l.MaxFields))
}

// over says that a count passes its limit. The count of an operation that
// expands beyond counting is given as at least MaxCount.
func over(what string, n int, unit string, limit int) string {
	s := what + " "
	if n >= MaxCount {
		s += "at least "
	}
	return s + strconv.Itoa(n) + " " + unit + ", over the limit of " + strconv.Itoa(limit)
}
