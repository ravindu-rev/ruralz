// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package precedence

import (
	"fmt"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Protocol fit: whether the protocol a Route serves can run the Policies
// of its effective chain (docs/architecture/07-multi-protocol.md
// "Validation rules"). A stream, which is a WebSocket session or a gRPC
// call that is not proven unary, has no body a Policy could read whole and
// nothing to cache, and an ai.* type reads the one decoded request of its
// Route. The upgrade that begins a session and the header section that begins
// a call are a request like any other but for its body, so a transform.request
// that reads none runs on both. A message to a broker is a request with its
// body, which every Policy can read, and the confirmation that answers it is a
// response without one.

// upstreamAuthPrefix starts the Policy types that sign the requests of a Node
// to an Upstream.
const upstreamAuthPrefix = "auth.upstream-"

// MethodOracle reads the descriptor sets that Upstream.spec.grpc.descriptors
// pins, which tell whether a method takes and returns one message each.
type MethodOracle interface {
	// Unary reports whether d, pinned by an Upstream of b, proves unary
	// every method that a match.grpc of service and method can match,
	// method "" being every method of the service. known is false when the
	// content of d is not at hand, as that of an image is not offline.
	Unary(b *hub.Bundle, d *v1alpha1.PinnedContent, service, method string) (unary, known bool)
}

// fit is what decides whether a protocol can run a Policy at the scope it
// is attached at.
type fit struct {
	// protocol is the one protocol whose requests the type reads
	// (registry.Entry.Protocol), or "".
	protocol v1alpha1.UpstreamProtocol
	// request is set when the Policy reads the request body whole, and
	// response when it reads that of the client response, which no Policy
	// does at Upstream scope. Both stay false in a Bundle whose requests and
	// responses all have a body to read (state.gates), where nothing reads
	// them.
	request, response bool
}

// served is what the Upstreams of a Route say about the protocols it
// serves.
type served struct {
	// ai is set when an Upstream of spec.upstreams or of a composition step
	// has protocol ai, and graphql when one has protocol graphql or the
	// Route has a supergraph.
	ai, graphql bool
	// websocket names the first Upstream of spec.upstreams with protocol
	// websocket, and broker the first one of a message broker, to which the
	// Route publishes.
	websocket, broker string
	// direct counts the legs, the first ones, that spec.upstreams names:
	// the only ones a call of a match.grpc Route goes to. It is 0 with a
	// supergraph.
	direct int
	// unknown is set when an Upstream of spec.upstreams or of a composition
	// step does not resolve (RZ-CFG-009 is stage H's), so the Route may
	// serve more than the others say.
	unknown bool
}

// add records the protocol p of the Upstream name, which direct says
// spec.upstreams names.
func (v *served) add(name string, p v1alpha1.UpstreamProtocol, direct bool) {
	switch p {
	case v1alpha1.UpstreamProtocolAI:
		v.ai = true
	case v1alpha1.UpstreamProtocolGraphQL:
		v.graphql = true
	case v1alpha1.UpstreamProtocolWebSocket:
		if direct && v.websocket == "" {
			v.websocket = name
		}
	default:
		if direct && v.broker == "" && brokermsg.IsBroker(p) {
			v.broker = name
		}
	}
}

// has reports whether the Route is known to serve p, the protocol of a
// one-protocol type.
func (v served) has(p v1alpha1.UpstreamProtocol) bool {
	return (p == v1alpha1.UpstreamProtocolAI && v.ai) || (p == v1alpha1.UpstreamProtocolGraphQL && v.graphql)
}

// lacks reports whether the Route is known not to serve p.
func (v served) lacks(p v1alpha1.UpstreamProtocol) bool { return !v.unknown && !v.has(p) }

// stream says why the requests of a Route are streams.
type stream struct {
	// upstream is the Upstream that makes them streams.
	upstream string
	// grpc is set for gRPC calls, and described when their Upstream has
	// descriptors, which do not prove every matched method unary; else
	// they are WebSocket sessions.
	grpc, described bool
}

// why ends the message of a finding on a Policy that needs what no stream
// has.
func (v *stream) why() string {
	switch {
	case !v.grpc:
		return fmt.Sprintf("which a session with websocket Upstream %q never has: its messages are chunks", v.upstream)
	case v.described:
		return fmt.Sprintf("which a gRPC stream never has: the grpc.descriptors of Upstream %q do not prove every matched method unary", v.upstream)
	default:
		return fmt.Sprintf("which a gRPC stream never has: Upstream %q has no grpc.descriptors that prove every matched method unary", v.upstream)
	}
}

// hint says how the Policy could run after all: descriptors may prove the
// calls unary. A WebSocket session is a stream whatever the Bundle says.
func (v *stream) hint() string {
	if !v.grpc || v.described {
		return ""
	}
	return fmt.Sprintf("set spec.grpc.descriptors on Upstream %q", v.upstream)
}

// streamOf returns why the requests of rt are streams, or nil when they are
// not, or when only descriptors that are not at hand could tell, which the
// online stage reads. legs are the Route's of spec.upstreams, in leg order.
// An http Upstream of a match.grpc Route is transcoded to, which only unary
// calls are (RZ-CFG-061), so it makes no stream. Each leg read is a unit of
// w.
func (s *state) streamOf(w *worker, rt *v1alpha1.Route, v served, legs []hub.Leg) *stream {
	if v.websocket != "" {
		return &stream{upstream: v.websocket}
	}
	m := rt.Spec.Match.GRPC
	if m == nil {
		return nil
	}
	for i := range legs {
		w.charge(siteStreamLeg, 1)
		up := s.upstreams[legs[i].Upstream].up
		if up.Spec.Protocol != v1alpha1.UpstreamProtocolGRPC {
			continue
		}
		if up.Spec.GRPC == nil || up.Spec.GRPC.Descriptors == nil {
			return &stream{upstream: legs[i].Upstream, grpc: true}
		}
		if s.r.methods == nil {
			continue
		}
		if unary, known := s.r.methods.Unary(s.b, up.Spec.GRPC.Descriptors, m.Service, m.Method); known && !unary {
			return &stream{upstream: legs[i].Upstream, grpc: true, described: true}
		}
	}
	return nil
}

// clientNeed names what the client-leg entry it needs that no stream has,
// or "": a response to cache, or a body to read whole, as every Policy does
// that runs in onRequestBody but a transform.request, whose config decides.
func clientNeed(it *attached) string {
	switch {
	case it.entry.Phases.Has(phase.OnRequestBody) && it.entry.Type != v1alpha1.PolicyTypeTransformRequest:
		return "needs onRequestBody"
	case it.fit.request:
		return "needs the whole request body"
	default:
		return answerNeed(it)
	}
}

// answerNeed names what the client-leg entry it needs of a response that the
// confirmation of a message never has, or "": something to cache, or a body to
// read whole.
func answerNeed(it *attached) string {
	switch {
	case it.entry.Type == v1alpha1.PolicyTypeCache:
		return "needs a response to cache"
	case it.fit.response:
		return "needs the whole response body"
	default:
		return ""
	}
}

// legNeed names the body that the upstream-leg entry it reads whole, or "".
// An auth.upstream-sigv4 that signs its payload can sign a WebSocket
// upgrade, whose body is empty, but no gRPC stream.
func legNeed(it *attached, grpc bool) string {
	switch {
	case it.entry.Phases.Has(phase.OnUpstreamResponseBody):
		return "needs onUpstreamResponseBody"
	case it.fit.request && (grpc || it.entry.Type != v1alpha1.PolicyTypeAuthUpstreamSigV4):
		return "needs the whole request body"
	default:
		return ""
	}
}

// confirmed ends the message of a finding on a Policy that needs what no
// answer of the broker Upstream name has.
func confirmed(name string) string {
	return fmt.Sprintf("which no message to Upstream %q gets: its broker answers with a confirmation, which has no body", name)
}

// checkProtocol offers to w, one per Policy, the Policies in the chain of
// the Route res that its protocol cannot run: v is what the Route serves,
// entries are its own Policies that stay in the chain, fate the Gateway's
// that do not, and legs its legs. A Policy the Route attaches is reported
// at its PolicyRef; an inherited one at spec.excludePolicies, where the
// Route could remove it; and an Upstream's at the Route's entry for the
// Upstream, since another Route may well run it. A Route Policy of type
// ai.mcp takes no part: it needs a Route without Upstreams, which stage H
// checks.
func (s *state) checkProtocol(w *worker, res *hub.Resource, rt *v1alpha1.Route, v served, entries []attached, fate map[int]removal, legs []hub.Leg) {
	legs = legs[:v.direct]
	str := s.streamOf(w, rt, v, legs)
	var composed *v1alpha1.Composition
	if v.ai {
		composed = rt.Spec.Composition
	}
	for i := range entries {
		w.charge(siteFitKept, 1)
		it := &entries[i]
		if it.entry.Type == v1alpha1.PolicyTypeAIMCP {
			continue
		}
		code, msg, hint := misfit(it, composed, str, v.broker)
		if p := it.fit.protocol; p != "" && v.lacks(p) {
			code, msg, hint = CodeProtocol, lacking(&it.entry, p), ""
		}
		if code != "" && w.admits(it.entry.Ref, code) {
			w.offer(diag.Diagnostic{
				Code: code, Severity: diag.SeverityError, Location: it.entry.Ref, Resource: res.ResourceID(),
				Path: entryPath(fieldPolicies, it.entry.Policy), Message: msg, Hint: hint,
			})
		}
	}
	if composed != nil || str != nil || v.broker != "" {
		s.checkInherited(w, res, composed, str, v.broker, fate)
	}
	if str != nil && str.grpc {
		s.checkLegs(w, res, str, legs)
	}
}

// checkInherited is checkProtocol for the Gateway Policies that fate leaves
// in the chain.
func (s *state) checkInherited(w *worker, res *hub.Resource, composed *v1alpha1.Composition, str *stream, broker string, fate map[int]removal) {
	in := inherited{s: s, w: w, res: res}
	for _, j := range s.gatewayFit {
		w.charge(siteFitGateway, 1)
		if _, gone := fate[j]; gone {
			continue
		}
		it := &s.gateway.items[j]
		if code, msg, hint := misfit(it, composed, str, broker); code != "" {
			in.offer(it, code, msg, hint)
		}
	}
}

// inherited offers to w the findings on the Gateway Policies that the Route res
// inherits and cannot run, each at its spec.excludePolicies, which it locates
// once.
type inherited struct {
	s        *state
	w        *worker
	res      *hub.Resource
	excluded *listLoc
}

// offer offers the finding code of the Gateway entry it, with its message and a
// hint on how the Route could run it after all, if any.
func (in *inherited) offer(it *attached, code, msg, hint string) {
	if in.excluded == nil {
		in.excluded = in.s.loc.list(in.w, in.res, fieldExclude, nil)
	}
	at := in.excluded.entry(-1, it.entry.Policy)
	if !in.w.admits(at, code) {
		return
	}
	switch {
	case !it.entry.Overridable:
		hint = fmt.Sprintf("%q has overridable: false, so no Route can exclude it", it.entry.Policy)
	case hint == "":
		hint = fmt.Sprintf("name %q in spec.excludePolicies", it.entry.Policy)
	default:
		hint += fmt.Sprintf(", or name %q in spec.excludePolicies", it.entry.Policy)
	}
	in.w.offer(diag.Diagnostic{
		Code: code, Severity: diag.SeverityError, Location: at, Resource: in.res.ResourceID(),
		Path: entryPath(fieldExclude, it.entry.Policy), Message: "Gateway " + msg, Hint: hint, Related: attachedAt(it),
	})
}

// checkLegs is checkProtocol for the Policies of the Upstreams of a
// match.grpc Route whose calls are streams: legs are those of
// spec.upstreams.
func (s *state) checkLegs(w *worker, res *hub.Resource, str *stream, legs []hub.Leg) {
	var ups *listLoc
	for i := range legs {
		unfit := s.upstreams[legs[i].Upstream].unfit
		for k := range unfit {
			w.charge(siteFitLeg, 1)
			it := &unfit[k]
			if ups == nil {
				ups = s.loc.list(w, res, fieldUpstreams, nil)
			}
			at := ups.entry(i, legs[i].Upstream)
			if !w.admits(at, CodeProtocol) {
				continue
			}
			w.offer(diag.Diagnostic{
				Code: CodeProtocol, Severity: diag.SeverityError, Location: at, Resource: res.ResourceID(),
				Path:    entryPath(fieldUpstreams, legs[i].Upstream),
				Message: "Upstream " + policyText(&it.entry) + " " + legNeed(it, true) + ", " + str.why(),
				Hint:    str.hint(), Related: attachedAt(it),
			})
		}
	}
}

// shares reports whether the clients of the websocket Upstream up share
// connections to it.
func shares(up *v1alpha1.Upstream) bool {
	ws := up.Spec.WebSocket
	return ws != nil && ws.Mode != nil && *ws.Mode == v1alpha1.WebSocketModeMultiplex
}

// checkSessions offers to w the Policies of the websocket Upstream res that
// no session can run, each at its PolicyRef, whichever Routes reach it. Those
// of an Upstream whose clients share connections, as shared says, run once
// for each connection and see no message, which is of one client
// (docs/architecture/07-multi-protocol.md "Multiplexing").
func (s *state) checkSessions(w *worker, res *hub.Resource, items []attached, shared bool) {
	str := stream{upstream: res.Name}
	for i := range items {
		w.charge(siteSessionItem, 1)
		it := &items[i]
		msg, hint := legNeed(it, false), ""
		switch {
		case msg != "":
			msg += ", " + str.why()
		case shared && it.entry.Phases.Has(phase.OnChunk):
			msg = fmt.Sprintf("needs onChunk, which runs for each client, while the Policies of websocket Upstream %q run once for the connection that its clients share", res.Name)
			hint = "attach it to the Route or the Gateway, or set spec.websocket.mode: direct"
		default:
			continue
		}
		if w.admits(it.entry.Ref, CodeProtocol) {
			w.offer(diag.Diagnostic{
				Code: CodeProtocol, Severity: diag.SeverityError, Location: it.entry.Ref, Resource: res.ResourceID(),
				Path: entryPath(fieldPolicies, it.entry.Policy), Message: policyText(&it.entry) + " " + msg, Hint: hint,
			})
		}
	}
}

// checkMessages offers to w the Policies of the broker Upstream res that no
// message can run, each at its PolicyRef, whichever Routes reach it. An
// auth.upstream-* one signs an HTTP request, and a Node signs in to a broker
// with messaging.credentials
// (docs/architecture/07-multi-protocol.md "Signing in to brokers"); and the
// confirmation of a message has no body for onUpstreamResponseBody.
func (s *state) checkMessages(w *worker, res *hub.Resource, items []attached) {
	for i := range items {
		w.charge(siteMessageItem, 1)
		it := &items[i]
		msg, hint := "", ""
		switch {
		case strings.HasPrefix(string(it.entry.Type), upstreamAuthPrefix):
			msg = fmt.Sprintf("signs HTTP requests, and Upstream %q takes messages", res.Name)
			hint = "set spec.messaging.credentials, with which a Node signs in to its brokers"
		case it.entry.Phases.Has(phase.OnUpstreamResponseBody):
			msg = "needs onUpstreamResponseBody, " + confirmed(res.Name)
		default:
			continue
		}
		if w.admits(it.entry.Ref, CodeProtocol) {
			w.offer(diag.Diagnostic{
				Code: CodeProtocol, Severity: diag.SeverityError, Location: it.entry.Ref, Resource: res.ResourceID(),
				Path: entryPath(fieldPolicies, it.entry.Policy), Message: policyText(&it.entry) + " " + msg, Hint: hint,
			})
		}
	}
}

// misfit returns the finding of the client-leg entry it on a Route whose
// composition, when set, calls an ai Upstream, whose requests, with str set,
// are streams, and which publishes to the Upstream broker, if any: its code,
// "" when the Route can run it, its message and its hint.
func misfit(it *attached, composed *v1alpha1.Composition, str *stream, broker string) (code, msg, hint string) {
	if composed != nil && it.fit.protocol == v1alpha1.UpstreamProtocolAI {
		if it.entry.Type != v1alpha1.PolicyTypeAITokenBudget {
			return CodeComposition, policyText(&it.entry) + " reads the one decoded request of its Route, and a composition sends one per ai step", ""
		}
		if composed.Mode != v1alpha1.CompositionModeAggregate {
			return CodeComposition, fmt.Sprintf("%s reserves once for every ai step, but in mode: %s a when decides, after earlier answers, which steps run",
				policyText(&it.entry), composed.Mode), "a Token Budget needs mode: aggregate"
		}
	}
	if str != nil {
		if need := clientNeed(it); need != "" {
			return CodeProtocol, policyText(&it.entry) + " " + need + ", " + str.why(), str.hint()
		}
	}
	if broker != "" {
		if need := answerNeed(it); need != "" {
			return CodeProtocol, policyText(&it.entry) + " " + need + ", " + confirmed(broker), ""
		}
	}
	return "", "", ""
}

// lacking is the message of the Route Policy e, whose type reads requests
// of the protocol p, on a Route that serves none.
func lacking(e *hub.Entry, p v1alpha1.UpstreamProtocol) string {
	or := ""
	if p == v1alpha1.UpstreamProtocolGraphQL {
		or = " and no supergraph"
	}
	return fmt.Sprintf("%s reads %s requests, but the Route has no %s Upstream%s", policyText(e), p, p, or)
}

// policyText names the Policy e and its type in a message.
func policyText(e *hub.Entry) string { return fmt.Sprintf("Policy %q (%s)", e.Policy, e.Type) }

// attachedAt returns the PolicyRef of it as a related location, or none
// when it is unknown.
func attachedAt(it *attached) []diag.Related {
	if it.entry.Ref.File == "" {
		return nil
	}
	return []diag.Related{{Location: it.entry.Ref, Message: "attached at"}}
}
