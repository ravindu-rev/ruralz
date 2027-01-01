// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/validate"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/forward"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// serving is what a Route serves its requests with beside its Filter
// Chain: the Forwarder, Decoder, Transcoder, Upgrade and Calls of its
// snapshot.Route.
type serving struct {
	forward    snapshot.Forwarder
	decoder    snapshot.Decoder
	transcoder snapshot.Transcoder
	upgrade    snapshot.Server
	calls      snapshot.Server
	// gate is set when a composition gates the client request body, or the Upstreams are
	// message brokers, and mutates when every request runs a mutation of the Bundle.
	gate, mutates bool
}

// gatesRequest reports whether what the Route serves with needs the client
// request body whole: its composition does, a broker Upstream, whose message it is, its
// Decoder, which reads the request before the first onRequestBody Policy, or its
// Transcoder, which makes a message of it behind the last one.
func (s serving) gatesRequest() bool { return s.gate || s.decoder != nil || s.transcoder != nil }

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
// 15 s, and 1 h for those operations, for every request of a websocket Route,
// and where models says that the Route calls some, itself or by an ai step of its
// composition.
func timeoutsOf(rt *v1alpha1.Route, p v1alpha1.UpstreamProtocol, models bool) (timeout, stream time.Duration) {
	if t := rt.Spec.Timeout; t != nil && *t > 0 {
		return time.Duration(*t), time.Duration(*t)
	}
	switch {
	case models, p == v1alpha1.UpstreamProtocolWebSocket:
		return resilience.DefaultStreamTimeout, resilience.DefaultStreamTimeout
	case p == v1alpha1.UpstreamProtocolGRPC, p == v1alpha1.UpstreamProtocolGraphQL:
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
func (b *build) servingOf(ctx context.Context, rt *v1alpha1.Route, res *hub.Resource, p v1alpha1.UpstreamProtocol) (serving, *refusal) {
	calls := rt.Spec.Match.GRPC != nil
	switch p {
	case v1alpha1.UpstreamProtocolHTTP:
		if !calls {
			return b.httpServing(rt, res)
		}
		return b.reverseServing(ctx, rt, res)
	case v1alpha1.UpstreamProtocolWebSocket:
		return b.webSocketServing(rt, res)
	case v1alpha1.UpstreamProtocolGRPC:
		if calls {
			return b.grpcServing(rt, res)
		}
		return b.transcodedServing(ctx, rt, res)
	case v1alpha1.UpstreamProtocolAI:
		return b.modelServing(rt), nil
	case v1alpha1.UpstreamProtocolGraphQL:
		return b.graphQLServing(rt, res)
	case v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS, v1alpha1.UpstreamProtocolMQTT:
		return b.brokerServing(rt, res)
	default:
		return serving{}, nil
	}
}

// brokerServing returns the serving of a Route to broker Upstreams: the forwarder of its
// upstreams, whose legs publish one message each. The value of a message is the request
// body, which the gate takes whole before the first leg
// (docs/architecture/07-multi-protocol.md "Publishing from HTTP").
func (b *build) brokerServing(rt *v1alpha1.Route, res *hub.Resource) (serving, *refusal) {
	f, r := b.forwarderOf(rt, res)
	if r != nil {
		return serving{}, r
	}
	return serving{forward: f, gate: true}, nil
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

// Close implements io.Closer. A panic of one goes on here once all of them
// ended.
func (s sharers) Close() error {
	var ended goroutine.Group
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

// grpcServing returns the serving of a match.grpc Route to grpc Upstreams: the
// Server of its calls, which knows their methods by the descriptors that the
// Upstreams pin (docs/architecture/07-multi-protocol.md "Method types, retries and
// balancing").
func (b *build) grpcServing(rt *v1alpha1.Route, res *hub.Resource) (serving, *refusal) {
	name, ups := rt.Metadata.Name, rt.Spec.Upstreams
	f, r := b.forwarderOf(rt, res)
	if r != nil {
		return serving{}, r
	}
	sets := make([]*descriptor.Set, len(ups))
	for i := range ups {
		if shared := b.descriptorsOf(ups[i].Name); shared != nil {
			sets[i] = shared.Set()
		}
	}
	m := rt.Spec.Match.GRPC
	return serving{calls: b.c.grpc.Server(grpc.Config{
		Forward: f, Service: m.Service, Method: m.Method, Sets: sets,
		Whole: b.wholeMessages(res, b.v.Chains[name]), Limits: b.limits,
	})}, nil
}

// transcodedServing returns the serving of a Route with HTTP criteria to grpc
// Upstreams: the Forwarder of its requests, and the Transcoder that makes calls of
// them by the google.api.http rules in the descriptors of the Upstreams
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and reflection").
func (b *build) transcodedServing(ctx context.Context, rt *v1alpha1.Route, res *hub.Resource) (serving, *refusal) {
	f, r := b.forwarderOf(rt, res)
	if r != nil {
		return serving{}, r
	}
	rules, r := b.forwardOf(ctx, rt, res)
	if r != nil {
		return serving{}, r
	}
	return serving{forward: f, transcoder: b.c.grpc.Transcoder(rules, b.limits)}, nil
}

// transcoding is which call each request of one Route is. The Route and the Filters that
// make requests for it share it, and the first that asks makes it.
type transcoding struct {
	once    sync.Once
	rules   *transcode.Forward
	refused *refusal
}

// transcodes reports whether rt makes gRPC calls of its HTTP requests.
func (b *build) transcodes(rt *v1alpha1.Route) bool {
	return rt.Spec.Match.GRPC == nil && b.protocolOf(rt) == v1alpha1.UpstreamProtocolGRPC
}

// forwardOf returns which call each request of rt is, a Route that transcodes and whose
// resource is res, or the refusal of descriptors that serve it nothing.
func (b *build) forwardOf(ctx context.Context, rt *v1alpha1.Route, res *hub.Resource) (*transcode.Forward, *refusal) {
	t := b.transcodings[rt.Metadata.Name]
	t.once.Do(func() {
		by, r := b.transcodersOf(ctx, rt, res)
		if r != nil {
			t.refused = r
			return
		}
		rules, err := transcode.NewForward(validate.Reach(b.b, b.c.reg, b.gw, rt), by...)
		if err != nil {
			t.refused = &refusal{res: res, path: specPath("upstreams"), err: err}
			return
		}
		t.rules = rules
	})
	return t.rules, t.refused
}

// transcodingOf is the filter.BuildEnv.Transcoding of every Filter. It has no rules for a
// Route that is refused, which ends the compile.
func (b *build) transcodingOf(ctx context.Context, route string) (rules *transcode.Forward, ok bool) {
	if b.transcodings[route] == nil {
		return nil, false
	}
	res, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindRoute, Name: route})
	rt, ok := hub.Object[v1alpha1.Route](res)
	if !ok || validate.RewritesPath(b.b, b.c.reg, b.gw, rt) {
		return nil, true
	}
	rules, _ = b.forwardOf(ctx, rt, res)
	return rules, true
}

// reverseServing returns the serving of a match.grpc Route to http Upstreams: a
// Server of its calls, which makes requests of them by the same rules
// (docs/architecture/07-multi-protocol.md "Reverse transcoding").
func (b *build) reverseServing(ctx context.Context, rt *v1alpha1.Route, res *hub.Resource) (serving, *refusal) {
	f, r := b.forwarderOf(rt, res)
	if r != nil {
		return serving{}, r
	}
	by, r := b.transcodersOf(ctx, rt, res)
	if r != nil {
		return serving{}, r
	}
	rules, err := transcode.NewReverse(validate.Reach(b.b, b.c.reg, b.gw, rt), by...)
	if err != nil {
		return serving{}, &refusal{res: res, path: specPath("upstreams"), err: err}
	}
	ups := make([]string, len(rt.Spec.Upstreams))
	sets := make([]*descriptor.Set, len(ups))
	for i, to := range rt.Spec.Upstreams {
		ups[i], sets[i] = to.Name, b.descriptorsOf(to.Name).Set()
	}
	m := rt.Spec.Match.GRPC
	return serving{calls: b.c.grpc.Server(grpc.Config{
		Forward: f, Service: m.Service, Method: m.Method, Sets: sets, Rules: rules, Upstreams: ups, Limits: b.limits,
	})}, nil
}

// transcodersOf returns the Transcoder of each Upstream of a Route that transcodes,
// or the refusal of one without usable descriptors, which validation has refused.
func (b *build) transcodersOf(ctx context.Context, rt *v1alpha1.Route, res *hub.Resource) ([]*transcode.Transcoder, *refusal) {
	by := make([]*transcode.Transcoder, len(rt.Spec.Upstreams))
	for i, to := range rt.Spec.Upstreams {
		err := errcode.Errorf(descriptor.CodeUnusable, "Upstream %q has no descriptors to transcode by", to.Name)
		if shared := b.descriptorsOf(to.Name); shared != nil {
			by[i], err = shared.Transcoder(ctx)
		}
		if err != nil {
			return nil, &refusal{res: res, path: specPath("upstreams").Append(diag.Keyed("name", to.Name)), err: err}
		}
	}
	return by, nil
}

// descriptorsOf returns the descriptor set that the Upstream name pins, nil for one
// without.
func (b *build) descriptorsOf(name string) *transcode.Shared {
	u, ok := b.b.Upstream(name)
	if !ok || u.Spec.GRPC == nil || u.Spec.GRPC.Descriptors == nil || b.c.d.Descriptors == nil {
		return nil
	}
	shared, _ := b.c.d.Descriptors(b.b, u.Spec.GRPC.Descriptors)
	return shared
}

// repeatable returns what the descriptors of the grpc Upstream u, called name, say of
// the calls that it may get twice, nil where there is nobody to ask.
func (b *build) repeatable(u *v1alpha1.Upstream, name string) func(path string) bool {
	if u.Spec.Protocol != v1alpha1.UpstreamProtocolGRPC {
		return nil
	}
	shared := b.descriptorsOf(name)
	if shared == nil {
		return nil
	}
	set := shared.Set()
	return func(path string) bool {
		m := set.MethodAt(path)
		return m != nil && m.Repeatable()
	}
}

// wholeMessages reports whether a Policy or a CEL field reads or writes the
// messages of a match.grpc Route, resource res with chain ch, whole: what
// validation wants descriptors for that prove every matched method unary
// (docs/architecture/07-multi-protocol.md "Validation rules").
func (b *build) wholeMessages(res *hub.Resource, ch *hub.Chain) bool {
	n := b.bodyNeeds(ch, false)
	if n.RequestGate || n.ResponseGate || n.ResponseTee || b.readsRequest(res, ch) {
		return true
	}
	return ch != nil && slices.ContainsFunc(ch.Legs, func(l hub.Leg) bool { return len(l.Phases[phase.OnUpstreamResponseBody]) > 0 })
}
