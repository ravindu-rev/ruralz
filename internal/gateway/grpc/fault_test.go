// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// TestClientLeaves: a client that resets its call ends it for the Upstream too, over
// every version of HTTP, while it waits for a reply and in the middle of a stream.
// The record has the status of a canceled call, and no RZ code, since nothing failed.
func TestClientLeaves(t *testing.T) {
	// held tells that the Upstream has a call and said what it has to say.
	held, over := make(chan struct{}, 1), make(chan error, 1)
	s := serve(t, func(c *mockgrpc.Call) error {
		m, err := c.Recv()
		if err == nil && len(c.Metadata["say"]) > 0 {
			err = c.Send(m)
		}
		if err != nil {
			return err
		}
		held <- struct{}{}
		<-c.Context().Done()
		over <- c.Context().Err()
		return c.Context().Err()
	})
	n := newNode(t, cart(t, "", s.Addr()))
	for _, w := range []wire{n.plain(1), n.plain(2), n.secure(3)} {
		for _, p := range every() {
			if p == nativeGRPC && w.major == 3 {
				continue
			}
			for _, m := range []struct {
				name, path string
				kind       connect.StreamType
				says       bool
			}{
				{"a unary call", cartPut, unaryKind, false},
				{"a stream before its first message", cartWatch, connect.StreamTypeServer, false},
				{"a stream", cartWatch, connect.StreamTypeServer, true},
			} {
				t.Run(fmt.Sprintf("%s in %s over %s", m.name, p, w.name), func(t *testing.T) {
					ctx, leave := context.WithCancel(within(t))
					defer leave()
					records := len(n.access.Records())
					c, md, waits := w.client(p), http.Header{}, []chan struct{}{held}
					if m.says {
						heard := make(chan struct{}, 1)
						c.heard = func() { heard <- struct{}{} }
						md.Set("Say", "one")
						waits = append(waits, heard)
					}
					done := make(chan *reply, 1)
					go func() { done <- c.call(ctx, m.path, m.kind, md, item("pen", 2)) }()
					for _, wait := range waits {
						select {
						case <-wait:
						case <-ctx.Done():
							t.Fatalf("the call ended with %v before its client left", <-done)
						}
					}
					leave()
					if r := <-done; r.code != connect.CodeCanceled {
						t.Errorf("the client's call ended with %v", r)
					}
					select {
					case err := <-over:
						if err == nil {
							t.Error("the Upstream's call ended without an error")
						}
					case <-within(t).Done():
						t.Fatal("the Upstream never learns that the client left")
					}
					rec := n.records(records + 1)[records]
					if rec.Status != int(connect.CodeCanceled) || rec.Code != "" {
						t.Errorf("the access record has the status %d and the code %q, want %d and none", rec.Status, rec.Code, connect.CodeCanceled)
					}
					n.lastRecord()
					if used := n.budget.Used(); used != 0 {
						t.Errorf("%d bytes are held after the call", used)
					}
				})
			}
		}
	}
}

// partial is the body of a call with the content type media whose client sent a part
// of a message, which has no envelope when unary, and then neither goes on nor ends.
func partial(tb testing.TB, media string, unary bool) (*io.PipeReader, func()) {
	tb.Helper()
	r, w := io.Pipe()
	part := item(strings.Repeat("p", 100), 2)
	if !unary {
		part = enveloped(0, part)
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		_, _ = io.WriteString(w, written(media, part[:len(part)/2]))
	}()
	tb.Cleanup(func() {
		_ = r.Close()
		<-sent
	})
	return r, func() { <-sent }
}

// result is what a function returned.
type result[T any] struct {
	v   T
	err error
}

// beside runs f beside the test, which gets its result from the channel.
func beside[T any](f func() (T, error)) <-chan result[T] {
	done := make(chan result[T], 1)
	go func() {
		v, err := f()
		done <- result[T]{v, err}
	}()
	return done
}

// TestClientInsideAMessage: a client that breaks its request off inside a message
// gets no answer, and its call no Upstream; one that goes silent there gets
// DEADLINE_EXCEEDED once its time is over.
func TestClientInsideAMessage(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, "  timeout: 10s\n", s.Addr()))
	for _, w := range []wire{n.plain(1), n.plain(2), n.secure(3)} {
		for _, p := range every() {
			if p == nativeGRPC && w.major == 3 {
				continue
			}
			for _, m := range []struct {
				name, path string
				unary      bool
			}{{"a unary call", cartPut, true}, {"a stream", cartWatch, false}} {
				short := p == connectRPC && m.unary
				media := p.media("proto", short)
				// Over HTTP/2 and HTTP/3 the leg of a stream opens before its first
				// message is whole.
				opened := !m.unary && w.major > 1
				// request sends the first half of a message.
				request := func(ctx context.Context, t *testing.T) (*http.Response, error) {
					t.Helper()
					calls := s.Calls()
					body, sent := partial(t, media, short)
					req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.base+m.path, body)
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("Content-Type", media)
					done := beside(func() (*http.Response, error) { return w.http.Do(req) })
					sent()
					n.eventually("the Node to have the request", func() bool { return n.units.InUse() == 1 })
					if opened {
						n.eventually("the Upstream to have the call", func() bool { return s.Calls() > calls })
					}
					if ctx.Value(silent{}) != nil {
						n.eventually("its deadline to pass", func() bool {
							n.clk.Advance(time.Second)
							return len(done) > 0
						})
					} else {
						ctx.Value(leaving{}).(context.CancelFunc)()
						// The client of net/http waits for the body that it reads from.
						_ = body.Close()
					}
					r := <-done
					return r.v, r.err
				}
				name := fmt.Sprintf("%s in %s over %s", m.name, p, w.name)
				t.Run(name+", broken off", func(t *testing.T) {
					records, calls := len(n.access.Records()), s.Calls()
					ctx, leave := context.WithCancel(within(t))
					defer leave()
					res, err := request(context.WithValue(ctx, leaving{}, leave), t)
					if err == nil {
						_ = res.Body.Close()
						t.Errorf("the client that left has the response %d", res.StatusCode)
					}
					rec := n.records(records + 1)[records]
					if rec.Status != int(connect.CodeCanceled) || rec.Code != "" {
						t.Errorf("the access record has the status %d and the code %q, want %d and none", rec.Status, rec.Code, connect.CodeCanceled)
					}
					if m.unary && s.Calls() != calls {
						t.Error("half a message reached the Upstream")
					}
				})
				t.Run(name+", silent", func(t *testing.T) {
					calls := s.Calls()
					res, err := request(context.WithValue(within(t), silent{}, true), t)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = res.Body.Close() }()
					b, err := io.ReadAll(res.Body)
					if err != nil {
						t.Fatal(err)
					}
					a := &answer{status: res.StatusCode, header: res.Header, trailer: res.Trailer, body: string(b)}
					want := titled("RZ-RT-007")
					if opened {
						want = titled("RZ-UP-003")
					}
					if code, message, msgs := a.ended(t, p, short); code != connect.CodeDeadlineExceeded || message != want || len(msgs) > 0 {
						t.Errorf("the call ended with %v %q after %q, want DEADLINE_EXCEEDED %q", code, message, msgs, want)
					}
					if m.unary && s.Calls() != calls {
						t.Error("half a message reached the Upstream")
					}
				})
			}
		}
	}
	n.lastRecord()
	if used := n.budget.Used(); used != 0 {
		t.Errorf("%d bytes are held after the calls", used)
	}
}

// silent and leaving are the context keys that say how a client goes on that sent
// half a message.
type (
	silent  struct{}
	leaving struct{}
)

// TestUpstreamFaults: an Upstream that breaks a call off, or answers with what is no
// gRPC, ends it with UNAVAILABLE and the code of a failed leg: RZ-UP-004 before the
// client has anything of the answer, as for every unary call, and RZ-UP-009 behind
// the response headers of a stream and what came with them.
func TestUpstreamFaults(t *testing.T) {
	pen := item("pen", 2)
	begin := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/grpc")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
	}
	say := func(w http.ResponseWriter, b []byte) {
		_, _ = w.Write(b)
		_ = http.NewResponseController(w).Flush()
	}
	large := strings.Repeat("m", 4<<20)
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
		// headers tells that the response headers of a call go ahead of the fault, and
		// message that a message does.
		headers, message bool
	}{
		{"ends without a status", func(w http.ResponseWriter, _ *http.Request) { begin(w) }, true, false},
		{"ends without a status behind a message", func(w http.ResponseWriter, _ *http.Request) {
			begin(w)
			say(w, mockgrpc.Frame([]byte(pen)))
		}, true, true},
		{"resets the call", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, false, false},
		{"resets the call behind a message", func(w http.ResponseWriter, _ *http.Request) {
			begin(w)
			say(w, mockgrpc.Frame([]byte(pen)))
			panic(http.ErrAbortHandler)
		}, true, true},
		{"ends inside a message", func(w http.ResponseWriter, _ *http.Request) {
			begin(w)
			say(w, mockgrpc.Frame([]byte(pen))[:7])
		}, true, false},
		{"sends too much metadata", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Large", large)
			begin(w)
			say(w, mockgrpc.Frame([]byte(pen)))
		}, false, false},
		{"sends too much metadata behind a message", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Trailer", "Grpc-Status, Large")
			begin(w)
			say(w, mockgrpc.Frame([]byte(pen)))
			w.Header().Set("Grpc-Status", "0")
			w.Header().Set("Large", large)
		}, true, true},
		{"answers with a page", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			say(w, []byte("<h1>It works</h1>"))
		}, false, false},
		{"answers with an HTTP error", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "busy", http.StatusServiceUnavailable) }, false, false},
		{"sends a compressed message without saying how", func(w http.ResponseWriter, _ *http.Request) {
			begin(w)
			m := mockgrpc.Frame([]byte(pen))
			m[0] = 1
			say(w, m)
		}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address := raws(t, func(w http.ResponseWriter, r *http.Request) {
				// The message is the end of the request, so nothing of it is lost.
				_, _ = io.Copy(io.Discard, r.Body)
				tc.answer(w, r)
			})
			b := cart(t, "")
			b.docs[0] = upstreamDoc("shop", described(shopSet(t))+"  retries: {attempts: 0}\n", address)
			n := newNode(t, b)
			for _, p := range every() {
				for _, m := range []struct {
					name, path string
					kind       connect.StreamType
				}{{"unary", cartPut, unaryKind}, {"stream", cartWatch, connect.StreamTypeServer}} {
					t.Run(m.name+" in "+string(p), func(t *testing.T) {
						want, msgs := titled("RZ-UP-004"), []string(nil)
						if m.kind != unaryKind {
							if tc.headers {
								want = outcome{code: "RZ-UP-009", http: http.StatusBadGateway}.text()
							}
							if tc.message {
								msgs = []string{pen}
							}
						}
						r := n.plain(2).client(p).call(within(t), m.path, m.kind, nil, pen)
						if r.code != connect.CodeUnavailable || r.message != want || !slices.Equal(r.msgs, msgs) {
							t.Errorf("the call ended with %v, want %q and UNAVAILABLE %q", r, msgs, want)
						}
						if rec := n.lastRecord(); rec.Status != int(connect.CodeUnavailable) || !strings.HasPrefix(want, rec.Code+":") {
							t.Errorf("the access record has the status %d and the code %q", rec.Status, rec.Code)
						}
					})
				}
			}
		})
	}
}
