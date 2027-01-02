// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// clientValue is the client's body as the outgoing request of a message has it.
type clientValue struct {
	io.ReadCloser
	snapshot.BodyHolder
}

// TestLegHeldBody checks a body that a Policy of the Upstream writes for a request
// whose own can be held: the bytes of the Policy stay, without a copy and with their
// reservation, when the leg and the request are over, and so does the client's body,
// of which they may be a part.
func TestLegHeldBody(t *testing.T) {
	f := newFixture(t)
	x := f.gatedRequest(t, `{"client":1}`, jsonHeader())
	l := x.Leg("events", "")
	out := outRequest(t, x, "")
	out.Body = clientValue{ReadCloser: out.Body, BodyHolder: &x.reqBody}
	l.SetLeg(&filter.Leg{Upstream: "events", Attempt: 1, Request: out})
	l.Enter(legPolicy(), phase.OnUpstreamRequest, nil)
	m := l.Exchange().Message()
	if err := m.SetBody(context.Background(), []byte(`{"first":1}`)); err != nil {
		t.Fatal(err)
	}
	text := []byte(`{"second":2}`)
	if err := m.SetBody(context.Background(), text); err != nil {
		t.Fatal(err)
	}
	h, ok := out.Body.(snapshot.BodyHolder)
	if !ok {
		t.Fatalf("the body of the request is a %T, want one that can be held", out.Body)
	}
	b, release, err := h.Hold()
	if err != nil || &b[0] != &text[0] || readAll(t, out.Body) != string(text) {
		t.Fatalf("Hold() = %q, %v, want the bytes of the last Policy", b, err)
	}
	if _, _, err := h.Hold(); !errors.Is(err, errHeld) {
		t.Errorf("a second Hold() = %v, want errHeld", err)
	}
	l.Release()
	f.pool.Put(x)
	if got := f.bud.Used(); got != 2*32<<10 || string(b) != string(text) {
		t.Errorf("the budget has %d bytes and the body is %q after the request, want the two bodies", got, b)
	}
	release()
	if got := f.bud.Used(); got != 0 {
		t.Errorf("the budget has %d bytes after the release, want 0", got)
	}
}

// TestLegHeldBodyAfterLeg checks that a body that a Policy wrote cannot be held once
// its leg is over, which has given the memory back.
func TestLegHeldBodyAfterLeg(t *testing.T) {
	f := newFixture(t)
	x := f.gatedRequest(t, `{}`, jsonHeader())
	defer f.pool.Put(x)
	l := x.Leg("events", "")
	out := outRequest(t, x, "")
	out.Body = clientValue{ReadCloser: out.Body, BodyHolder: &x.reqBody}
	l.SetLeg(&filter.Leg{Upstream: "events", Attempt: 1, Request: out})
	l.Enter(legPolicy(), phase.OnUpstreamRequest, nil)
	if err := l.Exchange().Message().SetBody(context.Background(), []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	l.Release()
	if b, _, err := out.Body.(snapshot.BodyHolder).Hold(); b != nil || !errors.Is(err, errClosed) {
		t.Errorf("Hold() after the leg = %q, %v, want errClosed", b, err)
	}
}

// TestLegHeldBodyWithoutRoom checks that the two accounts that share the increments of
// the leg from then on may need one more than it had, and that a budget without one
// keeps the body with the leg.
func TestLegHeldBodyWithoutRoom(t *testing.T) {
	f := newFixtureBudget(t, 4*32<<10) // A quarter of it is the share of the streams.
	x := f.gatedRequest(t, `{}`, jsonHeader())
	defer f.pool.Put(x)
	l := x.Leg("events", "")
	defer l.Release()
	out := outRequest(t, x, "")
	out.Body = clientValue{ReadCloser: out.Body, BodyHolder: &x.reqBody}
	l.SetLeg(&filter.Leg{Upstream: "events", Attempt: 1, Request: out})
	l.Enter(legPolicy(), phase.OnUpstreamRequest, nil)
	if err := l.Exchange().Reserve(33 << 10); err != nil {
		t.Fatal(err)
	}
	if err := l.Exchange().Message().SetBody(context.Background(), make([]byte, 31<<10)); err != nil {
		t.Fatal(err)
	}
	used := f.bud.Used()
	if b, _, err := out.Body.(snapshot.BodyHolder).Hold(); b != nil || !errors.Is(err, filter.ErrBudget) || f.bud.Used() != used {
		t.Errorf("Hold() without room = %d bytes, %v with %d bytes of the budget, want ErrBudget and %d", len(b), err, f.bud.Used(), used)
	}
}
