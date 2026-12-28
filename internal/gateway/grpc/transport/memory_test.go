// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/mem"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// errSpent is the error of a purse without room.
var errSpent = errors.New("the purse is spent")

// purse is a Memory of limit bytes.
type purse struct {
	limit int64
	// asked, when not nil, takes the size of each message that waits, which goes on once
	// given has a word for it: whether it gets its memory.
	asked chan int64
	given chan bool

	mu         sync.Mutex
	held, most int64
	// sizes are those of the messages that were about to arrive.
	sizes []int64
}

func (p *purse) take(size, n int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held+n > p.limit {
		return errSpent
	}
	p.held += n
	p.most = max(p.most, p.held)
	if size > 0 {
		p.sizes = append(p.sizes, size)
	}
	return nil
}

// Reserve implements Memory.
func (p *purse) Reserve(size, n int64) error {
	if size > 0 && p.asked != nil {
		return errSpent
	}
	return p.take(size, n)
}

// Await implements Memory.
func (p *purse) Await(ctx context.Context, size, n int64) error {
	if p.asked == nil {
		return p.take(size, n)
	}
	select {
	case p.asked <- size:
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	select {
	case ok := <-p.given:
		if !ok {
			return errSpent
		}
		return p.take(size, n)
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// Release implements Memory.
func (p *purse) Release(n int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held -= n; p.held < 0 {
		panic("the purse gets back more than it gave")
	}
}

// count returns what the purse gave and did not get back, and the most of that.
func (p *purse) count() (held, most int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held, p.most
}

// metered counts the memory of a pool that is in use.
type metered struct {
	mem.BufferPool
	// seen gets the count whenever it grows.
	seen func(used int64)

	mu   sync.Mutex
	used int64
}

func (m *metered) Get(n int) *[]byte {
	b := m.BufferPool.Get(n)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used += int64(cap(*b))
	m.seen(m.used)
	return b
}

func (m *metered) Put(b *[]byte) {
	m.mu.Lock()
	m.used -= int64(cap(*b))
	m.mu.Unlock()
	m.BufferPool.Put(b)
}

func (m *metered) inUse() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.used
}

// noise returns n bytes that no compression makes shorter.
func noise(n int) string {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(b)
	return string(b)
}

// TestMessagesAreReservedFirst: what the transport holds of the messages of a server is
// reserved, but for what fits into the window of a stream, and nothing is once the body
// of the response is read or closed.
func TestMessagesAreReservedFirst(t *testing.T) {
	// The window, and what a message leaves of its first and its last piece.
	const unasked = streamWindow + 2*piece
	for _, tc := range []struct {
		name string
		msg  string
		zip  bool
	}{
		{"a message within the window", noise(streamWindow - prefix), false},
		{"a message over it", noise(streamWindow + 1), false},
		{"a large message", noise(5 << 20), false},
		{"a message that grows", strings.Repeat("m", 5<<20), true},
		{"a message that does not", noise(3 << 20), true},
		{"a short message", "m", true},
	} {
		for _, shape := range []string{"unary", "streamed"} {
			for _, end := range []string{"read", "closed"} {
				t.Run(tc.name+"/"+shape+"/"+end, func(t *testing.T) {
					s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
						if tc.zip {
							if err := grpc.SetSendCompressor(c.Context(), "gzip"); err != nil {
								return err
							}
						}
						return c.Send([]byte(tc.msg))
					}})
					p := &purse{limit: 1 << 30}
					r := newRig(t, s.Addr(), nil)
					m := &metered{BufferPool: r.buffers, seen: func(used int64) {
						if held, _ := p.count(); used > held+unasked {
							t.Errorf("%d bytes are in use and %d reserved", used, held)
						}
					}}
					r.buffers = m
					call := &Call{Memory: p}
					var resp *http.Response
					var err error
					if shape == "unary" {
						resp, err = r.RoundTrip(r.request(t.Context(), call, nil, http.NoBody, 0))
					} else {
						resp, err = r.stream(t.Context(), call, sending())
					}
					if err != nil {
						t.Fatal(err)
					}
					if end == "read" {
						if shape == "unary" {
							b, err := io.ReadAll(resp.Body)
							if err != nil || string(b) != tc.msg {
								t.Errorf("the reply has %d bytes, %v; want %d", len(b), err, len(tc.msg))
							}
						} else if got, zip, err := nextRaw(resp.Body); err != nil || zip != tc.zip || !zip && got != tc.msg {
							t.Errorf("the message has %d bytes, compressed %t, %v; want %d", len(got), zip, err, len(tc.msg))
						}
						if held, _ := p.count(); held != 0 {
							t.Errorf("after the message was read %d bytes are reserved, want none", held)
						}
					}
					_ = resp.Body.Close()
					if held, _ := p.count(); held != 0 {
						t.Errorf("at the end %d bytes are reserved, want none", held)
					}
					if end == "read" || shape == "unary" {
						// grpc-go leaves what nobody read of a stream to the collector.
						eventually(t, "the memory to go back", func() bool { return m.inUse() == 0 })
					}
				})
			}
		}
	}
}

// TestLargeMessageWaits: a server gets no leave to send a message that is larger than
// the window of its stream until the call has the memory for it. Other calls on the
// connection go on meanwhile.
func TestLargeMessageWaits(t *testing.T) {
	const size = 200_000
	msg := noise(size)
	for _, shape := range []string{"unary", "streamed"} {
		t.Run(shape, func(t *testing.T) {
			pings, grants := make(chan struct{}), make(chan uint32, 8)
			addr := listen(t, func(p *peer) {
				var large uint32
				for {
					f, ok := p.any()
					switch {
					case !ok:
						return
					case f.kind == frameHeaders && large == 0:
						large = f.stream
						p.send(headers(large), data(large, mockgrpc.Frame([]byte(msg))[:prefix+3]))
						go func() {
							<-pings
							p.send(ping())
						}()
					case f.kind == frameHeaders:
						p.answer(f.stream, mockgrpc.Frame([]byte("small")))
					case f.kind == framePing:
						// Whatever the client sent before is in by now.
						pings <- struct{}{}
					case f.kind == frameWindow && f.stream == large && large > 0:
						grants <- binary.BigEndian.Uint32(f.payload)
						for part := range slices.Chunk(mockgrpc.Frame([]byte(msg))[prefix+3:], piece) {
							p.send(data(large, part))
						}
						p.send(trailer(large, "0"))
					}
				}
			}, nil)
			r := newRig(t, addr, nil)
			p := &purse{limit: 1 << 30, asked: make(chan int64), given: make(chan bool)}
			got := make(chan string, 1)
			go func() {
				defer close(got)
				if shape == "unary" {
					_, body, err := r.unary(t.Context(), &Call{Memory: p}, nil, "")
					if err != nil {
						t.Error(err)
					}
					got <- body
					return
				}
				resp, err := r.stream(t.Context(), &Call{Memory: p}, sending())
				if err != nil {
					t.Error(err)
					return
				}
				m, err := next(resp.Body)
				if err != nil {
					t.Error(err)
				}
				_ = resp.Body.Close()
				got <- m
			}()
			if n := <-p.asked; n != size {
				t.Errorf("a message of %d bytes waits, want %d", n, size)
			}
			if _, body, err := r.unary(t.Context(), &Call{Memory: &purse{}}, nil, ""); body != "small" || err != nil {
				t.Errorf("another call gave %q, %v", body, err)
			}
			pings <- struct{}{}
			<-pings
			select {
			case n := <-grants:
				t.Errorf("the server may send %d bytes before there is memory for them", n)
			default:
			}
			p.given <- true
			if n := <-grants; n != size {
				t.Errorf("the server may send %d bytes then, want %d", n, size)
			}
			if m := <-got; m != msg {
				t.Errorf("the message has %d bytes, want %d", len(m), size)
			}
			if held, most := p.count(); held != 0 || most < size {
				t.Errorf("%d bytes are reserved at the end and were %d at most, want none and at least %d", held, most, size)
			}
		})
	}
}

// TestNoMemory: a message for which there is no memory ends the body of the response
// with the error of the Memory, and the server learns that the call is over. The
// response headers are the server's, who did answer.
func TestNoMemory(t *testing.T) {
	large := noise(1 << 20)
	for _, tc := range []struct {
		name  string
		msg   string
		zip   bool
		unary bool
		limit int64
	}{
		{"a large reply", large, false, true, taken(1<<20) - 1},
		{"a compressed reply without a reader", large, true, true, taken(1<<20+1<<10) + inflating - 1},
		{"a compressed reply that grows", strings.Repeat("m", 1<<20), true, true, inflating + 1<<20 - 1},
		{"a large message of a stream", large, false, false, taken(1<<20) - 1},
		{"a compressed message of a stream", large, true, false, 1 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			over := make(chan struct{})
			s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
				defer close(over)
				if tc.zip {
					if err := grpc.SetSendCompressor(c.Context(), "gzip"); err != nil {
						return err
					}
				}
				if err := c.SetHeader(map[string][]string{"x-head": {"h"}}); err != nil {
					return err
				}
				if err := c.Send([]byte(tc.msg)); err != nil {
					return err
				}
				if !tc.unary {
					<-c.Context().Done()
				}
				return nil
			}})
			r := newRig(t, s.Addr(), nil)
			p := &purse{limit: tc.limit}
			call := &Call{Memory: p}
			var resp *http.Response
			var err error
			if tc.unary {
				resp, err = r.RoundTrip(r.request(t.Context(), call, nil, http.NoBody, 0))
			} else {
				resp, err = r.stream(t.Context(), call, sending())
			}
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Head") != "h" || resp.ContentLength != -1 {
				t.Errorf("the response is %d with length %d and header %v", resp.StatusCode, resp.ContentLength, resp.Header)
			}
			if b, err := io.ReadAll(resp.Body); len(b) > 0 || !errors.Is(err, errSpent) {
				t.Errorf("the body has %d bytes and ends with %v, want none, %v", len(b), err, errSpent)
			}
			if held, _ := p.count(); held != 0 {
				t.Errorf("%d bytes are reserved, want none", held)
			}
			_ = resp.Body.Close()
			<-over
		})
	}
}

// TestWaitEnds: a message that waits for its memory lets go of the call when that is
// canceled and when its server ends it.
func TestWaitEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		ends func(cancel context.CancelFunc, p *peer, stream uint32)
	}{
		{"the call is canceled", func(cancel context.CancelFunc, _ *peer, _ uint32) { cancel() }},
		{"the server refuses it", func(_ context.CancelFunc, p *peer, stream uint32) { p.send(refuse(stream)) }},
		{"the connection ends", func(_ context.CancelFunc, p *peer, _ uint32) { _ = p.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type open struct {
				p      *peer
				stream uint32
			}
			opened := make(chan open, 1)
			addr := listen(t, func(p *peer) {
				stream, ok := p.call()
				if !ok {
					return
				}
				p.send(headers(stream), data(stream, binary.BigEndian.AppendUint32([]byte{0}, 1<<20)))
				opened <- open{p, stream}
				for ok {
					_, ok = p.any()
				}
			}, nil)
			r := newRig(t, addr, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := &purse{limit: 1 << 30, asked: make(chan int64), given: make(chan bool)}
			resp, err := r.stream(ctx, &Call{Memory: p}, sending())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			ended := make(chan error, 1)
			go func() {
				_, err := next(resp.Body)
				ended <- err
			}()
			<-p.asked
			o := <-opened
			tc.ends(cancel, o.p, o.stream)
			if err := <-ended; err == nil || errors.Is(err, errSpent) {
				t.Errorf("the body ends with %v", err)
			}
			_ = resp.Body.Close()
			if held, _ := p.count(); held != 0 {
				t.Errorf("%d bytes are reserved, want none", held)
			}
		})
	}
}

// TestCallsShareAConnection: of many calls on one connection each reserves for its own
// messages.
func TestCallsShareAConnection(t *testing.T) {
	s := server(t, mockgrpc.Config{Handler: mockgrpc.Unary(func(_ *mockgrpc.Call, m []byte) ([]byte, error) {
		n := binary.BigEndian.Uint32(m)
		return make([]byte, n), nil
	})})
	r := newRig(t, s.Addr(), nil)
	if _, _, err := r.unary(t.Context(), &Call{}, nil, "\x00\x00\x00\x00"); err != nil {
		t.Fatal(err)
	}
	var calls sync.WaitGroup
	for i := range 60 {
		calls.Go(func() {
			for round := range 5 {
				size := int64(streamWindow + 1 + 1000*i + round)
				if i%3 == 0 {
					size = int64(i)
				}
				p := &purse{limit: 1 << 30}
				_, body, err := r.unary(t.Context(), &Call{Memory: p}, nil, string(binary.BigEndian.AppendUint32(nil, uint32(size)))) //nolint:gosec // G115: the sizes are small.
				if err != nil || int64(len(body)) != size {
					t.Errorf("a call for %d bytes got %d, %v", size, len(body), err)
				}
				var want []int64
				if size > streamWindow {
					want = []int64{size}
				}
				if held, _ := p.count(); held != 0 || !slices.Equal(p.sizes, want) {
					t.Errorf("a call for %d bytes reserved for messages of %v and has %d bytes left, want %v", size, p.sizes, held, want)
				}
			}
		})
	}
	calls.Wait()
	if n := r.dials.Load(); n != 1 {
		t.Errorf("the calls took %d connections, want one", n)
	}
}

// TestBuffers: a frame that is not full takes no more than twice its length, and a full
// one no more than that.
func TestBuffers(t *testing.T) {
	p := buffers()
	for _, n := range []int{1<<10 + 1, 2 << 10, 5000, 8 << 10, 8<<10 + 1, piece - 1, piece} {
		if b := p.Get(n); len(*b) != n || cap(*b) >= 2*n && cap(*b) > 2<<10 || cap(*b) > piece {
			t.Errorf("a frame of %d bytes takes %d", n, cap(*b))
		}
	}
	for _, size := range []int64{streamWindow + 1, piece*8 - prefix, piece*8 - prefix + 1, 1 << 20} {
		frames := int64(0)
		for range slices.Chunk(make([]byte, size+prefix), piece) {
			frames++
		}
		if got := taken(size); got != frames*piece {
			t.Errorf("taken(%d) = %d, want %d frames of %d", size, got, frames, piece)
		}
	}
}

// socket keeps what is written to it.
type socket struct {
	net.Conn
	b []byte
}

func (s *socket) Write(b []byte) (int, error) {
	s.b = append(s.b, b...)
	return len(b), nil
}

// TestHeldFrames: of what grpc-go writes, only the frames wait that open a window for a
// message without its memory, however the writes cut the frames, and they go out between
// two frames.
func TestHeldFrames(t *testing.T) {
	windows := func(stream, size uint32) []byte { return appendWindowUpdate(nil, stream, size) }
	of := func(kind byte, stream uint32, payload []byte) []byte {
		b := encode(kind, payload)
		binary.BigEndian.PutUint32(b[5:], stream)
		return b
	}
	long := of(0, 3, []byte(noise(100)))
	parts := [][]byte{
		[]byte(preface),
		encode(typeSettings, setting(4, streamWindow)),
		windows(0, 1<<20),
		of(1, 1, []byte("headers")),
		windows(1, streamWindow+1), // held back
		long,
		windows(3, streamWindow),
		windows(3, streamWindow+2), // there is memory for it
		windows(5, 1<<20),          // nobody's
		of(0, 1, nil),
		windows(1, 1000),
		of(3, 1, []byte("rst!")),
	}
	all := slices.Concat(parts...)
	want := slices.Concat(slices.Concat(parts[:4]...), slices.Concat(parts[5:]...))
	for size := 1; size <= len(all); size++ {
		s := new(socket)
		c := newConn(s, func() {}, func() {})
		poor := &purse{limit: 1 << 30, asked: make(chan int64), given: make(chan bool)}
		rich := &purse{limit: 1 << 30}
		for _, m := range []*purse{poor, rich} {
			of := &call{Context: t.Context(), m: &member{c: c}, memory: m, cancel: func(error) {}}
			of.room.reading = true
			c.join(of)
		}
		for part := range slices.Chunk(all, size) {
			if n, err := c.Write(part); n != len(part) || err != nil {
				t.Fatalf("Write() = %d, %v", n, err)
			}
		}
		if string(s.b) != string(want) {
			t.Fatalf("in parts of %d bytes %d of %d went out:\n%x\nwant\n%x", size, len(s.b), len(all), s.b, want)
		}
		// In the middle of a frame the one that waited lets that end first.
		s.b = nil
		if _, err := c.Write(long[:50]); err != nil {
			t.Fatal(err)
		}
		if n := <-poor.asked; n != streamWindow+1 {
			t.Fatalf("a message of %d bytes waits, want %d", n, streamWindow+1)
		}
		poor.given <- true
		c.waits.Wait()
		if len(s.b) != 50 {
			t.Fatalf("%d bytes went out into the middle of a frame", len(s.b)-50)
		}
		if _, err := c.Write(long[50:]); err != nil {
			t.Fatal(err)
		}
		if got := slices.Concat(long, parts[4]); string(s.b) != string(got) {
			t.Fatalf("the frame that waited went out as %x, want it behind the other", s.b[min(len(s.b), len(long)):])
		}
	}
}
