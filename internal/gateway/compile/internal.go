// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// headerAuthorization is the header field the auth.jwt and auth.basic Policies
// read, in canonical form.
const headerAuthorization = "Authorization"

// revision returns the display form of the Revision's digest, "" for a
// Revision without one.
func (b *build) revision() string {
	if b.v.Revision.Digest.IsZero() {
		return ""
	}
	return b.v.Revision.Digest.Short()
}

// internalRequests gives every Route whose chain holds a Filter that makes
// internal requests (filter.Dispatcher) the Routes these are for, each with
// the header fields its Policies authenticate the client by
// (docs/architecture/03-data-plane.md "Internal requests").
func (b *build) internalRequests() {
	byName := make(map[string]*snapshot.Route, len(b.routes))
	for _, rt := range b.routes {
		byName[rt.Name] = rt
	}
	for _, rt := range b.routes {
		for _, p := range rt.Chain.Policies {
			d, ok := p.Filter.(filter.Dispatcher)
			if !ok {
				continue
			}
			if rt.Internal == nil {
				rt.Internal = &snapshot.Internal{Targets: map[string][]string{}}
			}
			for _, name := range d.Targets() {
				if t := byName[name]; t != nil && servesInternal(t) {
					rt.Internal.Targets[name] = b.credentialFields(name)
				}
			}
		}
		if in := rt.Internal; in != nil {
			for _, fields := range in.Targets {
				in.Keep = append(in.Keep, fields...)
			}
			slices.Sort(in.Keep)
			in.Keep = slices.Compact(in.Keep)
		}
	}
}

// servesInternal reports whether rt can answer an internal request: an HTTP
// exchange whose response comes from the Route's Upstreams. These are http ones, grpc
// ones where the Route makes gRPC calls of its requests, or graphql ones where it runs a
// fixed operation, so that it has no Decoder to read the operations of clients with.
// Validation holds the targets of an ai.mcp Policy to that already (RZ-CFG-060).
func servesInternal(rt *snapshot.Route) bool {
	if rt.Forward == nil || rt.Calls != nil {
		return false
	}
	switch rt.Protocol {
	case v1alpha1.UpstreamProtocolHTTP:
		return true
	case v1alpha1.UpstreamProtocolGRPC:
		return rt.Transcoder != nil
	case v1alpha1.UpstreamProtocolGraphQL:
		return rt.Decoder == nil
	default:
		return false
	}
}

// credentialFields returns the header fields, in canonical form, that
// authenticate a client to the Route: Authorization, and the config.header of
// each auth.api-key Policy of its effective chain.
func (b *build) credentialFields(route string) []string {
	out := []string{headerAuthorization}
	ch := b.v.Chains[route]
	if ch == nil {
		return out
	}
	for _, e := range distinct(&ch.Client) {
		if e.Type != v1alpha1.PolicyTypeAuthAPIKey {
			continue
		}
		r, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: e.Policy})
		if r == nil {
			continue
		}
		var configured *string
		if c, ok := r.Config.(*v1alpha1.AuthAPIKeyConfig); ok && c != nil {
			configured = c.Header
		}
		if k := http.CanonicalHeaderKey(auth.APIKeyHeader(configured)); !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}
