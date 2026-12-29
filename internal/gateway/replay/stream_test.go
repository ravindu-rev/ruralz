// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestReplayReadsAStream checks that the Response Cache gets an event stream
// as the onChunk Policies of the leg leave it, without those of the client
// chain, that one a Policy ended early ends in an error and never as a whole
// body, and that a stream without a reservation is no response. The leg ends
// with the body.
func TestReplayReadsAStream(t *testing.T) {
	onChunk := func(name string, scope phase.Scope, do func(filter.Chunk) filter.Result) *snapshot.Policy {
		p := handlertest.Policy(name, phase.ClassCustom, v1alpha1.PolicyTypePlugin, handlertest.FilterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
			return do(x.Chunk())
		}), phase.OnChunk)
		p.Scope = scope
		return p
	}
	never := func(filter.Chunk) filter.Result {
		t.Error("a Policy of the client chain saw a replay")
		return filter.Next()
	}
	upper := func(c filter.Chunk) filter.Result {
		if err := c.Replace([]byte(strings.ToUpper(string(c.Data())))); err != nil {
			return filter.Undecided("", err)
		}
		return filter.Next()
	}
	tests := []struct {
		name string
		do   func(filter.Chunk) filter.Result
		// spent has others hold the whole buffer budget.
		spent bool
		want  string
		err   error
		code  string
	}{
		{name: "whole", do: upper, want: "DATA: 1\n\nDATA: 2\n\n"},
		{name: "ended on purpose", do: func(c filter.Chunk) filter.Result { c.End(""); return filter.Next() }, want: "data: 1\n\n", err: stream.ErrEnd},
		{name: "failed", do: func(filter.Chunk) filter.Result { return filter.Undecided("", io.ErrNoProgress) }, err: io.ErrNoProgress, code: "RZ-PLG-001"},
		{name: "without a reservation", do: upper, spent: true, err: ErrGenerated, code: "RZ-RT-004"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, 4)
			if tt.spent {
				if err := f.budget.ReserveStream(f.budget.Total(), 0); err != nil {
					t.Fatal(err)
				}
			}
			var leg *snapshot.LegStream
			legs := &legRunner{fn: func(ctx context.Context, name string, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				run := o.Hooks.BeginLeg(ctx, name, "")
				if !run.Keep(&filter.Leg{Upstream: name, Attempt: 1}, nil) {
					t.Error("the leg has no onChunk Policy")
				}
				leg = snapshot.NewLegStream(run, nil)
				return &snapshot.UpstreamResponse{
					Status: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Upstream: name, Leg: leg,
					Body: &legBody{Reader: strings.NewReader("data: 1\n\ndata: 2\n\n"), end: func() { leg.End(ctx) }},
				}, nil
			}}
			rt := plainRoute(0)
			rt.Policies = []*snapshot.Policy{onChunk("client", phase.ScopeRoute, never)}
			rt.Legs = map[string][]*snapshot.Policy{"orders": {onChunk("leg", phase.ScopeUpstream, tt.do)}}
			f.publish(handlertest.Spec{Legs: legs, Routes: []handlertest.Route{rt}})
			resp, _, err := f.p.Replay(t.Context(), "orders", "orders", "", saved(t, "http://api.example/v1", http.Header{}))
			var got []byte
			if err == nil {
				got, err = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
			}
			if code, _ := errcode.CodeOf(err); string(got) != tt.want || !errors.Is(err, tt.err) || code != tt.code {
				t.Errorf("read %q, %v; want %q, %v %s", got, err, tt.want, tt.err, tt.code)
			}
			if !leg.Ended() || f.units.InUse() != 0 {
				t.Errorf("leg ended: %t; units %d", leg.Ended(), f.units.InUse())
			}
		})
	}
}

// legBody is a leg's body, whose Close ends the leg.
type legBody struct {
	io.Reader
	end func()
}

func (b *legBody) Close() error { b.end(); return nil }
