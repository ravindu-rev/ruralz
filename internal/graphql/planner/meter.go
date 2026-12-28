// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"slices"
	"sync/atomic"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"

	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
)

// Bounds on the work of the engine that Participants cannot tell before it
// begins (docs/architecture/07-multi-protocol.md "What a request becomes").
const (
	// maxSteps is how much work planning an operation may take, in steps of
	// about a nanosecond (target).
	maxSteps = 1_000_000_000
	// askSteps is what it counts for each question to a subgraph's
	// configuration, with the work that the engine does between two of them.
	askSteps = 500
	// maxWritten is how many fields the engine may write while it plans
	// (target): those that Participants counts, those it adds for keys, and
	// what it replaced by copies, which it keeps until it is done. The result
	// of the plan may have as many.
	maxWritten = 10 * supergraph.MaxFields
	// asksPerLook is how often the meter looks for the end of the request.
	asksPerLook = 1 << 10
)

// errStopped unwinds the engine once the meter stopped it. No caller sees it.
var errStopped = errors.New("planning was stopped")

// stop says why the engine was stopped.
type stop uint32

const (
	goesOn stop = iota
	// tooLong is set for too much work, tooLarge for too many fields, and
	// ended when the request is over.
	tooLong
	tooLarge
	ended
)

// meter counts the work of the engine on one operation, over all attempts to
// plan it. The engine has no bound of its own, and no way to be stopped, but
// it asks the configuration of the subgraphs about everything it does.
type meter struct {
	// over is closed when the request is over.
	over <-chan struct{}
	// operation is what the engine works on.
	operation *ast.Document
	planners  int64
	// asked may be counted by several goroutines of the engine at a time.
	asked  atomic.Int64
	reason atomic.Uint32
}

// halt stops the engine. Its goroutines each end at the next question.
func (m *meter) halt(why stop) {
	m.reason.CompareAndSwap(uint32(goesOn), uint32(why))
	panic(errStopped)
}

// ask counts a question.
func (m *meter) ask() {
	n := m.asked.Add(1)
	if stop(m.reason.Load()) != goesOn {
		panic(errStopped)
	}
	switch {
	case n*askSteps > maxSteps:
		m.halt(tooLong)
	case len(m.operation.Fields) > maxWritten:
		m.halt(tooLarge)
	case n%asksPerLook == 0:
		select {
		case <-m.over:
			m.halt(ended)
		default:
		}
	default:
	}
}

// plan counts a request to a subgraph that the engine begins to write. It
// writes all of them in one walk over the operation, in which each asks at
// every field whether it is one of its own, and looks for that through what
// the others have.
func (m *meter) plan() {
	m.planners++
	nodes := int64(len(m.operation.Fields) + len(m.operation.InlineFragments))
	if m.asked.Load()*askSteps+nodes*m.planners*m.planners > maxSteps {
		m.halt(tooLong)
	}
}

// metered is the configuration of a subgraph as one operation is planned with
// it: it counts the questions, and does without what the planner is not told
// of. The engine has parameters of types that no other package can name, so
// these are parameters of the type here, which the compiler works out from the
// method.
type metered[L, F, P, C, R any] struct {
	plan.DataSource
	meter *meter
	// told is the configuration that the engine is told of, and keyed is set
	// where it lacks some of the keys. elsewhere are the fields that another
	// subgraph is asked for.
	told      plan.FederationMetaData
	keyed     bool
	elsewhere map[plan.FieldCoordinate]bool
	create    func(L, F, P, C) R
}

// meteredBy returns ds, whose method CreatePlannerConfiguration is create,
// with its questions counted by m.
func meteredBy[L, F, P, C, R any](m *meter, ds plan.DataSource, create func(L, F, P, C) R) metered[L, F, P, C, R] {
	return metered[L, F, P, C, R]{DataSource: ds, meter: m, told: ds.FederationConfiguration(), create: create}
}

// with returns the data source, that of the subgraph i, without what the
// planner is not told of by p.
func (s metered[L, F, P, C, R]) with(i int, p supergraph.Participants) metered[L, F, P, C, R] {
	unused := map[int]supergraph.UnusedKey{}
	for _, u := range p.Unused {
		if u.Subgraph == i {
			unused[u.Key] = u
		}
	}
	if s.keyed = len(unused) > 0; s.keyed {
		all := s.told.Keys
		s.told.Keys = make(plan.FederationFieldConfigurations, 0, len(all))
		for j, k := range all {
			u, is := unused[j]
			if is && !u.Returned {
				continue
			}
			k.DisableEntityResolver = k.DisableEntityResolver || is
			s.told.Keys = append(s.told.Keys, k)
		}
	}
	for _, f := range p.Elsewhere {
		if f.Subgraph == i {
			if s.elsewhere == nil {
				s.elsewhere = map[plan.FieldCoordinate]bool{}
			}
			s.elsewhere[plan.FieldCoordinate{TypeName: f.Type, FieldName: f.Field}] = true
		}
	}
	s.told.Provides = slices.DeleteFunc(slices.Clone(s.told.Provides), func(c plan.FederationFieldConfiguration) bool {
		return slices.Contains(p.Unprovided, supergraph.Coordinate{Subgraph: i, Type: c.TypeName, Field: c.FieldName})
	})
	return s
}

// CreatePlannerConfiguration implements plan.DataSource.
func (s metered[L, F, P, C, R]) CreatePlannerConfiguration(l L, f F, p P, c C) R {
	s.meter.plan()
	return s.create(l, f, p, c)
}

// FederationConfiguration implements plan.DataSource.
func (s metered[L, F, P, C, R]) FederationConfiguration() plan.FederationMetaData {
	s.meter.ask()
	return s.told
}

// RequiredFieldsByKey implements plan.DataSource.
func (s metered[L, F, P, C, R]) RequiredFieldsByKey(typeName string) []plan.FederationFieldConfiguration {
	s.meter.ask()
	if !s.keyed {
		return s.DataSource.RequiredFieldsByKey(typeName)
	}
	return s.told.Keys.FilterByTypeAndResolvability(typeName, true)
}

// HasKeyRequirement implements plan.DataSource.
func (s metered[L, F, P, C, R]) HasKeyRequirement(typeName, set string) bool {
	s.meter.ask()
	if !s.keyed {
		return s.DataSource.HasKeyRequirement(typeName, set)
	}
	return s.told.Keys.HasSelectionSet(typeName, "", set)
}

// HasRootNode implements plan.DataSource, as the methods below do.
func (s metered[L, F, P, C, R]) HasRootNode(typeName, fieldName string) bool {
	s.meter.ask()
	return !s.elsewhere[plan.FieldCoordinate{TypeName: typeName, FieldName: fieldName}] && s.DataSource.HasRootNode(typeName, fieldName)
}

func (s metered[L, F, P, C, R]) HasExternalRootNode(typeName, fieldName string) bool {
	s.meter.ask()
	return s.DataSource.HasExternalRootNode(typeName, fieldName)
}

func (s metered[L, F, P, C, R]) HasRootNodeWithTypename(typeName string) bool {
	s.meter.ask()
	return s.DataSource.HasRootNodeWithTypename(typeName)
}

func (s metered[L, F, P, C, R]) HasChildNode(typeName, fieldName string) bool {
	s.meter.ask()
	return s.DataSource.HasChildNode(typeName, fieldName)
}

func (s metered[L, F, P, C, R]) HasExternalChildNode(typeName, fieldName string) bool {
	s.meter.ask()
	return s.DataSource.HasExternalChildNode(typeName, fieldName)
}

func (s metered[L, F, P, C, R]) HasChildNodeWithTypename(typeName string) bool {
	s.meter.ask()
	return s.DataSource.HasChildNodeWithTypename(typeName)
}

func (s metered[L, F, P, C, R]) HasEntity(typeName string) bool {
	s.meter.ask()
	return s.DataSource.HasEntity(typeName)
}

func (s metered[L, F, P, C, R]) Hash() plan.DSHash {
	s.meter.ask()
	return s.DataSource.Hash()
}

func (s metered[L, F, P, C, R]) UpstreamSchema() (*ast.Document, bool) {
	s.meter.ask()
	return s.DataSource.UpstreamSchema()
}
