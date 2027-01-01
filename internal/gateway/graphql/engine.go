// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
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
	// made of, and each plan that operations run, once for all of them.
	Budget *body.Budget
	// Units is the in-flight unit ceiling, of which each request to a subgraph
	// takes one; nil takes none.
	Units *admission.Units
	// Logger records what is behind an operation without a result and a result with
	// errors, which its client does not learn; nil discards.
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
	// statuses is the status of a response with each registered code, read-only.
	statuses map[string]int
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
	plans := &body.Account{}
	plans.Bind(c.Budget, body.Gate, 0)
	e := &Engine{
		clk: c.Clock, budget: c.Budget, units: c.Units, log: c.Logger, statuses: errcode.Statuses(),
		plans:  planner.NewCache(planner.CacheBytes, planner.Workers(), plans),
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
	// Sockets has the connections that the subscriptions take to a subgraph.
	Sockets *websocket.Engine
	// Limits are the snapshot's effective limits.
	Limits snapshot.Limits
}

// Supergraph runs operations on the graphql.supergraph of one Route in one
// snapshot, for its clients (NewFederated) or for its Bundle (NewFixed). It is safe
// for concurrent use, and its snapshot closes it.
type Supergraph struct {
	engine  *Engine
	planner *planner.Planner
	limits  snapshot.Limits
	feeds   feeds
}

// NewSupergraph returns the Supergraph of a Route. Its error is a subgraph without
// an Upstream, which validation refuses first.
func NewSupergraph(c SupergraphConfig) (*Supergraph, error) {
	s := &Supergraph{engine: c.Engine, limits: c.Limits, feeds: feedsOf(c.Engine, c.Route, c.Sockets, &c.Limits)}
	graphs := c.Graph.Supergraph().Subgraphs
	legs := make(map[string]planner.Leg, len(graphs))
	for i := range graphs {
		g := &graphs[i]
		name, leg, ok := c.Upstream(g.Name)
		if !ok {
			return nil, fmt.Errorf("graphql: Route %q has no Upstream for the subgraph %q", c.Route, g.Name)
		}
		way := &subgraph{of: s, name: g.Name, path: g.Path, upstream: name, leg: leg, most: c.Limits.MaxResponseBodyBytes}
		legs[g.Name] = planner.Leg{Transport: way, Subscribe: way.subscribe}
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

// journal is the Node's log for the operations of a Route. It has at debug what their
// clients are not told: a line for each request at a higher level would let a failing
// service fill the log.
type journal struct {
	log *slog.Logger
	// route is the Route's metadata.name.
	route string
}

// behind returns the attributes of a debug record of causes, none where there are none or
// the log takes no such record. The Upstream that they are about is named unless that is "".
func (j *journal) behind(ctx context.Context, upstream string, causes ...error) []slog.Attr {
	if len(causes) == 0 || !j.log.Enabled(ctx, slog.LevelDebug) {
		return nil
	}
	texts := make([]string, len(causes))
	for i, err := range causes {
		texts[i] = err.Error()
	}
	attrs := append(make([]slog.Attr, 0, 4),
		slog.String(catalog.KeyResourceKind, string(v1alpha1.KindRoute)),
		slog.String(catalog.KeyResourceName, j.route))
	if upstream != "" {
		attrs = append(attrs, slog.String(catalog.KeyUpstream, upstream))
	}
	return append(attrs, slog.String(catalog.KeyError, strings.Join(texts, "; ")))
}

// ended records the cause of an operation without a result, or without any more of them.
func (j *journal) ended(ctx context.Context, upstream string, cause error) {
	if attrs := j.behind(ctx, upstream, cause); attrs != nil {
		j.log.LogAttrs(ctx, slog.LevelDebug, "a GraphQL operation has failed", attrs...)
	}
}

// refused records what is behind err, the refusal of a request, where there is more than
// its client is told and than its access record says.
func (j *journal) refused(ctx context.Context, err error) {
	if e := (*gql.Error)(nil); errors.As(err, &e) && e.Cause != nil {
		j.ended(ctx, "", errcode.Errorf(e.Code, "%s", e.Explain()))
	}
}

// failed records why an operation of a session has ended with err, which no access record
// says, or a subscription, of which that has no more than the code
// (docs/architecture/07-multi-protocol.md "End of an operation"). at is the Upstream whose
// results the client was getting, "" for none; an error of a leg names its own. An error
// without a code is that of a client which is asked for its document, or the answer of a
// Policy: neither has failed.
func (f *feeds) failed(ctx context.Context, at string, err error) {
	if !f.log.Enabled(ctx, slog.LevelDebug) {
		return
	}
	code := f.refusal(err).code
	if code == "" {
		return
	}
	if leg := (*upstream.LegError)(nil); errors.As(err, &leg) {
		at, err = leg.Upstream, leg.Err
	}
	if e := (*gql.Error)(nil); errors.As(err, &e) {
		err = errcode.Errorf(code, "%s", e.Explain())
	} else if _, coded := errcode.CodeOf(err); !coded {
		err = errcode.Wrap(code, err)
	}
	f.ended(ctx, at, err)
}

// errPanic is the cause of a request to a subgraph that a fault of the Node ended.
var errPanic = errors.New("graphql: the request to the subgraph panicked")

// logPanic records the recovered fault v of a request to the subgraph g: the type
// of the panic's value, never its text, which may hold data of the request, and the
// stack of the goroutine where it happened.
func (s *Supergraph) logPanic(ctx context.Context, g *subgraph, v any) {
	s.feeds.log.ErrorContext(ctx, "subgraph request panic recovered", append([]any{
		catalog.KeyResourceKind, string(v1alpha1.KindRoute), catalog.KeyResourceName, s.feeds.route, catalog.KeyUpstream, g.upstream,
	}, faultlog.Attrs(*goroutine.Recovered(v))...)...)
}
