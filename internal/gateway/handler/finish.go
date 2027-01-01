// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/tap"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/genai"
)

// waitClock is the Excluder on which the Upstream layer marks its I/O, or a
// State Store driver its round trips: it excludes each section from the
// request's gateway-added time and also measures their union on its own, the
// access record's upstream_duration and state_store_duration
// (docs/architecture/10-observability.md "Gateway-added time").
type waitClock struct {
	gw  *emit.GatewayTimer
	own emit.GatewayTimer
}

// Enter opens a section on both timers.
func (w *waitClock) Enter(now time.Time) {
	w.gw.Enter(now)
	w.own.Enter(now)
}

// Leave closes it on both.
func (w *waitClock) Leave(now time.Time) {
	w.gw.Leave(now)
	w.own.Leave(now)
}

// spent returns the union of the sections of a request that ran from start to
// end; 0 for a clock anomaly.
func (w *waitClock) spent(start, end time.Time) time.Duration {
	d, ok := w.own.Result(end)
	if !ok {
		return 0
	}
	return end.Sub(start) - d
}

// finish ends the request after its response: what it held of a stream, the
// outcome Final reports, onLog and every Finish (on a context that the
// client's departure does not cancel), the usage records of its model calls,
// the request metrics, the access record, the /tap event and the server span
// (docs/architecture/03-data-plane.md "Phases";
// docs/architecture/10-observability.md "Access logs"). An attempt of a message
// that was none has nothing of all this (withdraw).
func (st *state) finish(ctx context.Context) {
	h, x := st.h, st.x
	end := h.clk.Now()
	st.endGateway(end)
	dur := end.Sub(st.start)
	lctx := context.WithoutCancel(ctx)
	st.endStream(lctx)
	status := st.status
	if !st.committed {
		// The client went away before any response.
		status = 0
	}
	if st.msg != nil {
		st.msg.settle(status, st.code)
	}
	x.SetFinal(filter.Final{Status: status, Code: st.code, Committed: st.committed, UpstreamReached: st.reached.Load()}, dur)
	if st.msg != nil && st.msg.held() {
		st.withdraw(lctx)
		return
	}
	if st.run != nil {
		st.run.Log(lctx)
	}
	st.modelUsage()
	var (
		gw   time.Duration
		gwOK bool
	)
	if !st.unmeasured {
		gw, gwOK = x.Timer().Observe(st.stripe, st.lm.GatewayDuration, h.node.GatewayDurationSkipped)
	}
	st.count(status, end, dur)
	st.accessRecord(status, dur, end, gw, gwOK)
	st.publishTap(status, dur)
	st.endSpan(status)
}

// endGateway ends the gateway-added time of the request at now, if it has not
// ended yet: at the last byte of the response, or at the header section of an
// event stream. What follows, such as the events or onLog, is no part of it
// (docs/architecture/10-observability.md "Gateway-added time").
func (st *state) endGateway(now time.Time) {
	if st.x != nil {
		st.x.Timer().End(now)
	}
}

// requestBytes returns the body bytes read from the client: those its
// Server read for a served request, in the framing of the protocol, else
// those of the request body, and never fewer than were read for its Route.
func (st *state) requestBytes() int64 {
	n := st.x.BodyRead()
	if st.callIO != nil {
		n = max(n, st.callIO.r.n.Load())
	}
	return n
}

// finalStatus returns what the access record and /tap report as the status
// of a request that ended with status: the one its Server gave for a
// committed exchange, such as a gRPC status (snapshot.Call), else status. A
// call whose client went away before any answer has the gRPC status of one
// that was canceled, since 0 is that of success.
func (st *state) finalStatus(status int) int {
	switch {
	case st.endSet && st.committed:
		return st.endStatus
	case st.proto == emit.ProtoGRPC && !st.committed:
		return int(transcode.Canceled)
	default:
		return status
	}
}

// count records the request metrics: ruralz_http_requests_total and
// ruralz_http_request_duration_seconds on the Route (or _unmatched), or for a
// session ruralz_http_session_duration_seconds of its protocol in the
// latter's place, ruralz_http_listener_requests_total with the response's
// origin,
// ruralz_http_node_responses_total for a Node-generated response with a
// code, the body sizes, and in Control mode the counts of the Rollout that
// assigned the snapshot's Revision, which Rollout gates read. A request
// whose client went away before any response has no status to count.
func (st *state) count(status int, end time.Time, dur time.Duration) {
	h, s := st.h, st.stripe
	rm := st.view.unmatched
	if st.route != nil && st.route.Metrics != nil {
		rm = st.route.Metrics
	}
	if status != 0 {
		rm.Requests.Inc(s, status)
		st.lm.Requests.Inc(s, st.proto, status, emit.OriginOf(st.code, st.fromUpstream))
	}
	if c := st.snap.Rollout; c != nil {
		c.Observe(s, status, st.x.Rejected())
	}
	hist, d := rm.Duration, uint64(max(dur, 0))
	if st.session && st.proto >= emit.NumProtocols {
		hist = st.lm.Session(st.proto)
	}
	if st.decision.Sampled {
		hist.RecordExemplar(s, d, emit.Exemplar{TraceID: st.decision.TraceID, SpanID: st.decision.ServerSpanID, Time: end})
	} else {
		hist.Record(s, d)
	}
	if st.generated && st.code != "" {
		h.node.NodeResponses.Inc(s, st.code)
	}
	st.lm.RequestBody.Record(s, uint64(max(st.requestBytes(), 0)))
	st.lm.ResponseBody.Record(s, uint64(max(st.respBytes, 0)))
}

// logged reports whether the access record of x is written, because
// Gateway.spec.telemetry.accessLog.when of its snapshot selects it, over the onLog
// variables (Base, response with its code, upstream, duration). A runtime error
// writes it and counts ruralz_telemetry_access_log_cel_errors_total. The record of a
// request that called an AIProvider is written without asking when, since the usage of
// the call is read from it.
func (h *Handler) logged(snap *snapshot.Snapshot, x *exchange.Request, s emit.Stripe) bool {
	when := snap.Gateway.AccessLogWhen
	if when == nil || x.CalledProvider() {
		return true
	}
	x.Enter(nil, phase.OnLog, nil)
	ok, err := when.EvalBool(x.Exchange().Vars())
	if err != nil {
		h.node.AccessLogCELErrors.Add(s, 1)
		return true
	}
	return ok
}

// accessRecord writes the access record of the request (logged). The writer copies
// every field at Submit, so the record never references the request's memory.
func (st *state) accessRecord(status int, dur time.Duration, end time.Time, gw time.Duration, gwOK bool) {
	h, x := st.h, st.x
	if h.alog == nil || !h.logged(st.snap, x, st.stripe) {
		return
	}
	rec := h.alog.Acquire()
	x.FillAccess(rec)
	rec.SpanID, rec.Sampled = st.decision.ServerSpanID, st.decision.Sampled
	rec.Revision = st.view.revision
	rec.Protocol = protoLabel(st.proto)
	rec.Status, rec.Code = st.finalStatus(status), st.code
	rec.Duration = dur
	rec.RequestBytes, rec.ResponseBytes = st.requestBytes(), st.respBytes
	rec.Messages, rec.MessagesIn, rec.MessagesOut = st.counted, st.in, st.out
	rec.GatewayDuration, rec.GatewayDurationSkipped = gw, !gwOK
	rec.UpstreamDuration, rec.StateStoreDuration = st.up.spent(st.start, end), st.state.spent(st.start, end)
	rec.ClientAddress = addrText(st.src, st.r.RemoteAddr)
	rec.TLSVersion = tlsVersion(st.r.TLS)
	rec.Upstream, rec.Endpoint, rec.Attempts = st.upstream, st.endpoint, st.attempts
	if m := st.msg; m != nil {
		rec.MessagePosition, rec.MessageAttempt = m.Position, m.Attempt
	}
	h.alog.Submit(rec)
}

// publishTap reports the finished exchange to /tap when a subscriber
// listens (tap.Hub.Active is one atomic load).
func (st *state) publishTap(status int, dur time.Duration) {
	h, x := st.h, st.x
	if !h.tap.Active() {
		return
	}
	route := unmatchedRoute
	if st.route != nil {
		route = st.route.Name
	}
	consumer := ""
	if id := x.Exchange().Identity(); id != nil && id.Consumer != nil {
		consumer = id.Consumer.Name
	}
	used, asked := usage.Reported(x.ModelCalls())
	st.ev = tap.Event{
		Time: st.start, TraceID: st.decision.TraceID, Listener: st.listenerName, Protocol: protoLabel(st.proto),
		Route: route, Method: st.r.Method, Host: x.Exchange().Host(), Path: st.path,
		Status: st.finalStatus(status), Code: st.code, Duration: dur,
		RequestBytes: st.requestBytes(), ResponseBytes: st.respBytes,
		Messages: st.counted, MessagesIn: st.in, MessagesOut: st.out,
		Tokens: asked, InputTokens: used.AllInput(), OutputTokens: used.Output,
		Upstream: st.upstream, Endpoint: st.endpoint, Consumer: consumer,
		RequestHeaders: st.r.Header, ResponseHeaders: st.w.Header(), Credentials: st.view.creds,
	}
	h.tap.Publish(st.stripe, &st.ev)
	st.ev = tap.Event{}
}

// endSpan ends the server span with the Revision, the Consumer and Tier
// when authenticated, the virtual model and the candidates that were tried
// when the request called one, what the Decoder of the Route says of the
// request, the method and the gRPC status of a call, the status and the RZ
// code.
func (st *state) endSpan(status int) {
	s := st.span
	if s == nil || st.spanEnded {
		return
	}
	st.spanEnded = true
	if st.view.revision != "" {
		s.SetAttr(catalog.AttrRevision, slog.StringValue(st.view.revision))
	}
	if id := st.x.Exchange().Identity(); id != nil && id.Consumer != nil {
		s.SetAttr(catalog.AttrConsumer, slog.StringValue(id.Consumer.Name))
		if t := id.Consumer.Tier; t != "" {
			s.SetAttr(catalog.AttrTier, slog.StringValue(t))
		}
	}
	if st.decision.Sampled {
		genai.Request(s, st.x.ModelCalls())
		if v, ok := st.x.Exchange().Protocol().(snapshot.Described); ok {
			v.Describe(s)
		}
	}
	if st.proto == emit.ProtoGRPC {
		end := transcode.Code(max(st.finalStatus(status), 0)) //nolint:gosec // G115: a gRPC status, which is a uint32.
		s.SetAttr(catalog.AttrRPCSystem, slog.StringValue(catalog.RPCSystemGRPC))
		s.SetAttr(catalog.AttrRPCMethod, slog.StringValue(strings.TrimPrefix(st.path, "/")))
		s.SetAttr(catalog.AttrRPCStatus, slog.StringValue(end.String()))
	}
	s.End(status, st.code, "")
}

// addrText returns source.ip as the access record writes it, the address
// without a port, "" when unknown; for the connection peer it is the
// address part of r.RemoteAddr, a string net/http already holds.
func addrText(src filter.Source, remote string) string {
	if !src.IP.IsValid() {
		return ""
	}
	if !src.FromHeader {
		if host, _, err := net.SplitHostPort(remote); err == nil {
			if a, err := netip.ParseAddr(host); err == nil && a == src.IP {
				return host
			}
		}
	}
	return src.IP.String()
}

// tlsVersion returns the access record's tls_version: 1.2 or 1.3, as CEL
// source.tlsVersion reads it, "" on cleartext.
func tlsVersion(s *tls.ConnectionState) string {
	if s == nil {
		return ""
	}
	switch s.Version {
	case tls.VersionTLS13:
		return "1.3"
	case tls.VersionTLS12:
		return "1.2"
	default:
		return ""
	}
}
