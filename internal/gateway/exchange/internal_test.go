// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// TestInternal checks where filter.Exchange.Internal runs a request: in every
// request Phase of the client view, through Start.Internal, and nowhere else,
// neither in a later Phase, on a leg, nor for a request that was given none,
// such as an internal one or the next one of the pooled state.
func TestInternal(t *testing.T) {
	f := newFixture(t)
	want := &filter.InternalResponse{Status: http.StatusOK}
	q := &filter.InternalRequest{Route: "orders"}
	var ran []*filter.InternalRequest
	s := start("/mcp")
	s.Internal = func(_ context.Context, q *filter.InternalRequest) (*filter.InternalResponse, error) {
		ran = append(ran, q)
		return want, nil
	}
	x := f.pool.Get()
	x.Begin(serverRequest(http.MethodPost, "/mcp", "", nil), s)
	x.SetRoute(testRoute("mcp", snapshot.BodyNeeds{}), nil)
	p := testPolicy("tools", 0, phase.ClassTransform, phase.ScopeRoute, 0)

	for ph := range phase.Count {
		if !ph.ClientLeg() {
			continue
		}
		ran = nil
		x.Enter(p, ph, nil)
		got, err := x.Exchange().Internal(t.Context(), q)
		if ph.CanShortCircuit() {
			if err != nil || got != want || len(ran) != 1 || ran[0] != q {
				t.Errorf("Internal in %v = %v, %v after %d requests, want the response of the one", ph, got, err, len(ran))
			}
		} else if !errors.Is(err, filter.ErrNotAvailable) || got != nil || len(ran) != 0 {
			t.Errorf("Internal in %v = %v, %v after %d requests, want ErrNotAvailable and none", ph, got, err, len(ran))
		}
	}

	ran = nil
	l := x.Leg("orders", "")
	l.Enter(p, phase.OnUpstreamRequest, nil)
	if got, err := l.Exchange().Internal(t.Context(), q); !errors.Is(err, filter.ErrNotAvailable) || got != nil || len(ran) != 0 {
		t.Errorf("Internal on a leg = %v, %v after %d requests, want ErrNotAvailable and none", got, err, len(ran))
	}
	l.Release()
	f.pool.Put(x)

	y := f.begin(serverRequest(http.MethodPost, "/mcp", "", nil))
	defer f.pool.Put(y)
	y.Enter(p, phase.OnRequestBody, nil)
	if got, err := y.Exchange().Internal(t.Context(), q); !errors.Is(err, filter.ErrNotAvailable) || got != nil || len(ran) != 0 {
		t.Errorf("Internal of a request without = %v, %v after %d requests, want ErrNotAvailable and none", got, err, len(ran))
	}
}
