// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"io"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// The operation of the tests of this file, and what its request says before the
// variables.
const (
	fixedDocument = `query Get($id: ID!, $n: Int) { product(id: $id, first: $n) { id } }`
	fixedHead     = `{"query":"query Get($id:ID!$n:Int){product(id:$id first:$n){id}}","operationName":"Get","variables":`
)

// sender is the Sender behind a fixed operation: it keeps the last leg, and
// answers 200.
type sender struct {
	o snapshot.Outbound
	t upstream.Target
}

// ForwardTo implements Sender.
func (s *sender) ForwardTo(_ context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	s.o, s.t = *o, t
	return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
}

// fixedOf returns the leg of a Route whose operation is fixedDocument with these
// variables, for requests of at most limit bytes, and what is behind it.
func fixedOf(tb testing.TB, limit int64, variables map[string]string) (*fixed, *sender, error) {
	tb.Helper()
	op, err := gql.ParseFixed(fixedDocument)
	if err != nil {
		tb.Fatal(err)
	}
	s := &sender{}
	c := FixedConfig{Route: "rest", Operation: op, Forward: s, Limits: snapshot.Limits{MaxRequestBodyBytes: limit}}
	// The names go in backward, so that their order in a request is the leg's doing.
	for _, name := range slices.Backward(slices.Sorted(maps.Keys(variables))) {
		c.Variables = append(c.Variables, Variable{Name: name, Value: celtest.Program(tb, celtest.At(expr.PlaceOperationVariables), variables[name])})
	}
	f, err := newFixed(&c)
	return f, s, err
}

// ledgered is an exchange whose memory a ledger gives out.
type ledgered struct {
	filter.Exchange
	l *allocs.Ledger
}

// Reserve implements filter.Exchange.
func (x *ledgered) Reserve(n int64) error { return x.l.Reserve(n) }

// Release implements filter.Exchange.
func (x *ledgered) Release(n int64) { x.l.Release(n) }

// TestFixedLeg covers the request of a fixed operation as its leg gets it: the same
// bytes for each attempt, marked as the Node's own, with the variables in the order
// of their names, and nothing of the client's request changed by it.
func TestFixedLeg(t *testing.T) {
	n := newNode(t, 1<<20)
	f, s, err := fixedOf(t, 1<<20, map[string]string{"n": "size(request.body)", "id": `request.query["id"]`})
	if err != nil {
		t.Fatal(err)
	}
	h := http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"identity"}, "X-Tag": make([]string, 1, 8), "Accept": {"text/html"}}
	h["X-Tag"][0] = "a"
	x := n.begin(arrival(http.MethodPut, "/products?id=7", `[1,2,3]`, h))
	x.Enter(nil, phase.OnRequestBody, nil)
	o := x.Outbound()
	o.Trailer = http.Header{"X-Sum": {"1"}}
	before, was := o.X.Header().Clone(), *o

	target := upstream.Target{Step: "s", Method: http.MethodPost, Path: Path}
	if _, err := f.Leg(t.Context(), o, target); err != nil {
		t.Fatal(err)
	}
	if s.t != target {
		t.Errorf("the leg goes to %+v, want %+v", s.t, target)
	}
	want := fixedHead + `{"id":"7","n":3}}`
	for i := range 2 {
		rc, err := s.o.Body.Open()
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(rc); err != nil || string(b) != want {
			t.Errorf("attempt %d gets %q (%v), want %q", i, b, err, want)
		}
	}
	if b := s.o.Body; !b.Replayable() || b.ContentLength() != int64(len(want)) || string(b.Buffered()) != want {
		t.Errorf("the body is replayable: %t, of length %d, with %q in memory", b.Replayable(), b.ContentLength(), b.Buffered())
	}
	if !s.o.Own || s.o.Trailer != nil {
		t.Errorf("the request is the Node's own: %t, with the client's trailers: %t", s.o.Own, s.o.Trailer != nil)
	}

	// A leg that changes its header fields changes them for itself.
	own := s.o.X.Header()
	own["X-Tag"] = append(own["X-Tag"], "b")
	if got := o.X.Header(); !maps.EqualFunc(got, before, slices.Equal) || got["X-Tag"][:2][1] != "" {
		t.Errorf("the client's header fields are %q, want %q", got, before)
	}
	if o.Own || o.Body != was.Body || o.Trailer == nil || o.X != was.X {
		t.Error("the leg changed the client's request")
	}
}

// TestFixedIdempotency covers which fixed operations an Upstream may get twice at the
// same time, all of them by POST: the queries.
func TestFixedIdempotency(t *testing.T) {
	for document, want := range map[string]snapshot.Idempotency{"{a}": snapshot.Idempotent, "query Q{a}": snapshot.Idempotent, "mutation{a}": snapshot.NotIdempotent} {
		op, err := gql.ParseFixed(document)
		if err != nil {
			t.Fatal(err)
		}
		s := &sender{}
		f, err := newFixed(&FixedConfig{Route: "rest", Operation: op, Forward: s, Limits: snapshot.Limits{MaxRequestBodyBytes: 1 << 20}})
		if err != nil {
			t.Fatal(err)
		}
		o := newNode(t, 1<<20).begin(arrival(http.MethodGet, "/products", "", nil)).Outbound()
		if _, err := f.Leg(t.Context(), o, upstream.Target{Method: http.MethodPost, Path: Path}); err != nil {
			t.Fatal(err)
		}
		if s.o.Idempotency != want || o.Idempotency != snapshot.IdempotentByMethod {
			t.Errorf("the leg of %s has the idempotency %d and the client's request %d, want %d and %d", document, s.o.Idempotency, o.Idempotency, want, snapshot.IdempotentByMethod)
		}
	}
}

// TestFixedReservesBeforeWriting covers the memory of a request whose length is
// known only once it is written: whatever that takes, the copies included, is reserved
// before it is taken, and what stays reserved is what the request takes. Where the
// budget has no room for one of them the leg sends nothing, and gives back the rest.
func TestFixedReservesBeforeWriting(t *testing.T) {
	const limit = 64 << 10
	n := newNode(t, 1<<20)
	n.limit = limit
	f, s, err := fixedOf(t, limit, map[string]string{"id": "request.body.id"})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, length := range []int{1, 256, 257, 4096, 60 << 10} {
		t.Run(strconv.Itoa(length), func(t *testing.T) {
			value := strings.Repeat("i", length)
			x := n.begin(post(`{"id":"` + value + `"}`))
			x.Enter(nil, phase.OnRequestBody, nil)
			// What the client's body reads as is there before.
			if _, err := x.Outbound().X.Message().Decoded(t.Context()); err != nil {
				t.Fatal(err)
			}
			leg := func(l *allocs.Ledger) error {
				l.Refusal, s.o.Body = filter.ErrBudget, nil
				o := *x.Outbound()
				o.X = &ledgered{Exchange: o.X, l: l}
				_, err := f.Leg(t.Context(), &o, upstream.Target{})
				return err
			}
			l := &allocs.Ledger{Heap: allocs.Watch()}
			if err := leg(l); err != nil {
				t.Fatal(err)
			}
			if l.Heap.Measure(l.Reserved); !raceEnabled && l.Heap.Over > 4<<10 {
				t.Errorf("the heap was %d bytes above what was reserved", l.Heap.Over)
			}
			want := fixedHead + `{"id":"` + value + `"}}`
			if got := string(s.o.Body.Buffered()); got != want {
				t.Errorf("the request has %d bytes, want %d", len(got), len(want))
			}
			size := int64(len(want))
			if took := jsonval.AllocSize(size, false); l.Reserved != took || l.Peak > 3*size+8<<10 {
				t.Errorf("%d bytes stay reserved, and %d were at most, want %d and no more than three times as many", l.Reserved, l.Peak, took)
			}
			for after := range l.Calls {
				no := &allocs.Ledger{After: after}
				if after == 0 {
					no.Limit = 1
				}
				err := leg(no)
				if code, _ := errcode.CodeOf(err); code != "RZ-RT-004" || s.o.Body != nil || no.Reserved != 0 {
					t.Errorf("with %d grants of memory: %v, and %d bytes stay reserved, want RZ-RT-004, nothing sent and nothing reserved", after, err, no.Reserved)
				}
			}
		})
	}
}

// TestFixedUnreadableBody covers why a variable that reads the body has no value:
// the expression, a body whose JSON is over its limit, or a Node without memory for
// it. Each has its own code, and none of them sends anything.
func TestFixedUnreadableBody(t *testing.T) {
	short := `{"id":[` + strings.TrimSuffix(strings.Repeat("0,", 24), ",") + `]}`
	long := `{"id":[` + strings.TrimSuffix(strings.Repeat("0,", 20<<10), ",") + `]}`
	for _, tt := range []struct {
		name, body    string
		budget, limit int64
		code          string
	}{
		{"a member that is not there", `{"n":1}`, 1 << 20, 1 << 20, "RZ-RT-015"},
		{"over the limit once it is read", short, 1 << 20, int64(len(short)), "RZ-RT-003"},
		{"no memory to read it", long, 128 << 10, 1 << 20, "RZ-RT-004"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, tt.budget)
			n.limit = tt.limit
			f, s, err := fixedOf(t, tt.limit, map[string]string{"id": "request.body.id"})
			if err != nil {
				t.Fatal(err)
			}
			x := n.begin(post(tt.body))
			x.Enter(nil, phase.OnRoute, nil)
			_, err = f.Leg(t.Context(), x.Outbound(), upstream.Target{})
			if got, _ := errcode.CodeOf(err); got != tt.code {
				t.Errorf("the request fails with %q (%v), want %s", got, err, tt.code)
			}
			if s.o.Body != nil {
				t.Errorf("sent %q", s.o.Body.Buffered())
			}
		})
	}
}

// TestNewFixedRefuses covers a variable that the operation does not declare.
func TestNewFixedRefuses(t *testing.T) {
	op, err := gql.ParseFixed(fixedDocument)
	if err != nil {
		t.Fatal(err)
	}
	c := FixedConfig{Route: "rest", Operation: op, Forward: &sender{}, Variables: []Variable{{Name: "none"}}}
	if _, err := NewFixed(c); err == nil || !strings.Contains(err.Error(), `"none"`) {
		t.Errorf("NewFixed fails with %v, want an error that names the variable", err)
	}
}
