// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// ErrUnanswered is the uncoded error of a leg with a Caller whose last
// attempt got a response that is no answer (Caller.Done).
var ErrUnanswered = errors.New("upstream: the response of the last attempt is no answer")

// Caller makes the calls of a leg whose attempts do not forward the client's
// request: those of an ai Upstream, whose provider may speak another API than
// the client (docs/architecture/06-ai-llm-gateway.md "Unified API"). The
// Policies of the Upstream see the request and the response in the client's
// API, so a Caller makes the request twice, as they see it and as it goes
// out, and turns the response before they see it.
//
// The leg calls it on its own goroutine, for each attempt in the order of the
// methods from Request on. An attempt that the Phases or Send end is not sent,
// and one that ends because the request itself did is not judged, so Fail,
// Retry and Done do not follow then.
type Caller interface {
	// Hooks returns the upstream-leg Phases of the request, which begin with
	// its first attempt; nil runs none. The legs of one request share them, so
	// a leg with a Caller does not end them, unless a Policy waits for the
	// messages of the response: then they end as the Leg of that response.
	Hooks(ctx context.Context) snapshot.LegRun
	// Request returns the request of the attempt as the Policies see it, with
	// the context ctx. All it holds is the attempt's own.
	Request(ctx context.Context, a CallAttempt) *http.Request
	// Send returns the request that goes to the Endpoint in place of r, the
	// request of Request as the Policies left it. Nothing changes it any more.
	// With an error nothing is sent, and the leg ends.
	Send(ctx context.Context, r *http.Request) (*http.Request, error)
	// Receive reads as much of resp as says how the attempt went and returns
	// the response that the Policies see, with the status of resp. The
	// deadline of the attempt goes on until then. After an error, with which
	// it has closed the body of resp, the attempt counts as one that got no
	// response.
	Receive(ctx context.Context, resp *http.Response) (*http.Response, error)
	// Fail says that the attempt got no response, before the Policies hear of
	// it: err, of the kind, is what the round trip or Receive returned, or says
	// that the deadline of the attempt passed meanwhile. The leg has closed the
	// body of a response that Receive returned too late.
	Fail(kind resilience.Kind, err error)
	// Retry reports whether the attempt, which has ended or has its response,
	// may be followed by another one of the leg. asked says that a Policy
	// asked for that; else retryOn has to agree. The other conditions of a
	// retry hold in either case.
	Retry(asked bool) bool
	// Done says whether another attempt follows, and reports whether the
	// attempt's response is the answer of the leg. It never is before another
	// attempt. The Caller has closed the body of a response that is none.
	Done(again bool) bool
	// Ended says that an attempt is over, once for each Request, and hands over
	// its span with what the leg would have ended it with: the Caller ends s, for
	// what the span says of a call may be known only later than the leg is done
	// with it. For an answer it comes with the end of its body, or with that of
	// the Leg of the response where a Policy waits for the messages.
	Ended(s emit.Span, status int, errType string)
}

// CallAttempt is an attempt as its Caller knows it.
type CallAttempt struct {
	// Number counts the attempts of the request from 1, those of its earlier
	// legs included (Target.Attempts).
	Number int
	// Span is the attempt's span, which is open until the Caller ends it
	// (Caller.Ended).
	Span emit.Span
}

// receive has the leg's Caller read the start of resp, the answer to req, or all
// of it. Its reads are Upstream I/O, out of gateway-added time, as are those that
// the reader of the leg's response makes later. No Caller asks for an upgrade, so
// a 101 is no response. A Caller that panics has not closed the body.
func (ls *legState) receive(ctx context.Context, req *http.Request, resp *http.Response) (*http.Response, error) {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return nil, switched(nil, req, resp)
	}
	body, returned := resp.Body, false
	defer func() {
		if !returned {
			_ = body.Close()
		}
	}()
	if ex := ls.o.Excluder; ex != nil {
		resp.Body = &excludedBody{ReadCloser: resp.Body, ex: ex, clk: ls.u.rt.m.clk}
	}
	resp, err := ls.t.Caller.Receive(ctx, resp)
	returned = true
	return resp, err
}

// excludedBody marks each read of an Upstream's response body out of
// gateway-added time.
type excludedBody struct {
	io.ReadCloser
	ex  emit.Excluder
	clk clock.Clock
}

// Read reads the body.
func (b *excludedBody) Read(p []byte) (int, error) {
	b.ex.Enter(b.clk.Now())
	n, err := b.ReadCloser.Read(p)
	b.ex.Leave(b.clk.Now())
	return n, err
}
