// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
)

// componentRollout is the process-log component of the Rollout engine.
const componentRollout = "rollout"

// rolloutService builds r.rollouts, the engine of promotions, Rollouts,
// Drift, the published Node counts and the online key rotation, and returns
// its service, which runs on the leader
// (docs/architecture/04-control-plane-and-gitops.md "Rollout states").
func (r *replica) rolloutService() (service, error) {
	o, err := r.rolloutOptions()
	if err != nil {
		return service{}, err
	}
	if r.rollouts, err = rollout.New(o); err != nil {
		return service{}, err
	}
	return service{name: "rollout", lead: r.rollouts.Lead}, nil
}

// rolloutOptions returns what the engine works with. It sees Nodes through
// r.live, fetches artifacts through r.sources and keeps an online key until
// r.revocations signs nothing with it, so their services come before its.
func (r *replica) rolloutOptions() (rollout.Options, error) {
	compiler, err := r.rolloutCompiler()
	if err != nil {
		return rollout.Options{}, err
	}
	return rollout.Options{
		Store: r.store, Keys: r.keys, Live: r.live, Signs: r.revocations.Signs, Compiler: compiler, Prometheus: r.prometheus, Newest: r.newestBinary,
		Replica: r.id, Meter: r.rt.Meter(), Tracer: r.rt.Tracer(), Clock: r.clk, Logger: r.rt.Logger(componentRollout),
	}, nil
}

// rolloutCompiler returns the configuration pipeline every binary builds,
// which reproduces the NACKs of Nodes, those about a Plugin or policy
// artifact or pinned content included, and compares the Revisions of a
// revert.
func (r *replica) rolloutCompiler() (rollout.Compiler, error) {
	c, err := cel.New()
	if err != nil {
		return nil, fmt.Errorf("rollout: %w", err)
	}
	return rollout.NewCompiler(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(),
		Plugins: pluginhost.Checker{Clock: r.clk}, CEL: c, Now: r.clk.Now,
		PluginArtifacts: r.sources.registries.Plugins(), PolicyArtifacts: r.sources.registries.Policies(),
		Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(), PinnedImages: r.sources.registries.Pinned(),
	}, r.store)
}

// prometheus returns the store that external Rollout gates query, as the
// process configuration in force names it.
func (r *replica) prometheus() rollout.Prometheus {
	p := r.cfg.Load().Metrics.Prometheus
	return rollout.Prometheus{URL: p.URL, CAFile: p.CAFile, TokenFile: p.TokenFile}
}

// newestBinary returns the version of the newest Ruralz Control binary that
// serves, this one or that of a replica reporting to this leader: during an
// upgrade the first N replica already makes the N-1 Nodes the older ones
// (docs/engineering/04-release-versioning-and-compatibility.md "Version
// skew").
func (r *replica) newestBinary() controlstore.Version {
	newest, _ := controlstore.ParseVersion(buildinfo.Get().Version)
	for _, l := range r.store.LiveReports() {
		if v, err := controlstore.ParseVersion(l.BinaryVersion); err == nil && v.Compare(newest) > 0 {
			newest = v
		}
	}
	return newest
}
