// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// answerer is a field that says what answers the requests of a Route: its
// name in a message and its path below spec.
type answerer struct {
	name string
	path []diag.PathElem
}

// answerers returns the fields of sp that answer its requests and are set,
// in the order messages name them. An empty upstreams list sends no request
// anywhere, so it is not set.
func answerers(sp *v1alpha1.RouteSpec) []answerer {
	var set []answerer
	if len(sp.Upstreams) > 0 {
		set = append(set, answerer{"upstreams", []diag.PathElem{diag.Field("upstreams")}})
	}
	if sp.Composition != nil {
		set = append(set, answerer{"composition", []diag.PathElem{diag.Field("composition")}})
	}
	if sp.Redirect != nil {
		set = append(set, answerer{"redirect", []diag.PathElem{diag.Field("redirect")}})
	}
	if sp.GraphQL != nil && sp.GraphQL.Supergraph != nil {
		set = append(set, answerer{"graphql.supergraph", []diag.PathElem{diag.Field("graphql"), diag.Field("supergraph")}})
	}
	return set
}

// routeTarget is what a Route's fields say about where its requests go.
type routeTarget struct {
	// set are the fields that answer its requests (answerers).
	set []answerer
	// without says in a message what takes the place of upstreams on a
	// Route without any, such as "sets composition instead".
	without string
	// missing is set once the Route is reported to have no answer at all.
	missing bool
	// protocol is the one protocol of the Upstreams of spec.upstreams, and
	// upstream the first of them; both are "" when none resolves or their
	// protocols differ, which is a finding of its own.
	protocol v1alpha1.UpstreamProtocol
	upstream string
	// messages is set for a Route that takes messages instead of requests.
	messages bool
}

// target checks that exactly one thing answers the requests of a Route
// (docs/architecture/02-configuration-model.md "Route"), RZ-CFG-005: its
// upstreams, composition, redirect or graphql.supergraph, or an ai.mcp
// Policy it attaches, which answers every request itself and so stands
// beside none of them. The schema holds that at most one of the first three
// is present. A Route without an answer that attaches a Policy that does not
// resolve is left alone: that Policy may be the ai.mcp one.
func (u *unit) target(sp *v1alpha1.RouteSpec) routeTarget {
	t := routeTarget{set: answerers(sp)}
	mcp, unknown := u.mcpPolicy(sp.Policies)
	switch {
	case mcp != "":
		t.without = "attaches ai.mcp Policy " + quote(mcp) + " instead"
		at := u.f.path(specPath(diag.Field("policies"), diag.Keyed("name", mcp)))
		for _, a := range t.set {
			u.report(CodeSchema, specPath(a.path...),
				"Policy "+quote(mcp)+" (ai.mcp) answers every request of its Route, and this Route sets "+a.name+" too",
				"remove "+a.name+": each tool names the Route it calls", []diag.Related{{Location: at, Message: "attached at"}})
		}
	case len(t.set) == 0:
		t.without = "has none"
		if !unknown {
			t.missing = true
			u.report(CodeSchema, specPath(),
				"nothing answers this Route's requests: it sets none of upstreams, composition, redirect and graphql.supergraph, and attaches no ai.mcp Policy", "", nil)
		}
	default:
		t.without = "sets " + t.set[0].name + " instead"
		// The schema admits only graphql.supergraph beside another one.
		for _, a := range t.set[1:] {
			u.report(CodeSchema, specPath(a.path...), a.name+" answers the Route's requests itself, and this Route sets "+t.set[0].name+" too",
				"remove "+t.set[0].name+" or "+a.name, nil)
		}
	}
	return t
}

// mcpPolicy returns the first ai.mcp Policy that refs attach, or "", and
// whether one of them names no Policy, whose type is then unknown.
func (u *unit) mcpPolicy(refs []v1alpha1.PolicyRef) (name string, unknown bool) {
	for _, ref := range refs {
		u.w.charge(1)
		r, ok := u.ix.lookup(v1alpha1.KindPolicy, ref.Name)
		if !ok {
			unknown = true
			continue
		}
		if p, ok := hub.Object[v1alpha1.Policy](r); ok && p != nil && p.Spec.Type == v1alpha1.PolicyTypeAIMCP {
			return ref.Name, false
		}
	}
	return "", unknown
}

// protocolOf returns the protocol of the Upstream name and where it is
// declared, as the related location of a finding on it; false when no
// Upstream has the name, which is the finding of the reference (RZ-CFG-009).
func (u *unit) protocolOf(name string) (v1alpha1.UpstreamProtocol, []diag.Related, bool) {
	u.w.charge(1)
	r, ok := u.ix.lookup(v1alpha1.KindUpstream, name)
	if !ok {
		return "", nil, false
	}
	up, ok := hub.Object[v1alpha1.Upstream](r)
	if !ok || up == nil {
		return "", nil, false
	}
	return up.Spec.Protocol, []diag.Related{{Location: r.Source.Start, Message: "declared in"}}, true
}

// forwarding checks the protocols of the Upstreams a Route calls
// (docs/architecture/07-multi-protocol.md "Validation rules"), RZ-CFG-005,
// and records in t the one its upstreams speak: one protocol across
// upstreams, since dispatch is per Route; an ai Upstream only as the one
// entry, since the surface decoder reads the body before an entry is picked;
// and composition steps only to http and ai Upstreams. A message goes on to http
// Upstreams and to message brokers alone, and from a step to http ones.
func (u *unit) forwarding(sp *v1alpha1.RouteSpec, t *routeTarget) {
	mixed := false
	for _, e := range sp.Upstreams {
		p, declared, ok := u.protocolOf(e.Name)
		if !ok {
			continue
		}
		at := specPath(diag.Field("upstreams"), diag.Keyed("name", e.Name))
		switch {
		case t.messages && !messageUpstream(p):
			mixed = true
			u.report(CodeSchema, at,
				"Upstream "+quote(e.Name)+" has protocol "+string(p)+", and the messages that match.topic takes go to http, kafka, nats and mqtt Upstreams", "", declared)
		case p == v1alpha1.UpstreamProtocolAI && len(sp.Upstreams) > 1:
			mixed = true
			u.report(CodeSchema, at,
				"Upstream "+quote(e.Name)+" has protocol ai, which has to be the only entry of upstreams: its request is read before an entry is picked",
				"split the load over the candidates of its AIModels", declared)
		case t.upstream == "":
			t.upstream, t.protocol = e.Name, p
		case p != t.protocol:
			mixed = true
			u.report(CodeSchema, at,
				"Upstream "+quote(e.Name)+" has protocol "+string(p)+", and Upstream "+quote(t.upstream)+" has protocol "+string(t.protocol)+
					": the entries of upstreams speak one protocol", "", declared)
		}
	}
	if mixed {
		t.upstream, t.protocol = "", ""
	}
	if c := sp.Composition; c != nil {
		for _, s := range c.Steps {
			p, declared, ok := u.protocolOf(s.Upstream)
			calls := "a step calls an http or ai Upstream"
			if t.messages {
				calls = "a step of a Route with match.topic calls an http Upstream"
			}
			if ok && p != v1alpha1.UpstreamProtocolHTTP && (t.messages || p != v1alpha1.UpstreamProtocolAI) {
				u.report(CodeSchema, specPath(diag.Field("composition"), diag.Field("steps"), diag.Keyed("name", s.Name), diag.Field("upstream")),
					"step "+quote(s.Name)+" calls Upstream "+quote(s.Upstream)+" of protocol "+string(p)+", and "+calls, "", declared)
			}
		}
	}
}

// protocolMatch checks that the protocol criteria of a Route can match a
// request it serves (docs/architecture/07-multi-protocol.md "Validation
// rules"), RZ-CFG-005: match.grpc only on a Route whose upstreams are grpc
// or http, and match.graphql on no Route of gRPC calls or WebSocket
// sessions, neither of which it ever matches.
func (u *unit) protocolMatch(sp *v1alpha1.RouteSpec, t *routeTarget) {
	base := specPath(diag.Field("match"))
	if sp.Match.GRPC != nil {
		at := base.Append(diag.Field("grpc"))
		const goes = "match.grpc matches gRPC calls, which go to grpc Upstreams or, transcoded, to http ones"
		switch {
		case len(sp.Upstreams) == 0 && !t.missing:
			u.report(CodeSchema, at, goes+", and this Route "+t.without, "", nil)
		case t.upstream != "" && t.protocol != v1alpha1.UpstreamProtocolGRPC && t.protocol != v1alpha1.UpstreamProtocolHTTP:
			_, declared, _ := u.protocolOf(t.upstream)
			u.report(CodeSchema, at, goes+", and Upstream "+quote(t.upstream)+" has protocol "+string(t.protocol), "", declared)
		}
	}
	if sp.Match.GraphQL == nil {
		return
	}
	at := base.Append(diag.Field("graphql"))
	switch {
	case sp.Match.GRPC != nil:
		u.report(CodeSchema, at, "match.graphql reads the operation of a GraphQL request, and a gRPC call, which match.grpc asks for, has none",
			"match the two with a Route each", nil)
	case t.protocol == v1alpha1.UpstreamProtocolWebSocket:
		_, declared, _ := u.protocolOf(t.upstream)
		u.report(CodeSchema, at, "match.graphql never matches an upgrade, so no session would reach websocket Upstream "+quote(t.upstream), "", declared)
	}
}

// graphQL checks a Route's graphql object: the pin of its supergraph; its
// subgraphs, which belong to a supergraph, map each of its subgraphs and
// name graphql Upstreams (RZ-CFG-062); and its operation, which goes to the
// supergraph or to graphql upstreams and whose target is a dot path
// (RZ-CFG-005). Stage K reads the document of the operation, which the
// limits of the Route's Policies bound, and holds the target against it.
func (u *unit) graphQL(sp *v1alpha1.RouteSpec, t *routeTarget) {
	g := sp.GraphQL
	if g == nil {
		return
	}
	base := specPath(diag.Field("graphql"))
	subgraphs := base.Append(diag.Field("subgraphs"))
	switch {
	case g.Supergraph != nil:
		u.pinned(base.Append(diag.Field("supergraph")), g.Supergraph)
		u.subgraphs(subgraphs, g)
	case len(g.Subgraphs) > 0:
		u.report(CodeSupergraph, subgraphs, "graphql.subgraphs maps the subgraphs of graphql.supergraph, which this Route does not set", "", nil)
	default:
	}
	for _, s := range g.Subgraphs {
		if p, declared, ok := u.protocolOf(s.Upstream); ok && p != v1alpha1.UpstreamProtocolGraphQL {
			u.report(CodeSupergraph, subgraphs.Append(diag.Keyed("name", s.Name), diag.Field("upstream")),
				"subgraph "+quote(s.Name)+" is mapped to Upstream "+quote(s.Upstream)+" of protocol "+string(p)+", and only a graphql Upstream serves a subgraph", "", declared)
		}
	}
	if g.Operation == nil {
		return
	}
	at := base.Append(diag.Field("operation"))
	u.dotPath(at.Append(diag.Field("target")), g.Operation.Target)
	if g.Supergraph != nil {
		return
	}
	const goes = "graphql.operation goes to graphql Upstreams or a supergraph"
	if len(sp.Upstreams) == 0 {
		if !t.missing {
			u.report(CodeSchema, at, goes+", and this Route "+t.without, "", nil)
		}
		return
	}
	for _, e := range sp.Upstreams {
		if p, declared, ok := u.protocolOf(e.Name); ok && p != v1alpha1.UpstreamProtocolGraphQL {
			u.report(CodeSchema, at, goes+", and Upstream "+quote(e.Name)+" has protocol "+string(p), "", declared)
			return
		}
	}
}

// pinned checks the path of content that at pins as a file
// (docs/architecture/02-configuration-model.md "Content pinned by digest"),
// RZ-CFG-005: relative to the Bundle root, with / separators and no empty,
// "." or ".." segment. The schema holds that c names a file with its digest
// or an image, never both, and the pipeline reads the file.
func (u *unit) pinned(at diag.Path, c *v1alpha1.PinnedContent) {
	u.w.charge(1)
	if c == nil || c.Image != "" {
		return
	}
	if reason := pinned.PathReason(c.File); reason != "" {
		u.report(CodeSchema, at.Append(diag.Field("file")), "file "+quote(c.File)+" is not a path below the Bundle root: "+reason,
			"write it relative to the Bundle root, with / separators and no empty, . or .. segment", nil)
	}
}

// protocolFields checks the fields of an Upstream that only some protocols
// use (docs/architecture/02-configuration-model.md "Upstream"), each
// RZ-CFG-005: a field another protocol would ignore, the TLS that httpVersion
// h2c excludes and http3 needs, and the settings of a WebSocket session. The
// healthCheck of a message broker is a finding as a whole (brokerClient).
func (u *unit) protocolFields(sp *v1alpha1.UpstreamSpec) {
	u.httpVersion(sp)
	only := func(field, protocols string, path ...diag.PathElem) { u.only(sp, field, protocols, specPath(path...)) }
	if sp.GRPC != nil {
		if sp.Protocol != v1alpha1.UpstreamProtocolGRPC && sp.Protocol != v1alpha1.UpstreamProtocolHTTP {
			only("grpc", "grpc or http", diag.Field("grpc"))
		}
		u.pinned(specPath(diag.Field("grpc"), diag.Field("descriptors")), sp.GRPC.Descriptors)
	}
	if g := sp.GraphQL; g != nil && g.Subscriptions != nil && *g.Subscriptions != v1alpha1.GraphQLSubscriptionsWebSocket &&
		sp.Protocol != v1alpha1.UpstreamProtocolGraphQL {
		only("graphql.subscriptions", "graphql", diag.Field("graphql"), diag.Field("subscriptions"))
	}
	if ws := sp.WebSocket; ws != nil {
		if sp.Protocol != v1alpha1.UpstreamProtocolWebSocket {
			only("websocket", "websocket", diag.Field("websocket"))
		}
		u.webSocket(ws)
	}
	if sp.HealthCheck != nil && sp.HealthCheck.Active != nil && !brokermsg.IsBroker(sp.Protocol) {
		a := sp.HealthCheck.Active
		active := []diag.PathElem{diag.Field("healthCheck"), diag.Field("active")}
		grpc := sp.Protocol == v1alpha1.UpstreamProtocolGRPC
		if a.Service != "" && !grpc {
			only("healthCheck.active.service", "grpc", append(active, diag.Field("service"))...)
		}
		if a.Path != nil && *a.Path != "/" && grpc {
			u.report(CodeSchema, specPath(active...).Append(diag.Field("path")),
				"the check of a grpc Upstream is a grpc.health.v1 call, which has no path", "remove path; service names what the check asks about", nil)
		}
	}
}

// only reports a field at path that only Upstreams of protocols use, and sp is of
// another one.
func (u *unit) only(sp *v1alpha1.UpstreamSpec, field, protocols string, path diag.Path) {
	u.report(CodeSchema, path, field+" applies to protocol "+protocols+" only, and this Upstream has protocol "+string(sp.Protocol), "", nil)
}

// httpVersion checks the HTTP version an Upstream pins: only toward an http
// or graphql Upstream, whose other protocols fix theirs, h2c in cleartext
// and http3 over TLS.
func (u *unit) httpVersion(sp *v1alpha1.UpstreamSpec) {
	v := sp.HTTPVersion
	if v == nil || *v == v1alpha1.UpstreamHTTPVersionAuto {
		return
	}
	at := specPath(diag.Field("httpVersion"))
	switch {
	case !slices.Contains([]v1alpha1.UpstreamProtocol{v1alpha1.UpstreamProtocolHTTP, v1alpha1.UpstreamProtocolGraphQL}, sp.Protocol):
		u.report(CodeSchema, at, "httpVersion applies to protocol http or graphql only, and this Upstream has protocol "+string(sp.Protocol), "", nil)
	case *v == v1alpha1.UpstreamHTTPVersionH2C && sp.TLS != nil:
		u.report(CodeSchema, at, "httpVersion h2c is HTTP/2 in cleartext, and this Upstream sets tls",
			"use auto: over TLS, ALPN picks HTTP/2", []diag.Related{{Location: u.f.path(specPath(diag.Field("tls"))), Message: "tls set in"}})
	case *v == v1alpha1.UpstreamHTTPVersionHTTP3 && sp.TLS == nil:
		u.report(CodeSchema, at, "httpVersion http3 runs over TLS only, and this Upstream has no tls",
			"set tls; tls: {} verifies the Endpoints against the system roots", nil)
	default:
	}
}

// sharedProtocol is the subprotocol of the connection to an Endpoint that sessions
// share, which the Node alone speaks
// (docs/architecture/07-multi-protocol.md "Shared connections").
const sharedProtocol = "ruralz.mux.v1"

// webSocket checks the session settings of an Upstream: claims go into the
// envelope that opens a session, which only mode multiplex sends, and the
// Node selects from subprotocols in that mode alone, where a client could
// name each of them; a writeTimeout of zero would end every session at its
// first message.
func (u *unit) webSocket(ws *v1alpha1.UpstreamWebSocket) {
	base := specPath(diag.Field("websocket"))
	direct := ws.Mode == nil || *ws.Mode != v1alpha1.WebSocketModeMultiplex
	if len(ws.Claims) > 0 && direct {
		u.report(CodeSchema, base.Append(diag.Field("claims")),
			"websocket.claims go into the envelope that opens a session, which only mode multiplex sends", "remove claims or use mode multiplex", nil)
	}
	protocols := base.Append(diag.Field("subprotocols"))
	if len(ws.Subprotocols) > 0 && direct {
		u.report(CodeSchema, protocols, "the Node selects from websocket.subprotocols in mode multiplex only; in mode direct the Upstream selects",
			"remove subprotocols or use mode multiplex", nil)
	}
	for _, p := range ws.Subprotocols {
		u.w.charge(1)
		switch {
		case !httpfield.IsToken(p):
			u.report(CodeSchema, protocols.Append(diag.Item(p)), "subprotocol "+quote(p)+" is no token, so no client can offer it", "", nil)
		case p == sharedProtocol:
			u.report(CodeSchema, protocols.Append(diag.Item(p)), "subprotocol "+quote(p)+" is that of the connection which the sessions share, and no client speaks it", "", nil)
		}
	}
	if ws.WriteTimeout != nil && time.Duration(*ws.WriteTimeout) <= 0 {
		u.report(CodeSchema, base.Append(diag.Field("writeTimeout")), "websocket.writeTimeout is zero, so no message could be written", "", nil)
	}
}
