// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// EngineConfig is what an Engine shares with the rest of its Node.
type EngineConfig struct {
	// Clock judges the deadline of a request and the age of an answer; nil means
	// clock.Real().
	Clock clock.Clock
	// Budget is limits.maxBufferedBytes, which holds the results and what they are
	// made of.
	Budget *body.Budget
	// Units is the in-flight unit ceiling, of which each request to a subgraph
	// takes one; nil takes none.
	Units *admission.Units
	// Logger records why a result has errors, which its client does not learn; nil
	// discards.
	Logger *slog.Logger
}

// Engine is what the supergraphs of a Node have in common, in every snapshot: the
// plans of their operations, and the places for the results that are made at one
// time. It is safe for concurrent use.
type Engine struct {
	clk    clock.Clock
	budget *body.Budget
	units  *admission.Units
	log    *slog.Logger
	plans  *planner.Cache
	// places returns the Resolver of the Node, which a Node without a supergraph
	// never makes: it has a goroutine.
	places func() *planner.Resolver
}

// NewEngine returns the Engine of a Node that ends with ctx.
//
// It makes as many results at one time as the Node has in-flight units. Each
// request that has an operation holds one of these, so none waits for a place, and
// a slow subgraph holds back no operation but those that ask it
// (docs/architecture/07-multi-protocol.md "Results").
func NewEngine(ctx context.Context, c EngineConfig) *Engine {
	e := &Engine{
		clk: c.Clock, budget: c.Budget, units: c.Units, log: c.Logger,
		plans:  planner.NewCache(planner.CacheBytes, planner.Workers()),
		places: sync.OnceValue(func() *planner.Resolver { return planner.NewResolver(ctx, admission.DefaultUnits) }),
	}
	if e.clk == nil {
		e.clk = clock.Real()
	}
	if e.log == nil {
		e.log = slog.New(slog.DiscardHandler)
	}
	return e
}

// SupergraphConfig is what a Supergraph is made of.
type SupergraphConfig struct {
	// Route is the Route's metadata.name.
	Route  string
	Engine *Engine
	// Graph is what graphql.supergraph pins.
	Graph *planner.Graph
	// Upstream returns the leg to the Upstream that graphql.subgraphs gives a
	// subgraph, and its name.
	Upstream func(subgraph string) (name string, leg composition.Leg, ok bool)
	// Limits are the snapshot's effective limits.
	Limits snapshot.Limits
}

// Supergraph runs operations on the graphql.supergraph of one Route in one
// snapshot, for its clients (NewFederated) or for its Bundle (NewFixed). It is safe
// for concurrent use, and its snapshot closes it.
type Supergraph struct {
	engine  *Engine
	route   string
	planner *planner.Planner
	limits  snapshot.Limits
}

// NewSupergraph returns the Supergraph of a Route. Its error is a subgraph without
// an Upstream, which validation refuses first.
func NewSupergraph(c SupergraphConfig) (*Supergraph, error) {
	s := &Supergraph{engine: c.Engine, route: c.Route, limits: c.Limits}
	graphs := c.Graph.Supergraph().Subgraphs
	legs := make(map[string]planner.Leg, len(graphs))
	for i := range graphs {
		g := &graphs[i]
		name, leg, ok := c.Upstream(g.Name)
		if !ok {
			return nil, fmt.Errorf("graphql: Route %q has no Upstream for the subgraph %q", c.Route, g.Name)
		}
		legs[g.Name] = planner.Leg{Transport: &subgraph{
			of: s, name: g.Name, path: g.Path, upstream: name, leg: leg, most: c.Limits.MaxResponseBodyBytes,
		}}
	}
	s.planner = planner.New(c.Graph, func(g *supergraph.Subgraph) planner.Leg { return legs[g.Name] }, c.Engine.plans)
	return s, nil
}

// Close implements io.Closer: no new request comes to s, and the plans of its
// supergraph go once no other Route has it.
func (s *Supergraph) Close() error {
	s.planner.Close()
	return nil
}

// behind returns the attributes of a debug record of causes, which are behind the
// answer to an operation and which its client is not told: a line for each request
// at a higher level would let a failing subgraph fill the log. It returns none when
// there is no cause or the log takes no debug record.
func (s *Supergraph) behind(ctx context.Context, causes []error) []slog.Attr {
	if len(causes) == 0 || !s.engine.log.Enabled(ctx, slog.LevelDebug) {
		return nil
	}
	texts := make([]string, len(causes))
	for i, err := range causes {
		texts[i] = err.Error()
	}
	return []slog.Attr{
		slog.String(catalog.KeyResourceKind, string(v1alpha1.KindRoute)),
		slog.String(catalog.KeyResourceName, s.route),
		slog.String(catalog.KeyError, strings.Join(texts, "; ")),
	}
}

// refused records what is behind err, the refusal of an operation, where there is
// more than the client is told.
func (s *Supergraph) refused(ctx context.Context, err error) {
	e := (*gql.Error)(nil)
	if !errors.As(err, &e) || e.Cause == nil {
		return
	}
	if attrs := s.behind(ctx, []error{errcode.Errorf(e.Code, "%s: %w", e.Message, e.Cause)}); attrs != nil {
		s.engine.log.LogAttrs(ctx, slog.LevelDebug, "a GraphQL operation has no result", attrs...)
	}
}

// errPanic is the cause of a request to a subgraph that a fault of the Node ended.
var errPanic = errors.New("graphql: the request to the subgraph panicked")

// logPanic records a recovered fault of a request to the subgraph g: the type of
// the panic's value, never its text, which may hold data of the request, and the
// stack.
func (s *Supergraph) logPanic(ctx context.Context, g *subgraph, v any) {
	s.engine.log.LogAttrs(ctx, slog.LevelError, "subgraph request panic recovered",
		slog.String(catalog.KeyResourceKind, string(v1alpha1.KindRoute)),
		slog.String(catalog.KeyResourceName, s.route),
		slog.String(catalog.KeyUpstream, g.upstream),
		slog.String(catalog.KeyPanicType, fmt.Sprintf("%T", v)),
		slog.String(catalog.KeyStack, string(debug.Stack())))
}
