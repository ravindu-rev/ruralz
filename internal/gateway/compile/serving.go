// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/forward"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// serving is what a Route serves its requests with beside its Filter
// Chain: the Forwarder, Decoder, Upgrade and Calls of its snapshot.Route.
type serving struct {
	forward snapshot.Forwarder
	decoder snapshot.Decoder
	upgrade snapshot.Server
	calls   snapshot.Server
	// gate is set when a composition gates the client request body.
	gate bool
}

// gatesRequest reports whether what the Route serves with needs the client
// request body whole: its composition does, or its Decoder, which reads the
// request before the first onRequestBody Policy.
func (s serving) gatesRequest() bool { return s.gate || s.decoder != nil }

// protocolOf returns the protocol of a Route's upstreams, which validation
// holds to one protocol: that of the first entry, graphql for a supergraph,
// whose subgraphs are graphql Upstreams, and http for every other Route: a
// composition, whose steps go to http Upstreams or decode the model request
// they send themselves, a redirect, and a Route an ai.mcp Policy answers.
func (b *build) protocolOf(rt *v1alpha1.Route) v1alpha1.UpstreamProtocol {
	if g := rt.Spec.GraphQL; g != nil && g.Supergraph != nil {
		return v1alpha1.UpstreamProtocolGraphQL
	}
	if len(rt.Spec.Upstreams) > 0 {
		if u, ok := b.b.Upstream(rt.Spec.Upstreams[0].Name); ok {
			return u.Spec.Protocol
		}
	}
	return v1alpha1.UpstreamProtocolHTTP
}

// timeoutsOf returns the effective timeout of a Route of protocol p, and
// that of its requests that turn out to be a streamed gRPC call, a GraphQL
// subscription or a WebSocket session: spec.timeout for both, else, and for
// 0, the defaults computed from the protocol
// (docs/architecture/09-traffic-management-and-resilience.md "Deadlines"):
// 15 s, and 1 h for those operations and for every request of a websocket
// or ai Route.
func timeoutsOf(rt *v1alpha1.Route, p v1alpha1.UpstreamProtocol) (timeout, stream time.Duration) {
	if t := rt.Spec.Timeout; t != nil && *t > 0 {
		return time.Duration(*t), time.Duration(*t)
	}
	switch p {
	case v1alpha1.UpstreamProtocolWebSocket, v1alpha1.UpstreamProtocolAI:
		return resilience.DefaultStreamTimeout, resilience.DefaultStreamTimeout
	case v1alpha1.UpstreamProtocolGRPC, v1alpha1.UpstreamProtocolGraphQL:
		return resilience.DefaultRouteTimeout, resilience.DefaultStreamTimeout
	default:
		return resilience.DefaultRouteTimeout, resilience.DefaultRouteTimeout
	}
}

// servingOf returns what Route rt, resource res, of protocol p serves its
// requests with over the snapshot's Upstream set, or the refusal of its
// forwarder or its composition, at the field it is about.
//
// Each protocol the release serves has its case. Any other protocol never
// comes this far, since the serve check refused it with RZ-CFG-040; its
// Route would serve nothing, and the handler would answer its requests as
// an internal fault.
func (b *build) servingOf(rt *v1alpha1.Route, res *hub.Resource, p v1alpha1.UpstreamProtocol) (serving, *refusal) {
	switch p {
	case v1alpha1.UpstreamProtocolHTTP:
		if r := b.httpUnserved(rt, res); r != nil {
			return serving{}, r
		}
		return b.httpServing(rt, res)
	case v1alpha1.UpstreamProtocolWebSocket:
		return b.webSocketServing(rt, res)
	case v1alpha1.UpstreamProtocolGRPC:
		if r := b.grpcUnserved(rt, res); r != nil {
			return serving{}, r
		}
		return b.grpcServing(rt, res)
	case v1alpha1.UpstreamProtocolAI:
		return b.modelServing(rt), nil
	case v1alpha1.UpstreamProtocolGraphQL:
		return b.graphQLServing(rt, res)
	default:
		return serving{}, nil
	}
}

// webSocketServing returns the serving of a Route to websocket Upstreams: a
// Server of its upgrades, whose sessions each have the settings of the
// Upstream its weighted pick chose. It forwards nothing beside them, since
// the handler refuses a plain request.
func (b *build) webSocketServing(rt *v1alpha1.Route, res *hub.Resource) (serving, *refusal) {
	if len(rt.Spec.Upstreams) == 0 {
		return serving{}, nil
	}
	f, r := b.forwarderOf(rt, res)
	if r != nil {
		return serving{}, r
	}
	settings := make(map[string]websocket.Settings, len(rt.Spec.Upstreams))
	for _, to := range rt.Spec.Upstreams {
		if u, ok := b.b.Upstream(to.Name); ok {
			settings[to.Name] = websocket.SettingsOf(u.Spec.WebSocket)
		}
	}
	srv := b.c.webSockets.NewServer(websocket.Config{
		Route: rt.Metadata.Name, Forward: f, Upstreams: settings, MaxMessage: b.limits.MaxChunkBytes, Logger: b.c.log,
	})
	if srv.Shares() {
		b.sharers = append(b.sharers, srv)
	}
	return serving{upgrade: srv}, nil
}

// sharers are the Servers of a snapshot whose sessions share connections, which
// outlive them. They end all at once, so that a freed snapshot waits no longer for
// many Routes than for one.
type sharers []*websocket.Server

// Close implements io.Closer.
func (s sharers) Close() error {
	var ended sync.WaitGroup
	for _, srv := range s {
		ended.Go(func() { _ = srv.Close() })
	}
	ended.Wait()
	return nil
}

// forwarderOf returns the plain-upstreams forwarder of a Route.
func (b *build) forwarderOf(rt *v1alpha1.Route, res *hub.Resource) (*forward.Forwarder, *refusal) {
	f, err := forward.New(rt.Metadata.Name, rt.Spec.Upstreams, b.set, b.c.d.Rand)
	if err != nil {
		return nil, &refusal{res: res, path: specPath("upstreams"), err: err}
	}
	return f, nil
}

// httpServing returns the serving of an http Route: its composition, or
// the plain-upstreams forwarder. A Route with neither, which validation
// admits only with an ai.mcp Policy that answers every request, forwards
// nothing.
func (b *build) httpServing(rt *v1alpha1.Route, res *hub.Resource) (serving, *refusal) {
	if comp := rt.Spec.Composition; comp != nil {
		steps := b.modelSteps(rt)
		c, err := b.c.d.Composition.Compile(composition.Input{
			Route: rt.Metadata.Name, Composition: comp, Methods: rt.Spec.Match.Methods,
			Upstream: func(n string) (composition.Leg, bool) {
				if b.callsModels(n) {
					return steps, true
				}
				u, ok := b.set.Upstream(n)
				if !ok {
					return nil, false
				}
				return u, true
			},
			Builder: b.builder, Limits: b.limits,
		})
		if err != nil {
			return serving{}, &refusal{res: res, path: specPath("composition"), err: err}
		}
		out := serving{forward: c, gate: c.RequestGate()}
		if steps != nil {
			out.decoder = steps
		}
		return out, nil
	}
	if len(rt.Spec.Upstreams) == 0 {
		return serving{}, nil
	}
	f, r := b.forwarderOf(rt, res)
	if r != nil {
		return serving{}, r
	}
	return serving{forward: f}, nil
}

// httpUnserved returns the refusal of what the release does not serve on a Route
// to http Upstreams: gRPC calls, which would have to become HTTP requests, and a
// mirror that is a grpc Upstream, for which a request would have to become a call.
func (b *build) httpUnserved(rt *v1alpha1.Route, res *hub.Resource) *refusal {
	if rt.Spec.Match.GRPC != nil {
		return unserved(res, specPath("match", "grpc"), "gRPC calls go to grpc Upstreams only in this release")
	}
	for _, m := range rt.Spec.Mirrors {
		if u, ok := b.b.Upstream(m.Upstream); ok && u.Spec.Protocol == v1alpha1.UpstreamProtocolGRPC {
			return unserved(res, specPath("mirrors").Append(diag.Keyed("upstream", m.Upstream)),
				"Upstream "+m.Upstream+" has protocol grpc, and this release mirrors to http Upstreams only")
		}
	}
	return nil
}

// grpcUnserved returns the refusal of what the release does not serve on a Route
// to grpc Upstreams: HTTP requests, which would have to become calls, and mirrors.
func (b *build) grpcUnserved(rt *v1alpha1.Route, res *hub.Resource) *refusal {
	switch {
	case rt.Spec.Match.GRPC == nil:
		return unserved(res, specPath("upstreams"), "grpc Upstreams take the calls of match.grpc only in this release")
	case len(rt.Spec.Mirrors) > 0:
		return unserved(res, specPath("mirrors"), "this release mirrors no gRPC calls")
	default:
		return nil
	}
}

// unserved returns the RZ-CFG-040 of resource res at path.
func unserved(res *hub.Resource, path diag.Path, message string) *refusal {
	return &refusal{res: res, path: path, err: errcode.Errorf(registry.CodeUnserved, "%s", message)}
}

// grpcServing returns the serving of a match.grpc Route to grpc Upstreams: the
// Server of its calls, which knows their methods by the descriptors that the
// Upstreams pin (docs/architecture/07-multi-protocol.md "Method types, retries and
// balancing").
func (b *build) grpcServing(rt *v1alpha1.Route, res *hub.Resource) (serving, *refusal) {
	name, ups := rt.Metadata.Name, rt.Spec.Upstreams
	f, err := forward.New(name, ups, b.set, b.c.d.Rand)
	if err != nil {
		return serving{}, &refusal{res: res, path: specPath("upstreams"), err: err}
	}
	sets := make([]*descriptor.Set, len(ups))
	for i := range ups {
		sets[i] = b.descriptorsOf(ups[i].Name)
	}
	m := rt.Spec.Match.GRPC
	return serving{calls: b.c.grpc.Server(grpc.Config{
		Forward: f, Service: m.Service, Method: m.Method, Sets: sets,
		Whole: b.wholeMessages(res, b.v.Chains[name]), Limits: b.limits,
	})}, nil
}

// descriptorsOf returns the descriptor set that the Upstream name pins, nil for one
// without.
func (b *build) descriptorsOf(name string) *descriptor.Set {
	u, ok := b.b.Upstream(name)
	if !ok || u.Spec.GRPC == nil || u.Spec.GRPC.Descriptors == nil || b.c.d.Descriptors == nil {
		return nil
	}
	set, _ := b.c.d.Descriptors(b.b, u.Spec.GRPC.Descriptors)
	return set
}

// wholeMessages reports whether a Policy or a CEL field reads or writes the
// messages of a match.grpc Route, resource res with chain ch, whole: what
// validation wants descriptors for that prove every matched method unary
// (docs/architecture/07-multi-protocol.md "Validation rules").
func (b *build) wholeMessages(res *hub.Resource, ch *hub.Chain) bool {
	n := b.bodyNeeds(ch, false)
	if n.RequestGate || n.ResponseGate || n.ResponseTee || b.strictJSON(res, ch, v1alpha1.UpstreamProtocolGRPC) {
		return true
	}
	return ch != nil && slices.ContainsFunc(ch.Legs, func(l hub.Leg) bool { return len(l.Phases[phase.OnUpstreamResponseBody]) > 0 })
}
