// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of the response to a request with a subscription (live): what a client over
// Server-Sent Events gets, and how the goroutine of the subscription and that of the
// request work together.

// What the client gets of reviewEvent, and at the end of a subscription.
const (
	oneEvent = "event: next\ndata: " + reviewEvent + "\n\n"
	noMore   = "event: complete\ndata:\n\n"
)

// What a service with WebSockets says at the end of the operation, and what it hears of one
// that nobody waits for.
const over = `{"id":"1","type":"complete"}`

// errAway ends the wait for the next result of a stream that has to go away.
var errAway = errors.New("the stream has to go away")

// asking is a request with a subscription, for which the test does what the request
// handler does.
type asking struct {
	tb  testing.TB
	n   *node
	clk *clocktest.Fake
	// came is closed once there is the response u, or err, or once the Forwarder has
	// panicked with fault.
	came  chan struct{}
	u     *snapshot.UpstreamResponse
	err   error
	fault any
	// stop ends the request, and away its wait for the next result alone.
	stop, away context.CancelCauseFunc

	// of is the response with the events, and st the stream that they pass.
	of *live
	st *stream.Stream
	// hears asks for the next result, and returns what the client gets: an event, the last
	// words of a stream that is complete, or why there is none.
	hears func() string
	// held is what the budget had before.
	held int64
}

// asks sends the request r, with a subscription, to p.
func (n *node) asks(p interface {
	snapshot.Decoder
	snapshot.Forwarder
}, clk *clocktest.Fake, r *http.Request, mods ...func(*snapshot.Outbound),
) *asking {
	n.tb.Helper()
	o := n.accepted(p, r)
	for _, mod := range mods {
		mod(o)
	}
	ctx, stop := context.WithCancelCause(n.tb.Context())
	wait, away := context.WithCancelCause(ctx)
	a := &asking{tb: n.tb, n: n, clk: clk, came: make(chan struct{}), stop: stop, away: away, held: n.budget.Used()}
	a.hears = func() string { return a.next(ctx, wait) }
	go func() {
		defer close(a.came)
		defer func() { a.fault = recover() }()
		a.u, a.err = p.Forward(ctx, o)
	}()
	return a
}

// awaits waits for c, which is what.
func (a *asking) awaits(c <-chan struct{}, what string) {
	a.tb.Helper()
	select {
	case <-c:
	case <-time.After(wspeer.Watchdog):
		a.tb.Fatalf("there is no end of the wait for %s", what)
	}
}

// opens returns the response with the events, and opens the stream that they pass.
func (a *asking) opens() *snapshot.UpstreamResponse {
	a.tb.Helper()
	a.awaits(a.came, "the response")
	if a.fault != nil || a.err != nil || a.u.Source == nil {
		a.tb.Fatalf("the response is %+v, %v, with the fault %v, want events", a.u, a.err, a.fault)
	}
	st, err := stream.Open(stream.Config{Budget: a.n.budget, MaxChunk: chunkBytes})
	if err != nil {
		a.tb.Fatal(err)
	}
	a.of, a.st = a.u.Source.(*live), st
	return a.u
}

// next is hears for a request of ctx, whose wait for a result is that of wait.
func (a *asking) next(ctx, wait context.Context) string {
	h := a.st.Half(stream.ToClient)
	p, err := a.of.Next(wait, h)
	switch {
	case errors.Is(err, io.EOF):
		return string(a.of.Last())
	case err != nil:
		return endOf(err)
	case p.Idle:
		return string(p.Data)
	}
	defer h.Done()
	out, err := h.Run(ctx, p)
	if err != nil {
		return endOf(err)
	}
	before, behind, err := a.of.Frame(out)
	if err != nil {
		return endOf(err)
	}
	defer a.of.Sent(out)
	return string(before) + string(out) + string(behind)
}

// wants checks what the client gets next, while do, unless it is nil, has the service do
// its part.
func (a *asking) wants(what string, do func()) {
	a.tb.Helper()
	heard := make(chan string, 1)
	go func() { heard <- a.hears() }()
	if do != nil {
		do()
	}
	select {
	case got := <-heard:
		if got != what {
			a.tb.Fatalf("the client gets %q, want %q", got, what)
		}
	case <-time.After(wspeer.Watchdog):
		a.tb.Fatalf("the client waits for %q", what)
	}
}

// goAway does what the request handler does for a stream that has to go away.
func (a *asking) goAway() {
	a.away(errAway)
	a.of.Interrupt()
}

// ends ends the request, while do, unless it is nil, has the service do its part, and
// checks that nothing of it is left.
func (a *asking) ends(do func()) {
	a.tb.Helper()
	over := make(chan struct{})
	go func() {
		defer close(over)
		a.st.Close()
		a.u.Leg.End(context.Background())
		_ = a.u.Body.Close()
		// Nobody has taken it from the list of those that have to go away meanwhile.
		a.of.Interrupt()
	}()
	if do != nil {
		do()
	}
	a.awaits(over, "the end of the leg")
	a.left()
}

// left checks that nothing of the request is left.
func (a *asking) left() {
	a.tb.Helper()
	a.stop(nil)
	if used := a.n.budget.Used(); used != a.held {
		a.tb.Errorf("%d bytes are reserved, want the %d from before", used, a.held)
	}
	if n := a.clk.Pending(); n != 0 {
		a.tb.Errorf("%d timers are left", n)
	}
}

// TestLive follows a subscription over Server-Sent Events from the request to its end: the
// response is there once the service has the subscription, with a header section of the
// Node, each event of the service is one of the client, and the last one says that no other
// comes.
func TestLive(t *testing.T) {
	l, services := dialing(t)
	n, p, clk := reading(t, l)
	a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
	s := <-services
	s.Want(text, `{"type":"connection_init"}`)
	select {
	case <-a.came:
		t.Errorf("there is a response %+v, %v before the service has the subscription", a.u, a.err)
	default:
	}
	s.Send(text, `{"type":"connection_ack"}`)
	s.Want(text, `{"id":"1","type":"subscribe","payload":`+asked+`}`)
	u := a.opens()
	want := http.Header{"Content-Type": {"text/event-stream"}, "Cache-Control": {"no-store"}, "Vary": {"Accept"}}
	if u.Status != http.StatusOK || !maps.EqualFunc(u.Header, want, slices.Equal[[]string]) || !u.Live || u.Composed || u.Generated != nil {
		t.Errorf("the response is %+v, want one of the Node with the header %v", u, want)
	}
	if u.Upstream != "reviews-upstream" || u.Endpoint != "reviews:4000" || u.Attempts != 2 {
		t.Errorf("the response comes from %s, %s after %d attempts, want what the leg came to", u.Upstream, u.Endpoint, u.Attempts)
	}
	if n, err := u.Body.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Errorf("the body gives %d bytes and %v, want the events in the Source alone", n, err)
	}
	if _, again := u.Source.(stream.Resumer); !again {
		t.Error("the client is not told that it may subscribe again")
	}
	for range 2 {
		a.wants(oneEvent, func() { s.Send(text, next(reviewEvent)) })
	}
	a.wants(noMore, func() { s.Send(text, over) })
	a.ends(func() { s.WantGoodbye(1000, "") })
	if n := l.ended.Load(); n != 1 {
		t.Errorf("the attempt ended %d times, want once", n)
	}
}

// TestLiveSupergraph is TestLive for a subscription on a supergraph, whose events have what
// another subgraph adds to them.
func TestLiveSupergraph(t *testing.T) {
	l, services := dialing(t)
	s, f := follows(t, l)
	a := s.asks(f, s.clk, added())
	service := <-services
	service.Want(text, `{"type":"connection_init"}`)
	service.Send(text, `{"type":"connection_ack"}`)
	service.Want(text, `{"id":"1","type":"subscribe","payload":`+l.one().text+`}`)
	if u := a.opens(); u.Status != http.StatusOK || !u.Live || !u.Composed || u.Header.Get("Content-Type") != "text/event-stream" || u.Upstream != "reviews-upstream" {
		t.Errorf("the response is %+v, want a composed one with events", u)
	}
	for range 2 {
		a.wants("event: next\ndata: "+addedResult+"\n\n", func() { service.Send(text, next(addedEvent)) })
	}
	a.wants(noMore, func() { service.Send(text, over) })
	a.ends(func() { service.WantGoodbye(1000, "") })
	s.idle()
}

// TestLiveTurns covers a client that takes its events slowly: the Node takes the next one
// from the service only once the client has the one before and asks for another, so that no
// event waits in the Node.
func TestLiveTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		s := <-services
		opened(s)
		a.opens()
		var taken atomic.Int64
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			for range 3 {
				s.Send(text, next(reviewEvent))
				taken.Add(1)
			}
		}()
		for i := range int64(3) {
			synctest.Wait()
			if got := taken.Load(); got != i {
				t.Fatalf("the Node has taken %d events for a client that has %d", got, i)
			}
			a.wants(oneEvent, nil)
		}
		<-sent
		a.wants(noMore, func() { s.Send(text, over) })
		a.ends(func() { s.WantGoodbye(1000, "") })
	})
}

// TestLiveEnds covers how the subscription may end that a client over Server-Sent Events
// has, and what the client gets behind the events before: the last words of a stream that
// is complete, or the code of the error event.
func TestLiveEnds(t *testing.T) {
	const complete = "event: complete\n\n"
	for _, tt := range []struct {
		name, text string
		then       io.Reader
		stop       error
		client     []string
	}{
		{name: "complete", text: oneEvent + complete, client: []string{oneEvent, noMore}},
		{name: "complete without an event", text: complete, client: []string{noMore}},
		{name: "the service drops it", text: oneEvent, then: broken{err: io.ErrUnexpectedEOF}, client: []string{oneEvent, "RZ-UP-009"}},
		{name: "the service ends without a word", text: oneEvent, client: []string{oneEvent, "RZ-UP-009"}},
		{name: "an event that is no result", text: "event: next\ndata: {}\n\n" + complete, client: []string{"RZ-RT-015"}},
		{name: "an event over the cap", text: "event: next\ndata: {\"data\":{\"a\":\"" + strings.Repeat("a", chunkBytes) + "\"}}\n\n" + complete, client: []string{"RZ-RT-013"}},
		{name: "the time of the request is over", text: oneEvent, then: silence(), stop: context.DeadlineExceeded, client: []string{oneEvent, context.DeadlineExceeded.Error()}},
		{name: "the client is gone", text: oneEvent, then: silence(), stop: context.Canceled, client: []string{oneEvent, context.Canceled.Error()}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := streaming(t, tt.text, tt.then)
			n, p, clk := reading(t, l)
			a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
			a.opens()
			last := len(tt.client) - 1
			for _, want := range tt.client[:last] {
				a.wants(want, nil)
			}
			a.wants(tt.client[last], func() {
				if tt.stop != nil {
					a.stop(tt.stop)
				}
			})
			a.ends(nil)
			if n := l.ended.Load(); n != 1 {
				t.Errorf("the attempt ended %d times, want once", n)
			}
		})
	}
}

// TestLiveServiceErrors covers a service that ends the subscription with errors: they are
// the last result of the client, behind which the stream is complete. Where the Node has no
// memory for it, the client learns that in its place.
func TestLiveServiceErrors(t *testing.T) {
	list := `[{"message":"` + strings.Repeat("n", chunkBytes/2) + `"}]`
	message := `{"id":"1","type":"error","payload":` + list + `}`
	for _, tt := range []struct {
		name string
		// left is what the Node has left, 0 for enough.
		left   int64
		client []string
	}{
		{"with room", 0, []string{"event: next\ndata: {\"errors\":" + list + "}\n\n", noMore}},
		// What there is takes the message and the names in it, and no copy of its errors.
		{"without room", chunkBytes + namesBytes, []string{"RZ-RT-004"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, services := dialing(t)
			n, p, clk := reading(t, l)
			a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
			s := <-services
			opened(s)
			a.opens()
			back := func() {}
			if tt.left > 0 {
				back = spend(n, a.st, tt.left)
			}
			a.wants(tt.client[0], func() { s.Send(text, message) })
			for _, want := range tt.client[1:] {
				a.wants(want, nil)
			}
			back()
			a.ends(func() { s.WantGoodbye(1000, "") })
		})
	}
}

// TestLiveLog covers what the Node's log has of a subscription that failed, of which the
// access record has the code alone: the Route, the Upstream, and what is behind the code. No
// word of the service is in it, and it has nothing of a subscription that did not fail.
func TestLiveLog(t *testing.T) {
	const (
		secret = "words of the service"
		head   = `level=DEBUG msg="a GraphQL operation has failed" resource_kind=Route resource_name=live upstream=reviews-upstream error="`
	)
	for _, tt := range []struct {
		name string
		// early is set for a service that has not acknowledged the connection.
		early bool
		// do is what the service does, nil where the client leaves.
		do   func(s *wspeer.Peer)
		want string
	}{
		{
			"a message that nobody expects", true, func(s *wspeer.Peer) { s.Send(text, `{"type":"connection_error","payload":{"message":"`+secret+`"}}`) },
			"RZ-RT-015: the service does not keep to the protocol of the subscription: the first message is no connection_ack",
		},
		{
			"a close frame before the subscription", true, func(s *wspeer.Peer) { s.Bye(4403, secret) },
			"RZ-UP-004: the service closed the connection with the code 4403",
		},
		{
			"a close frame", false, func(s *wspeer.Peer) { s.Bye(4400, secret) },
			"RZ-UP-009: the service closed the connection with the code 4400",
		},
		{
			"an event with a member twice", false, func(s *wspeer.Peer) { s.Send(text, next(`{"data":null,"data":"`+secret+`"}`)) },
			"RZ-RT-015: the service does not keep to the protocol of the subscription: the message is not strict JSON",
		},
		{"errors of the operation", false, func(s *wspeer.Peer) { s.Send(text, `{"id":"1","type":"error","payload":[{"message":"`+secret+`"}]}`) }, ""},
		{"complete", false, func(s *wspeer.Peer) { s.Send(text, over) }, ""},
		{"a client that leaves", false, nil, ""},
	} {
		of := func(t *testing.T, n *node, clk *clocktest.Fake, p interface {
			snapshot.Decoder
			snapshot.Forwarder
		}, r *http.Request, l *line, services <-chan *wspeer.Peer,
		) {
			a := n.asks(p, clk, r, func(o *snapshot.Outbound) { o.Gone = func() bool { return tt.do == nil } })
			s := <-services
			s.Want(text, `{"type":"connection_init"}`)
			if !tt.early {
				s.Send(text, `{"type":"connection_ack"}`)
				s.Want(text, `{"id":"1","type":"subscribe","payload":`+l.one().text+`}`)
				a.opens()
			}
			// The service takes its goodbye, whatever that is.
			gone := make(chan struct{})
			go func() {
				defer close(gone)
				if tt.do != nil {
					tt.do(s)
				}
				for {
					if f, err := s.Read(); err != nil || f.First == wspeer.Fin|wspeer.Close {
						s.Leave()
						return
					}
				}
			}()
			switch {
			case tt.early:
				a.awaits(a.came, "the end of the request")
				a.left()
			case tt.do == nil:
				a.stop(context.Canceled)
				a.ends(nil)
			default:
				for again := true; again; {
					again = strings.HasPrefix(a.hears(), "event: next")
				}
				a.ends(nil)
			}
			a.awaits(gone, "the end of the service")
			want := tt.want
			if want != "" {
				want = head + want + "\"\n"
			}
			if got := n.log.String(); got != want {
				t.Errorf("the log has %q, want %q", got, want)
			}
		}
		t.Run("pass-through/"+tt.name, func(t *testing.T) {
			l, services := dialing(t)
			n, p, clk := reading(t, l)
			of(t, n, clk, p, post(`{"query":`+quoted(reviewed)+`}`), l, services)
		})
		t.Run("supergraph/"+tt.name, func(t *testing.T) {
			l, services := dialing(t)
			s, f := follows(t, l)
			of(t, s.node, s.clk, f, added(), l, services)
		})
	}
}

// reads is a reader out of a function.
type reads func(p []byte) (int, error)

func (r reads) Read(p []byte) (int, error) { return r(p) }

// TestLiveUnopened covers a request whose subscription no service has opened, and which has
// no event stream then: a service's own answer goes to the client as that to any other
// request, an error of the operation is told in the words of GraphQL, and any other has its
// code, for the problem document. Each has what the leg came to.
func TestLiveUnopened(t *testing.T) {
	const page = "<html>Bad Request</html>"
	refusal := &filter.Response{Status: http.StatusBadGateway, Code: "RZ-RT-012"}
	for _, tt := range []struct {
		name   string
		answer func(ctx context.Context, l *line) (*snapshot.UpstreamResponse, error)
		mod    func(o *snapshot.Outbound)
		stop   error
		// status and text are the response, 0 for the error with code.
		status     int
		text, code string
		// nobody is set where the request does not get to a service.
		nobody bool
	}{
		{
			name: "a service that answers otherwise", status: http.StatusBadRequest, text: page,
			answer: func(ctx context.Context, l *line) (*snapshot.UpstreamResponse, error) {
				r := strings.NewReader(page)
				// The body of a response is there as long as its request.
				return l.response(http.StatusBadRequest, "text/html", reads(func(p []byte) (int, error) {
					if err := ctx.Err(); err != nil {
						return 0, err
					}
					return r.Read(p)
				})), nil
			},
		},
		{
			name: "events that nobody can read", status: http.StatusBadGateway, code: "RZ-RT-015",
			text: `{"errors":[{"message":"the service answered with events that nobody can read","extensions":{"code":"RZ-RT-015"}}]}`,
			answer: func(_ context.Context, l *line) (*snapshot.UpstreamResponse, error) {
				u := l.response(http.StatusOK, "text/event-stream", strings.NewReader(oneEvent))
				u.Header["Content-Encoding"] = []string{"gzip"}
				return u, nil
			},
		},
		{
			name: "no answer", code: "RZ-UP-001",
			answer: func(context.Context, *line) (*snapshot.UpstreamResponse, error) {
				return nil, &upstream.LegError{Upstream: "reviews-upstream", Endpoint: "reviews:4000", Attempts: 2, Err: errcode.Errorf("RZ-UP-001", "refused")}
			},
		},
		{
			name: "a Policy that reads the body of a response", code: "RZ-RT-012", nobody: true,
			mod: func(o *snapshot.Outbound) { o.Hooks = &policies{refusal: refusal} },
		},
		{
			name: "a Policy that has made a query of it", status: http.StatusBadRequest, code: "RZ-RT-033", nobody: true,
			text: `{"errors":[{"message":"the operation is no subscription any more","extensions":{"code":"RZ-RT-033"}}]}`,
			mod: func(o *snapshot.Outbound) {
				if err := o.X.Message().SetBody(context.Background(), []byte(`{"query":"{ reviews }"}`)); err != nil {
					t.Error(err)
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := &line{tb: t}
			l.answer = func(ctx context.Context) (*snapshot.UpstreamResponse, error) { return tt.answer(ctx, l) }
			n, p, clk := reading(t, l)
			a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(o *snapshot.Outbound) {
				if tt.mod != nil {
					tt.mod(o)
				}
			})
			a.awaits(a.came, "the response")
			if a.fault != nil {
				t.Fatalf("the Forwarder has panicked with %v", a.fault)
			}
			var of upstream.LegError
			switch {
			case tt.status == 0:
				if code, _ := errcode.CodeOf(a.err); a.u != nil || code != tt.code {
					t.Fatalf("the response is %+v, %v, want an error with %s", a.u, a.err, tt.code)
				}
				if le := (*upstream.LegError)(nil); errors.As(a.err, &le) {
					of = *le
				}
			case a.err != nil || a.u.Status != tt.status || a.u.Source != nil || a.u.Live:
				t.Fatalf("the response is %+v, %v, want one with the status %d", a.u, a.err, tt.status)
			case tt.code != "":
				if made := a.u.Generated; made == nil || made.Code != tt.code || string(made.Body) != tt.text {
					t.Errorf("the response is %+v, want one of the Node with %s and %s", a.u.Generated, tt.code, tt.text)
				}
				of.Upstream, of.Endpoint, of.Attempts = a.u.Upstream, a.u.Endpoint, a.u.Attempts
			default:
				if b, err := io.ReadAll(a.u.Body); err != nil || string(b) != tt.text || a.u.Generated != nil {
					t.Errorf("the body has %q, %v, want that of the service", b, err)
				}
				_ = a.u.Body.Close()
				of.Upstream, of.Endpoint, of.Attempts = a.u.Upstream, a.u.Endpoint, a.u.Attempts
			}
			if tt.nobody != (of.Upstream == "") || !tt.nobody && (of.Upstream != "reviews-upstream" || of.Endpoint != "reviews:4000" || of.Attempts != 2) {
				t.Errorf("the access record gets %s, %s and %d attempts of the leg", of.Upstream, of.Endpoint, of.Attempts)
			}
			if tt.nobody && len(l.got) != 0 {
				t.Errorf("the service got %d requests", len(l.got))
			}
			a.left()
		})
	}
}

// TestLiveUnopenedInTime covers a request that ends while its service has not acknowledged
// the connection yet: the client does not wait for what the service makes of that.
func TestLiveUnopenedInTime(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop error
		want string
	}{
		{"its time is over", context.DeadlineExceeded, "RZ-UP-003"},
		{"its client is gone", context.Canceled, context.Canceled.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, services := dialing(t)
			n, p, clk := reading(t, l)
			a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(o *snapshot.Outbound) {
				o.Gone = func() bool { return errors.Is(tt.stop, context.Canceled) }
			})
			s := <-services
			s.Want(text, `{"type":"connection_init"}`)
			a.stop(tt.stop)
			s.WantClose(1000, "")
			a.awaits(a.came, "the error")
			if a.u != nil || endOf(a.err) != tt.want {
				t.Errorf("the response is %+v, %v, want the error %s", a.u, a.err, tt.want)
			}
			s.WantEnd()
			a.left()
		})
	}
}

// TestLiveGoesAway covers a stream that has to go away, as at a Drain: it ends where it
// waits for the service, and an event that the Node has in hand goes to the client before,
// if it is there within 5 seconds.
func TestLiveGoesAway(t *testing.T) {
	t.Run("while it waits for an event", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		s := <-services
		opened(s)
		a.opens()
		a.wants(oneEvent, func() { s.Send(text, next(reviewEvent)) })
		a.wants(errAway.Error(), a.goAway)
		a.ends(func() {
			s.Want(text, over)
			s.WantGoodbye(1000, "")
		})
	})
	t.Run("before it waits for one", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		s := <-services
		opened(s)
		a.opens()
		a.goAway()
		a.ends(func() {
			s.Want(text, over)
			s.WantGoodbye(1000, "")
		})
	})
	t.Run("with an event in hand", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		began, goOn := make(chan struct{}), make(chan struct{})
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(o *snapshot.Outbound) {
			o.Hooks = &policies{n: n, run: func(b []byte) ([]byte, error) {
				close(began)
				<-goOn
				return b, nil
			}}
		})
		s := <-services
		opened(s)
		a.opens()
		a.wants(oneEvent, func() {
			s.Send(text, next(reviewEvent))
			<-began
			a.goAway()
			clk.Advance(websocket.CloseTimeout - 1)
			close(goOn)
		})
		// No other event begins.
		a.wants(errAway.Error(), nil)
		a.ends(func() {
			s.Want(text, over)
			s.WantGoodbye(1000, "")
		})
	})
	t.Run("with an event in hand that takes too long", func(t *testing.T) {
		l, services := dialing(t)
		s, f := follows(t, l)
		s.products.hangs = make(chan struct{}, 1)
		a := s.asks(f, s.clk, added())
		service := <-services
		service.Want(text, `{"type":"connection_init"}`)
		service.Send(text, `{"type":"connection_ack"}`)
		service.Want(text, `{"id":"1","type":"subscribe","payload":`+l.one().text+`}`)
		a.opens()
		a.wants(errLeft.Error(), func() {
			service.Send(text, next(addedEvent))
			<-s.products.hangs
			a.goAway()
			due(t, s.clk, websocket.CloseTimeout)
			service.Want(text, over)
		})
		a.ends(func() { service.WantGoodbye(1000, "") })
	})
}

// keeping returns a validation.graphql Policy whose keepAlive is d.
func keeping(d time.Duration) *snapshot.Policy {
	return limits(gql.RulesOf(&v1alpha1.ValidationGraphQLConfig{KeepAlive: (*v1alpha1.Duration)(&d)}, nil))
}

// TestLiveSilence covers a stream without an event: its client gets a comment each time that
// it has heard nothing for the interval, 15 seconds unless a Policy sets another one. An
// event breaks the silence, one that a Policy keeps from the client does not.
func TestLiveSilence(t *testing.T) {
	const usual = 15 * time.Second
	for name, tt := range map[string]struct {
		every    time.Duration
		policies []*snapshot.Policy
	}{
		"without a Policy":                  {usual, nil},
		"with a Policy that leaves it out":  {usual, []*snapshot.Policy{limits(gql.DefaultRules())}},
		"with the interval of a Policy":     {2 * time.Second, []*snapshot.Policy{limits(gql.DefaultRules()), keeping(2 * time.Second)}},
		"with the shorter one of two":       {2 * time.Second, []*snapshot.Policy{keeping(time.Minute), keeping(2 * time.Second)}},
		"with one longer than that of none": {time.Minute, []*snapshot.Policy{keeping(time.Minute)}},
	} {
		of := func(t *testing.T, n *node, clk *clocktest.Fake, p interface {
			snapshot.Decoder
			snapshot.Forwarder
		}, r *http.Request, s func() *wspeer.Peer, event, result string,
		) {
			a := n.asks(p, clk, r)
			service := s()
			a.opens()
			for range 2 {
				a.wants(comment, func() { due(t, clk, tt.every) })
			}
			clk.Advance(tt.every / 2)
			a.wants(result, func() { service.Send(text, next(event)) })
			a.wants(comment, func() { due(t, clk, tt.every) })
			clk.Advance(tt.every / 2)
			a.of.Sent(nil)
			a.wants(comment, func() { due(t, clk, tt.every-tt.every/2) })
			a.wants(noMore, func() { service.Send(text, over) })
			a.ends(func() { service.WantGoodbye(1000, "") })
		}
		t.Run("pass-through "+name, func(t *testing.T) {
			l, services := dialing(t)
			n, p, clk := reading(t, l, tt.policies...)
			of(t, n, clk, p, post(`{"query":`+quoted(reviewed)+`}`), func() *wspeer.Peer {
				s := <-services
				opened(s)
				return s
			}, reviewEvent, oneEvent)
		})
		t.Run("supergraph "+name, func(t *testing.T) {
			l, services := dialing(t)
			s, _ := follows(t, l)
			of(t, s.node, s.clk, s.federated(tt.policies...), added(), func() *wspeer.Peer {
				service := <-services
				service.Want(text, `{"type":"connection_init"}`)
				service.Send(text, `{"type":"connection_ack"}`)
				service.Want(text, `{"id":"1","type":"subscribe","payload":`+l.one().text+`}`)
				return service
			}, addedEvent, "event: next\ndata: "+addedResult+"\n\n")
		})
	}
}

// TestLiveLongSilence covers a client that a Policy leaves alone however long nothing
// happens: nothing of the stream waits for a time then.
func TestLiveLongSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l, keeping(0))
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		s := <-services
		opened(s)
		a.opens()
		a.wants(oneEvent, func() {
			synctest.Wait()
			// The time of what the service has taken is over, too.
			clk.Advance(24 * time.Hour)
			synctest.Wait()
			if n := clk.Pending(); n != 0 {
				t.Errorf("%d timers run for a client that may hear nothing", n)
			}
			s.Send(text, next(reviewEvent))
		})
		a.wants(noMore, func() { s.Send(text, over) })
		a.ends(func() { s.WantGoodbye(1000, "") })
	})
}

// TestLiveSilenceWithAnEventInHand covers a silence that begins with an event of the service,
// while a Policy or another subgraph takes its time with it: the client gets a comment, and
// then the event. A stream that has to go away waits for the event alone.
func TestLiveSilenceWithAnEventInHand(t *testing.T) {
	const every = 2 * time.Second
	for _, away := range []bool{false, true} {
		l, services := dialing(t)
		n, p, clk := reading(t, l, keeping(every))
		began, goOn := make(chan struct{}), make(chan struct{})
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(o *snapshot.Outbound) {
			o.Hooks = &policies{n: n, run: func(b []byte) ([]byte, error) {
				close(began)
				<-goOn
				return b, nil
			}}
		})
		s := <-services
		opened(s)
		a.opens()
		if !away {
			a.wants(comment, func() {
				s.Send(text, next(reviewEvent))
				<-began
				due(t, clk, every)
			})
			a.wants(oneEvent, func() { close(goOn) })
			a.wants(noMore, func() { s.Send(text, over) })
			a.ends(func() { s.WantGoodbye(1000, "") })
			continue
		}
		a.wants(oneEvent, func() {
			s.Send(text, next(reviewEvent))
			<-began
			a.goAway()
			clk.Advance(2 * every)
			close(goOn)
		})
		a.wants(errAway.Error(), nil)
		a.ends(func() {
			s.Want(text, over)
			s.WantGoodbye(1000, "")
		})
	}
}

// TestLiveCloses covers a request that ends wherever its subscription stands: nothing of
// that runs any more once the leg has ended, and nobody waits for a result that no one
// takes.
func TestLiveCloses(t *testing.T) {
	left := func(s *wspeer.Peer) func() {
		return func() {
			s.Want(text, over)
			s.WantGoodbye(1000, "")
		}
	}
	t.Run("before the first result", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		s := <-services
		opened(s)
		a.opens()
		a.ends(left(s))
	})
	t.Run("while it waits for a result", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(o *snapshot.Outbound) { o.Gone = func() bool { return true } })
		s := <-services
		opened(s)
		a.opens()
		a.wants(oneEvent, func() { s.Send(text, next(reviewEvent)) })
		a.wants(context.Canceled.Error(), func() { a.stop(context.Canceled) })
		a.ends(left(s))
	})
	t.Run("with a result that comes too late", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		began, goOn := make(chan struct{}), make(chan struct{})
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(o *snapshot.Outbound) {
			o.Gone = func() bool { return true }
			o.Hooks = &policies{n: n, run: func(b []byte) ([]byte, error) {
				close(began)
				<-goOn
				return b, nil
			}}
		})
		s := <-services
		opened(s)
		a.opens()
		// The time of the request is over, whatever is in hand.
		a.wants(context.Canceled.Error(), func() {
			s.Send(text, next(reviewEvent))
			<-began
			a.stop(context.Canceled)
		})
		a.ends(func() {
			close(goOn)
			left(s)()
		})
	})
	t.Run("behind the last result", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		s := <-services
		opened(s)
		a.opens()
		a.wants(noMore, func() { s.Send(text, over) })
		a.wants(noMore, nil)
		a.ends(func() { s.WantGoodbye(1000, "") })
	})
}

// TestLiveFrame covers what stands around a result in the event of the client, and what a
// Policy of the client chain may have made of it.
func TestLiveFrame(t *testing.T) {
	const head = "event: next\ndata: "
	n := newNode(t, 1<<20)
	st, err := stream.Open(stream.Config{Budget: n.budget, MaxChunk: chunkBytes})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	half := st.Half(stream.ToClient)
	for _, tt := range []struct {
		name, given, left string
		// want is the data of the event, "" for one that the client does not get.
		want string
	}{
		{"as the service sent it", reviewEvent, reviewEvent, reviewEvent},
		{"line breaks between its tokens", "{\"data\":\r\n{\"a\":\n\n\"b\\n\\r\"}\r}", "{\"data\":\r\n{\"a\":\n\n\"b\\n\\r\"}\r}", `{"data":  {"a":  "b\n\r"} }`},
		{"another result", reviewEvent, "{\n\"data\": null}\n", `{ "data": null} `},
		{"no result", reviewEvent, `{}`, ""},
		{"no JSON", reviewEvent, "event: complete\n\n", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := &live{framing: framing{given: []byte(tt.given), half: half}}
			b := []byte(tt.left)
			if tt.given == tt.left {
				b = l.given
			}
			before, behind, err := l.Frame(b)
			switch {
			case tt.want == "":
				if code, _ := errcode.CodeOf(err); code != "RZ-PLG-007" {
					t.Errorf("Frame = %q, %q, %v, want RZ-PLG-007", before, behind, err)
				}
			case err != nil || string(before)+string(b)+string(behind) != head+tt.want+"\n\n":
				t.Errorf("the client gets %q%q%q, %v, want the data %q", before, b, behind, err, tt.want)
			}
		})
	}
	t.Run("without room to read it", func(t *testing.T) {
		defer spend(n, st, namesBytes-1)()
		l := &live{framing: framing{given: []byte(reviewEvent), half: half}}
		if _, _, err := l.Frame([]byte(`{"data":null}`)); endOf(err) != "RZ-RT-004" {
			t.Errorf("Frame = %v, want RZ-RT-004", err)
		}
	})
	var l live
	for _, tt := range []struct {
		name, got, want string
	}{
		{"the end of a stream that is complete", string(l.Last()), noMore},
		{"the end of one that failed", string(l.End(stream.End{Code: "RZ-UP-009", Problem: []byte(`{"code":"RZ-UP-009"}`)})), "event: error\ndata: {\"code\":\"RZ-UP-009\"}\n\n"},
		{"the end of one that goes away", string(l.End(stream.End{Code: "RZ-RT-014", Problem: []byte(`{}`), Retry: 1500 * time.Millisecond})), "retry: 1500\n\n"},
	} {
		if tt.got != tt.want {
			t.Errorf("%s is %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

// TestLiveFault covers a fault in the work on a subscription, which is on a goroutine of its
// own: the request has it, with the stack that it had there, wherever the request is.
func TestLiveFault(t *testing.T) {
	raised := func(t *testing.T, v any) {
		t.Helper()
		if fault, ok := v.(snapshot.Fault); !ok || fault.Value != "a fault" || !bytes.Contains(fault.Stack, []byte("live_test.go")) {
			t.Errorf("the request panics with %+v, want the fault and its stack", v)
		}
	}
	t.Run("before the response", func(t *testing.T) {
		l := &line{tb: t, answer: func(context.Context) (*snapshot.UpstreamResponse, error) { panic("a fault") }}
		n, p, clk := reading(t, l)
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		a.awaits(a.came, "the fault")
		raised(t, a.fault)
		a.left()
	})
	t.Run("at an event", func(t *testing.T) {
		l := streaming(t, oneEvent, silence())
		n, p, clk := reading(t, l)
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(o *snapshot.Outbound) {
			o.Hooks = &policies{n: n, run: func([]byte) ([]byte, error) { panic("a fault") }}
		})
		u := a.opens()
		func() {
			defer func() { raised(t, recover()) }()
			t.Errorf("the client gets %q", a.hears())
		}()
		// The request handler closes the body of a response whose request has panicked, and
		// nothing else.
		_ = u.Body.Close()
		a.st.Close()
		a.left()
	})
	t.Run("behind the last event", func(t *testing.T) {
		l := &line{tb: t}
		l.answer = func(context.Context) (*snapshot.UpstreamResponse, error) {
			u := l.response(http.StatusOK, "text/event-stream", nil)
			u.Body = &unclosed{strings.NewReader("event: complete\n\n")}
			return u, nil
		}
		n, p, clk := reading(t, l)
		a := n.asks(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		u := a.opens()
		a.wants(noMore, nil)
		a.st.Close()
		func() {
			defer func() { raised(t, recover()) }()
			u.Leg.End(t.Context())
			t.Error("the end of the leg has no fault")
		}()
		_ = u.Body.Close()
		a.left()
	})
}

// unclosed is a body whose Close panics.
type unclosed struct{ io.Reader }

func (*unclosed) Close() error { panic("a fault") }
