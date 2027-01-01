// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/fips140"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/isolation"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/device"
	"github.com/ravindu-rev/ruralz/internal/gateway/eventsource"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler"
	"github.com/ravindu-rev/ruralz/internal/gateway/reload"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/testmessage"
	"github.com/ravindu-rev/ruralz/internal/sdnotify"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// exchangeDeps are what every request of the Node shares: its buffer
// budget, the decoder of JSON bodies and its Region, which CEL reads as
// region.
func (n *node) exchangeDeps(dec exchange.Decoder) exchange.Deps {
	return exchange.Deps{Budget: n.budget, Decoder: dec, Region: n.s.Region}
}

// compileDeps are what the snapshot compiler builds every Revision with:
// the Node's parts and its Region, which it holds the allowedRegions of
// each AIModel against.
func (n *node) compileDeps(
	celc expr.Compiler, engine *composition.Engine, replayer filter.Replayer, models compile.ModelDeps,
) compile.Deps {
	return compile.Deps{
		Pipeline: n.pipe, CEL: celc, Filters: n.filters, Engines: checks.Engines(), PolicyArtifacts: n.artifacts,
		PinnedImages: n.artifacts.Pinned(), Descriptors: checks.Descriptors, Budget: n.budget, Secrets: n.res, LookupEnv: n.p.lookupEnv,
		StateStores: n.stores, Upstreams: n.ups, Composition: engine, Meter: n.rt.Meter(), Status: n.rt, Clock: n.clk,
		Logger: n.rt.Logger(componentCompile), Replayer: replayer, Region: n.s.Region, FIPS: fips140.Enabled(),
		Models: models, GraphQL: n.graphs,
		HasConsumer:  func(p v1alpha1.UpstreamProtocol) bool { return n.p.consumers[p] != nil },
		KeepsLetters: n.desk != nil,
	}
}

// eventSources returns the engine of the event sources. Their messages run through h as
// the requests of clients do, in the same buffer budget, and h publishes their dead
// letters.
func (n *node) eventSources(h *handler.Handler) *eventsource.Engine {
	c := eventsource.Config{
		Snapshots: n.retirer, Runner: h, Letters: h, Consumers: n.p.consumers, Budget: n.budget, Status: n.rt,
		Clock: n.clk, Rand: n.p.rand, Log: n.rt.Logger(componentEventSource), Grace: retire.DefaultGrace,
	}
	if n.desk != nil {
		n.fromDesk(&c)
	}
	return eventsource.New(c)
}

// graphEngine returns what the supergraphs of every Revision share. What it runs ends
// with the Node, and not with ctx, the context of its start.
func (n *node) graphEngine(ctx context.Context) *graphql.Engine {
	own, end := context.WithCancel(context.WithoutCancel(ctx))
	n.onClose("supergraphs", end)
	return graphql.NewEngine(own, graphql.EngineConfig{
		Clock: n.clk, Budget: n.budget, Units: n.units, Logger: n.rt.Logger(componentGraphQL),
	})
}

// modelDeps are what the calls to LLM providers take of the Node: the token
// registry of the auth.upstream-* Policies, which runs among the Components
// of the Filters, the egress guard of the token endpoints and of the calls
// of Policies, the MAC key, which also tags the IDs of the state that a
// provider stores, and the buffer budget.
func (n *node) modelDeps(guard *egress.Guard) (compile.ModelDeps, error) {
	keeper, err := isolation.NewKeeper(n.s.MACKey.Bytes())
	if err != nil {
		return compile.ModelDeps{}, err
	}
	d := compile.ModelDeps{
		Credentials: credential.Factory{Registry: n.credentials(), Guard: guard, NodeID: func() string { return n.id().String() }, Clock: n.clk},
		Keeper:      keeper, Budget: n.budget,
	}
	if n.p.roots != nil {
		d.Credentials.TLS = tlsconf.Client(n.p.roots)
	}
	return d, nil
}

// credentials returns the registry of the access tokens and the keyless AWS
// credentials that the Node fetches, which runs among the Components of the Filters.
func (n *node) credentials() *upstreamcred.Registry {
	for _, c := range n.filters.Components() {
		if r, ok := c.(*upstreamcred.Registry); ok {
			return r
		}
	}
	return nil
}

// budgetPart is the Node buffer budget as an activation switches it: right
// after the swap the budget takes the Revision's limits.maxBufferedBytes
// for new reservations and keeps the outstanding ones, so the budget is
// carried across Hot Reloads (body.Budget.SetTotal;
// docs/architecture/03-data-plane.md "Bounded resources").
type budgetPart struct{ budget *body.Budget }

// Prepare reads the Revision's limits.maxBufferedBytes; nothing can fail.
func (p budgetPart) Prepare(_ context.Context, next reload.Compiled) (reload.Switch, error) {
	return budgetSwitch{budget: p.budget, total: next.Snapshot().Gateway.Limits.MaxBufferedBytes}, nil
}

// budgetSwitch applies one Revision's total.
type budgetSwitch struct {
	budget *body.Budget
	total  int64
}

// Commit sets the total.
func (s budgetSwitch) Commit(context.Context) error {
	s.budget.SetTotal(s.total)
	return nil
}

// Abort keeps the running total.
func (budgetSwitch) Abort() {}

// sourcesPart brings the event sources in line with each Revision that becomes active.
// It comes behind budgetPart, since a source of Kafka takes its memory as it starts. A
// handover successor commits its Parts once the holder accepted it, so it takes no message
// before, and its sources read beside those of the holder until that one drains
// (docs/architecture/07-multi-protocol.md "Limits of an event source"). desk is nil for a
// Node whose sources read from brokers.
type sourcesPart struct {
	engine *eventsource.Engine
	desk   *testmessage.Desk
}

// Prepare has nothing to ready: the consumers of a source connect beside the activation,
// and a broker that is away refuses no Revision.
func (p sourcesPart) Prepare(context.Context, reload.Compiled) (reload.Switch, error) {
	return sourcesSwitch(p), nil
}

// sourcesSwitch tells the event sources of the new snapshot, and then the desk.
type sourcesSwitch sourcesPart

// Commit returns at once.
func (s sourcesSwitch) Commit(context.Context) error {
	s.engine.Refresh()
	if s.desk != nil {
		s.desk.Revised()
	}
	return nil
}

// Abort keeps the sources as they are.
func (sourcesSwitch) Abort() {}

// devicePart has the Node look at the connections of its MQTT listeners right
// after an activation: one whose sign-in does not hold by the new snapshot
// ends (docs/architecture/07-multi-protocol.md "MQTT listeners"). It stands
// behind the listeners, so a device that connects again finds the new one.
type devicePart struct{ devices *device.Server }

// Prepare has nothing to ready; nothing can fail.
func (p devicePart) Prepare(context.Context, reload.Compiled) (reload.Switch, error) { return p, nil }

// Commit says that another snapshot became current, without waiting for what
// comes of it.
func (p devicePart) Commit(context.Context) error {
	p.devices.Revised()
	return nil
}

// Abort leaves the connections alone.
func (devicePart) Abort() {}

// goAway is what the Drain does right after the listeners stopped accepting
// connections (drain.Config.GoAway): no further device signs in, and every
// stream and session of the Node, the connections of devices among them, hears
// of the Drain at a time of its own within window.
func (n *node) goAway(window time.Duration) {
	n.devices.Drain()
	n.streams.Drain(window)
}

// adminProbe returns the admin server's watchdog probe over the admin
// socket the Node serves, which pins the admin TLS certificate when the
// Node has one (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "Handover under systemd").
func (n *node) adminProbe() sdnotify.Probe {
	return sdnotify.HealthzProbe(n.adminSock.Addr, n.adminTLS)
}
