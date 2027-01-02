// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/device"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// SignInTime is how long the Policy of a listener may take to sign a device in, from its CONNECT on (target):
// as long as the device had for that.
const SignInTime = 10 * time.Second

// errSignInTime ends the context of a sign-in that took longer.
var errSignInTime = errors.New("handler: the Policy did not decide on a device in time")

var _ device.Gate = (*Handler)(nil)

// SignIn implements device.Gate: the CONNECT of a device is a request for the one Policy that
// mqtt.authentication of its listener names (docs/architecture/07-multi-protocol.md "MQTT listeners"). It
// holds an in-flight unit and a pin as any request does, and the Policy runs on the exchange and the executor
// of one, with its when, its failureMode and its metrics. Nothing of a Route is there: no Router, no other
// Phase, no span, no /tap event and no request metric. An access record says how it went.
func (h *Handler) SignIn(ctx context.Context, a *device.Applicant) device.Verdict {
	start := h.clk.Now()
	if !h.units.TryAcquire(1) {
		return h.turnedAway(codeFull)
	}
	defer h.units.Release(1)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	pin := &snapshot.PinnedRequest{Cancel: func() { cancel(nil) }}
	snap := h.snaps.Pin(a.Conn.Stripe(), pin)
	if snap == nil {
		return h.turnedAway(codeDrain)
	}
	defer h.snaps.Unpin(snap, a.Conn.Stripe(), pin)
	defer h.clk.AfterFuncAt(start.Add(SignInTime), func() { cancel(errSignInTime) }).Stop()
	s := signIn{h: h, a: a, start: start, snap: snap, pin: pin, sent: filter.Connect{UserName: a.UserName, Password: a.Password}}
	return s.run(ctx)
}

// turnedAway returns the verdict on a device that code refuses before anybody looked at it. It leaves no
// access record, as a request does not that gets the same.
func (h *Handler) turnedAway(code string) device.Verdict {
	return device.Verdict{Status: h.statusOf(code), Code: code}
}

// signIn is the sign-in of one device.
type signIn struct {
	h     *Handler
	a     *device.Applicant
	start time.Time
	snap  *snapshot.Snapshot
	pin   *snapshot.PinnedRequest
	// sent is what the Policy reads, and where it leaves its Grant.
	sent filter.Connect
}

// run has the Policy decide, writes the access record and returns the verdict.
func (s *signIn) run(ctx context.Context) device.Verdict {
	h, conn := s.h, s.a.Conn
	chain := s.chain()
	view := h.viewOf(s.snap)
	at := view.trusted.Resolve(conn.Peer(), nil)
	dev := &ingress.Device{Source: filter.Source{IP: at.IP, Port: at.Port, Peer: at.Peer, PeerTrusted: at.PeerTrusted}}
	scheme := v1alpha1.ListenerProtocolMQTT
	if s.a.TLS != nil {
		scheme = v1alpha1.ListenerProtocolMQTTS
		dev.TLS = &filter.ConnTLS{State: s.a.TLS, ClientCertRequested: conn.ClientCertRequested(), Cache: conn.Cache()}
	}
	// A sign-in has no span, so nothing samples it.
	var decision emit.Decision
	h.tracer.Decide(nil, 0, &decision)
	x := h.pool.Get()
	defer h.pool.Put(x)
	r := &http.Request{Method: http.MethodConnect, URL: &url.URL{}, Header: http.Header{}, Body: http.NoBody}
	x.Begin(r.WithContext(ctx), &exchange.Start{
		TraceID: decision.TraceID, Time: s.start, Listener: conn.Listener(), Scheme: string(scheme),
		Source: dev.Source, TLS: dev.TLS, Stripe: conn.Stripe(), Limits: s.snap.Gateway.Limits, Connect: &s.sent,
	})

	policy := h.exec.Begin(x, chain, storeOf(s.snap))
	defer policy.Release()
	var refused *filter.Response
	switch {
	case chain == nil:
		// A Revision took the listener away, or changed it, since the device connected. Its next
		// connection comes to what there is now.
		refused = &filter.Response{Status: http.StatusServiceUnavailable}
	case ctx.Err() == nil:
		refused = policy.Request(ctx, phase.OnRequestHeaders)
	}
	status, code := s.outcome(ctx, x, refused)
	took := h.clk.Now().Sub(s.start)
	if status != 0 {
		x.SetGenerated(&filter.Response{Status: status, Code: code})
	}
	x.SetFinal(filter.Final{Status: status, Code: code, Committed: status != 0}, took)
	policy.Log(context.WithoutCancel(ctx))
	if h.alog != nil && h.logged(s.snap, x, conn.Stripe()) {
		rec := h.alog.Acquire()
		x.FillAccess(rec)
		rec.SpanID = decision.ServerSpanID
		rec.Revision, rec.Protocol = view.revision, protoLabel(emit.ProtoMQTT)
		rec.Status, rec.Code, rec.Duration, rec.GatewayDurationSkipped = status, code, took, true
		rec.ClientAddress, rec.TLSVersion = addrText(dev.Source, ""), tlsVersion(s.a.TLS)
		h.alog.Submit(rec)
	}
	if status != http.StatusOK {
		return device.Verdict{Status: status, Code: code}
	}
	dev.Identity = x.Exchange().Identity()
	v := device.Verdict{Status: status, Device: dev, Grant: s.sent.Grant}
	if c := dev.Identity.Consumer; c != nil {
		v.Consumer = s.snap.ConsumerDigests[c.Name]
	}
	return v
}

// chain returns the chain with the Policy, which is nil where the listener is not in the snapshot as it was
// when the device connected.
func (s *signIn) chain() *snapshot.Chain {
	l := listenerOf(s.snap, s.a.Conn.Listener())
	if l == nil || l.MQTT == nil || l.MQTT.Digest != s.a.Conn.MQTT().Digest {
		return nil
	}
	return &l.MQTT.SignIn
}

// outcome returns the status that an HTTP client would get where the request x got the answer refused or, with
// nil, none, and the RZ code of it: 200 for a device that the Policy has authenticated, and 0 where its
// connection ended before.
func (s *signIn) outcome(ctx context.Context, x *exchange.Request, refused *filter.Response) (status int, code string) {
	h := s.h
	s.pin.Mu.Lock()
	ended := retire.Code(s.pin.Ended)
	s.pin.Mu.Unlock()
	switch {
	case ended != "":
		return h.statusOf(ended), ended
	case errors.Is(context.Cause(ctx), errSignInTime):
		// Whatever the Policy says then, it did not decide: a hash that nobody had the time to check is
		// no wrong password.
		return h.statusOf(executor.CodeUndecided), executor.CodeUndecided
	case ctx.Err() != nil:
		return 0, ""
	case refused != nil:
		return refused.Status, refused.Code
	case x.Exchange().Identity() == nil:
		return h.statusOf(executor.CodeAuthSkipped), executor.CodeAuthSkipped
	default:
		return http.StatusOK, ""
	}
}
