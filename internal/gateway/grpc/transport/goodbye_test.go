// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// Tests for the time that a server has for the last message of a call that its owner
// ends behind it (docs/architecture/07-multi-protocol.md "The leg to a grpc Upstream").

// Causes that end the calls of these tests: the word of their owner, the end of the time
// for the last message, and a client that is gone.
var (
	errEnough = errors.New("enough")
	errLate   = errors.New("late")
	errGone   = errors.New("gone")
)

// parting is a streamed call whose owner ends it as soon as its last message is out.
type parting struct {
	spec *Call
	// left is closed once the owner is done with the call. By then bye and err are what
	// Last returned, end is why the call ended, and lates how often Last called late.
	left  chan struct{}
	bye   *Goodbye
	err   error
	end   error
	lates atomic.Int32
}

// part makes a streamed call whose client sends msgs, the last of which ends it.
func (r *rig) part(ctx context.Context, t *testing.T, msgs ...string) *parting {
	return r.partAfter(ctx, t, nil, msgs...)
}

// partAfter is part with a last message that waits until ready is closed.
func (r *rig) partAfter(ctx context.Context, t *testing.T, ready <-chan struct{}, msgs ...string) *parting {
	p := &parting{spec: &Call{}, left: make(chan struct{})}
	ctx, cancel := context.WithCancelCause(ctx)
	last := len(msgs) - 1
	up := &uplink{run: func(s Sender) {
		for _, m := range msgs[:last] {
			if err := s.Send([]byte(m)); err != nil {
				t.Errorf("Send() = %v", err)
			}
		}
		if ready != nil {
			<-ready
		}
		p.bye, p.err = s.Last([]byte(msgs[last]), func() {
			p.lates.Add(1)
			cancel(errLate)
		})
		cancel(errEnough)
	}}
	go func() {
		defer close(p.left)
		defer cancel(nil)
		resp, err := r.stream(ctx, p.spec, up)
		if err == nil {
			_, err = messagesOf(resp.Body)
			_ = resp.Body.Close()
		}
		up.runs.Wait()
		p.end = err
	}()
	return p
}

// closed reports whether done is closed.
func closed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// over waits until the owner is done with the call, whose last message is out.
func (p *parting) over(t *testing.T) {
	t.Helper()
	eventually(t, "the call to end", func() bool { return closed(p.left) })
	if p.err != nil || p.bye == nil || p.spec.Goodbye() != p.bye || !errors.Is(p.end, errEnough) || p.lates.Load() != 0 {
		t.Fatalf("Last() = %v, %v with the goodbye %v of the call, which ended with %v; late was called %d times", p.bye, p.err, p.spec.Goodbye(), p.end, p.lates.Load())
	}
}

// failed waits until the owner is done with the call, which ended with cause before its
// last message was out.
func (p *parting) failed(t *testing.T, cause error, lates int32) {
	t.Helper()
	eventually(t, "the call to end", func() bool { return closed(p.left) })
	if p.err == nil || p.bye != nil || !errors.Is(p.end, cause) || p.lates.Load() != lates {
		t.Errorf("Last() = %v, %v and the call ended with %v, want an error and %v; late was called %d times, want %d", p.bye, p.err, p.end, cause, p.lates.Load(), lates)
	}
}

// parted waits until the goodbye of the server is over.
func (p *parting) parted(t *testing.T) {
	t.Helper()
	eventually(t, "the goodbye to end", func() bool { return closed(p.bye.Done()) })
}

// byHand starts a server whose connections the test serves itself, as they come.
func byHand(t *testing.T, settings []byte) (addr string, peers <-chan *peer) {
	t.Helper()
	came := make(chan *peer, 8)
	return listen(t, func(p *peer) {
		_ = p.SetReadDeadline(time.Now().Add(patience))
		came <- p
		<-t.Context().Done()
	}, func(int) []byte { return settings }), came
}

// arrival returns the next connection.
func arrival(t *testing.T, peers <-chan *peer) *peer {
	t.Helper()
	select {
	case p := <-peers:
		return p
	case <-time.After(patience):
		t.Fatal("no connection came")
		return nil
	}
}

// String says what a frame of the client is about.
func (f frame) String() string {
	switch {
	case f.kind == frameHeaders:
		return "headers"
	case f.kind == frameData && f.flags&flagEnd != 0 && len(f.payload) == 0:
		return "end"
	case f.kind == frameData:
		return fmt.Sprintf("message %q", f.payload[min(prefix, len(f.payload)):])
	case f.kind == frameRST && len(f.payload) == numberSize:
		return fmt.Sprintf("reset %d", binary.BigEndian.Uint32(f.payload))
	case f.kind == frameWindow:
		return "window"
	case f.kind == framePing:
		return "ping"
	default:
		return fmt.Sprintf("a frame of type %d", f.kind)
	}
}

// says fails the test unless the frames of the client on its first stream up to the next
// one of kind are want. The answer to a PING is on no stream, and counts too.
func (p *peer) says(t *testing.T, kind byte, want ...string) {
	t.Helper()
	var got []string
	for {
		f, ok := p.any()
		if !ok {
			t.Fatalf("the connection ended behind %q, want %q", got, want)
		}
		if f.stream == 1 || f.kind == framePing {
			got = append(got, f.String())
			if f.kind == kind {
				break
			}
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the client says %q, want %q", got, want)
	}
}

// silent fails the test if the client has said anything else there by now.
func (p *peer) silent(t *testing.T) {
	t.Helper()
	p.send(ping())
	p.says(t, framePing, "ping")
}

// TestLastMessageReadLate: a server on grpc-go, which drops what it has not read of a call
// that is reset, gets the last message of one that ended long ago for its client, and the
// end behind it. It hears of no reset meanwhile, and nothing of what it sends before that
// waits for a client that is gone.
func TestLastMessageReadLate(t *testing.T) {
	gone, ended := make(chan struct{}), make(chan error, 1)
	s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
		<-gone
		ended <- func() error {
			for range 64 {
				if err := c.Send(make([]byte, streamWindow)); err != nil {
					return fmt.Errorf("a message for the client: %w", err)
				}
			}
			for _, want := range []string{"first", "last"} {
				if m, err := c.Recv(); err != nil || string(m) != want {
					return fmt.Errorf("the server got %q, %w, want %q", m, err, want)
				}
			}
			if m, err := c.Recv(); !errors.Is(err, io.EOF) {
				return fmt.Errorf("behind the last message came %q, %w", m, err)
			}
			return c.Context().Err()
		}()
		return nil
	}})
	p := newRig(t, s.Addr(), nil).part(t.Context(), t, "first", "last")
	p.over(t)
	if closed(p.bye.Done()) {
		t.Error("the goodbye is over before the server has read anything")
	}
	close(gone)
	if err := <-ended; err != nil {
		t.Error(err)
	}
	p.parted(t)
}

// TestGoodbyeTime: the server of a call gets the last message, the end of the messages and
// room for whatever it sends, and the reset only once its time is up. The connection serves
// other calls all the same.
func TestGoodbyeTime(t *testing.T) {
	addr, peers := byHand(t, nil)
	r := newRig(t, addr, nil)
	call := r.part(t.Context(), t, "last")
	p := arrival(t, peers)
	p.says(t, frameWindow, "headers", `message "last"`, "end", "window")
	call.over(t)
	p.send(headers(1), data(1, mockgrpc.Frame([]byte("nobody reads this"))))
	r.clk.Advance(GoodbyeTimeout - 1)
	p.silent(t)
	if closed(call.bye.Done()) {
		t.Error("the goodbye is over before its time")
	}

	other := r.calls(t, 1)
	s, _ := p.call()
	p.answer(s, mockgrpc.Frame(nil))
	other()

	r.clk.Advance(1)
	p.says(t, frameRST, "reset 8")
	call.parted(t)
	p.silent(t)
	if n := r.dials.Load(); n != 1 {
		t.Errorf("the pool opened %d connections, want 1", n)
	}
}

// TestGoodbyeKeepsThePlace: a call keeps its place on the connection until the goodbye of
// its server is over, since that counts it as long. The next call on the connection comes
// behind the reset.
func TestGoodbyeKeepsThePlace(t *testing.T) {
	addr, peers := byHand(t, maxStreams(1))
	r := newRig(t, addr, nil)
	call := r.part(t.Context(), t, "last")
	first := arrival(t, peers)
	first.says(t, frameWindow, "headers", `message "last"`, "end", "window")
	call.over(t)

	other := r.calls(t, 1)
	second := arrival(t, peers)
	s, _ := second.call()
	second.answer(s, mockgrpc.Frame(nil))
	other()

	r.clk.Advance(GoodbyeTimeout)
	call.parted(t)
	other = r.calls(t, 1)
	first.says(t, frameRST, "reset 8")
	if s, _ = first.call(); s != 3 {
		t.Fatalf("the next call has the stream %d, want 3", s)
	}
	first.answer(s, mockgrpc.Frame(nil))
	other()
}

// TestServerEndsItsGoodbye: the goodbye is over as soon as the server ends the call, in
// whatever way, or is lost, and no reset follows.
func TestServerEndsItsGoodbye(t *testing.T) {
	for name, end := range map[string]func(p *peer){
		"a status":            func(p *peer) { p.send(headers(1), trailer(1, "0")) },
		"a status alone":      func(p *peer) { p.send(trailer(1, "5")) },
		"the end of its data": func(p *peer) { p.send(headers(1), frame{kind: frameData, flags: flagEnd, stream: 1}) },
		"a reset":             func(p *peer) { p.send(refuse(1)) },
		"a lost connection":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			addr, peers := byHand(t, nil)
			r := newRig(t, addr, nil)
			call := r.part(t.Context(), t, "last")
			p := arrival(t, peers)
			p.says(t, frameWindow, "headers", `message "last"`, "end", "window")
			call.over(t)
			if closed(call.bye.Done()) {
				t.Fatal("the goodbye is over before the server ended the call")
			}
			if end == nil {
				_ = p.Close()
				call.parted(t)
				return
			}
			end(p)
			call.parted(t)
			r.clk.Advance(GoodbyeTimeout)
			p.silent(t)
		})
	}
}

// TestGoodbyeCut: a goodbye that is cut short ends with the reset at once, and once. What
// waits for its end runs before anybody hears of that, or at once when it is over.
func TestGoodbyeCut(t *testing.T) {
	addr, peers := byHand(t, nil)
	r := newRig(t, addr, nil)
	call := r.part(t.Context(), t, "last")
	p := arrival(t, peers)
	p.says(t, frameWindow, "headers", `message "last"`, "end", "window")
	call.over(t)
	ran := 0
	call.bye.After(func() {
		if ran++; closed(call.bye.Done()) {
			t.Error("the goodbye was over before what waits for that")
		}
	})
	if ran != 0 {
		t.Error("After ran its function before the end")
	}
	call.bye.Cut()
	if ran != 1 || !closed(call.bye.Done()) {
		t.Errorf("after Cut the function ran %d times, and over is %t", ran, closed(call.bye.Done()))
	}
	p.says(t, frameRST, "reset 8")
	call.bye.Cut()
	r.clk.Advance(GoodbyeTimeout)
	p.silent(t)
	call.bye.After(func() { ran++ })
	if ran != 2 {
		t.Errorf("the functions ran %d times, want once each", ran)
	}
}

// TestGoodbyeBehindGoAway: a server that is about to close the connection still has its
// goodbye. grpc-go is done with such a connection when it has no call on it, but it closes
// only behind the goodbye.
func TestGoodbyeBehindGoAway(t *testing.T) {
	for name, tt := range map[string]struct {
		// early has the server announce that before the call ends, and ends has it end the
		// call itself.
		early, ends bool
	}{
		"announced before, and its time runs out":    {early: true},
		"announced before, and it ends the call":     {early: true, ends: true},
		"announced meanwhile, and its time runs out": {},
		"announced meanwhile, and it ends the call":  {ends: true},
	} {
		t.Run(name, func(t *testing.T) {
			addr, peers := byHand(t, nil)
			r := newRig(t, addr, nil)
			ready := make(chan struct{})
			call := r.partAfter(t.Context(), t, ready, "last")
			p := arrival(t, peers)
			p.says(t, frameHeaders, "headers")
			r.mu.Lock()
			c := r.members[0].c
			r.mu.Unlock()
			if tt.early {
				p.send(goAway(1))
				eventually(t, "the connection to leave the pool", func() bool {
					r.mu.Lock()
					defer r.mu.Unlock()
					return len(r.members) == 0
				})
			}
			close(ready)
			p.says(t, frameWindow, `message "last"`, "end", "window")
			call.over(t)
			if !tt.early {
				p.send(goAway(1))
			}
			eventually(t, "grpc-go to close the connection", func() bool { return closed(c.closed) })
			if closed(call.bye.Done()) {
				t.Error("the goodbye ends with what grpc-go has of the connection")
			}
			if tt.ends {
				p.send(trailer(1, "0"))
			} else {
				r.clk.Advance(GoodbyeTimeout)
			}
			call.parted(t)
			var said []string
			for {
				f, ok := p.any()
				if !ok {
					break
				}
				if f.stream == 1 {
					said = append(said, f.String())
				}
			}
			if _, err := p.r.ReadByte(); errors.Is(err, os.ErrDeadlineExceeded) {
				t.Error("the connection stays open behind its last goodbye")
			}
			// The end of the connection says as much as the reset before it, which it may
			// overtake.
			if len(said) > 0 && (tt.ends || !slices.Equal(said, []string{"reset 8"})) {
				t.Errorf("behind the goodbye the client says %q", said)
			}
		})
	}
}

// TestLastFindsNoRoom: the last message waits for the window of its stream no longer than
// the server has for its goodbye. Then the call ends with the reset, and so it does at
// once when the client leaves meanwhile.
func TestLastFindsNoRoom(t *testing.T) {
	const noWindow = 0
	full := strings.Repeat("a", copied)
	for name, msgs := range map[string][]string{
		"it waits itself":        {"last"},
		"others wait before it":  {full, full, full, full, "last"},
		"a large one, by itself": {strings.Repeat("a", 1<<20)},
	} {
		for _, leaves := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, client leaves: %t", name, leaves), func(t *testing.T) {
				addr, peers := byHand(t, setting(4, noWindow))
				r := newRig(t, addr, nil)
				ctx, leave := context.WithCancelCause(t.Context())
				defer leave(nil)
				at := r.clk.Now().Add(GoodbyeTimeout)
				call := r.part(ctx, t, msgs...)
				p := arrival(t, peers)
				p.says(t, frameHeaders, "headers")
				if err := r.clk.BlockUntilDue(t.Context(), at); err != nil {
					t.Fatal(err)
				}
				if closed(call.left) {
					t.Fatal("Last did not wait for the server")
				}
				if leaves {
					leave(errGone)
					call.failed(t, errGone, 0)
				} else {
					r.clk.Advance(GoodbyeTimeout)
					call.failed(t, errLate, 1)
				}
				p.says(t, frameRST, "reset 8")
				if bye := call.spec.Goodbye(); bye == nil || !closed(bye.Done()) {
					t.Error("the goodbye goes on without the message")
				}
				r.clk.Advance(GoodbyeTimeout)
				p.silent(t)
			})
		}
	}
}

// framed returns a frame on a stream.
func framed(kind, flags byte, stream uint32, payload []byte) []byte {
	b := encode(kind, payload)
	b[4] = flags
	binary.BigEndian.PutUint32(b[5:], stream)
	return b
}

// TestHeldReset: however the writes of grpc-go cut its frames, the reset of a call stays
// back while the server has its goodbye, and others do not. In its place goes what grpc-go
// dropped of the call and the room for the server. The reset at the end of the goodbye
// comes between two frames.
func TestHeldReset(t *testing.T) {
	const wide = 1 << 20
	message, end, reset := framed(typeData, 0, 1, []byte("last")), newEnd(1), newReset(1)
	other, next, room := newReset(3), framed(typeHeaders, 4, 5, []byte("headers")), newWindowUpdate(1, wide)
	for name, tt := range map[string]struct {
		in, want [][]byte
		wide     uint32
		// early has the reset come before the message is known to be out.
		early bool
	}{
		"behind the end":           {in: [][]byte{message, end, reset, next}, want: [][]byte{message, end, room, next}, wide: wide},
		"in the place of the end":  {in: [][]byte{message, reset, other, next}, want: [][]byte{message, end, room, other, next}, wide: wide},
		"without room to give":     {in: [][]byte{message, end, reset, next}, want: [][]byte{message, end, next}},
		"of a message that is not": {in: [][]byte{message, reset, next}, want: [][]byte{message, reset, next}, wide: wide, early: true},
	} {
		t.Run(name, func(t *testing.T) {
			in, want := slices.Concat(tt.in...), slices.Concat(tt.want...)
			for size := 1; size <= len(in); size++ {
				s := new(socket)
				c := newConn(s, func() {}, func() {})
				if _, err := c.Write([]byte(preface)); err != nil {
					t.Fatal(err)
				}
				s.b = nil
				bye := c.part(1, tt.wide, clocktest.New(time.Unix(0, 0)), func() {})
				if !tt.early && !bye.hold() {
					t.Fatal("there is no reset to hold back")
				}
				for part := range slices.Chunk(in, size) {
					if n, err := c.Write(part); n != len(part) || err != nil {
						t.Fatalf("Write() = %d, %v", n, err)
					}
				}
				if string(s.b) != string(want) {
					t.Fatalf("in parts of %d bytes went out\n%x\nwant\n%x", size, s.b, want)
				}
				if tt.early && bye.hold() {
					t.Error("the reset is held back that went out already")
				}
				// In the middle of a frame the reset lets that end first.
				s.b = nil
				if _, err := c.Write(next[:10]); err != nil {
					t.Fatal(err)
				}
				bye.Cut()
				c.waits.Wait()
				if string(s.b) != string(next[:10]) {
					t.Fatalf("%x went out into the middle of a frame", s.b[10:])
				}
				if _, err := c.Write(next[10:]); err != nil {
					t.Fatal(err)
				}
				behind := reset
				if tt.early {
					behind = nil
				}
				if got := slices.Concat(next, behind); string(s.b) != string(got) {
					t.Fatalf("at the end went out\n%x\nwant\n%x", s.b, got)
				}
			}
		})
	}
}

// TestResetGoesFirst: the frames of the connection itself go out before the next one of
// grpc-go, such as the reset of a call before the one that has its place.
func TestResetGoesFirst(t *testing.T) {
	s := new(socket)
	c := newConn(s, func() {}, func() {})
	if _, err := c.Write([]byte(preface)); err != nil {
		t.Fatal(err)
	}
	s.b = nil
	c.mu.Lock()
	c.queue(newReset(1))
	c.mu.Unlock()
	next := slices.Concat(framed(typeHeaders, 4, 3, []byte("headers")), newEnd(3))
	if _, err := c.Write(next); err != nil {
		t.Fatal(err)
	}
	if want := slices.Concat(newReset(1), next); string(s.b) != string(want) {
		t.Errorf("%x went out, want %x", s.b, want)
	}
}

// TestGoodbyeWindow: the window that a server gets for what nobody reads any more never
// passes the largest one with what grpc-go opened it by for the longest message, and holds
// a lot where the messages are not that long.
func TestGoodbyeWindow(t *testing.T) {
	for _, limit := range []int64{0, maxMessage, 1 << 30, math.MaxInt32 - streamWindow, math.MaxInt32, math.MaxInt64} {
		c := &call{Context: t.Context(), m: &member{c: newConn(new(socket), func() {}, func() {})}, clk: clocktest.New(time.Unix(0, 0)), spec: &Call{}, number: 1}
		c.in.limit = limit
		wide := int64(c.part(func() {}).wide)
		if opened := streamWindow + prefix + min(limit, math.MaxInt32); wide > 0 && opened+wide > math.MaxInt32 {
			t.Errorf("with messages of %d bytes the window grows by %d behind %d", limit, wide, opened)
		}
		if limit <= 1<<30 && wide < 1<<29 {
			t.Errorf("with messages of %d bytes the window grows by %d", limit, wide)
		}
	}
}

// TestNoGoodbyeWithoutAConnection: nobody has a goodbye on a connection that is lost, and
// one that it had is over with it.
func TestNoGoodbyeWithoutAConnection(t *testing.T) {
	c := newConn(new(lostSocket), func() {}, func() {})
	clk := clocktest.New(time.Unix(0, 0))
	bye := c.part(1, 1, clk, func() {})
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the connection is not lost")
	}
	if !closed(bye.Done()) || clk.Pending() != 0 {
		t.Error("the goodbye goes on without its connection")
	}
	if c.part(3, 1, clk, func() {}) != nil {
		t.Error("a goodbye begins on a connection that is lost")
	}
}

// lostSocket is a connection from which nothing comes any more.
type lostSocket struct{ socket }

func (*lostSocket) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// TestFramesEnd checks which frames of a server end a stream, however its bytes are cut
// into reads.
func TestFramesEnd(t *testing.T) {
	in := slices.Concat(
		framed(typeHeaders, flagEndHeaders, 1, []byte("headers")),
		framed(typeData, 0, 1, framed(typeReset, 0, 9, nil)),
		framed(typeSettings, flagAck, 0, nil),
		framed(framePing, flagAck, 0, make([]byte, 8)),
		framed(typeData, flagEndStream, 3, []byte("last")),
		framed(typeHeaders, flagEndHeaders|flagEndStream, 5, []byte("trailers")),
		framed(typeReset, 0, 1<<31|7, make([]byte, numberSize)),
		newWindowUpdate(11, 1),
	)
	for size := 1; size <= len(in); size++ {
		var got []uint32
		f := frames{ended: func(stream uint32) { got = append(got, stream) }}
		for part := range slices.Chunk(in, size) {
			f.scan(part)
		}
		if want := []uint32{3, 5, 7}; !slices.Equal(got, want) {
			t.Errorf("in parts of %d bytes the streams %v end, want %v", size, got, want)
		}
	}
}
