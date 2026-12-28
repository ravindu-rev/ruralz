// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

var _ upstream.Caller = (*run)(nil)

// Hooks implements upstream.Caller.
func (r *run) Hooks(ctx context.Context) snapshot.LegRun {
	r.hook(ctx)
	if r.hooks != nil && r.draft != nil {
		return stepHooks{r.hooks, r}
	}
	return r.hooks
}

// hook begins the Phases of a leg, unless one is open.
func (r *run) hook(ctx context.Context) {
	if r.hooks == nil && r.out.Hooks != nil {
		r.hooks = r.out.Hooks.BeginLeg(ctx, r.up.Name, r.step)
	}
}

// Request implements upstream.Caller: the request in the API of the client, at the
// origin of the provider, with those fields of the client that a provider may get.
func (r *run) Request(ctx context.Context, a upstream.CallAttempt) *http.Request {
	r.span, r.attempt, r.answer, r.response, r.failure, r.broken, r.more = a.Span, nil, nil, nil, nil, false, false
	allowed := r.to.Provider.Spec.AllowedBetas
	h := dialect.ProviderHeader(r.msg.header, allowed)
	r.shown = h.Clone()
	q := &http.Request{
		Method: r.msg.method, URL: &url.URL{Scheme: r.target.Base.Scheme, Host: r.target.Base.Host, RawQuery: r.msg.query},
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: h, Host: r.target.Base.Host,
		Body: unread{}, ContentLength: int64(len(r.msg.body)),
	}
	routematch.SetRequestPath(q.URL, r.msg.path)
	if r.draft != nil {
		r.redraft(q, allowed)
	}
	return q.WithContext(ctx)
}

// Send implements upstream.Caller: the call of the provider, with what the Policies
// of the Upstream have changed in q (docs/architecture/06-ai-llm-gateway.md "Native
// passthrough").
func (r *run) Send(ctx context.Context, q *http.Request) (*http.Request, error) {
	r.asked = q
	if err := r.prepare(ctx, q); err != nil {
		return nil, err
	}
	h := r.made.Header.Clone()
	carry(h, r.shown, q.Header)
	// A transport would ask for a coding, and name itself, where the fields are
	// missing.
	h["Accept-Encoding"] = []string{"identity"}
	if _, ok := h["User-Agent"]; !ok {
		h["User-Agent"] = []string{""}
	}
	to, err := provider.CallURL(r.to.Provider.Spec.Dialect, r.target.Base, r.made.Path, join(r.made.Query, added(r.msg.query, q.URL.RawQuery)))
	if err != nil {
		r.fatal = refusal(r.call, err)
		return nil, err
	}
	out := (&http.Request{
		Method: r.made.Method, URL: to, Host: to.Host, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: h,
	}).WithContext(ctx)
	if p := r.payload; len(r.made.Body) > 0 {
		out.Body, out.ContentLength = p.reader(), int64(len(r.made.Body))
		out.GetBody = func() (io.ReadCloser, error) { return p.reader(), nil }
	}
	r.abandon()
	r.reached.Store(false)
	r.attempt = r.call.Begin(r.to, r.env.Clock.Now())
	if r.env.Started != nil {
		r.env.Started(r.call, r.attempt, r.span, r.made)
	}
	// Nothing changes, logs or copies the request behind its credential.
	if err := r.target.Credential.Attach(ctx, out); err != nil {
		if ctx.Err() == nil || resilience.Expired(ctx) {
			r.failure = &modelcall.Failure{Class: dialect.FailureCredential, Err: err}
			r.reroute()
		}
		return nil, err
	}
	r.attempt.Started = r.env.Clock.Now()
	return out, nil
}

// abandon marks the attempt before the one that begins now, if the Node itself has
// ended it: its provider may go on with it all the same, and bill it
// (docs/architecture/06-ai-llm-gateway.md "Settlement").
func (r *run) abandon() {
	attempts := r.call.Attempts()
	if n := len(attempts); n > 0 && r.cut && attempts[n-1].Settlement == usage.SettlementInterrupted {
		attempts[n-1].Settlement = usage.SettlementAbandoned
	}
	r.cut = false
}

// Receive implements upstream.Caller. It reads an answer as far as its first content
// event, which commits it, or to its end where nothing of it may go out before
// (docs/architecture/06-ai-llm-gateway.md "Streaming"). The Policies of the Upstream
// get what is left of its header for a client, and what they set themselves goes on
// from there. No API has a trailer section, so nothing of one goes on either.
func (r *run) Receive(ctx context.Context, resp *http.Response) (*http.Response, error) {
	given := resp.Header
	httpfield.StripHopByHop(given, httpfield.TowardClient)
	resp = &http.Response{
		Status: resp.Status, StatusCode: resp.StatusCode, Proto: resp.Proto, ProtoMajor: resp.ProtoMajor, ProtoMinor: resp.ProtoMinor,
		Header: dialect.ClientHeader(given), Body: resp.Body, ContentLength: resp.ContentLength, Request: r.asked,
	}
	r.attempt.Status, r.response = resp.StatusCode, resp
	switch r.read(ctx, resp, given); {
	case r.answer == nil:
		_ = resp.Body.Close()
	case r.failure != nil && !r.declined():
		_ = r.answer.Close()
	default:
		if r.failure == nil {
			r.answer.commit(func(over error) { r.early(ctx, over) }, nil)
		}
		resp.Body = r.answer
		return resp, nil
	}
	resp.Body = http.NoBody
	switch r.failure.Class {
	case dialect.FailureServer, dialect.FailurePreContent:
		if resp.StatusCode/100 == 2 {
			// The provider has not answered, whatever its status says: retryOn,
			// failureWhen and the health of the Endpoint take it for that.
			return nil, r.failure.Err
		}
	default:
	}
	return resp, nil
}

// declined reports an attempt that the content policy of the provider has ended.
func (r *run) declined() bool {
	return r.failure != nil && r.failure.Class == dialect.FailureContentPolicy
}

// Fail implements upstream.Caller.
func (r *run) Fail(kind resilience.Kind, err error) {
	r.cut = r.cut || kind == resilience.KindTimeout
	if r.failure != nil {
		return
	}
	r.failure = &modelcall.Failure{Class: dialect.FailureConnect, Status: r.attempt.Status, Err: err}
	if kind == resilience.KindTimeout || r.attempt.Status != 0 {
		r.failure.Class = dialect.FailurePreContent
	}
}

// Retry implements upstream.Caller.
func (r *run) Retry(asked bool) bool {
	if r.failure == nil {
		return asked && r.call.Another()
	}
	r.reroute()
	return r.call.Another() && (asked || r.verdict == modelcall.Retry)
}

// reroute ends the attempt, which has failed, and asks the routing what follows.
func (r *run) reroute() {
	r.settle()
	r.verdict = r.routing.Failed(r.attempt)
}

// others reports whether another candidate is asked after a failed attempt.
func (r *run) others() bool { return r.verdict != modelcall.Fail && r.follow() }

// errAsked is why the answer of an attempt went nowhere that did not fail. Its
// Failure has no class, since nothing is wrong with the candidate.
var errAsked = errors.New("ai: a Policy of the Upstream asks for another attempt")

// Done implements upstream.Caller.
func (r *run) Done(again bool) bool {
	switch {
	case r.declined():
		r.park()
	case r.failure == nil && !again:
		return r.answer != nil
	case r.failure == nil:
		_, over := r.answer.result()
		r.cut = over == nil
		r.failure = &modelcall.Failure{Status: r.attempt.Status, Err: errAsked}
		_ = r.answer.Close()
		r.reroute()
	}
	r.more = again || r.others()
	return false
}

// Ended implements upstream.Caller. Whatever has ended the attempt, it is settled
// before its span ends.
func (r *run) Ended(s emit.Span, status int, errType string) {
	defer s.End(status, "", errType)
	r.settle()
	if r.attempt != nil && r.env.Ended != nil {
		r.env.Ended(r.call, r.attempt, s, r.more)
	}
}

// park keeps what the attempt has been refused with, in the place of an earlier one.
func (r *run) park() {
	r.forget()
	if s, ok := r.answer.(*events); ok {
		// It is whole, and its connection goes with the attempt.
		_ = s.raw.Close()
	}
	r.refused = &refused{attempt: r.attempt, response: r.response, answer: r.answer, asked: r.asked, span: r.span}
}
