// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/fips140"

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
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/reload"
	"github.com/ravindu-rev/ruralz/internal/sdnotify"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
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
	}
}

// graphEngine returns what the supergraphs of every Revision share. What it runs ends
// with the Node, and not with ctx, the context of its start.
func (n *node) graphEngine(ctx context.Context) *graphql.Engine {
	own, end := context.WithCancel(context.WithoutCancel(ctx))
	n.onClose(end)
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

// adminProbe returns the admin server's watchdog probe over the admin
// socket the Node serves, which pins the admin TLS certificate when the
// Node has one (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "Handover under systemd").
func (n *node) adminProbe() sdnotify.Probe {
	return sdnotify.HealthzProbe(n.adminSock.Addr, n.adminTLS)
}
