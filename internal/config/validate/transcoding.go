// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"context"
	"errors"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Descriptors returns the descriptor set that the Upstream up of b pins, the value that
// the hook of hub.PinnedDescriptors gave, or nil for an Upstream without one and while its
// content is not at hand (hub.Bundle.PinnedValue).
func Descriptors(b *hub.Bundle, up *v1alpha1.Upstream) *transcode.Shared {
	if up.Spec.GRPC == nil {
		return nil
	}
	v, _ := b.PinnedValue(hub.PinnedDescriptors, up.Spec.GRPC.Descriptors)
	shared, _ := v.(*transcode.Shared)
	return shared
}

// Reach returns what the criteria of the Route rt, in the Bundle b with the Gateway
// gw, say about the requests that the google.api.http rules of its Upstreams read
// (docs/architecture/07-multi-protocol.md "What a Route reaches"). A path or grpc
// criterion says nothing about them where a Policy of the Route may write another path
// first. Validation and the snapshot compiler of a Node both go by it.
func Reach(b *hub.Bundle, reg *registry.Registry, gw *v1alpha1.Gateway, rt *v1alpha1.Route) *reach.Route {
	c := routematch.CriteriaOf(&rt.Spec.Match)
	if (c.Path != nil || c.GRPC != nil) && RewritesPath(b, reg, gw, rt) {
		c.Path, c.GRPC = nil, nil
	}
	return reach.New(&c)
}

// RewritesPath reports whether a Policy of the client leg of the Route rt, in the Bundle
// b with the Gateway gw, is a transform.request that writes the path.
func RewritesPath(b *hub.Bundle, reg *registry.Registry, gw *v1alpha1.Gateway, rt *v1alpha1.Route) bool {
	return len(clientPolicies(b, reg, gw, rt, func(r *hub.Resource) bool {
		c, ok := r.Config.(*v1alpha1.TransformRequestConfig)
		return ok && c != nil && slices.ContainsFunc(c.Set, func(s v1alpha1.TransformRequestSet) bool {
			return s.Target == v1alpha1.TransformRequestTargetPath
		})
	})) > 0
}

// clientPolicies returns the Policies among those of the client leg of the Route rt, in the
// Bundle b with the Gateway gw, that keep accepts, or all of them for a nil keep: the
// Route's own, then those of the Gateway that the Route neither excludes nor replaces in
// their slot
// (docs/architecture/02-configuration-model.md "Attachment and precedence").
func clientPolicies(b *hub.Bundle, reg *registry.Registry, gw *v1alpha1.Gateway, rt *v1alpha1.Route, keep func(r *hub.Resource) bool) []*hub.Resource {
	sp := &rt.Spec
	var out []*hub.Resource
	kept := func(name string) *hub.Resource {
		if r, _ := b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: name}); r != nil && (keep == nil || keep(r)) {
			return r
		}
		return nil
	}
	for _, ref := range sp.Policies {
		if r := kept(ref.Name); r != nil {
			out = append(out, r)
		}
	}
	if gw == nil {
		return out
	}
	slot := func(name string) string {
		p, ok := b.Policy(name)
		if !ok || p == nil {
			return ""
		}
		e, ok := reg.Lookup(p.Spec.Type)
		if !ok {
			return ""
		}
		return e.EffectiveSlot(p)
	}
	for _, g := range gw.Spec.Policies {
		r := kept(g.Name)
		if r == nil || slices.ContainsFunc(sp.ExcludePolicies, func(x v1alpha1.PolicyRef) bool { return x.Name == g.Name }) {
			continue
		}
		if s := slot(g.Name); !slices.ContainsFunc(sp.Policies, func(own v1alpha1.PolicyRef) bool { return slot(own.Name) == s }) {
			out = append(out, r)
		}
	}
	return out
}

// transcoding checks that the descriptors of its Upstreams serve a Route that
// transcodes (docs/architecture/07-multi-protocol.md "Validation rules"),
// RZ-CFG-061: one that sends requests with HTTP criteria to grpc Upstreams, or the
// calls of match.grpc to http ones. Each Upstream pins a set whose google.api.http
// rules hold, and the Route reaches a unary method by one of them. A set that is not
// at hand proves nothing: that of an image is there at the online stage and at a
// Node's activation, and one that cannot be read is a finding of its own.
func (u *unit) transcoding(ctx context.Context, rt *v1alpha1.Route, t *routeTarget) {
	calls := rt.Spec.Match.GRPC != nil
	say := "which call an HTTP request is"
	switch {
	case !calls && t.protocol == v1alpha1.UpstreamProtocolGRPC:
	case calls && t.protocol == v1alpha1.UpstreamProtocolHTTP:
		say = "which HTTP request a call is"
	default:
		return
	}
	at := specPath(diag.Field("upstreams"))
	ts := make([]*transcode.Transcoder, 0, len(rt.Spec.Upstreams))
	pins := make([][]diag.Related, 0, len(rt.Spec.Upstreams))
	for _, e := range rt.Spec.Upstreams {
		u.w.charge(1)
		r, _ := u.ix.lookup(v1alpha1.KindUpstream, e.Name)
		up, ok := hub.Object[v1alpha1.Upstream](r)
		if !ok || up == nil {
			return
		}
		entry := at.Append(diag.Keyed("name", e.Name))
		if up.Spec.GRPC == nil || up.Spec.GRPC.Descriptors == nil {
			u.report(CodeTranscoding, entry, "Upstream "+quote(e.Name)+" pins no grpc.descriptors, whose google.api.http rules say "+say,
				"pin a FileDescriptorSet of the services as grpc.descriptors", []diag.Related{{Location: r.Source.Start, Message: "declared in"}})
			continue
		}
		pinned := []diag.Related{{
			Location: u.l.newFinder(r, u.w).path(specPath(diag.Field("grpc"), diag.Field("descriptors"))), Message: "descriptors pinned in",
		}}
		by, err := u.ix.transcoder(ctx, up)
		if err != nil {
			u.unusable(entry, err, pinned)
		}
		if by != nil {
			ts, pins = append(ts, by), append(pins, pinned)
		}
	}
	if len(ts) < len(rt.Spec.Upstreams) || u.ix.badMatch[u.idx] {
		return
	}
	if !calls {
		if _, err := u.v.forward(u.ix, u.r.Name, rt, ts); err != nil {
			u.unusable(at, err, pins[0])
		}
		return
	}
	by := Reach(u.ix.bundle, u.v.reg, u.ix.gw, rt)
	if _, err := transcode.NewReverse(by, ts...); err != nil {
		// Each Upstream gets requests by its own rules, so the finding may be about
		// those of another than the first.
		of := slices.IndexFunc(ts, func(t *transcode.Transcoder) bool {
			_, alone := transcode.NewReverse(by, t)
			return alone != nil && alone.Error() == err.Error()
		})
		u.unusable(at, err, pins[max(of, 0)])
	}
}

// unusable reports err, why the descriptors pinned at related serve a Route nothing,
// at at. Any other error is that of a run that ended.
func (u *unit) unusable(at diag.Path, err error, related []diag.Related) {
	if e, ok := errors.AsType[*httprule.Error](err); ok {
		u.report(CodeTranscoding, at, e.Msg, e.Hint, related)
	}
}
