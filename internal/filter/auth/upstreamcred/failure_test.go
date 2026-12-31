// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamcred

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// recReasons records the failed fetches of each reason.
type recReasons [emit.NumAIRefreshFailureReasons]recCounter

// handles returns the counters for a Holder.
func (r *recReasons) handles() (out [emit.NumAIRefreshFailureReasons]emit.Counter) {
	for i := range r {
		out[i] = &r[i]
	}
	return out
}

// values returns what each counter holds.
func (r *recReasons) values() (out [emit.NumAIRefreshFailureReasons]uint64) {
	for i := range r {
		out[i] = r[i].n.Load()
	}
	return out
}

// only returns the values of one failure, for reason.
func only(reason int) (out [emit.NumAIRefreshFailureReasons]uint64) {
	out[reason] = 1
	return out
}

// TestFailureReasons: a failed fetch counts once for its reason and once in the
// counter without one. The reason is what its Source gives, wherever that stands
// in the chain of the error, or what kept the request from its answer; a
// credential that is over as it arrives and a Source that panics hold nothing the
// Node can use.
func TestFailureReasons(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	answers := func(err error) responder {
		return func(context.Context, int, secret.Store, time.Time) (Credential, error) { return Credential{}, err }
	}
	for _, tt := range []struct {
		name    string
		answer  responder
		timeout time.Duration
		want    int
	}{
		{"what the Source says", answers(Failure(emit.AIRefreshSecret, errEndpoint)), time.Hour, emit.AIRefreshSecret},
		{"what the Source says, wrapped", answers(fmt.Errorf("token request: %w", Failure(emit.AIRefreshDenied, errEndpoint))), time.Hour, emit.AIRefreshDenied},
		{"what the Source says of a timeout", answers(Failure(emit.AIRefreshUnavailable, context.DeadlineExceeded)), time.Hour, emit.AIRefreshUnavailable},
		{"no word of the Source", answers(errEndpoint), time.Hour, emit.AIRefreshConnect},
		{"a refused connection", answers(&url.Error{Op: "Post", URL: "https://id.example/token", Err: refused}), time.Hour, emit.AIRefreshConnect},
		{"an address that the egress guard refuses", answers(fmt.Errorf("token request: %w", egress.ErrDenied)), time.Hour, emit.AIRefreshConnect},
		{"a connection that timed out", answers(&net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}), time.Hour, emit.AIRefreshTimeout},
		{"a request past its deadline", answers(&url.Error{Op: "Post", URL: "https://id.example/token", Err: context.DeadlineExceeded}), time.Hour, emit.AIRefreshTimeout},
		{"a fetch past its timeout", func(ctx context.Context, _ int, _ secret.Store, _ time.Time) (Credential, error) {
			<-ctx.Done()
			return Credential{}, errLate
		}, time.Millisecond, emit.AIRefreshTimeout},
		{"a redirect", answers(fmt.Errorf("token request: %w", egress.ErrRedirect)), time.Hour, emit.AIRefreshInvalid},
		{"an answer that is too long", answers(fmt.Errorf("token response: %w", egress.ErrBodyTooLarge)), time.Hour, emit.AIRefreshInvalid},
		{"a credential that is over", issue(0), time.Hour, emit.AIRefreshInvalid},
		{"a Source that panics", func(context.Context, int, secret.Store, time.Time) (Credential, error) { panic("source failure") }, time.Hour, emit.AIRefreshInvalid},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := running(t)
			all, reasons := &recCounter{}, &recReasons{}
			l := h.reg.Acquire(Key{Provider: "vertex", Params: testParams{}, Timeout: tt.timeout}, func() Source { return newSource(tt.answer) },
				Holder{Failures: all, Reasons: reasons.handles()})
			t.Cleanup(l.Close)
			if _, _, err := l.Get(t.Context(), emit.NoopExcluder()); err == nil {
				t.Fatal("Get returned a credential")
			}
			h.waitFetches(1)
			if got, want := reasons.values(), only(tt.want); got != want || all.n.Load() != 1 {
				t.Errorf("the failures by reason are %v and %d in all, want %v and 1", got, all.n.Load(), want)
			}
		})
	}
}

// TestFailureKeepsItsError: a failure with a reason reads and matches as the
// error it is made of.
func TestFailureKeepsItsError(t *testing.T) {
	err := fmt.Errorf("fetch: %w", Failure(emit.AIRefreshInvalid, errEndpoint))
	if !errors.Is(err, errEndpoint) || err.Error() != "fetch: "+errEndpoint.Error() {
		t.Errorf("the failure is %q, want the text and the identity of %q", err, errEndpoint)
	}
}

// TestReasonOfStatus covers what an answer other than 200 counts as.
func TestReasonOfStatus(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusCreated: emit.AIRefreshInvalid, http.StatusNoContent: emit.AIRefreshInvalid,
		http.StatusFound: emit.AIRefreshInvalid, http.StatusNotModified: emit.AIRefreshInvalid,
		http.StatusBadRequest: emit.AIRefreshDenied, http.StatusUnauthorized: emit.AIRefreshDenied,
		http.StatusForbidden: emit.AIRefreshDenied, http.StatusNotFound: emit.AIRefreshDenied,
		http.StatusRequestTimeout: emit.AIRefreshUnavailable, http.StatusTooManyRequests: emit.AIRefreshUnavailable,
		http.StatusInternalServerError: emit.AIRefreshUnavailable, http.StatusBadGateway: emit.AIRefreshUnavailable,
		http.StatusServiceUnavailable: emit.AIRefreshUnavailable, http.StatusGatewayTimeout: emit.AIRefreshUnavailable,
	} {
		if got := ReasonOfStatus(status); got != want {
			t.Errorf("the status %d counts as reason %d, want %d", status, got, want)
		}
	}
}
