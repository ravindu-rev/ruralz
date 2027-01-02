// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/manager"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Serve is the serve check, step 7 of the validation gate, on its own:
// every resource of v, a Revision pl produced, against pl's served-feature
// table and Policy type registry, each RZ-CFG-040 finding located through
// files (pipeline.Result.Files; nil locates it by its resource's own
// source), exactly as Compile reports them. It needs none of the Node's
// other parts, so the configuration conformance suite runs the Node's
// serve check in process. v must hold a Bundle; for anything else it is
// ErrInput.
func Serve(pl *pipeline.Pipeline, v *hub.Validated, files *tree.FileTable) (diag.List, error) {
	if pl == nil || v == nil || v.Bundle == nil {
		return nil, fmt.Errorf("%w: Serve needs a pipeline and a validated Revision", ErrInput)
	}
	return pl.Unserved(v.Bundle, files)
}

// serve is the serve check, step 7 of the validation gate: every resource
// of v, whether a Route reaches it or not, against what the release serves
// (pipeline.Pipeline.Unserved, which ruralz warns from), against the message
// brokers that the Node has clients for, and those that it can read from for the event
// sources, and, on a Node in FIPS 140-3 mode, against what that mode excludes. It returns
// every RZ-CFG-040 finding, sorted.
func (c *Compiler) serve(v *hub.Validated, loc locator) (diag.List, error) {
	out, err := c.d.Pipeline.Unserved(v.Bundle, loc.files)
	if err != nil {
		return out, err
	}
	refused := func(r *hub.Resource, path diag.Path) bool {
		return slices.ContainsFunc(out, func(d diag.Diagnostic) bool {
			return d.Resource != nil && *d.Resource == *r.ResourceID() && d.Path.String() == path.String()
		})
	}
	for _, r := range v.Bundle.Resources() {
		if u, ok := hub.Object[v1alpha1.Upstream](r); ok && u != nil {
			protocol, path := u.Spec.Protocol, specPath("protocol")
			if brokermsg.IsBroker(protocol) && !c.d.Upstreams.HasClient(protocol) && !refused(r, path) {
				out = append(out, loc.finding(registry.CodeUnserved, r, path, fmt.Errorf("%w %s", errNoClient, protocol)))
			}
		}
		if gw, ok := hub.Object[v1alpha1.Gateway](r); ok && gw != nil && !refused(r, specPath("eventSources")) {
			for _, src := range gw.Spec.EventSources {
				u, ok := v.Bundle.Upstream(src.Upstream)
				if ok && !c.consumes(u.Spec.Protocol) {
					path := specPath("eventSources").Append(diag.Keyed("name", src.Name), diag.Field("upstream"))
					out = append(out, loc.finding(registry.CodeUnserved, r, path, fmt.Errorf("%w %s", errNoConsumer, u.Spec.Protocol)))
				}
			}
		}
		if c.d.FIPS {
			for _, path := range http3Fields(r) {
				out = append(out, loc.finding(registry.CodeUnserved, r, path, errFIPS))
			}
		}
	}
	out.Sort()
	return out, nil
}

// consumes reports whether the Node has a consumer for the protocol of an event source.
func (c *Compiler) consumes(p v1alpha1.UpstreamProtocol) bool {
	return c.d.HasConsumer != nil && c.d.HasConsumer(p)
}

// errNoClient is the finding of an Upstream whose message broker the Node cannot talk to,
// and errNoConsumer that of an event source whose broker it cannot read from.
var (
	errNoClient   = errors.New("this build has no client for the protocol")
	errNoConsumer = errors.New("this build has no consumer for the protocol")
)

// errFIPS is the finding of a field that asks for HTTP/3 on a Node in FIPS
// 140-3 mode: quic-go protects the first packets of a connection outside
// the validated module (docs/engineering/01-tech-stack-and-libraries.md
// "FIPS build").
var errFIPS = errors.New("HTTP/3 is not served in FIPS 140-3 mode")

// http3Fields returns the fields of r that ask for HTTP/3: http3 of a
// listener and httpVersion of an Upstream.
func http3Fields(r *hub.Resource) []diag.Path {
	var out []diag.Path
	if gw, ok := hub.Object[v1alpha1.Gateway](r); ok && gw != nil {
		for _, l := range gw.Spec.Listeners {
			if l.HTTP3 != nil && *l.HTTP3 {
				out = append(out, specPath("listeners").Append(diag.Keyed("name", l.Name), diag.Field("http3")))
			}
		}
	}
	if u, ok := hub.Object[v1alpha1.Upstream](r); ok && u != nil {
		if v := u.Spec.HTTPVersion; v != nil && *v == v1alpha1.UpstreamHTTPVersionHTTP3 {
			out = append(out, specPath("httpVersion"))
		}
	}
	return out
}

// resolve resolves every secretRef of the Revision, step 9 of the
// validation gate: each use the pipeline found (hub.Validated.Secrets)
// and, for a Gateway without stateStore, RURALZ_STATE_STORE_URL when the
// variable is set, a use at the Gateway's spec; unset or blank, the
// memory driver serves (manager.SpecOf). It returns every failing use
// (RZ-CFG-026, or RZ-CFG-042 for a State Store URL without credentials),
// sorted; ctx's error when it ended meanwhile.
func (b *build) resolve(ctx context.Context) (diag.List, error) {
	uses := make([]secret.Use, 0, len(b.v.Secrets)+1)
	for _, s := range b.v.Secrets {
		u := secret.Use{Ref: secret.RefOf(s.Ref), Resource: s.Resource, Path: s.Path, Loc: s.Loc, Kind: s.Kind}
		if u.Loc == (diag.Location{}) {
			if r, ok := b.b.Get(hub.ID{Kind: v1alpha1.Kind(s.Resource.Kind), Name: s.Resource.Name}); ok {
				u.Loc = b.loc.at(r, s.Path)
			}
		}
		uses = append(uses, u)
	}
	if b.gw.Spec.StateStore == nil {
		// A blank value is unset, as manager.SpecOf reads it.
		if v, ok := b.c.lookupEnv(manager.EnvStateStoreURL); ok && strings.Trim(v, " \t\r\n") != "" {
			uses = append(uses, secret.Use{
				Ref: manager.EnvRef(), Resource: *b.gwRes.ResourceID(), Path: specPath(),
				Loc: b.loc.at(b.gwRes, specPath()), Kind: secret.KindStateStoreURL,
			})
		}
	}
	st, ds := b.c.d.Secrets.Resolve(ctx, uses)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if st == nil || ds.HasErrors() {
		if len(ds) == 0 {
			return nil, errors.New("compile: the secret resolver returned neither a Store nor a finding")
		}
		ds.Sort()
		return ds, nil
	}
	b.secrets = st
	return nil, nil
}

// stores acquires the snapshot's State Store handles, the end of step 9:
// Gateway spec.stateStore resolved with the secret table, one new handle
// per role. An opener's refusal, a URL the transport rules refuse
// (RZ-CFG-042), one that does not fit its topology or a TLS value that
// does not load (RZ-CFG-026), or a client certificate without its key
// (RZ-CFG-005), is a finding at the connection's block: spec.stateStore,
// or spec.stateStore.cache for the cache connection; at spec without
// stateStore, when RURALZ_STATE_STORE_URL is refused.
func (b *build) stores(ctx context.Context) (diag.List, error) {
	spec, err := manager.SpecOf(b.gw.Spec.StateStore, b.secrets)
	if err != nil {
		// The schema, stage H (the zone map hosts) and the resolution rule
		// out every SpecOf error.
		return nil, fmt.Errorf("compile: stateStore: %w", err)
	}
	spec.Limits, spec.Caches, spec.Semantic = b.limitPolicies, b.cachePolicies, b.semantic
	// A Node that is its own State Store keeps room for the counters.
	b.sharedStore = spec.Main.Driver == statestore.DriverRedis && spec.Cache == nil
	hs, err := b.c.d.StateStores.Acquire(ctx, spec)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		code, ok := findingCode(err)
		if !ok {
			return nil, fmt.Errorf("compile: open the State Store: %w", err)
		}
		path := specPath("stateStore")
		var oe *manager.OpenError
		switch {
		case b.gw.Spec.StateStore == nil:
			path = specPath()
		case errors.As(err, &oe) && oe.Role == statestore.RoleCache:
			path = specPath("stateStore", "cache")
		}
		return diag.List{b.loc.finding(code, b.gwRes, path, err)}, nil
	}
	b.opened.handles = hs
	return nil, nil
}
