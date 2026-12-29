// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// Tests of the subscriptions at a service (feed), whoever they are for: a taker that
// tells what it gets, on a PassThrough and on a supergraph.

const (
	// reviewed is the subscription of the tests, and asked what the service gets of it.
	reviewed = `subscription { reviewAdded(upc: "1") { body } }`
	asked    = `{"query":"subscription{reviewAdded(upc:\"1\"){body}}"}`
	// reviewEvent is an event of it.
	reviewEvent = `{"data":{"reviewAdded":{"body":"fine"}}}`
	// chunkBytes is limits.maxChunkBytes in the tests.
	chunkBytes = 1 << 10
)

// epoch is when the tests begin.
func epoch() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC) }

// line is the way to a service with subscriptions: it keeps what it is asked for, and
// answer answers.
type line struct {
	tb     testing.TB
	answer func(ctx context.Context) (*snapshot.UpstreamResponse, error)

	// writes, unless it is nil, gets a value as each write to a connection begins.
	writes chan struct{}

	mu  sync.Mutex
	got []taken
	// ended counts the attempts that have.
	ended atomic.Int64
}

var _ Sender = (*line)(nil)

// ForwardTo implements Sender.
func (l *line) ForwardTo(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	l.mu.Lock()
	l.got = append(l.got, taken{*o, t, string(o.Body.Buffered())})
	l.mu.Unlock()
	return l.answer(ctx)
}

// Leg implements composition.Leg.
func (l *line) Leg(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	return l.ForwardTo(ctx, o, t)
}

// one returns the one request that l got.
func (l *line) one() taken {
	l.tb.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.got) != 1 {
		l.tb.Fatalf("the service got %d requests, want one", len(l.got))
	}
	return l.got[0]
}

// response returns a response of the service whose body counts its Close.
func (l *line) response(status int, contentType string, r io.Reader) *snapshot.UpstreamResponse {
	return &snapshot.UpstreamResponse{
		Status: status, Header: http.Header{"Content-Type": {contentType}}, Body: &lineBody{Reader: r, l: l},
		Upstream: "reviews-upstream", Endpoint: "reviews:4000", Attempts: 2,
	}
}

// lineBody is the body of a response, or what is read of the connection behind a 101.
type lineBody struct {
	io.Reader
	l    *line
	once sync.Once
}

func (b *lineBody) Close() error {
	b.once.Do(func() { b.l.ended.Add(1) })
	return nil
}

// dialing returns the line to a service with WebSockets, and the service's end of each
// connection that a leg opens.
func dialing(tb testing.TB) (l *line, services <-chan *wspeer.Peer) {
	tb.Helper()
	opened := make(chan *wspeer.Peer, 4)
	l = &line{tb: tb}
	l.answer = func(context.Context) (*snapshot.UpstreamResponse, error) {
		near, far := net.Pipe()
		opened <- wspeer.NewServer(tb, far)
		u := l.response(http.StatusSwitchingProtocols, "", near)
		u.Body = &socketBody{lineBody: lineBody{Reader: near, l: l}, conn: near}
		return u, nil
	}
	return l, opened
}

// socketBody is the snapshot.Switched of a 101.
type socketBody struct {
	lineBody
	conn net.Conn
}

var _ snapshot.Switched = (*socketBody)(nil)

func (b *socketBody) Interrupt() { _ = b.conn.Close() }
func (*socketBody) Window() int  { return 0 }
func (b *socketBody) Write(p []byte) (int, error) {
	if b.l.writes != nil {
		b.l.writes <- struct{}{}
	}
	return b.conn.Write(p)
}

func (b *socketBody) Close() error {
	_ = b.lineBody.Close()
	return b.conn.Close()
}

// streaming returns the line to a service that answers with the event stream in text,
// and then with what follows it, nil for the end.
func streaming(tb testing.TB, text string, then io.Reader) *line {
	tb.Helper()
	l := &line{tb: tb}
	l.answer = func(ctx context.Context) (*snapshot.UpstreamResponse, error) {
		r := io.Reader(strings.NewReader(text))
		if then != nil {
			r = io.MultiReader(r, then)
		}
		return l.response(http.StatusOK, "text/event-stream", &following{Reader: r, ctx: ctx.Done()}), nil
	}
	return l
}

// following is a body whose reads end with the request.
type following struct {
	io.Reader
	ctx <-chan struct{}
}

func (f *following) Read(p []byte) (int, error) {
	n, err := f.Reader.Read(p)
	if errors.Is(err, errQuiet) {
		<-f.ctx
		return 0, context.Canceled
	}
	return n, err
}

// errQuiet is a service that has nothing more to say, and keeps the stream open.
var errQuiet = errors.New("the service is quiet")

// silence is what follows the events of a service that keeps the stream open.
func silence() io.Reader { return broken{err: errQuiet} }

// viewer is a taker that tells what it gets.
type viewer struct {
	tb testing.TB
	st *stream.Stream
	// heard has what it got, one after the other.
	heard chan string
	// denied is the error of open, and ends that of next.
	denied, ends error
	// inHand is how many messages of the service it waits for, and leaving is set for one
	// that waits for none any more.
	inHand  int
	leaving bool
	// told, unless it is nil, gets the error of over.
	told func(error)
}

// enter implements holder.
func (v *viewer) enter() bool {
	v.inHand++
	return !v.leaving
}

// leave implements holder.
func (v *viewer) leave() { v.inHand-- }

func (v *viewer) open(_ context.Context, u *snapshot.UpstreamResponse) (*stream.Half, error) {
	v.heard <- "open " + u.Upstream
	return v.st.Half(stream.ToClient), v.denied
}

func (v *viewer) next(_ context.Context, result []byte) error {
	v.heard <- "next " + string(result)
	v.st.Half(stream.ToClient).Done()
	return v.ends
}

func (v *viewer) failed(_ context.Context, list []byte) error {
	v.heard <- "failed " + string(list)
	return nil
}

func (v *viewer) answered(_ context.Context, u *snapshot.UpstreamResponse) error {
	text := ""
	if u.Generated != nil {
		text = string(u.Generated.Body)
	} else if b, err := io.ReadAll(u.Body); err != nil {
		v.tb.Errorf("reading the answer: %v", err)
	} else {
		text = string(b)
		_ = u.Body.Close()
	}
	v.heard <- "answered " + http.StatusText(u.Status) + " " + text
	return nil
}

func (v *viewer) refused(_ context.Context, err error) { v.heard <- "refused " + endOf(err) }

func (v *viewer) over(_ context.Context, err error) {
	if v.told != nil {
		v.told(err)
	}
	v.heard <- "over " + endOf(err)
}

// endOf returns the code of err, its text where it has none, and "complete" for nil.
func endOf(err error) string {
	if leg := (*upstream.LegError)(nil); errors.As(err, &leg) {
		err = leg.Err
	}
	var own *gql.Error
	switch code, coded := errcode.CodeOf(err); {
	case err == nil:
		return "complete"
	case coded:
		return code
	case errors.As(err, &own):
		return own.Code
	default:
		return err.Error()
	}
}

// want checks what the viewer hears next.
func (v *viewer) want(texts ...string) {
	v.tb.Helper()
	for _, want := range texts {
		select {
		case got := <-v.heard:
			if got != want {
				v.tb.Fatalf("the client hears %q, want %q", got, want)
			}
		case <-time.After(wspeer.Watchdog):
			v.tb.Fatalf("the client waits for %q", want)
		}
	}
}

// watched is a subscription that runs.
type watched struct {
	*viewer
	n    *node
	clk  *clocktest.Fake
	stop context.CancelCauseFunc
	// done is closed once nothing of the subscription is left, and fault is what it
	// panicked with.
	done  chan struct{}
	fault any
}

// watching is what a test changes of a subscription before it begins.
type watching struct {
	o *snapshot.Outbound
	v *viewer
}

// subscriber is a PassThrough or a Federated.
type subscriber interface {
	snapshot.Decoder
	subscribe(ctx context.Context, o *snapshot.Outbound, t taker)
}

// accepted returns the Outbound of r, a request with a subscription, once p has read it.
func (n *node) accepted(p snapshot.Decoder, r *http.Request) *snapshot.Outbound {
	n.tb.Helper()
	r.Header["Accept"] = []string{"text/event-stream"}
	x := n.begin(r)
	x.Enter(nil, phase.OnRequestBody, nil)
	decoded, refused := p.Decode(n.tb.Context(), x.Exchange())
	if refused != nil {
		n.tb.Fatalf("Decode refuses the subscription with %s", refused.Body)
	}
	x.SetProtocol(decoded)
	return x.Outbound()
}

// watch runs the subscription of r on p.
func (n *node) watch(p subscriber, clk *clocktest.Fake, r *http.Request, mods ...func(*watching)) *watched {
	n.tb.Helper()
	o := n.accepted(p, r)
	st, err := stream.Open(stream.Config{Budget: n.budget, MaxChunk: chunkBytes})
	if err != nil {
		n.tb.Fatal(err)
	}
	w := &watched{viewer: &viewer{tb: n.tb, st: st, heard: make(chan string, 16)}, n: n, clk: clk, done: make(chan struct{})}
	of := &watching{o: o, v: w.viewer}
	for _, mod := range mods {
		mod(of)
	}
	ctx, stop := context.WithCancelCause(n.tb.Context())
	w.stop = stop
	go func() {
		defer close(w.done)
		defer func() { w.fault = recover() }()
		p.subscribe(ctx, of.o, w.viewer)
	}()
	return w
}

// ends waits for the end of the subscription, which leaves nothing behind.
func (w *watched) ends() {
	w.tb.Helper()
	select {
	case <-w.done:
	case <-time.After(wspeer.Watchdog):
		w.tb.Fatal("the subscription does not end")
	}
	w.stop(nil)
	w.st.Close()
	select {
	case more := <-w.heard:
		w.tb.Errorf("the client hears %q behind the end", more)
	default:
	}
	if used := w.n.budget.StreamUsed(); used != 0 {
		w.tb.Errorf("%d bytes of streams stay reserved", used)
	}
	if n := w.clk.Pending(); n != 0 {
		w.tb.Errorf("%d timers are left", n)
	}
}

// reading returns a node whose PassThrough sends what it gets to l, for a Route with these
// Policies.
func reading(tb testing.TB, l Sender, policies ...*snapshot.Policy) (*node, *PassThrough, *clocktest.Fake) {
	tb.Helper()
	n, clk := newNode(tb, 1<<20), clocktest.New(epoch())
	p, err := NewPassThrough(Config{
		Route: "live", Forward: l, Policies: policies, Store: n.cache, Sockets: websocket.NewEngine(clk),
		Engine: NewEngine(tb.Context(), EngineConfig{Clock: clk, Budget: n.budget, Logger: n.logger()}), Limits: snapshot.Limits{MaxChunkBytes: chunkBytes},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return n, p, clk
}

// text is the first byte of a message in one frame of text.
const text = wspeer.Fin | wspeer.Text

// opened has the service take the connection and the operation.
func opened(s *wspeer.Peer) {
	s.Want(text, `{"type":"connection_init"}`)
	s.Send(text, `{"type":"connection_ack"}`)
	s.Want(text, `{"id":"1","type":"subscribe","payload":`+asked+`}`)
}

// next is an event of the service.
func next(event string) string { return `{"id":"1","type":"next","payload":` + event + `}` }

// TestSubscribeSocket follows a subscription at a service with WebSockets from its first
// message to its last: the leg opens it with a request that the Node has worded, both
// peers ping, each event is one result for the client, and complete ends it all.
func TestSubscribeSocket(t *testing.T) {
	l, services := dialing(t)
	n, p, clk := reading(t, l)
	r := post(`{"query":` + quoted(reviewed) + `,"operationName":null,"extensions":{"x":1}}`)
	r.Header["Authorization"], r.Header["Content-Encoding"] = []string{"Bearer of a Policy"}, nil
	w := n.watch(p, clk, r)
	s := <-services
	got := l.one()
	if want := (upstream.Target{Method: http.MethodPost, Subscription: true}); got.to != want {
		t.Errorf("the leg goes to %+v, want %+v", got.to, want)
	}
	if h := got.o.X.Header(); h.Get("Accept") != "text/event-stream" || h.Get("Content-Type") != "application/json" || h.Get("Authorization") != "Bearer of a Policy" {
		t.Errorf("the leg sends the header %v", h)
	}
	operation := strings.TrimSuffix(asked, "}") + `,"extensions":{"x":1}}`
	if !got.o.Own || !got.o.Readable || got.text != operation {
		t.Errorf("the leg sends %s, worded by the Node: %t, readable: %t; want %s", got.text, got.o.Own, got.o.Readable, operation)
	}

	s.Want(text, `{"type":"connection_init"}`)
	s.Send(text, `{"type":"ping","payload":{"at":1}}`)
	s.Want(text, `{"type":"pong","payload":{"at":1}}`)
	s.Send(text, `{"type":"pong"}`)
	s.Send(text, `{"type":"connection_ack","payload":{"hello":"there"}}`)
	s.Want(text, `{"id":"1","type":"subscribe","payload":`+operation+`}`)
	w.want("open reviews-upstream")
	s.Send(text, next(reviewEvent))
	w.want("next " + reviewEvent)
	s.Send(text, `{"type":"ping"}`)
	s.Want(text, `{"type":"pong"}`)
	s.Send(text, `{"type":"pong","payload":{}}`)
	s.Send(text, next(`{ "data": null, "errors": [{"message":"no"}] }`))
	w.want(`next { "data": null, "errors": [{"message":"no"}] }`)
	s.Send(text, `{"id":"1","type":"complete"}`)
	// The client learns it before the service has taken its goodbye.
	w.want("over complete")
	s.WantGoodbye(1000, "")
	w.ends()
	if n := l.ended.Load(); n != 1 {
		t.Errorf("the attempt ended %d times, want once", n)
	}
}

// TestSubscribeSocketEnds covers each way in which a service with WebSockets ends a
// subscription: what the client hears, and what the service does. One that has no
// operation yet gets its close frame and no time to answer that.
func TestSubscribeSocketEnds(t *testing.T) {
	long := `{"data":{"a":"` + strings.Repeat("a", chunkBytes) + `"}}`
	for _, tt := range []struct {
		name string
		// early is set for a service that ends it before it acknowledged the
		// connection.
		early bool
		do    func(s *wspeer.Peer)
		// client is what the client hears at the end, and code and reason the goodbye
		// that the service gets. A service that gets a complete before it has let go
		// of nothing.
		client   []string
		code     int
		reason   string
		complete bool
	}{
		{
			name: "errors of the operation", do: func(s *wspeer.Peer) { s.Send(text, `{"id":"1","type":"error","payload":[{"message":"no"}]}`) },
			client: []string{`failed [{"message":"no"}]`, "over complete"}, code: 1000,
		},
		{
			name: "errors that are none", do: func(s *wspeer.Peer) { s.Send(text, `{"id":"1","type":"error","payload":{"message":"no"}}`) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "the payload of the error message is no list of errors",
		},
		{
			name: "an unknown type", do: func(s *wspeer.Peer) { s.Send(text, `{"id":"1","type":"data","payload":{}}`) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "a service sends no message of this type",
		},
		{
			name: "a second acknowledgement", do: func(s *wspeer.Peer) { s.Send(text, `{"type":"connection_ack"}`) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "a service sends no message of this type",
		},
		{
			name: "an event of another operation", do: func(s *wspeer.Peer) { s.Send(text, `{"id":"2","type":"next","payload":{"data":null}}`) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "the message is for an operation that nobody asked for",
		},
		{
			name: "a binary message", do: func(s *wspeer.Peer) { s.Send(wspeer.Fin|wspeer.Binary, next(reviewEvent)) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "the message is binary",
		},
		{
			name: "a member that stands there twice", do: func(s *wspeer.Peer) { s.Send(text, next(`{"data":{"a":1,"a":2}}`)) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "the message is not strict JSON",
		},
		{
			name: "a ping whose payload is no object", do: func(s *wspeer.Peer) { s.Send(text, `{"type":"ping","payload":1}`) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "the payload of the message is no object",
		},
		{
			name: "an event that is no result", do: func(s *wspeer.Peer) { s.Send(text, next(`{"dat":{}}`)) },
			client: []string{"over RZ-RT-015"}, code: 1000, complete: true,
		},
		{
			name: "an event without a payload", do: func(s *wspeer.Peer) { s.Send(text, `{"id":"1","type":"next"}`) },
			client: []string{"over RZ-RT-015"}, code: 1000, complete: true,
		},
		{
			name: "an event over the cap", do: func(s *wspeer.Peer) { s.Feed(s.Encode(text, next(long))) },
			client: []string{"over RZ-RT-013"}, code: 1009,
		},
		{
			name: "a close frame", do: func(s *wspeer.Peer) { s.Bye(4400, "a reason of its own") },
			client: []string{"over RZ-UP-009"}, code: 4400, reason: "a reason of its own",
		},
		{
			name: "a connection that breaks", do: func(s *wspeer.Peer) { s.Leave() },
			client: []string{"over RZ-UP-009"}, code: wspeer.None,
		},
		{
			name: "a frame that breaks the rules", do: func(s *wspeer.Peer) { s.Write([]byte{text | 0x20, 0}) },
			client: []string{"over RZ-UP-009"}, code: 1002,
		},
		{
			name: "a close frame before the acknowledgement", early: true, do: func(s *wspeer.Peer) { s.Bye(4403, "Forbidden") },
			client: []string{"over RZ-UP-004"}, code: 4403, reason: "Forbidden",
		},
		{
			name: "a connection that breaks before that", early: true, do: func(s *wspeer.Peer) { s.Leave() },
			client: []string{"over RZ-UP-004"}, code: wspeer.None,
		},
		{
			name: "an event before that", early: true, do: func(s *wspeer.Peer) { s.Send(text, next(reviewEvent)) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "the first message is no connection_ack",
		},
		{
			name: "an acknowledgement whose payload is no object", early: true, do: func(s *wspeer.Peer) { s.Send(text, `{"type":"connection_ack","payload":[]}`) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "the payload of the message is no object",
		},
		{
			name: "an acknowledgement that is no JSON", early: true, do: func(s *wspeer.Peer) { s.Send(text, `connection_ack`) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "the message is not strict JSON",
		},
		{
			name: "a binary acknowledgement", early: true, do: func(s *wspeer.Peer) { s.Send(wspeer.Fin|wspeer.Binary, `{"type":"connection_ack"}`) },
			client: []string{"over RZ-RT-015"}, code: 4004, reason: "the message is binary",
		},
		{
			name: "an acknowledgement over the cap", early: true, do: func(s *wspeer.Peer) { s.Feed(s.Encode(text, `{"type":"connection_ack","payload":`+long+`}`)) },
			client: []string{"over RZ-RT-013"}, code: 1009,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, services := dialing(t)
			n, p, clk := reading(t, l)
			w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
			s := <-services
			if tt.early {
				s.Want(text, `{"type":"connection_init"}`)
			} else {
				opened(s)
				w.want("open reviews-upstream")
			}
			tt.do(s)
			if tt.complete {
				s.Want(text, `{"id":"1","type":"complete"}`)
			}
			w.want(tt.client...)
			if tt.early && tt.code != wspeer.None {
				s.WantClose(tt.code, tt.reason)
				s.WantEnd()
			} else {
				s.WantGoodbye(tt.code, tt.reason)
			}
			w.ends()
			if n := l.ended.Load(); n != 1 {
				t.Errorf("the attempt ended %d times, want once", n)
			}
		})
	}
}

// TestSubscribeAckTimeout covers a service that opens the connection and does not
// acknowledge it: the client waits for 5 seconds and no longer, whatever the service
// makes of its goodbye.
func TestSubscribeAckTimeout(t *testing.T) {
	l, services := dialing(t)
	n, p, clk := reading(t, l)
	w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
	s := <-services
	s.Want(text, `{"type":"connection_init"}`)
	if err := clk.BlockUntilDue(t.Context(), epoch().Add(ackTimeout)); err != nil {
		t.Fatal(err)
	}
	clk.Advance(ackTimeout - 1)
	s.Send(text, `{"type":"ping"}`)
	s.Want(text, `{"type":"pong"}`)
	clk.Advance(1)
	s.WantClose(4504, "Connection acknowledgement timeout")
	w.want("over RZ-UP-003")
	s.WantEnd()
	w.ends()
}

// TestSubscribeAckInTime covers a service that has acknowledged the connection: the time
// that it had for that ends nothing any more.
func TestSubscribeAckInTime(t *testing.T) {
	l, services := dialing(t)
	n, p, clk := reading(t, l)
	w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
	s := <-services
	opened(s)
	w.want("open reviews-upstream")
	clk.Advance(time.Hour)
	s.Send(text, next(reviewEvent))
	w.want("next " + reviewEvent)
	s.Send(text, `{"id":"1","type":"complete"}`)
	w.want("over complete")
	s.WantGoodbye(1000, "")
	w.ends()
}

// TestSubscribeStopped covers an end that comes from the Node's side: a service that has
// the operation is told that nobody waits for it any more, unless the Node itself has no
// time for that. One that has none yet gets no time to answer the close frame, since who
// asked for the subscription waits for the end.
func TestSubscribeStopped(t *testing.T) {
	gone := func(yes bool) func(*watching) {
		return func(w *watching) { w.o.Gone = func() bool { return yes } }
	}
	for _, tt := range []struct {
		name  string
		cause error
		early bool
		gone  bool
		// client is what the client hears, unless it is gone, and cut that the service
		// gets no goodbye.
		client string
		cut    bool
	}{
		{name: "the client has let go of it", cause: errLeft, client: errLeft.Error()},
		{name: "the client is gone", cause: context.Canceled, gone: true, client: context.Canceled.Error()},
		{name: "the timeout of the Route", cause: context.DeadlineExceeded, client: "RZ-UP-009"},
		{name: "the timeout of the Route before the acknowledgement", cause: context.DeadlineExceeded, early: true, client: "RZ-UP-003"},
		{name: "the client lets go before the acknowledgement", cause: errLeft, early: true, client: errLeft.Error()},
		{name: "the Node ends", cause: errors.New("the end of the Node"), client: "the end of the Node", cut: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, services := dialing(t)
			n, p, clk := reading(t, l)
			w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), gone(tt.gone))
			s := <-services
			if tt.early {
				s.Want(text, `{"type":"connection_init"}`)
			} else {
				opened(s)
				w.want("open reviews-upstream")
				s.Send(text, next(reviewEvent))
				w.want("next " + reviewEvent)
			}
			w.stop(tt.cause)
			switch {
			case tt.cut:
				s.WantEnd()
			case tt.early:
				s.WantClose(1000, "")
				s.WantEnd()
			default:
				s.Want(text, `{"id":"1","type":"complete"}`)
				s.WantGoodbye(1000, "")
			}
			w.want("over " + tt.client)
			w.ends()
		})
	}
}

// TestSubscribeStoppedBehindItsEnd covers a client that lets go of a subscription which its
// service has completed: that gets the goodbye to the connection, and no word of an
// operation that it does not have any more.
func TestSubscribeStoppedBehindItsEnd(t *testing.T) {
	// What the Node hears first is a matter of chance, so there are many of them.
	for range 50 {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		var stop context.CancelCauseFunc
		ready := make(chan struct{})
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) {
			w.v.told = func(error) {
				<-ready
				stop(errLeft)
			}
		})
		stop = w.stop
		close(ready)
		s := <-services
		opened(s)
		w.want("open reviews-upstream")
		s.Send(text, `{"id":"1","type":"complete"}`)
		w.want("over complete")
		s.WantGoodbye(1000, "")
		w.ends()
	}
}

// TestSubscribeRefusedByClient covers a client that cannot have the subscription, or
// takes no more events: the service is told, and the reason stays the first one.
func TestSubscribeRefusedByClient(t *testing.T) {
	refusal := errcode.Errorf("RZ-RT-005", "full")
	for _, tt := range []struct {
		name string
		mod  func(*watching)
		with []string
		end  string
	}{
		{"at the beginning", func(w *watching) { w.v.denied = refusal }, nil, "over RZ-RT-005"},
		{"at an event", func(w *watching) { w.v.ends = refusal }, []string{"next " + reviewEvent}, "over RZ-RT-005"},
		{"by a Policy that ends the stream on purpose", func(w *watching) { w.v.ends = stream.ErrEnd }, []string{"next " + reviewEvent}, "over complete"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, services := dialing(t)
			n, p, clk := reading(t, l)
			w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), tt.mod)
			s := <-services
			opened(s)
			w.want("open reviews-upstream")
			if tt.with != nil {
				s.Send(text, next(reviewEvent))
				w.want(tt.with...)
			}
			s.Want(text, `{"id":"1","type":"complete"}`)
			w.want(tt.end)
			s.WantGoodbye(1000, "")
			w.ends()
		})
	}
}

// due has clk go on for the time in, once something waits for just that long.
func due(t *testing.T, clk *clocktest.Fake, in time.Duration) {
	t.Helper()
	at := clk.Now().Add(in)
	if err := clk.BlockUntilDue(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	clk.Set(at)
}

// TestSubscribeServiceTakesNothing covers a service that reads nothing of what the Node
// sends: the write bound ends the operation, and a goodbye that it does not take waits
// for 5 seconds.
func TestSubscribeServiceTakesNothing(t *testing.T) {
	t.Run("the operation", func(t *testing.T) {
		l, services := dialing(t)
		l.writes = make(chan struct{}, 8)
		n, p, clk := reading(t, l)
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		s := <-services
		s.Want(text, `{"type":"connection_init"}`)
		s.Send(text, `{"type":"connection_ack"}`)
		<-l.writes
		<-l.writes
		due(t, clk, websocket.DefaultWriteTimeout)
		due(t, clk, websocket.CloseTimeout)
		w.want("over RZ-UP-003")
		w.ends()
	})
	for name, tt := range map[string]struct {
		stop error
		over string
	}{
		"the operation of a client that lets go":   {errLeft, errLeft.Error()},
		"the operation of a client without a time": {context.DeadlineExceeded, "RZ-UP-003"},
	} {
		t.Run(name, func(t *testing.T) {
			l, services := dialing(t)
			l.writes = make(chan struct{}, 8)
			n, p, clk := reading(t, l)
			w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
			s := <-services
			s.Want(text, `{"type":"connection_init"}`)
			s.Send(text, `{"type":"connection_ack"}`)
			<-l.writes
			<-l.writes
			clk.Advance(time.Second)
			w.stop(tt.stop)
			if errors.Is(tt.stop, errLeft) {
				// The word that nobody waits any more goes behind the operation.
				due(t, clk, 5*time.Second)
			}
			w.want("over " + tt.over)
			w.ends()
			s.WantEnd()
		})
	}
	t.Run("a pong", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		s := <-services
		opened(s)
		w.want("open reviews-upstream")
		clk.Advance(websocket.DefaultWriteTimeout)
		s.Send(text, `{"type":"ping"}`)
		due(t, clk, websocket.DefaultWriteTimeout)
		due(t, clk, websocket.CloseTimeout)
		w.want("over RZ-UP-009")
		w.ends()
	})
	t.Run("the goodbye", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		s := <-services
		opened(s)
		w.want("open reviews-upstream")
		// The time that the service had to acknowledge the connection ends at another
		// moment than the one that it has for the goodbye.
		clk.Advance(time.Second)
		w.stop(errLeft)
		due(t, clk, websocket.CloseTimeout)
		w.want("over " + errLeft.Error())
		s.WantEnd()
		w.ends()
	})
}

// TestSubscribeExcluded checks that the wait for a service to acknowledge the connection
// is no time of the Node.
func TestSubscribeExcluded(t *testing.T) {
	l, services := dialing(t)
	n, p, clk := reading(t, l)
	var out spent
	w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) { w.o.Excluder = &out })
	s := <-services
	s.Want(text, `{"type":"connection_init"}`)
	clk.Advance(3 * time.Second)
	s.Send(text, `{"type":"connection_ack"}`)
	s.Want(text, `{"id":"1","type":"subscribe","payload":`+asked+`}`)
	w.want("open reviews-upstream")
	s.Send(text, `{"id":"1","type":"complete"}`)
	w.want("over complete")
	s.WantGoodbye(1000, "")
	w.ends()
	if out.total != 3*time.Second {
		t.Errorf("%s are left out, want the 3 seconds that the service took", out.total)
	}
}

// spent is an emit.Excluder that adds up.
type spent struct {
	since time.Time
	total time.Duration
}

var _ emit.Excluder = (*spent)(nil)

func (s *spent) Enter(at time.Time) { s.since = at }
func (s *spent) Leave(at time.Time) { s.total += at.Sub(s.since) }

// TestSubscribeFault covers a fault of the Node while an event is on its way: the
// connection is cut, and the fault goes on to whoever runs the subscription.
func TestSubscribeFault(t *testing.T) {
	l, services := dialing(t)
	n, p, clk := reading(t, l)
	w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) { w.o.Hooks = &policies{n: n, run: func([]byte) ([]byte, error) { panic("a fault") }} })
	s := <-services
	opened(s)
	w.want("open reviews-upstream")
	s.Send(text, next(reviewEvent))
	s.WantEnd()
	w.ends()
	if w.fault != "a fault" {
		t.Errorf("the subscription panicked with %v, want the fault", w.fault)
	}
	if n := l.ended.Load(); n != 1 {
		t.Errorf("the attempt ended %d times, want once", n)
	}
}

// policies is the snapshot.LegHooks of a leg with an onChunk Policy: run makes of a
// message what goes on, and why the stream ends behind it.
type policies struct {
	snapshot.LegHooks
	n      *node
	run    func(b []byte) ([]byte, error)
	denied error
	whole  int
	// st is the stream that the Policies see the events on.
	st *stream.Stream
	// refusal is that of a Policy that reads a response body, nil where there is none, and
	// begun counts how often it was asked for.
	refusal *filter.Response
	begun   int
}

// BeginSubscription implements snapshot.LegHooks.
func (p *policies) BeginSubscription(context.Context) *filter.Response {
	p.begun++
	return p.refusal
}

// Events implements snapshot.LegHooks.
func (p *policies) Events(*snapshot.LegStream, stream.Codec) (*stream.Stream, error) {
	if p.denied != nil {
		return nil, p.denied
	}
	cfg := stream.Config{MaxChunk: chunkBytes, Chain: p}
	if p.n != nil {
		cfg.Budget = p.n.budget
	}
	var err error
	p.st, err = stream.Open(cfg)
	return p.st, err
}

// Whole implements snapshot.LegHooks.
func (p *policies) Whole(context.Context, *snapshot.UpstreamResponse) { p.whole++ }

// Run implements stream.Chain.
func (p *policies) Run(_ context.Context, c *stream.Chunk) error {
	out, err := p.run(c.Data())
	if errors.Is(err, stream.ErrEnd) {
		c.End("")
		err = nil
	}
	if err != nil {
		return err
	}
	if string(out) != string(c.Data()) {
		return c.Replace(out)
	}
	return nil
}

// Close implements stream.Chain.
func (*policies) Close() {}

// TestSubscribeLegPolicies covers the onChunk Policies of the Upstream: each sees the
// GraphQL results alone, and what it makes of one is a result, or nothing.
func TestSubscribeLegPolicies(t *testing.T) {
	for _, tt := range []struct {
		name string
		run  func(b []byte) ([]byte, error)
		// client is what the client hears of two events and a complete.
		client []string
		// left is set for a subscription that the Policy ends.
		left bool
	}{
		{"that changes nothing", func(b []byte) ([]byte, error) { return b, nil }, []string{"next " + reviewEvent, "next " + reviewEvent, "over complete"}, false},
		{
			"that changes each", func([]byte) ([]byte, error) { return []byte(`{"data":{"reviewAdded":null}}`), nil },
			[]string{`next {"data":{"reviewAdded":null}}`, `next {"data":{"reviewAdded":null}}`, "over complete"},
			false,
		},
		{"that drops each", func([]byte) ([]byte, error) { return nil, nil }, []string{"over complete"}, false},
		{"that makes no result of it", func([]byte) ([]byte, error) { return []byte(`{}`), nil }, []string{"over RZ-PLG-007"}, true},
		{"that fails", func([]byte) ([]byte, error) { return nil, errcode.Errorf("RZ-PLG-003", "a trap") }, []string{"over RZ-PLG-003"}, true},
		{"that ends it", func(b []byte) ([]byte, error) { return b, stream.ErrEnd }, []string{"next " + reviewEvent, "over complete"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, services := dialing(t)
			n, p, clk := reading(t, l)
			w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) { w.o.Hooks = &policies{n: n, run: tt.run} })
			s := <-services
			opened(s)
			w.want("open reviews-upstream")
			s.Send(text, next(reviewEvent))
			if tt.left {
				s.Want(text, `{"id":"1","type":"complete"}`)
			} else {
				s.Send(text, next(reviewEvent))
				s.Send(text, `{"id":"1","type":"complete"}`)
			}
			w.want(tt.client...)
			s.WantGoodbye(1000, "")
			w.ends()
		})
	}
	t.Run("without room", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) { w.o.Hooks = &policies{denied: errRoom} })
		s := <-services
		// The service was not asked for anything yet.
		s.WantClose(1001, "")
		w.want("over RZ-RT-004")
		w.ends()
	})
	t.Run("of an event that is no result", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) {
			w.o.Hooks = &policies{n: n, run: func(b []byte) ([]byte, error) {
				t.Errorf("a Policy sees %s", b)
				return b, nil
			}}
		})
		s := <-services
		opened(s)
		w.want("open reviews-upstream")
		s.Send(text, next(`[]`))
		s.Want(text, `{"id":"1","type":"complete"}`)
		w.want("over RZ-RT-015")
		s.WantGoodbye(1000, "")
		w.ends()
	})
}

// TestSubscribeBodyPolicy covers a Policy of the client chain that reads the body of a
// response, which is asked once, behind the checks of the operation: one that refuses the
// subscription keeps it from the service.
func TestSubscribeBodyPolicy(t *testing.T) {
	refusal := &filter.Response{Status: http.StatusBadGateway, Code: "RZ-RT-012"}
	for _, tt := range []struct {
		name    string
		refusal *filter.Response
		body    string
		client  []string
		asked   int
	}{
		{"that refuses it", refusal, "", []string{"refused RZ-RT-012"}, 1},
		{"that lets it pass", nil, "", []string{"open reviews-upstream", "over complete"}, 1},
		{"for what is no subscription", refusal, `{"query":"{ reviews }"}`, []string{"refused RZ-RT-033"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := streaming(t, "event: complete\n\n", nil)
			n, p, clk := reading(t, l)
			hooks := &policies{n: n, refusal: tt.refusal}
			w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) {
				w.o.Hooks = hooks
				if tt.body == "" {
					return
				}
				if err := w.o.X.Message().SetBody(t.Context(), []byte(tt.body)); err != nil {
					t.Fatal(err)
				}
			})
			w.want(tt.client...)
			w.ends()
			if want := len(tt.client) - 1; len(l.got) != want || hooks.begun != tt.asked {
				t.Errorf("the service got %d requests and the Policies were asked %d times, want %d and %d", len(l.got), hooks.begun, want, tt.asked)
			}
		})
	}
}

// TestSubscribeEvents covers a service that answers with an event stream: which of its
// events are results, and how the operation ends.
func TestSubscribeEvents(t *testing.T) {
	const one = "event: next\ndata: " + reviewEvent + "\n\n"
	for _, tt := range []struct {
		name, text string
		then       io.Reader
		client     []string
	}{
		{"each event and its end", one + one + "event: complete\ndata:\n\n", nil, []string{"next " + reviewEvent, "next " + reviewEvent, "over complete"}},
		{"an end without data", one + "event: complete\n\n", nil, []string{"next " + reviewEvent, "over complete"}},
		{"nothing behind the end", "event: complete\n\n" + one, nil, []string{"over complete"}},
		{"data on several lines", "event: next\ndata: {\"data\":\ndata:  null}\n\nevent: complete\n\n", nil, []string{"next {\"data\":\n null}", "over complete"}},
		{"comments and other events", ": ping\n\nevent: ping\ndata: {}\n\ndata: " + reviewEvent + "\n\nevent: next\n\n" + one + "event: complete\n\n", nil, []string{"next " + reviewEvent, "over complete"}},
		{"an event without its blank line", one + "event: complete\ndata:", nil, []string{"next " + reviewEvent, "over RZ-UP-009"}},
		{"a result without its blank line", "event: next\ndata: " + reviewEvent + "\n", nil, []string{"over RZ-UP-009"}},
		{"the end of the stream", one, nil, []string{"next " + reviewEvent, "over RZ-UP-009"}},
		{"a stream that breaks", one, broken{err: errors.New("reset")}, []string{"next " + reviewEvent, "over RZ-UP-009"}},
		{"a stream that a deadline ended", one, broken{err: errcode.Errorf("RZ-UP-003", "late")}, []string{"next " + reviewEvent, "over RZ-UP-003"}},
		{"an event that is no result", "event: next\ndata: {}\n\n", nil, []string{"over RZ-RT-015"}},
		{"an event over the cap", "event: next\ndata: {\"data\":{\"a\":\"" + strings.Repeat("a", chunkBytes) + "\"}}\n\n", nil, []string{"over RZ-RT-013"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := streaming(t, tt.text, tt.then)
			n, p, clk := reading(t, l)
			w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
			w.want("open reviews-upstream")
			w.want(tt.client...)
			w.ends()
			if got := l.one(); got.text != asked || got.to != (upstream.Target{Method: http.MethodPost, Subscription: true}) {
				t.Errorf("the service got %s on a leg to %+v", got.text, got.to)
			}
			if n := l.ended.Load(); n != 1 {
				t.Errorf("the attempt ended %d times, want once", n)
			}
		})
	}
	t.Run("a content coding", func(t *testing.T) {
		l := streaming(t, one, nil)
		plain := l.answer
		l.answer = func(ctx context.Context) (*snapshot.UpstreamResponse, error) {
			u, err := plain(ctx)
			u.Header["Content-Encoding"] = []string{"gzip"}
			return u, err
		}
		n, p, clk := reading(t, l)
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		w.want("over RZ-RT-015")
		w.ends()
	})
	t.Run("a client that lets go", func(t *testing.T) {
		l := streaming(t, one, silence())
		n, p, clk := reading(t, l)
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		w.want("open reviews-upstream", "next "+reviewEvent)
		w.stop(errLeft)
		w.want("over " + errLeft.Error())
		w.ends()
		if n := l.ended.Load(); n != 1 {
			t.Errorf("the attempt ended %d times, want once", n)
		}
	})
	t.Run("no room for joined lines", func(t *testing.T) {
		const event = "event: next\ndata: {\"data\":\ndata: null}\n\n"
		l := streaming(t, event, nil)
		n, p, clk := reading(t, l)
		var back func()
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) { back = spend(n, w.v.st, jsonval.AllocSize(int64(len(event)), false)) })
		w.want("open reviews-upstream", "over RZ-RT-004")
		back()
		w.ends()
	})
}

// namesBytes is what whoever reads a message takes at first for the names of its members,
// which have to differ (jsonval.Scanner).
const namesBytes = 64 * jsonval.NameBytes

// TestSubscribeWithoutRoomToRead covers a message of a service that the Node has the memory
// to take and not to read, which takes some for the names of the members: the client learns
// that in the place of what the message says, and the subscription is over. It waits for
// nothing, since whoever has the memory may wait too.
func TestSubscribeWithoutRoomToRead(t *testing.T) {
	const little = namesBytes - 1
	t.Run("an event of an event stream", func(t *testing.T) {
		n, p, clk := reading(t, streaming(t, "event: next\ndata: "+reviewEvent+"\n\n", silence()))
		var back func()
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) { back = spend(n, w.v.st, little) })
		w.want("open reviews-upstream", "over RZ-RT-004")
		back()
		w.ends()
	})
	for _, tt := range []struct {
		name string
		// hooks is set for a leg with a Policy, which gets the event first.
		hooks bool
	}{{"an event of a WebSocket connection", false}, {"an event for a Policy of the leg", true}} {
		t.Run(tt.name, func(t *testing.T) {
			l, services := dialing(t)
			n, p, clk := reading(t, l)
			hooks := &policies{n: n, run: func(b []byte) ([]byte, error) {
				t.Errorf("the Policy sees %s", b)
				return b, nil
			}}
			w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) {
				if tt.hooks {
					w.o.Hooks = hooks
				}
			})
			s := <-services
			opened(s)
			w.want("open reviews-upstream")
			at := w.st
			if tt.hooks {
				at = hooks.st
			}
			back := spend(n, at, little)
			s.Send(text, next(reviewEvent))
			w.want("over RZ-RT-004")
			s.Want(text, `{"id":"1","type":"complete"}`)
			s.WantGoodbye(1000, "")
			back()
			w.ends()
		})
	}
	t.Run("an acknowledgement", func(t *testing.T) {
		l, services := dialing(t)
		n, p, clk := reading(t, l)
		w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
		s := <-services
		s.Want(text, `{"type":"connection_init"}`)
		back := spendGates(n)
		s.Send(text, `{"type":"connection_ack"}`)
		w.want("over RZ-RT-004")
		s.WantClose(1000, "")
		s.WantEnd()
		back()
		w.ends()
	})
	t.Run("an answer that is one result", func(t *testing.T) {
		l := &line{tb: t}
		s, f := follows(t, l)
		var back func()
		l.answer = func(context.Context) (*snapshot.UpstreamResponse, error) {
			back = spendGates(s.node)
			return l.response(http.StatusOK, "application/json", strings.NewReader(`{"data":{"reviewAdded":{"body":"fine","product":null}}}`)), nil
		}
		w := s.watch(f, s.clk, added())
		w.want("over RZ-RT-004")
		back()
		w.ends()
		s.idle()
	})
}

// spendGates takes what gates may take of the budget of n, but for one increment, until
// back.
func spendGates(n *node) (back func()) {
	var taken body.Account
	taken.Bind(n.budget, body.Gate, 0)
	for taken.Reserve(body.Increment) == nil { //nolint:revive // the loop spends what gates may take
	}
	taken.Release(body.Increment)
	return taken.ReleaseAll
}

// spend takes what is left of the budget of n, until back, and all that st has of its
// own but for left bytes.
func spend(n *node, st *stream.Stream, left int64) (back func()) {
	n.tb.Helper()
	other, err := stream.Open(stream.Config{Budget: n.budget, MaxChunk: 1})
	if err != nil {
		n.tb.Fatal(err)
	}
	n.tb.Cleanup(other.Close)
	for size := 1 << 20; size > 0; size /= 2 {
		for other.Reserve(size) {
			continue
		}
	}
	for size := int64(1 << 20); size > 0; size /= 2 {
		for st.Half(stream.ToUpstream).Grab(size) {
			continue
		}
	}
	st.Half(stream.ToUpstream).Free(left)
	return other.Close
}

// TestSubscribeAnswered covers a service that opens no subscription: its answer is that
// to the client's request, and a leg without a response is an error with what the access
// record says of the leg.
func TestSubscribeAnswered(t *testing.T) {
	for _, tt := range []struct {
		name   string
		answer func(l *line) (*snapshot.UpstreamResponse, error)
		client []string
	}{
		{
			"with an error status", func(l *line) (*snapshot.UpstreamResponse, error) {
				return l.response(http.StatusBadRequest, "application/json", strings.NewReader(`{"errors":[]}`)), nil
			}, []string{`answered Bad Request {"errors":[]}`, "over complete"},
		},
		{
			"with JSON", func(l *line) (*snapshot.UpstreamResponse, error) {
				return l.response(http.StatusOK, "application/json", strings.NewReader(reviewEvent)), nil
			}, []string{"answered OK " + reviewEvent, "over complete"},
		},
		{
			"a Policy in its place", func(*line) (*snapshot.UpstreamResponse, error) {
				return &snapshot.UpstreamResponse{Status: http.StatusTooManyRequests, Generated: &filter.Response{Status: http.StatusTooManyRequests, Code: "RZ-RL-001"}}, nil
			}, []string{"answered Too Many Requests ", "over complete"},
		},
		{
			"nobody", func(*line) (*snapshot.UpstreamResponse, error) {
				return nil, &upstream.LegError{Upstream: "reviews-upstream", Attempts: 3, Err: errcode.Errorf("RZ-UP-001", "refused")}
			}, []string{"over RZ-UP-001"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := &line{tb: t}
			l.answer = func(context.Context) (*snapshot.UpstreamResponse, error) { return tt.answer(l) }
			n, p, clk := reading(t, l)
			w := n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`))
			w.want(tt.client...)
			w.ends()
		})
	}
}

// TestSubscribeSettles checks what a service gets of the client's request, whatever it
// came in: the operation as the Policies have left it, in a POST, beside the parameters
// that they wrote.
func TestSubscribeSettles(t *testing.T) {
	l := streaming(t, "event: complete\n\n", nil)
	n, p, clk := reading(t, l)
	w := n.watch(p, clk, get("query", reviewed, "tenant", "acme"), func(w *watching) {
		if err := w.o.X.Message().SetBody(t.Context(), []byte(`{"query":"subscription { reviewAdded(upc: \"2\") { author } }"}`)); err != nil {
			t.Fatal(err)
		}
	})
	w.want("open reviews-upstream", "over complete")
	w.ends()
	got := l.one()
	if want := `{"query":"subscription{reviewAdded(upc:\"2\"){author}}"}`; got.text != want {
		t.Errorf("the service got %s, want %s", got.text, want)
	}
	if q := got.o.X.Message().RawQuery(); q != "" {
		t.Errorf("the service got the query string %q of the client", q)
	}

	l = streaming(t, "event: complete\n\n", nil)
	n, p, clk = reading(t, l)
	w = n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) {
		if err := w.o.X.Message().SetBody(t.Context(), []byte(`{"query":"{ reviews }"}`)); err != nil {
			t.Fatal(err)
		}
	})
	w.want("refused RZ-RT-033")
	w.ends()
	if len(l.got) != 0 {
		t.Errorf("the service got %d requests for what is no subscription any more", len(l.got))
	}
}
