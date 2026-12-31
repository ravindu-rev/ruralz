// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// TestStreamBothWays checks that messages pass in both directions as they come,
// and that the server learns of the end of the client's.
func TestStreamBothWays(t *testing.T) {
	r := newRig(t, server(t, mockgrpc.Config{Handler: mockgrpc.Echo}).Addr(), nil)
	msgs := make(chan string)
	var sent atomic.Int64
	up := &uplink{run: func(s Sender) {
		for m := range msgs {
			if err := s.Send([]byte(m)); err != nil {
				t.Errorf("Send(%.10q) = %v", m, err)
			}
		}
		if err := s.CloseSend(); err != nil {
			t.Errorf("CloseSend() = %v", err)
		}
	}}
	go func() { msgs <- "first" }()
	resp, err := r.stream(t.Context(), &Call{Sent: func() { sent.Add(1) }}, up)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got, err := next(resp.Body); err != nil || got != "first" {
		t.Fatalf("the first message is %q, %v", got, err)
	}
	for _, m := range []string{"", "x", strings.Repeat("y", copied), strings.Repeat("z", 1<<20)} {
		msgs <- m
		if got, err := next(resp.Body); err != nil || got != m {
			t.Fatalf("a message of %d bytes came back with %d, %v", len(m), len(got), err)
		}
	}
	close(msgs)
	if got, err := next(resp.Body); !errors.Is(err, io.EOF) {
		t.Errorf("after the last message came %q, %v; want the end", got, err)
	}
	up.runs.Wait()
	if resp.StatusCode != http.StatusOK || resp.Trailer.Get("Grpc-Status") != "0" {
		t.Errorf("the response is %d with trailer %v, want 200 and status 0", resp.StatusCode, resp.Trailer)
	}
	if starts, held := up.counts(); starts != 1 || held != 1 || sent.Load() != 1 {
		t.Errorf("Start, Hold and Sent were called %d, %d and %d times, want once each", starts, held, sent.Load())
	}
}

func TestStreamAnswers(t *testing.T) {
	tail := map[string][]string{"x-tail": {"t"}}
	tests := []struct {
		name    string
		answer  mockgrpc.Handler
		status  int
		msgs    []string
		header  map[string]string
		trailer map[string]string
	}{
		{
			name: "messages",
			answer: func(c *mockgrpc.Call) error {
				_ = c.SetHeader(map[string][]string{"x-head": {"h"}})
				c.SetTrailer(tail)
				return errors.Join(c.Send([]byte("1")), c.Send(nil), c.Send([]byte("3")))
			},
			status:  200,
			msgs:    []string{"1", "", "3"},
			header:  map[string]string{"X-Head": "h"},
			trailer: map[string]string{"X-Tail": "t", "Grpc-Status": "0"},
		},
		{
			name:    "response headers alone",
			answer:  func(c *mockgrpc.Call) error { return c.SendHeader() },
			status:  200,
			trailer: map[string]string{"Grpc-Status": "0"},
		},
		{
			name:    "nothing",
			answer:  func(c *mockgrpc.Call) error { c.SetTrailer(tail); return nil },
			status:  200,
			trailer: map[string]string{"X-Tail": "t", "Grpc-Status": "0"},
		},
		{
			name: "a status without response headers",
			answer: func(c *mockgrpc.Call) error {
				c.SetTrailer(tail)
				return mockgrpc.Status(code(codes.Unauthenticated), "who")
			},
			status: 401,
			header: map[string]string{"X-Tail": "t", "Grpc-Status": "16", "Grpc-Message": "who"},
		},
		{
			name: "a status after response headers",
			answer: func(c *mockgrpc.Call) error {
				_ = c.SendHeader()
				return mockgrpc.Status(code(codes.Unavailable), "later")
			},
			status:  200,
			trailer: map[string]string{"Grpc-Status": "14", "Grpc-Message": "later"},
		},
		{
			name: "a status after messages",
			answer: func(c *mockgrpc.Call) error {
				_ = c.Send([]byte("1"))
				c.SetTrailer(tail)
				return mockgrpc.Status(code(codes.DataLoss), "gone")
			},
			status:  200,
			msgs:    []string{"1"},
			trailer: map[string]string{"X-Tail": "t", "Grpc-Status": "15", "Grpc-Message": "gone"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, server(t, mockgrpc.Config{Handler: tt.answer}).Addr(), nil)
			up := sending("m")
			resp, err := r.stream(t.Context(), &Call{}, up)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			got, err := messagesOf(resp.Body)
			if err != nil || resp.StatusCode != tt.status || !slices.Equal(got, tt.msgs) {
				t.Errorf("the response is %d %q, %v; want %d %q", resp.StatusCode, got, err, tt.status, tt.msgs)
			}
			if _, ok := resp.Header["Grpc-Status"]; ok != (tt.header["Grpc-Status"] != "") {
				t.Errorf("the header is %v", resp.Header)
			}
			if (resp.Trailer == nil) != (tt.trailer == nil) {
				t.Errorf("the trailer is %v, want %v", resp.Trailer, tt.trailer)
			}
			for k, v := range tt.header {
				if got := resp.Header.Get(k); got != v {
					t.Errorf("header %s = %q, want %q", k, got, v)
				}
			}
			for k, v := range tt.trailer {
				if got := resp.Trailer.Get(k); got != v {
					t.Errorf("trailer %s = %q, want %q", k, got, v)
				}
			}
			up.runs.Wait()
		})
	}
}

// TestStreamOfClient checks a call whose messages are all the client's.
func TestStreamOfClient(t *testing.T) {
	s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
		var all []byte
		for {
			m, err := c.Recv()
			if errors.Is(err, io.EOF) {
				return c.Send(all)
			}
			if err != nil {
				return err
			}
			all = append(all, m...)
		}
	}})
	r := newRig(t, s.Addr(), nil)
	resp, err := r.stream(t.Context(), &Call{}, sending("a", "b", "c"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got, err := messagesOf(resp.Body); err != nil || !slices.Equal(got, []string{"abc"}) {
		t.Errorf("the answer is %q, %v; want abc", got, err)
	}
}

func TestStreamFaults(t *testing.T) {
	for name, h := range faults() {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, raw(t, h).Addr(), nil)
			up := sending("hello")
			resp, err := r.stream(t.Context(), &Call{}, up)
			if err == nil {
				var got []string
				got, err = messagesOf(resp.Body)
				if err == nil {
					t.Errorf("the call returned %d %v %q %v, want an error", resp.StatusCode, resp.Header, got, resp.Trailer)
				}
				if n := resp.Trailer.Get("Grpc-Status"); n != "" {
					t.Errorf("the call has status %q beside its error %v", n, err)
				}
				_ = resp.Body.Close()
			}
			up.runs.Wait()
		})
	}
}

// TestStreamMessageOverLimit checks that a message which is too large ends the
// stream after those before it.
func TestStreamMessageOverLimit(t *testing.T) {
	left := make(chan struct{})
	s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
		defer close(left)
		_ = errors.Join(c.Send(make([]byte, 100)), c.Send(make([]byte, 101)))
		<-c.Context().Done()
		return nil
	}})
	r := newRig(t, s.Addr(), nil)
	resp, err := r.stream(t.Context(), &Call{MaxMessage: 100}, sending())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := messagesOf(resp.Body)
	if len(got) != 1 || !errors.Is(err, filter.ErrTooLarge) {
		t.Errorf("the body gave %d messages and %v, want one and %v", len(got), err, filter.ErrTooLarge)
	}
	<-left
}

// TestIgnoredStream checks that a streamed call which the server took no notice
// of is opened again as long as no message went out, and never after one did.
func TestIgnoredStream(t *testing.T) {
	refusing := func(t *testing.T, wait bool) (string, *atomic.Int64) {
		var got atomic.Int64
		return listen(t, func(p *peer) {
			for {
				s, ok := p.call()
				if !ok {
					return
				}
				if got.Add(1) == 1 {
					if wait {
						// The first message is in.
						for {
							f, ok := p.next()
							if !ok {
								return
							}
							if f.kind == frameData {
								break
							}
						}
					}
					p.send(refuse(s))
					continue
				}
				p.answer(s, mockgrpc.Frame([]byte("done")))
			}
		}, nil), &got
	}

	addr, got := refusing(t, false)
	r := newRig(t, addr, nil)
	// The client half-closes and has no message.
	up := sending()
	resp, err := r.stream(t.Context(), &Call{}, up)
	if err != nil {
		t.Fatal(err)
	}
	if msgs, err := messagesOf(resp.Body); err != nil || !slices.Equal(msgs, []string{"done"}) {
		t.Errorf("the call got %q, %v; want its answer", msgs, err)
	}
	_ = resp.Body.Close()
	if starts, held := up.counts(); starts != 2 || held != 2 || got.Load() != 2 {
		t.Errorf("Start and Hold were called %d and %d times for %d streams, want 2 of each", starts, held, got.Load())
	}

	addr, got = refusing(t, true)
	r = newRig(t, addr, nil)
	var sent atomic.Int64
	if resp, err := r.stream(t.Context(), &Call{Sent: func() { sent.Add(1) }}, sending("m")); err == nil {
		_ = resp.Body.Close()
		t.Errorf("a call that was refused after its first message returned %v", resp)
	}
	if got.Load() != 1 || sent.Load() != 1 {
		t.Errorf("the call was opened %d times and Sent called %d times, want once", got.Load(), sent.Load())
	}
}

// TestStreamHooks checks when a streamed call has something to answer: Opened
// comes before the Uplink starts, and Sent with the first message, or with the end
// of the messages for an Upload and for a call without one. A call that is sent
// again calls neither again.
func TestStreamHooks(t *testing.T) {
	for _, tt := range []struct {
		name   string
		upload bool
		msgs   []string
		// refused has the server take no notice of the first stream.
		refused bool
		want    []string
	}{
		{"a stream", false, []string{"a", "b"}, false, []string{"opened", "sent", "a", "b", "end"}},
		{"a stream without a message", false, nil, false, []string{"opened", "sent", "end"}},
		{"an upload", true, []string{"a", "b"}, false, []string{"opened", "a", "b", "sent", "end"}},
		{"a call that is sent again", false, nil, true, []string{"opened", "sent", "end", "end"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addr := listen(t, func(p *peer) {
				first := tt.refused && p.n == 0
				for {
					s, ok := p.call()
					if !ok {
						return
					}
					if first {
						first = false
						p.send(refuse(s))
						continue
					}
					p.answer(s, nil)
				}
			}, nil)
			var mu sync.Mutex
			var got []string
			note := func(what string) {
				mu.Lock()
				defer mu.Unlock()
				got = append(got, what)
			}
			up := &uplink{run: func(s Sender) {
				for _, m := range tt.msgs {
					// A server that is done takes no more.
					_ = s.Send([]byte(m))
					note(m)
				}
				_ = s.CloseSend()
				note("end")
			}}
			spec := &Call{Upload: tt.upload, Opened: func() { note("opened") }, Sent: func() { note("sent") }}
			resp, err := newRig(t, addr, nil).stream(t.Context(), spec, up)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			up.runs.Wait()
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(got, tt.want) {
				t.Errorf("in turn came %q, want %q", got, tt.want)
			}
		})
	}
}

// TestSendLendsMemory checks that Send returns only when the memory of its
// message may be written again, and that a server which does not read holds it.
func TestSendLendsMemory(t *testing.T) {
	read := make(chan struct{})
	same := make(chan bool, 3)
	msgs := [][]byte{bytes.Repeat([]byte("a"), 100), bytes.Repeat([]byte("b"), copied+1), bytes.Repeat([]byte("c"), 1<<20)}
	s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
		<-read
		for _, msg := range msgs {
			m, err := c.Recv()
			same <- err == nil && bytes.Equal(m, msg)
		}
		return nil
	}})
	r := newRig(t, s.Addr(), nil)
	var returned atomic.Bool
	up := &uplink{run: func(s Sender) {
		b := make([]byte, 1<<20)
		for i, msg := range msgs {
			m := b[:copy(b, msg)]
			if err := s.Send(m); err != nil {
				t.Errorf("Send = %v", err)
			}
			clear(m)
			if i == len(msgs)-1 {
				returned.Store(true)
			}
		}
	}}
	go func() {
		if returned.Load() {
			t.Error("Send returned with a message that the server had no room for")
		}
		close(read)
	}()
	resp, err := r.stream(t.Context(), &Call{}, up)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	for i := range msgs {
		if !<-same {
			t.Errorf("message %d reached the server changed", i)
		}
	}
	up.runs.Wait()
}

// overlapped is an uplink whose server answers while the first message goes out.
type overlapped struct{ *uplink }

// Start implements Uplink.
func (u overlapped) Start(s Sender) {
	if own, ok := s.(*sender); ok {
		own.c.stream = &overlap{ClientStream: own.c.stream, sending: make(chan struct{}), answered: make(chan struct{})}
	}
	u.uplink.Start(s)
}

// overlap is a stream that takes the server's headers once grpc-go is sending the
// first message, which goes on once they are in.
type overlap struct {
	grpc.ClientStream
	begun             sync.Once
	sending, answered chan struct{}
}

// Header implements grpc.ClientStream.
func (o *overlap) Header() (metadata.MD, error) {
	<-o.sending
	defer close(o.answered)
	return o.ClientStream.Header()
}

// SendMsg implements grpc.ClientStream.
func (o *overlap) SendMsg(m any) error {
	defer o.begin() // for a message that grpc-go refuses
	out, ok := m.(*outgoing)
	if !ok {
		return fmt.Errorf("no message: %T", m)
	}
	return o.ClientStream.SendMsg(&outgoing{data: &watched{Buffer: out.data, o: o}})
}

// begin tells Header that the first message is on its way.
func (o *overlap) begin() { o.begun.Do(func() { close(o.sending) }) }

// watched is the memory of a message. grpc-go takes a reference to it as it begins to
// send, and another one for the connection, which tells that it is sending.
type watched struct {
	mem.Buffer
	o    *overlap
	refs atomic.Int32
}

// Ref implements mem.Buffer.
func (w *watched) Ref() {
	if w.refs.Add(1) == 2 {
		w.o.begin()
		<-w.o.answered
	}
	w.Buffer.Ref()
}

// TestFirstMessageMeetsTheAnswer checks that the messages of a client go on when the
// headers of the server come while the first of them goes out: Send returns, for a
// message whose memory it lends too.
func TestFirstMessageMeetsTheAnswer(t *testing.T) {
	for name, size := range map[string]int{"copied": 100, "lent": copied + 1} {
		t.Run(name, func(t *testing.T) {
			want := []string{strings.Repeat("a", size), strings.Repeat("b", size), "last"}
			got := make(chan []string, 1)
			s := raw(t, func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", contentType)
				w.Header().Set("Trailer", "Grpc-Status")
				_ = http.NewResponseController(w).Flush()
				msgs, err := messagesOf(req.Body)
				if err != nil {
					t.Errorf("the messages of the client ended with %v", err)
				}
				got <- msgs
				w.Header().Set("Grpc-Status", "0")
			})
			r := newRig(t, s.Addr(), nil)
			ctx, cancel := context.WithTimeout(t.Context(), patience)
			defer cancel()
			up := &uplink{run: func(s Sender) {
				for i, m := range want[:2] {
					if err := s.Send([]byte(m)); err != nil {
						t.Errorf("Send of message %d = %v", i, err)
					}
				}
				if err := s.Last([]byte(want[2])); err != nil {
					t.Errorf("Last() = %v", err)
				}
			}}
			resp, err := r.RoundTrip(r.request(ctx, &Call{}, nil, overlapped{up}, -1))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if _, err := messagesOf(resp.Body); err != nil {
				t.Errorf("the call ended with %v", err)
			}
			up.runs.Wait()
			if len(got) == 0 {
				t.Fatal("the server never got the end of the messages")
			}
			if msgs := <-got; !slices.Equal(msgs, want) {
				t.Errorf("the server got %d messages, want the %d of the client", len(msgs), len(want))
			}
		})
	}
}

// TestLastMessage checks that the last message of a call that its owner ends in
// the middle is with the server before it learns of the end, whatever its size and
// however late the server reads. What follows is the end of the messages, or that of
// the call alone: grpc-go says the first only once the server has room for more, also
// when nothing more comes.
func TestLastMessage(t *testing.T) {
	const window = 1 << 20 // what net/http's server lets in unread
	for name, tt := range map[string]struct {
		size int
		// late has the server read nothing until the call is over.
		late bool
	}{
		"empty":                  {size: 0},
		"small":                  {size: 100},
		"copied otherwise":       {size: copied},
		"large":                  {size: window},
		"small, read late":       {size: 100, late: true},
		"all the room, and late": {size: window - len("first") - 2*prefix, late: true},
	} {
		t.Run(name, func(t *testing.T) {
			got := make(chan []string, 1)
			s := raw(t, func(_ http.ResponseWriter, req *http.Request) {
				if tt.late {
					<-req.Context().Done()
				}
				msgs, err := messagesOf(req.Body)
				if err != nil && !strings.Contains(err.Error(), "CANCEL") {
					t.Errorf("the messages of the client ended with %v", err)
				}
				got <- msgs
				<-req.Context().Done() // no answer comes before the call is over
			})
			r := newRig(t, s.Addr(), nil)
			enough := errors.New("enough")
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			last := strings.Repeat("z", tt.size)
			up := &uplink{run: func(s Sender) {
				if err := errors.Join(s.Send([]byte("first")), s.Last([]byte(last))); err != nil {
					t.Errorf("Last() = %v", err)
				}
				cancel(enough)
			}}
			resp, err := r.stream(ctx, &Call{}, up)
			if err == nil {
				_ = resp.Body.Close()
			}
			if !errors.Is(err, enough) {
				t.Errorf("the call ended with %v, want the cause of its owner", err)
			}
			if msgs := <-got; !slices.Equal(msgs, []string{"first", last}) {
				t.Errorf("the server got %d messages, want both", len(msgs))
			}
			up.runs.Wait()
		})
	}
}

// TestLastAfterTheEnd checks that the last message of a call that is over fails.
func TestLastAfterTheEnd(t *testing.T) {
	s := server(t, mockgrpc.Config{Handler: func(*mockgrpc.Call) error { return nil }})
	r := newRig(t, s.Addr(), nil)
	var last Sender
	up := &uplink{run: func(s Sender) { last = s }}
	resp, err := r.stream(t.Context(), &Call{}, up)
	if err != nil {
		t.Fatal(err)
	}
	up.runs.Wait()
	_ = resp.Body.Close()
	if err := last.Last([]byte("m")); err == nil {
		t.Error("Last succeeded after the end of the call")
	}
}

// TestSendAfterTheEnd checks that a sender learns that the call is over, also in
// the middle of a message that the server does not take.
func TestSendAfterTheEnd(t *testing.T) {
	end := make(chan struct{})
	s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
		_ = c.SendHeader()
		<-end
		return mockgrpc.Status(code(codes.Canceled), "enough")
	}})
	r := newRig(t, s.Addr(), nil)
	done := make(chan error, 1)
	up := &uplink{run: func(s Sender) {
		for {
			if err := s.Send(make([]byte, 1<<20)); err != nil {
				done <- err
				return
			}
		}
	}}
	resp, err := r.stream(t.Context(), &Call{}, up)
	if err != nil {
		t.Fatal(err)
	}
	close(end)
	if _, err := messagesOf(resp.Body); err != nil || resp.Trailer.Get("Grpc-Status") != "1" {
		t.Errorf("the body ended with %v and trailer %v, want the server's status 1", err, resp.Trailer)
	}
	if err := <-done; err == nil {
		t.Error("Send succeeded after the end of the call")
	}
	_ = resp.Body.Close()
	up.runs.Wait()
}

// TestStreamClose checks that the server learns when the response is closed
// before its end, or the request's context ends.
func TestStreamClose(t *testing.T) {
	why := errors.New("the client left")
	for name, stop := range map[string]func(*http.Response, context.CancelCauseFunc) error{
		"closed": func(resp *http.Response, _ context.CancelCauseFunc) error {
			_ = resp.Body.Close()
			_, err := next(resp.Body)
			if !errors.Is(err, errClosed) {
				return errors.New("a closed body can be read")
			}
			return nil
		},
		"canceled": func(resp *http.Response, cancel context.CancelCauseFunc) error {
			cancel(why)
			_, err := next(resp.Body)
			_ = resp.Body.Close()
			if !errors.Is(err, why) {
				return errors.Join(errors.New("the body does not say why it ended"), err)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			left := make(chan struct{})
			s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
				_ = c.Send([]byte("1"))
				<-c.Context().Done()
				close(left)
				return nil
			}})
			r := newRig(t, s.Addr(), nil)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			resp, err := r.stream(ctx, &Call{}, &uplink{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if m, err := next(resp.Body); err != nil || m != "1" {
				t.Fatalf("the first message is %q, %v", m, err)
			}
			if err := stop(resp, cancel); err != nil {
				t.Error(err)
			}
			<-left
		})
	}
}
