// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// codeOf returns the RZ code of err.
func codeOf(err error) string {
	c, _ := errcode.CodeOf(err)
	return c
}

// sessionRoute is a Route served by f with a Route timeout of 5 s and one of an
// hour for its sessions.
func sessionRoute(f handlertest.ServerFunc) handlertest.Route {
	rt := callRoute(f)
	rt.Timeout, rt.StreamTimeout = 5*time.Second, time.Hour
	return rt
}

// TestCallLongLived checks what LongLived makes of a request: a long-lived
// operation with the Route's deadline for streams, on its context and its
// connection, measured as a session under the label its Server gives it and
// not as a request, without a gateway-added time, and with the message counts
// its Server gives.
func TestCallLongLived(t *testing.T) {
	k := newKit(t)
	tap := subscribe(t, k)
	inShare := func(want int64) {
		t.Helper()
		if n := k.units.LongLived(); n != want {
			t.Errorf("long-lived operations = %d, want %d", n, want)
		}
	}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(func(ctx context.Context, c snapshot.Call) {
		inShare(0)
		for range 2 { // a second call changes nothing
			if err := c.LongLived(snapshot.LongLived{}); err != nil {
				t.Errorf("LongLived: %v", err)
			}
			inShare(1)
		}
		c.CountAs(emit.ProtoSSE)
		c.Writer().WriteHeader(http.StatusOK)
		k.clk.Advance(time.Hour - time.Second)
		if err := ctx.Err(); err != nil {
			t.Errorf("the session ended before the Route's deadline for streams: %v", err)
		}
		k.clk.Advance(time.Second)
		<-ctx.Done()
		if err := context.Cause(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the session ended with %v, want its deadline", err)
		}
		c.Messages(3, 4)
	})}})
	w := newRecordingWriter()
	k.h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil))
	inShare(0)
	if last := w.writes[len(w.writes)-1]; !last.Equal(epoch().Add(time.Hour + RouteGrace)) {
		t.Errorf("write deadline = %v, want that of the Route's deadline for streams", last)
	}
	rec := k.record()
	if rec.Protocol != protoSSE || rec.Duration != time.Hour || !rec.Messages || rec.MessagesIn != 3 || rec.MessagesOut != 4 || !rec.GatewayDurationSkipped {
		t.Errorf("record = %+v, want an sse session of an hour, 3 messages in and 4 out, and no gateway duration", rec)
	}
	lh, rh := k.plan.ListenerHandles(handlertest.ListenerName), k.plan.RouteHandles("r")
	if v := lh.Sessions[emit.ProtoSSE].Values(); !slices.Equal(v, []uint64{uint64(time.Hour)}) || len(rh.Duration.Values()) != 0 {
		t.Errorf("durations = %v of sessions and %v of requests, want one session of an hour", v, rh.Duration.Values())
	}
	if v := lh.Gateway.Values(); len(v) != 0 || k.node.Skipped.Value() != 0 {
		t.Errorf("gateway durations = %v (%d skipped), want none measured", v, k.node.Skipped.Value())
	}
	if s := rh.Requests.Statuses(); !slices.Equal(s, []int{http.StatusOK}) {
		t.Errorf("route requests = %v, want the session counted", s)
	}
	<-tap.lines
	if line := tap.String(); !strings.Contains(line, `"messagesIn":3`) || !strings.Contains(line, `"messagesOut":4`) {
		t.Errorf("tap line %s, want the message counts", line)
	}
}

// TestCallLongLivedRefused checks a session past the share of long-lived
// operations: an error with RZ-RT-005, which stays one, and a 503 before
// commit through Fail. The request keeps the deadline and the measurements of
// an ordinary one.
func TestCallLongLivedRefused(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.units = 1 })
	k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(func(ctx context.Context, c snapshot.Call) {
		if err := c.LongLived(snapshot.LongLived{}); codeOf(err) != codeFull {
			t.Errorf("LongLived = %v, want RZ-RT-005", err)
		}
		err := c.LongLived(snapshot.LongLived{})
		if codeOf(err) != codeFull || c.GoingAway() != nil {
			t.Errorf("LongLived once more = %v, want RZ-RT-005 and no signal", err)
		}
		if _, live := c.Fail(ctx, err); live {
			c.Answer(ctx)
		}
	})}})
	wantProblem(t, k.get("/"), http.StatusServiceUnavailable, codeFull)
	if rec := k.record(); rec.Protocol != protoHTTP1 || rec.Messages || rec.GatewayDurationSkipped {
		t.Errorf("record = %+v, want an ordinary refused request", rec)
	}
	if v := k.plan.RouteHandles("r").Duration.Values(); len(v) != 1 {
		t.Errorf("request durations = %v, want one", v)
	}
	if k.units.LongLived() != 0 {
		t.Error("the refused session holds a place in the share")
	}
}

// TestCallGoingAway checks the one signal that asks a session to say goodbye:
// the code of why, when its snapshot becomes closing or its Node drains. A
// session that stays gets none from a Drain, and none has the channel before
// LongLived.
func TestCallGoingAway(t *testing.T) {
	for _, tt := range []struct {
		name  string
		stays bool
		why   string
		want  string
	}{
		{"retired", false, codeGrace, codeGrace},
		{"drained", false, codeDrain, codeDrain},
		{"retired though it stays", true, codeGrace, codeGrace},
		{"drained though it stays", true, codeDrain, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			var s *snapshot.Snapshot
			s = k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(func(ctx context.Context, c snapshot.Call) {
				if c.GoingAway() != nil {
					t.Error("a request that is no session has a signal")
				}
				if err := c.LongLived(snapshot.LongLived{Stays: tt.stays}); err != nil {
					t.Fatal(err)
				}
				goodbyes(k, s)[tt.why]()
				var got string
				select {
				case got = <-c.GoingAway():
				default:
				}
				if got != tt.want {
					t.Errorf("the signal is %q, want %q", got, tt.want)
				}
				if ctx.Err() != nil || c.Ended() != "" {
					t.Error("the signal ended the request")
				}
				if tt.want != "" {
					k.streams.Retire(&s.Streams)
					select {
					case got = <-c.GoingAway():
						t.Errorf("a second signal, %q", got)
					default:
					}
				}
				c.Refuse(ctx, &filter.Response{Status: http.StatusNoContent})
				c.Answer(ctx)
			})}})
			if res := k.get("/"); res.Code != http.StatusNoContent {
				t.Errorf("status = %d, want 204", res.Code)
			}
		})
	}
}

// TestStreamsLeaveTheRegistry checks that nobody asks a finished stream or
// session to go away: the state of its request serves the next one.
func TestStreamsLeaveTheRegistry(t *testing.T) {
	k := newKit(t)
	served := 0
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{
		at("events", 0, events(eventHeader(), nil, "data: a\n\n")),
		{Name: "session", Protocol: v1alpha1.UpstreamProtocolGRPC, Calls: handlertest.ServerFunc(func(ctx context.Context, c snapshot.Call) {
			if served++; served == 1 {
				if err := c.LongLived(snapshot.LongLived{}); err != nil {
					t.Error(err)
				}
			}
			c.Refuse(ctx, &filter.Response{Status: http.StatusNoContent})
			c.Answer(ctx)
		})},
	}})
	k.get("/events")
	k.get("/session")
	k.streams.Retire(&s.Streams)
	k.publish(handlertest.Spec{Routes: []handlertest.Route{at("events", 0, events(eventHeader(), nil, "data: a\n\n"))}})
	if res := k.get("/events"); res.Body.String() != "data: a\n\n" {
		t.Errorf("the stream of a new snapshot = %q, want it whole", res.Body.String())
	}
}

// TestCallStream checks the messages a Server passes through the request's
// onChunk Policies: those to the client in response order and those to the
// Upstream in request order, each as what goes on. Without a subscriber there
// is no stream, unless the protocol wants its messages held all the same.
func TestCallStream(t *testing.T) {
	var order []string
	logged := func(name string) *snapshot.Policy {
		p := onChunk(func(c filter.Chunk) filter.Result {
			dir := "up"
			if c.ToClient() {
				dir = "down"
			}
			order = append(order, name+" "+dir+" "+string(c.Data()))
			_ = c.Replace(append(slices.Clone(c.Data()), name[0]))
			return filter.Next()
		})
		p.Name = name
		return p
	}
	t.Run("both directions", func(t *testing.T) {
		k := newKit(t)
		res := k.serveOne(func(ctx context.Context, c snapshot.Call) {
			st, err := c.Stream(snapshot.StreamConfig{Scratch: true})
			if err != nil || st == nil || !st.Subscribed() || k.budget.Used() != stream.Reservation {
				t.Fatalf("Stream = %v, %v with %d bytes reserved, want one with subscribers", st, err, k.budget.Used())
			}
			defer st.Close()
			c.Refuse(ctx, &filter.Response{Status: http.StatusOK})
			for _, d := range []stream.Direction{stream.ToUpstream, stream.ToClient} {
				out, err := st.Half(d).Run(ctx, stream.Piece{Data: []byte("m")})
				if err != nil {
					t.Errorf("Run: %v", err)
				}
				order = append(order, "forward "+string(out))
				st.Half(d).Done()
			}
			c.Messages(st.Half(stream.ToUpstream).Count(), st.Half(stream.ToClient).Count())
			c.Answer(ctx)
		}, "", logged("a"), logged("b"))
		want := []string{"a up m", "b up ma", "forward mab", "b down m", "a down mb", "forward mba"}
		if res.Code != http.StatusOK || !slices.Equal(order, want) {
			t.Errorf("status %d, order %q, want %q", res.Code, order, want)
		}
		if rec := k.record(); rec.MessagesIn != 1 || rec.MessagesOut != 1 || k.budget.Used() != 0 {
			t.Errorf("record = %d messages in and %d out, %d bytes held, want 1, 1 and 0", rec.MessagesIn, rec.MessagesOut, k.budget.Used())
		}
	})
	t.Run("without a subscriber", func(t *testing.T) {
		k := newKit(t)
		k.serveOne(func(ctx context.Context, c snapshot.Call) {
			if st, err := c.Stream(snapshot.StreamConfig{}); st != nil || err != nil || k.budget.Used() != 0 {
				t.Errorf("Stream = %v, %v with %d bytes reserved, want nothing", st, err, k.budget.Used())
			}
			scratch, err := c.Stream(snapshot.StreamConfig{Scratch: true})
			if err != nil || scratch == nil || scratch.Subscribed() || k.budget.Used() != 0 {
				t.Fatalf("Stream = %v, %v with %d bytes reserved, want one that reserves nothing yet", scratch, err, k.budget.Used())
			}
			if err := scratch.Half(stream.ToClient).Work(ctx, 1); err != nil || k.budget.Used() != stream.Reservation {
				t.Errorf("Work = %v with %d bytes reserved", err, k.budget.Used())
			}
			if scratch.Close(); k.budget.Used() != 0 {
				t.Errorf("a stream that is closed has %d bytes", k.budget.Used())
			}
			st, err := c.Stream(snapshot.StreamConfig{Always: true, Scratch: true})
			if err != nil || st == nil || k.budget.Used() != stream.Reservation {
				t.Fatalf("Stream = %v, %v with %d bytes reserved, want one that holds its messages", st, err, k.budget.Used())
			}
			big := make([]byte, handlertest.DefaultLimits().MaxChunkBytes+1)
			if _, err := st.Half(stream.ToClient).Run(ctx, stream.Piece{Data: big}); codeOf(err) != codeTooLarge {
				t.Errorf("a message over limits.maxChunkBytes = %v, want RZ-RT-013", err)
			}
			st.Close()
			c.Refuse(ctx, &filter.Response{Status: http.StatusOK})
			c.Answer(ctx)
		}, "")
	})
	t.Run("without room", func(t *testing.T) {
		k := newKit(t)
		for {
			s, err := stream.Open(stream.Config{Budget: k.budget, MaxChunk: 1})
			if err != nil {
				break
			}
			defer s.Close()
		}
		wantProblem(t, k.serveOne(func(ctx context.Context, c snapshot.Call) {
			st, err := c.Stream(snapshot.StreamConfig{})
			if st != nil {
				t.Error("a stream without its reservation")
			}
			c.Fail(ctx, err)
			c.Answer(ctx)
		}, "", pass()), http.StatusServiceUnavailable, codeBudget)
	})
}

// TestCallStreamEarly checks a stream that a Server opens before the leg of its
// call runs: its messages pass the Route's onChunk Policies, and those of the
// Upstream as well once an attempt joined it. They are the body of the request
// from then on, which no Policy replaces. Without a subscriber there is no
// stream, unless the protocol wants its messages held all the same.
func TestCallStreamEarly(t *testing.T) {
	named := func(name string) *snapshot.Policy {
		p := onChunk(func(c filter.Chunk) filter.Result {
			_ = c.Replace(append(slices.Clone(c.Data()), name...))
			return filter.Next()
		})
		p.Name = name
		return p
	}
	for _, tt := range []struct {
		name string
		// route and up say who has an onChunk Policy, and always what the Server
		// asks for.
		route, up, always bool
		// first and joined are what a client's message leaves as before and after
		// the attempt joined, "" when there is no stream.
		first, joined string
	}{
		{"nobody", false, false, false, "", ""},
		{"nobody, held all the same", false, false, true, "m", "m"},
		{"the Route", true, false, false, "mr", "mr"},
		{"the Upstream", false, true, false, "m", "mu"},
		{"both", true, true, true, "mr", "mru"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			var set error
			body := handlertest.Policy("body", phase.ClassTransform, v1alpha1.PolicyTypeTransformRequest, filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
				set = x.Message().SetBody(ctx, []byte("other"))
				return filter.Next()
			}), phase.OnUpstreamRequest)
			rt := callRoute(func(ctx context.Context, c snapshot.Call) {
				st, err := c.Stream(snapshot.StreamConfig{Always: tt.always, Early: true})
				if err != nil || (st != nil) != (tt.first != "") {
					t.Errorf("Stream = %v, %v", st, err)
				}
				l := c.Outbound().Hooks.BeginLeg(ctx, "up", "")
				defer l.End(ctx)
				leg := filter.Leg{Upstream: "up", Attempt: 1, Request: httptest.NewRequestWithContext(ctx, http.MethodPost, "http://up/", nil)}
				if st != nil {
					defer st.Close()
					passes := func(want string) {
						if b, err := st.Half(stream.ToUpstream).Run(ctx, stream.Piece{Data: []byte("m")}); err != nil || string(b) != want {
							t.Errorf("a message leaves as %q, %v, want %q", b, err, want)
						}
						st.Half(stream.ToUpstream).Done()
					}
					passes(tt.first)
					l.OnUpstreamRequest(ctx, &leg)
					l.Join(&leg, nil)
					passes(tt.joined)
				} else {
					l.OnUpstreamRequest(ctx, &leg)
				}
				if errors.Is(set, filter.ErrNotAvailable) != (st != nil) {
					t.Errorf("a Policy that sets the body of the leg: %v", set)
				}
				c.Refuse(ctx, &filter.Response{Status: http.StatusOK})
				c.Answer(ctx)
			})
			rt.Legs = map[string][]*snapshot.Policy{"up": {body}}
			if tt.route {
				rt.Policies = append(rt.Policies, named("r"))
			}
			if tt.up {
				p := named("u")
				p.Scope = phase.ScopeUpstream
				rt.Legs["up"] = append(rt.Legs["up"], p)
			}
			k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
			res := k.do(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("body")))
			if res.Code != http.StatusOK || k.budget.Used() != 0 {
				t.Errorf("status %d with %d bytes held at the end, want 200 and none", res.Code, k.budget.Used())
			}
		})
	}
}

// TestCallOperation checks the units of the operations a session carries: each
// takes one of the Node's, a long-lived one a place in the share too, both given
// back once, and nothing kept by a refusal.
func TestCallOperation(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.units = 4 })
	held := func(units, longLived int64) {
		t.Helper()
		if k.units.InUse() != units || k.units.LongLived() != longLived {
			t.Errorf("%d units and %d places held, want %d and %d", k.units.InUse(), k.units.LongLived(), units, longLived)
		}
	}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(func(ctx context.Context, c snapshot.Call) {
		if err := c.LongLived(snapshot.LongLived{}); err != nil {
			t.Fatal(err)
		}
		held(1, 1)
		subscription, err := c.Operation(true)
		if err != nil {
			t.Fatal(err)
		}
		held(2, 2)
		if _, err := c.Operation(true); codeOf(err) != codeFull {
			t.Errorf("a subscription past the share = %v, want RZ-RT-005", err)
		}
		held(2, 2)
		query, err := c.Operation(false)
		if err != nil {
			t.Fatal(err)
		}
		more, err := c.Operation(false)
		if err != nil {
			t.Fatal(err)
		}
		held(4, 2)
		if _, err := c.Operation(false); codeOf(err) != codeFull {
			t.Errorf("an operation past the ceiling = %v, want RZ-RT-005", err)
		}
		query()
		query()
		held(3, 2)
		subscription()
		subscription()
		held(2, 1)
		more()
		c.Refuse(ctx, &filter.Response{Status: http.StatusOK})
		c.Answer(ctx)
	})}})
	k.get("/")
	held(0, 0)
}

// TestCallEndCodes checks the code a Server records for what ended its
// committed exchange: the error's own, RZ-UP-009 for a failure of the Upstream
// without one, none for a client that left, and that of the ending protocol
// before any other.
func TestCallEndCodes(t *testing.T) {
	bare := errors.New("reset")
	for _, tt := range []struct {
		name string
		end  func(k *kit, leave context.CancelFunc)
		err  error
		want string
	}{
		{"without a code", nil, bare, codeAfterCommit},
		{"with one", nil, errUpstream(codePlugin), codePlugin},
		{"the client left", func(_ *kit, leave context.CancelFunc) { leave() }, bare, ""},
		{"ended", func(k *kit, _ context.CancelFunc) { k.ended(k.t.Context()) }, errUpstream(codePlugin), codeDrain},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
				c.Writer().WriteHeader(http.StatusOK)
				if tt.end != nil {
					tt.end(k, leave)
					<-ctx.Done()
				}
				if got := c.EndCode(tt.err); got != tt.want {
					t.Errorf("EndCode = %q, want %q", got, tt.want)
				}
			})}})
			k.do(httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil))
		})
	}
}

// TestCallAnswersAnEventStream checks a Server whose leg answers with an event
// stream: Answer passes it on as the Route of an http Upstream does, through
// the onChunk Policies, in the share and as a session.
func TestCallAnswersAnEventStream(t *testing.T) {
	k := newKit(t)
	res := k.serveOne(func(ctx context.Context, c snapshot.Call) {
		if _, live := c.Respond(ctx, &snapshot.UpstreamResponse{Status: http.StatusOK, Header: eventHeader(), Body: &partBody{parts: []string{"data: a\n\nda", "ta: b\n\n"}}}); !live {
			t.Error("Respond reports the client gone")
		}
		if n := k.units.LongLived(); n != 1 {
			t.Errorf("long-lived operations = %d, want 1", n)
		}
		c.Answer(ctx)
	}, "", onChunk(func(c filter.Chunk) filter.Result {
		_ = c.Replace([]byte(strings.ToUpper(string(c.Data()))))
		return filter.Next()
	}))
	if res.Body.String() != "DATA: A\n\nDATA: B\n\n" {
		t.Errorf("the client got %q", res.Body.String())
	}
	if rec := k.record(); rec.Protocol != protoSSE || rec.MessagesOut != 2 {
		t.Errorf("record = %+v, want an sse session with 2 messages out", rec)
	}
}

// pipeWriter is the writer of a connection a Server can take over; peer is the
// client's end of it.
type pipeWriter struct {
	*httptest.ResponseRecorder
	conn, peer net.Conn
}

func newPipeWriter() *pipeWriter {
	w := &pipeWriter{ResponseRecorder: httptest.NewRecorder()}
	w.conn, w.peer = net.Pipe()
	return w
}

func (w *pipeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

// TestCallWriteTimeout checks the deadline of each write of a session: a client
// that takes nothing for the time its Server gave, or for WriteWindow without
// one, fails the write, on the response writer and on a connection the Server
// took over, through its buffered writer too. The end of the session is not
// held up by it.
func TestCallWriteTimeout(t *testing.T) {
	for _, tt := range []struct {
		name   string
		window time.Duration
		write  func(conn net.Conn, brw *bufio.ReadWriter) error
	}{
		{"connection", 20 * time.Second, func(c net.Conn, _ *bufio.ReadWriter) error {
			_, err := c.Write([]byte("message"))
			return err
		}},
		{"buffered writer, by default", 0, func(_ net.Conn, brw *bufio.ReadWriter) error {
			_, _ = brw.WriteString("message")
			return brw.Flush()
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			want := tt.window
			if want == 0 {
				want = WriteWindow
			}
			failed := make(chan error, 1)
			k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(func(_ context.Context, c snapshot.Call) {
				if err := c.LongLived(snapshot.LongLived{WriteTimeout: tt.window}); err != nil {
					t.Error(err)
				}
				conn, brw, err := http.NewResponseController(c.Writer()).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				failed <- tt.write(conn, brw)
			})}})
			w := newPipeWriter()
			done := make(chan struct{})
			go func() {
				defer close(done)
				k.h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil))
			}()
			if err := k.clk.BlockUntilDue(t.Context(), epoch().Add(want)); err != nil {
				t.Fatal(err)
			}
			k.clk.Advance(want - time.Second)
			select {
			case err := <-failed:
				t.Fatalf("the write ended with %v before its deadline", err)
			default:
			}
			k.clk.Advance(time.Second)
			if err := <-failed; !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("the write ended with %v, want its deadline", err)
			}
			<-done
			_ = w.peer.Close()
		})
	}
	t.Run("response writer", func(t *testing.T) {
		k := newKit(t)
		failed := make(chan error, 1)
		k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(func(_ context.Context, c snapshot.Call) {
			if err := c.LongLived(snapshot.LongLived{WriteTimeout: 20 * time.Second}); err != nil {
				t.Error(err)
			}
			_, err := c.Writer().Write([]byte("message"))
			failed <- err
		})}})
		c := newLiveClient(t)
		c.stallFrom()
		go c.serve(k.h, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil))
		<-c.stalled
		k.clk.Advance(20 * time.Second)
		if err := <-failed; !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("the write ended with %v, want its deadline", err)
		}
		c.ends()
	})
}

// TestCallPhasesAroundItsStream checks where the messages of a Server's stream
// stand among the Phases of its request: behind onResponse, which Respond runs,
// and before onLog, which runs once the session is over.
func TestCallPhasesAroundItsStream(t *testing.T) {
	k := newKit(t)
	var phases []string
	k.serveOne(func(ctx context.Context, c snapshot.Call) {
		c.Phase(ctx, phase.OnRequestHeaders)
		c.Respond(ctx, textResp(http.StatusOK, ""))
		st, err := c.Stream(snapshot.StreamConfig{Always: true})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := st.Half(stream.ToClient).Run(ctx, stream.Piece{Data: []byte("m")}); err != nil {
				t.Error(err)
			}
			st.Half(stream.ToClient).Done()
		}
		st.Close()
		c.Answer(ctx)
	}, "", handlertest.Policy("p", phase.ClassCustom, v1alpha1.PolicyTypePlugin, phaseLog(&phases, "p"), phase.OnRequestHeaders, phase.OnResponse, phase.OnChunk, phase.OnLog))
	want := []string{"p onRequestHeaders", "p onResponse", "p onChunk", "p onChunk", "p onLog"}
	if !slices.Equal(phases, want) {
		t.Errorf("Phases ran = %v, want %v", phases, want)
	}
}
