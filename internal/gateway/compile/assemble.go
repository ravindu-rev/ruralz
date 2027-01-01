// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// compile is step 10 of the validation gate: the Gateway settings, the
// metric label sets of what some Route reaches, the Upstream runtimes,
// the Filters, the Routes and the Routers. Every refusal of the step is a
// finding, so the step returns them all, sorted; ctx's error or a fault
// ends it at once.
func (b *build) compile(ctx context.Context) (diag.List, error) {
	b.prepare()
	if err := b.responseGates(ctx); err != nil {
		return nil, err
	}
	plan, err := b.c.d.Meter.Admit(b.shape())
	if err != nil {
		return nil, fmt.Errorf("compile: admit the metric label sets: %w", err)
	}
	b.plan = plan
	if err := b.compileGateway(); err != nil {
		return nil, err
	}
	if err := b.compileModels(); err != nil {
		return nil, err
	}
	cfgs, ok, err := b.upstreamConfigs()
	if err != nil {
		return nil, err
	}
	if err := b.buildFilters(ctx); err != nil {
		return nil, err
	}
	if ok {
		set, err := b.c.d.Upstreams.Compile(ctx, upstream.Input{Upstreams: cfgs, Secrets: b.secrets, TrustedProxies: b.gateway.TrustedProxies})
		switch {
		case err == nil:
			b.set, b.opened.set = set, set
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			return nil, err
		default:
			if err := b.refuseUpstreams(err); err != nil {
				return nil, err
			}
		}
		if err := b.bindModels(); err != nil {
			return nil, err
		}
	}
	b.legChains = map[string]*snapshot.LegChain{}
	whens, err := b.compileRoutes(ctx)
	if err != nil {
		return nil, err
	}
	if err := b.compileRouters(whens); err != nil {
		return nil, err
	}
	if len(b.findings) > 0 {
		b.findings.Sort()
		// A Policy refused alike at two attachments is one finding.
		ds := slices.CompactFunc(b.findings, sameFinding)
		if !b.reproduces {
			return ds, ErrTransient
		}
		return ds, nil
	}
	b.invalidators()
	b.internalRequests()
	if b.listeners, err = b.compileListeners(); err != nil {
		return nil, err
	}
	if b.eventSources, err = b.compileEventSources(); err != nil {
		return nil, err
	}
	if b.digests, err = b.consumerDigests(); err != nil {
		return nil, err
	}
	b.warnings = b.warningsOf()
	b.upstreamConns = b.connectionsOf()
	return nil, nil
}

// refuseUpstreams records err, which Manager.Compile returned although Manager.Check
// passed every Upstream: a broker Upstream whose client takes no settings such as those of
// the Revision (upstream.RefusedError), each at its resource. Any other refusal is reported
// at the Gateway, its message naming the Upstream.
func (b *build) refuseUpstreams(err error) error {
	all := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		all = joined.Unwrap()
	}
	for _, err := range all {
		at := refusal{res: b.gwRes, path: specPath(), err: err}
		var refused *upstream.RefusedError
		if errors.As(err, &refused) {
			if res, ok := b.b.Get(hub.ID{Kind: v1alpha1.KindUpstream, Name: refused.Upstream}); ok {
				at.res, at.err = res, refused.Err
			}
		}
		if err := b.refuse(at); err != nil {
			return err
		}
	}
	return nil
}

// sameFinding reports whether two findings read the same.
func sameFinding(a, b diag.Diagnostic) bool { return bytes.Equal(a.AppendText(nil), b.AppendText(nil)) }

// upstreamConfigs returns the configuration of every reached Upstream,
// with its compiled hashKey, retryOn, failureWhen and expressions of messaging and
// its metric handles, checked as the Upstream layer would compile it
// (upstream.Manager.Check): for an ai Upstream that of each candidate of its models
// (candidateConfigs). It notes the Upstreams whose messages read the body of a request
// (bodyReaders). ok is false when it recorded a refusal, here or before (compileModels),
// which leaves the Upstream set uncompiled.
func (b *build) upstreamConfigs() (cfgs []upstream.Config, ok bool, err error) {
	ok = len(b.findings) == 0
	b.bodyReaders = map[string]bool{}
	for _, name := range b.upstreams {
		res, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindUpstream, Name: name})
		u, isUp := hub.Object[v1alpha1.Upstream](res)
		if !isUp || u == nil {
			return nil, false, fmt.Errorf("compile: Upstream %q has no typed view", name)
		}
		published, read := b.read[name]
		cfg := upstream.Config{
			Upstream: u, Repeatable: b.repeatable(u, name), Metrics: b.plan.Upstream(name), Read: read, ReadOnly: read && !published,
		}
		compiled := true
		program := func(place expr.PlaceID, src string, path diag.Path) expr.Program {
			prg, iss := b.builder.Compile(expr.Site{Place: place}, src)
			if prg == nil {
				compiled = false
				if rerr := b.refuse(refusal{res: res, path: path, err: celError(iss)}); rerr != nil {
					err = rerr
				}
			}
			return prg
		}
		if lb := u.Spec.LoadBalancing; lb != nil && lb.HashKey != "" {
			cfg.HashKey = program(expr.PlaceHashKey, lb.HashKey, specPath("loadBalancing", "hashKey"))
		}
		if r := u.Spec.Retries; r != nil && r.RetryOn != "" {
			cfg.RetryOn = program(expr.PlaceRetryOn, r.RetryOn, specPath("retries", "retryOn"))
		}
		if cb := u.Spec.CircuitBreaker; cb != nil && cb.FailureWhen != "" {
			cfg.FailureWhen = program(expr.PlaceFailureWhen, cb.FailureWhen, specPath("circuitBreaker", "failureWhen"))
		}
		if m := u.Spec.Messaging; m != nil {
			cfg.Messaging = messagingOf(m, program)
			cfg.Messaging.MaxBodyBytes = b.limits.MaxRequestBodyBytes
			b.bodyReaders[name] = cfg.Messaging.ReadsBody()
		}
		if err != nil {
			return nil, false, err
		}
		if !compiled {
			ok = false
			continue
		}
		of := []upstream.Config{cfg}
		if u.Spec.Protocol == v1alpha1.UpstreamProtocolAI {
			of = b.candidateConfigs(cfg)
		}
		for i := range of {
			if cerr := b.c.d.Upstreams.Check(&of[i], b.secrets); cerr != nil {
				ok = false
				if rerr := b.refuse(refusal{res: res, path: specPath(), err: cerr}); rerr != nil {
					return nil, false, rerr
				}
				continue
			}
			cfgs = append(cfgs, of[i])
		}
	}
	return cfgs, ok, nil
}

// messagingOf compiles the expressions of a broker Upstream with program, which takes the
// place of one, its source and its path (docs/architecture/07-multi-protocol.md
// "Publishing from HTTP").
func messagingOf(m *v1alpha1.Messaging, program func(expr.PlaceID, string, diag.Path) expr.Program) *upstream.Messaging {
	at := func(place expr.PlaceID, src string, fields ...string) expr.Program {
		if src == "" {
			return nil
		}
		return program(place, src, specPath(fields...))
	}
	out := &upstream.Messaging{
		Topic:     at(expr.PlaceMessagingTopic, m.TopicExpression, "messaging", "topicExpression"),
		Key:       at(expr.PlaceMessagingKey, m.Key, "messaging", "key"),
		MessageID: at(expr.PlaceMessagingID, m.MessageID, "messaging", "messageId"),
		Headers:   make(map[string]expr.Program, len(m.Headers)),
	}
	for _, name := range slices.Sorted(maps.Keys(m.Headers)) {
		if prg := at(expr.PlaceMessagingHeaders, m.Headers[name], "messaging", "headers", name); prg != nil {
			out.Headers[name] = prg
		}
	}
	return out
}

// result assembles the compiled snapshot. Its Resources hold what the calls to
// AIProviders do, the Upstream set, the supergraphs of its Routes and every
// Filter that holds resources, those the previous snapshot shares included, so
// each stays open while a snapshot holding it lives; the retirer closes each
// instance once, from the last to the first (internal/gateway/retire).
func (b *build) result() *Compiled {
	hs := b.opened.handles
	res := slices.Clone(b.opened.models)
	res = append(res, b.set)
	if len(b.sharers) > 0 {
		// The shared connections are of the Upstream set, and end before it.
		res = append(res, b.sharers)
	}
	res = append(res, b.opened.graphs...)
	res = append(res, b.closers()...)
	s := &snapshot.Snapshot{
		Revision: b.v.Revision, Validated: b.v, Gateway: b.gateway, Listeners: b.listeners, EventSources: b.eventSources,
		Routers: b.routers, Routes: b.routes, Documents: b.matchDocuments(), Consumers: b.consumers, ConsumerDigests: b.digests,
		Programs: b.builder.Build(),
		Metrics:  b.plan, LegChains: b.legChains, Legs: b.set, MirrorLegs: b.set, Letters: b.set,
		StateStore: hs.Main, CacheStore: hs.Cache, Resources: res,
		EngineMemoryBytes: b.engineUsage.MemoryBytes, EngineEntities: b.engineUsage.Entities,
		PluginTimeout: b.pluginTimeout(),
	}
	retainer, _ := b.c.d.PolicyArtifacts.(Retainer)
	return &Compiled{
		Snapshot: s, Secrets: b.secrets, Upstreams: b.set, Warnings: b.warnings,
		UpstreamConnections: b.upstreamConns, resolver: b.c.d.Secrets, opened: b.opened,
		Artifacts: Artifacts{Plugins: b.pluginsRun(), Policies: b.artifacts},
		retained:  slices.Concat(b.artifacts, pluginImages(b.b), pinnedNames(b.b)), retainer: retainer,
	}
}

// pluginsRun returns the images of the Plugins whose Policies some Route runs,
// on its client leg or on an Upstream leg, sorted, each once: those the compile
// loaded.
func (b *build) pluginsRun() []string {
	var out []string
	for _, a := range b.atts {
		if a.pol.Spec.Type != v1alpha1.PolicyTypePlugin {
			continue
		}
		if pl, ok := b.b.Plugin(a.pol.Spec.Plugin); ok {
			out = append(out, pl.Spec.Image)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// pluginTimeout returns the largest limits.timeout of the Plugins whose
// Policies some Route runs, on its client leg or on an Upstream leg; 0
// without one.
func (b *build) pluginTimeout() time.Duration {
	var longest time.Duration
	for _, a := range b.atts {
		if a.pol.Spec.Type != v1alpha1.PolicyTypePlugin {
			continue
		}
		if pl, ok := b.b.Plugin(a.pol.Spec.Plugin); ok {
			longest = max(longest, pluginhost.TimeoutOf(&pl.Spec))
		}
	}
	return longest
}

// pluginImages returns the image of every Plugin of b, in canonical order:
// the Plugin artifacts the cache keeps beside the policy artifacts.
func pluginImages(b *hub.Bundle) []string {
	var out []string
	for _, r := range b.Resources() {
		if r.Kind != v1alpha1.KindPlugin {
			continue
		}
		if pl, ok := hub.Object[v1alpha1.Plugin](r); ok && pl != nil {
			out = append(out, pl.Spec.Image)
		}
	}
	return out
}
