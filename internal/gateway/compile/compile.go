// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/routing"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore/manager"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Errors of New and Compile.
var (
	// ErrDeps marks Deps New cannot build a Compiler from.
	ErrDeps = errors.New("compile: invalid dependencies")
	// ErrInput marks an Input no pipeline run produces, such as one
	// without a Revision or a Gateway: a programming error.
	ErrInput = errors.New("compile: invalid input")
)

// StateStores acquires the State Store handles of one snapshot, one new
// handle per role; *manager.Manager implements it.
type StateStores interface {
	Acquire(ctx context.Context, spec manager.Spec) (manager.Handles, error)
}

// Deps are the Node-wide parts the compiler uses for every Revision. The
// ruralzd wiring builds them once per process.
type Deps struct {
	// Pipeline is the configuration pipeline facade the Revisions come
	// from: its Registry runs the serve check, its HubIndex walks the
	// resources and its PolicySite gives each Policy field the site stage
	// J checked it at. Required.
	Pipeline *pipeline.Pipeline
	// CEL is the CEL compiler (internal/cel): its Builder compiles every
	// program of a snapshot. Required.
	CEL expr.Compiler
	// Filters are the Filter tables (internal/filter/builtin), injected so
	// the compiler never imports them. Required.
	Filters *filter.Registry
	// Engines are the offline sides of authz.opa and authz.cedar
	// (internal/filter/builtin/checks.Engines()), which compile the
	// policy artifacts the activation fetches; nil compiles none, and a
	// Revision naming a bundle is then a fault.
	Engines hub.Engines
	// PolicyArtifacts fetches the policy artifacts of authz.opa and
	// authz.cedar bundles, verified under the Plugin trust policy
	// (internal/gateway/artifact); nil fails each bundle with RZ-CFG-054.
	// One that implements Retainer keeps, after each activation, only the
	// artifacts and the pinned content the active Revision names.
	PolicyArtifacts hub.PolicyArtifacts
	// PinnedImages fetches the images that Revisions pin by digest,
	// verified under the Plugin trust policy (internal/gateway/artifact);
	// nil fails each with RZ-CFG-063.
	PinnedImages hub.PinnedImages
	// Descriptors returns the descriptor set that c, the grpc.descriptors of
	// an Upstream of b, pins, as the hook of the Pipeline read it
	// (internal/filter/builtin/checks.Descriptors). nil has none for any
	// Upstream, so the Node knows no method of one.
	Descriptors func(b *hub.Bundle, c *v1alpha1.PinnedContent) (*transcode.Shared, bool)
	// Budget is the Node's buffer budget, which the replies of transcoded calls are
	// charged to while the Node converts them. nil has room for none.
	Budget *body.Budget
	// Secrets resolves every secretRef of a Revision
	// (internal/secret/resolver). Required.
	Secrets secret.Resolver
	// LookupEnv reads the process environment Secrets reads, which tells
	// whether RURALZ_STATE_STORE_URL is set for a Gateway without
	// stateStore; nil means os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// StateStores acquires each snapshot's State Store handles
	// (internal/statestore/manager). Required.
	StateStores StateStores
	// Upstreams holds the Node's Upstream runtimes. Required.
	Upstreams *upstream.Manager
	// HasConsumer reports whether the Node can read from the message brokers of a
	// protocol for its event sources; nil means from none.
	HasConsumer func(v1alpha1.UpstreamProtocol) bool
	// KeepsLetters says that the dead letters of the event sources go to no broker
	// (ingress.Delivery.Take), so an Upstream that only those go to needs no client which
	// publishes.
	KeepsLetters bool
	// Composition is the composition engine. Required.
	Composition *composition.Engine
	// Models are what the calls of AI Routes to LLM providers take of the Node.
	// A Revision with an ai Upstream that a Route reaches requires its Budget.
	Models ModelDeps
	// GraphQL is what the supergraphs of the Node share. A Revision with a
	// graphql.supergraph requires it.
	GraphQL *graphql.Engine
	// Meter admits each Revision's metric label sets. Required.
	Meter emit.Meter
	// Status receives the degraded reasons Filters raise
	// (filter.BuildEnv.Status); nil records none.
	Status emit.NodeStatus
	// Clock is the Node clock of the Filters, of the WebSocket sessions and
	// of the build workers' yields; nil means clock.Real().
	Clock clock.Clock
	// Logger is the Filters' logger, and records a Filter whose Close
	// panics when a compile is discarded; nil discards.
	Logger *slog.Logger
	// Replayer revalidates Response Cache entries in the background
	// (internal/gateway/replay); nil revalidates every stale entry on the
	// request path.
	Replayer filter.Replayer
	// Rand draws the weighted picks of the plain-upstreams forwarders and
	// the first candidates of the strategies weighted and latency. It must be
	// safe for concurrent use; nil means the math/rand/v2 runtime generator.
	Rand rand.Source
	// Region is the Node's Region, its RURALZ_REGION; empty when unset. The
	// decoder of an AI Route holds the allowedRegions of the model a request
	// names against it before anything is reserved, cached or forwarded: a
	// Node without a Region, or with one outside the list, answers 403
	// RZ-AI-015 (docs/architecture/06-ai-llm-gateway.md "Data residency
	// routing").
	Region string
	// FIPS is set on a Node in FIPS 140-3 mode, which refuses HTTP/3 on a
	// listener and on an Upstream (docs/adr/0009-http-stack-net-http-quic-go.md).
	FIPS bool
	// Workers is the most Filter builds that run at once; zero means
	// Pipeline.Workers(), as the Node's activation runs the pipeline.
	Workers int
}

// Compiler is the snapshot compiler. It is immutable and safe for
// concurrent use, though a Node compiles one Revision at a time.
type Compiler struct {
	d         Deps
	reg       *registry.Registry
	workers   int
	clk       clock.Clock
	log       *slog.Logger
	lookupEnv func(string) (string, bool)
	// webSockets makes the sessions of every snapshot, which share its
	// memory.
	webSockets *websocket.Engine
	// grpc is what the Servers of match.grpc Routes and the Transcoders share, in
	// every snapshot.
	grpc *grpc.Library
	// estimator counts the tokens of every AI Route of the Node. Its
	// vocabulary takes a while to load and stays in memory, so only the first
	// Revision with an ai Upstream makes it.
	estimator func() (*estimate.Estimator, error)
	// documents has the GraphQL documents that the clients of the Node have
	// registered, for the Routes of every snapshot
	// (docs/architecture/07-multi-protocol.md "Depth, complexity and persisted
	// queries").
	documents *gql.Cache
	// routing is what the Node learns of the candidates of its AIModels from
	// its own traffic, which a Revision that leaves a candidate alone keeps.
	routing *routing.State
}

// New returns a Compiler over d. It fails with an error wrapping ErrDeps
// for a missing required dependency or a negative worker count.
func New(d Deps) (*Compiler, error) {
	missing := ""
	switch {
	case d.Pipeline == nil:
		missing = "Pipeline"
	case d.CEL == nil:
		missing = "CEL"
	case d.Filters == nil:
		missing = "Filters"
	case d.Secrets == nil:
		missing = "Secrets"
	case d.StateStores == nil:
		missing = "StateStores"
	case d.Upstreams == nil:
		missing = "Upstreams"
	case d.Composition == nil:
		missing = "Composition"
	case d.Meter == nil:
		missing = "Meter"
	}
	if missing != "" {
		return nil, fmt.Errorf("%w: %s is required", ErrDeps, missing)
	}
	if d.Workers < 0 {
		return nil, fmt.Errorf("%w: Workers %d is negative", ErrDeps, d.Workers)
	}
	c := &Compiler{d: d, reg: d.Pipeline.Registry(), workers: d.Workers, clk: d.Clock, log: d.Logger, lookupEnv: d.LookupEnv}
	if c.workers == 0 {
		c.workers = d.Pipeline.Workers()
	}
	if c.clk == nil {
		c.clk = clock.Real()
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	if c.lookupEnv == nil {
		c.lookupEnv = os.LookupEnv
	}
	c.webSockets = websocket.NewEngine(c.clk)
	c.grpc = grpc.NewLibrary(c.log, d.Budget)
	c.estimator = sync.OnceValues(func() (*estimate.Estimator, error) { return estimate.New(c.clk) })
	c.documents = gql.NewCache(gql.CacheBytes)
	c.routing = routing.New(routing.Options{Clock: c.clk, Rand: d.Rand})
	return c, nil
}

// Input is one Revision to compile.
type Input struct {
	// Validated is the pipeline's output for the Revision
	// (pipeline.Result.Validated). Required.
	Validated *hub.Validated
	// Files is the run's file table (pipeline.Result.Files), which locates
	// the findings; nil locates them by each resource's own source.
	Files *tree.FileTable
	// Previous is the active snapshot, whose Filters and CEL programs
	// carry over; nil before the first activation.
	Previous *snapshot.Snapshot
}

// Warning is one activation warning, which has no RZ code: the activation
// logs each once when it publishes the snapshot.
type Warning struct {
	// Resource names the resource the warning is about, when one is.
	Resource *diag.ResourceID
	// Message is one line.
	Message string
}

// Artifacts are the OCI artifacts that a snapshot runs, each reference once.
type Artifacts struct {
	// Plugins are the images of the Plugins whose Policies some Route runs.
	Plugins []string
	// Policies are the policy artifacts of the authz.opa and authz.cedar
	// Policies that some Route runs.
	Policies []string
}

// Compiled is one compiled Revision before it is published: the
// activation publishes Snapshot (retire.Holder.Publish), then calls
// Activate, or calls Discard when it never publishes it.
type Compiled struct {
	// Snapshot is the compiled snapshot. Binding and Pins are the
	// activation's: Publish creates the pins.
	Snapshot *snapshot.Snapshot
	// Secrets is the Revision's resolved secret table, which the listener
	// Set prepares the listeners with.
	Secrets secret.Store
	// Upstreams is the snapshot's Upstream layer (also its Legs and one of
	// its Resources).
	Upstreams *upstream.Set
	// Warnings are the activation warnings, in a stable order.
	Warnings []Warning
	// UpstreamConnections is the summed circuitBreaker.maxConnections of
	// the Upstreams some Route reaches, which the file descriptor warning
	// of docs/architecture/03-data-plane.md "Bounded resources" adds to
	// the connection ceilings.
	UpstreamConnections int
	// Artifacts are what a Node compiles the Revision from beside its
	// canonical form and what it pins.
	Artifacts Artifacts

	resolver secret.Resolver
	// retained are the references that retainer keeps at the swap.
	retained []string
	retainer Retainer
	opened   resources
	// state is 0 until Activate (1) or Discard (2).
	state atomic.Uint32
}

// Activate switches the Node to the compiled snapshot at the swap: the
// secret resolver polls its secret table, and the Upstream runtimes take
// its sources, health thresholds, metric handles and balancer plan. The
// activation calls it right after Publish; later calls, and calls after
// Discard, do nothing.
func (c *Compiled) Activate() {
	if !c.state.CompareAndSwap(0, 1) {
		return
	}
	c.resolver.Activate(c.Secrets)
	c.Upstreams.Activate()
	if c.retainer != nil {
		c.retainer.Retain(context.Background(), c.retained)
	}
}

// Discard releases a compiled snapshot that is never published: it closes
// the Filters the compile built that the active snapshot does not share,
// the supergraphs, the Upstream set and what the calls to its AIProviders hold,
// and releases the State Store handles. After Activate it does nothing, as the
// retirer then owns the snapshot's resources; later calls do nothing either.
func (c *Compiled) Discard() {
	if !c.state.CompareAndSwap(0, 2) {
		return
	}
	c.opened.release()
}

// resources are what one compile opened: the Filters it built that the
// previous snapshot does not hold, the supergraphs of its Routes, the Upstream
// set, what the calls to LLM providers hold, which is the credentials, the
// connections and what the snapshot names of the Node's model routing, and the
// State Store handles. release closes them, Filters first, as the retirer does.
type resources struct {
	filters []io.Closer
	graphs  []io.Closer
	set     *upstream.Set
	models  []io.Closer
	handles manager.Handles
	log     *slog.Logger
}

// release closes every Filter, the supergraphs, the set, what the calls to LLM
// providers hold and the handles. A panic of one is logged, and the rest are
// still closed.
func (r *resources) release() {
	for _, c := range slices.Backward(r.filters) {
		r.contain("filter", c.Close)
	}
	r.filters = nil
	for _, c := range r.graphs {
		r.contain("supergraph", c.Close)
	}
	r.graphs = nil
	if r.set != nil {
		r.contain("upstreams", r.set.Close)
		r.set = nil
	}
	for _, c := range r.models {
		r.contain("model calls", c.Close)
	}
	r.models = nil
	r.contain("state store handles", func() error { r.handles.Release(); return nil })
	r.handles = manager.Handles{}
}

// contain runs end, which closes part, and logs its panic instead of raising it,
// so one faulty part never keeps the others open.
func (r *resources) contain(part string, end func() error) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		r.log.Error("a part of a discarded snapshot panicked while closing", append([]any{"part", part}, faultlog.Attrs(f)...)...)
	})
	_ = end()
}

// Compile compiles one Revision. It returns the Compiled snapshot; or,
// for a Revision a step of the validation gate refuses, that step's
// findings, sorted as diagnostics, every one an RZ-CFG error, with
// ErrTransient beside them when none reproduces from the Revision; or an
// error for ctx (the compile deadline), which is a *BuildingError when it ended
// builds of Filters, an Input without a Revision or a Gateway
// (ErrInput), or a fault of the release, such as an error without an RZ
// code. A panic reaches the caller on its goroutine. On every outcome but
// success the compile has closed what it opened, keeping the Filters the
// previous snapshot shares.
func (c *Compiler) Compile(ctx context.Context, in Input) (*Compiled, diag.List, error) {
	v := in.Validated
	if v == nil || v.Bundle == nil {
		return nil, nil, fmt.Errorf("%w: no validated Revision", ErrInput)
	}
	b, err := c.newBuild(in)
	if err != nil {
		return nil, nil, err
	}
	// Step 7: refuse every feature this release does not serve.
	if ds, err := c.serve(v, b.loc); err != nil || len(ds) > 0 {
		return nil, ds, err
	}
	done := false
	defer func() { //nolint:contextcheck // released State Store handles close on the manager's own goroutines, past the compile.
		if !done {
			b.opened.release()
		}
	}()
	b.collect()
	// Step 1 for what the Revision names in a registry: fetch and verify
	// each pinned image and each policy artifact, hand the image to its
	// field, compile the bundle, and check the engines' Revision-wide
	// ceiling.
	if ds, err := b.fetch(ctx); err != nil || len(ds) > 0 {
		return nil, ds, err
	}
	// Step 9: resolve every secretRef and open the State Store handles.
	if ds, err := b.resolve(ctx); err != nil || len(ds) > 0 {
		return nil, ds, err
	}
	if ds, err := b.stores(ctx); err != nil || len(ds) > 0 {
		return nil, ds, err
	}
	// Step 10: compile Filters, Upstreams, Routes, Routers and event sources.
	if ds, err := b.compile(ctx); err != nil || len(ds) > 0 {
		return nil, ds, err
	}
	out := b.result()
	done = true
	return out, nil, nil
}

// effectiveTimeout returns a Policy's effective stateStoreTimeout:
// spec.stateStoreTimeout, else the Gateway's stateStore.timeout default.
func effectiveTimeout(p *v1alpha1.Policy, def time.Duration) time.Duration {
	if p.Spec.StateStoreTimeout != nil {
		return time.Duration(*p.Spec.StateStoreTimeout)
	}
	return def
}
