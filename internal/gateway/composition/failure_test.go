// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestErrorHasTheAnswer checks what the error of a composition tells of the answer that
// failed a step, by which a message is tried again or not
// (docs/architecture/07-multi-protocol.md "How a message ends"): its status, and the
// time that its Retry-After asks for, in seconds or as a date. It tells neither of a
// failure that is no answer.
func TestErrorHasTheAnswer(t *testing.T) {
	later := epoch().Add(90 * time.Second).Format(http.TimeFormat)
	earlier := epoch().Add(-time.Minute).Format(http.TimeFormat)
	said := func(status int, retry string) func(context.Context, upstream.Target) (*snapshot.UpstreamResponse, error) {
		return answer(func() *snapshot.UpstreamResponse {
			h := http.Header{"Content-Type": {"application/json"}}
			if retry != "" {
				h.Set("Retry-After", retry)
			}
			return respWith(status, h, `{}`)
		})
	}
	for _, tt := range []struct {
		name  string
		mode  v1alpha1.CompositionMode
		leg   func(context.Context, upstream.Target) (*snapshot.UpstreamResponse, error)
		code  string
		after time.Duration
		want  int
	}{
		{"seconds", v1alpha1.CompositionModeAggregate, said(http.StatusServiceUnavailable, "7"), CodeStepStatus, 7 * time.Second, 503},
		{"a date", v1alpha1.CompositionModeAggregate, said(http.StatusTooManyRequests, later), CodeStepStatus, 90 * time.Second, 429},
		{"a date that has passed", v1alpha1.CompositionModeAggregate, said(http.StatusTooManyRequests, earlier), CodeStepStatus, 0, 429},
		{"no time", v1alpha1.CompositionModeAggregate, said(http.StatusNotFound, ""), CodeStepStatus, 0, 404},
		{"no valid time", v1alpha1.CompositionModeAggregate, said(http.StatusRequestTimeout, "soon"), CodeStepStatus, 0, 408},
		{"a step before the last one", v1alpha1.CompositionModeSequential, said(http.StatusBadGateway, "3"), CodeStepStatus, 3 * time.Second, 502},
		{"no answer", v1alpha1.CompositionModeAggregate, func(context.Context, upstream.Target) (*snapshot.UpstreamResponse, error) {
			return nil, &upstream.LegError{Upstream: "a", Err: codedErr("RZ-UP-001")}
		}, "RZ-UP-001", 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, "a", "b")
			f.leg("a").fn = tt.leg
			f.leg("b").fn = said(http.StatusOK, "")
			_, err := f.forward(f.compile(composition(tt.mode, stepTo("first", "a", "/a"), stepTo("second", "b", "/b"))))
			var ce *Error
			if !errors.As(err, &ce) || codeOf(err) != tt.code || ce.Step != "first" {
				t.Fatalf("Forward = %v, want %s for the step first", err, tt.code)
			}
			if ce.Answer != tt.want || ce.RetryAfter != tt.after || ce.Final {
				t.Errorf("the error has the status %d and the time %v, final %v; want %d and %v", ce.Answer, ce.RetryAfter, ce.Final, tt.want, tt.after)
			}
		})
	}
}

// TestErrorOfAPolicyHasNoAnswer checks a step that a Policy of its Upstream answered:
// the request fails with the response of that Policy, and no Upstream has said anything.
func TestErrorOfAPolicyHasNoAnswer(t *testing.T) {
	f := newFixture(t, "a", "b")
	f.leg("a").fn = answer(func() *snapshot.UpstreamResponse {
		return &snapshot.UpstreamResponse{Status: 503, Upstream: "a", Generated: &filter.Response{Status: 503, Header: http.Header{"Retry-After": {"9"}}}}
	})
	resp, err := f.forward(f.compile(composition(v1alpha1.CompositionModeAggregate, stepTo("first", "a", "/a"), stepTo("second", "b", "/b"))))
	if err != nil || resp.Generated == nil || resp.Status != 503 {
		t.Errorf("Forward = %+v, %v, want the response of the Policy", resp, err)
	}
}

// TestErrorOfABroker checks that the error of a composition says whether the broker of
// its step refused the message for good.
func TestErrorOfABroker(t *testing.T) {
	for _, final := range []bool{true, false} {
		f := newFixture(t, "a")
		f.leg("a").fn = func(context.Context, upstream.Target) (*snapshot.UpstreamResponse, error) {
			return nil, &upstream.LegError{Upstream: "a", Attempts: 1, Err: codedErr("RZ-UP-013"), Final: final}
		}
		_, err := f.forward(f.compile(composition(v1alpha1.CompositionModeSequential, stepTo("s", "a", "/s"))))
		var ce *Error
		if !errors.As(err, &ce) || codeOf(err) != "RZ-UP-013" || ce.Final != final || ce.Answer != 0 {
			t.Errorf("Forward = %v, want RZ-UP-013 with Final %v", err, final)
		}
	}
}
