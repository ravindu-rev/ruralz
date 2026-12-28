// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"compress/flate"
	"io"
	"math/rand/v2"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// ways returns the two directions of the session, by the peer that sends.
func (r *rig) ways() map[string][2]peer {
	return map[string][2]peer{"to the Upstream": {r.client, r.upstream}, "to the client": {r.upstream, r.client}}
}

// TestRelayCopies checks messages of every size that no Policy sees, in both
// directions: they arrive as they were, in frames of 32 KiB at most and no more
// of them than that takes.
func TestRelayCopies(t *testing.T) {
	r := newRig(t)
	for way, p := range r.ways() {
		for i, n := range []int{0, 1, 125, 126, 4095, 4096, 4097, pieceSize - 1, pieceSize, pieceSize + 1, 2 * pieceSize, 2*pieceSize + 1, 200_000} {
			first, want := byte(fin|binry), noise(n%251, n)
			if i%2 == 0 {
				first, want = fin|text, []byte(strings.Repeat("é", n/2)+strings.Repeat("a", n%2))
			}
			p[0].Feed(wspeer.Encode(first, want, p[0].Client()))
			op, got, sizes := p[1].Message()
			if op != first&0x0f || !bytes.Equal(got, want) {
				t.Errorf("%d bytes %s arrive as %d with opcode %#x", n, way, len(got), op)
			}
			if len(sizes) != max(1, (n+pieceSize-1)/pieceSize) || slices.Max(sizes) > pieceSize {
				t.Errorf("%d bytes %s arrive in frames of %v", n, way, sizes)
			}
		}
	}
}

// TestRelayPassesFragmentsOn checks a message whose sender takes its time between
// two fragments: each arrives before the next is sent, whatever its size.
func TestRelayPassesFragmentsOn(t *testing.T) {
	r := newRig(t)
	for way, p := range r.ways() {
		first := byte(binry)
		for i, n := range []int{1, 5000, 0, pieceSize, 100_000, pieceSize + 1, 3} {
			want := noise(i, n)
			p[0].Feed(wspeer.Encode(first, want, p[0].Client()))
			var got []byte
			for len(got) < n {
				f := p[1].Next()
				if f.First != first {
					t.Fatalf("fragment %d %s begins with %#x, want %#x", i, way, f.First, first)
				}
				first = cont
				got = append(got, f.Payload...)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("fragment %d %s arrives as %d other bytes", i, way, len(got))
			}
		}
		p[0].Send(fin|cont, "")
		if f := p[1].Next(); f.First != fin|cont || len(f.Payload) != 0 {
			t.Errorf("the end of the message %s arrives as %v", way, f)
		}
	}
}

// TestRelayPassesCompressedFragmentsOn checks a compressed message whose sender
// flushed "one, " and sent a byte of what follows, which decompresses to nothing
// without the last fragment: "one, " does not wait for that one, whether the byte
// is a fragment of its own or ends the first one, and comes with it or later.
func TestRelayPassesCompressedFragmentsOn(t *testing.T) {
	// What was flushed ends at a byte, where the rest begins.
	one, two := string(deflated(t, []byte("one, ")))+inflateTail[:tailSize], string(deflated(t, []byte("two")))
	for way, zips := range map[string]func(*rigOptions){
		"to the Upstream": func(o *rigOptions) { o.Compression = true },
		"to the client":   func(o *rigOptions) { o.window = 15 },
	} {
		p := newRig(t, zips).ways()[way]
		for _, parts := range [][]part{
			{{text | rsv1, one, 0}, {cont, two[:1], 0}},
			{{text | rsv1, one + two[:1], 0}},
		} {
			b := wireBytes(p[0].Client(), parts...)
			for _, sent := range [][][]byte{{b}, {b[:len(b)-1], b[len(b)-1:]}} {
				for _, came := range sent {
					p[0].Feed(came)
				}
				p[1].Want(text, "one, ")
				p[0].Send(fin|cont, two[1:])
				p[1].Want(fin|cont, "two")
			}
		}
	}
}

// TestRelayPassesFragmentsOnBeforeAPong checks a ping between two fragments that
// come together, whose sender takes no pong for now: the first of them goes on all
// the same.
func TestRelayPassesFragmentsOnBeforeAPong(t *testing.T) {
	for _, p := range newRig(t).ways() {
		p[0].Feed(wireBytes(p[0].Client(), part{text, "one, ", 0}, part{fin | ping, "", 0}, part{fin | cont, "two", 0}))
		p[1].Want(text, "one, ")
		p[0].Want(fin|pong, "")
		p[1].Want(fin|cont, "two")
	}
}

// TestRelayJoinsFragments checks a message in many small fragments that come
// together: they go on together too, in no more frames than it took reads to get
// them and there are pings between them.
func TestRelayJoinsFragments(t *testing.T) {
	r := newRig(t)
	for way, p := range r.ways() {
		for _, n := range []int{2, 100, 5000} {
			first := byte(text)
			var b, want []byte
			pings := 0
			for i := range n {
				c := 'a' + byte(i%26)
				b, want = append(b, p[0].Encode(first, string(c))...), append(want, c)
				first = cont
				if i%1000 == 1 {
					b = append(append(b, p[0].Encode(cont, "")...), p[0].Encode(fin|ping, "")...)
					pings++
				}
			}
			b = append(b, p[0].Encode(fin|cont, "")...)
			p[0].Feed(b)
			// Each pong waits for its reader, and the message behind it does too.
			pongs := make(chan error, 1)
			go func() {
				var err error
				for i := 0; i < pings && err == nil; i++ {
					_, err = p[0].Read()
				}
				pongs <- err
			}()
			op, got, sizes := p[1].Message()
			if err := await(t, pongs, "pongs"); err != nil {
				t.Errorf("the pongs between %d fragments %s: %v", n, way, err)
			}
			if op != text || !bytes.Equal(got, want) {
				t.Errorf("%d fragments %s arrive as %d bytes with opcode %#x", n, way, len(got), op)
			}
			if most := len(b)/readBuffer + 1 + pings; len(sizes) > most {
				t.Errorf("%d fragments %s in %d bytes arrive in %d frames, want %d at most", n, way, len(b), len(sizes), most)
			}
		}
	}
}

// script is a connection whose peer sends parts, each once whoever reads the
// connection has all of those before and asks for more; waits runs right then.
// What is written to it is kept.
type script struct {
	net.Conn
	parts [][]byte
	waits func()
	// part is what is left of the part that is there, and read how much was read
	// in all.
	part []byte
	read int
	out  bytes.Buffer
}

// newScript returns a script that sends parts.
func newScript(parts ...[]byte) *script {
	near, _ := net.Pipe()
	return &script{Conn: near, parts: parts}
}

// Read implements net.Conn.
func (s *script) Read(p []byte) (int, error) {
	if len(s.part) == 0 {
		s.waits()
		if len(s.parts) == 0 {
			return 0, io.EOF
		}
		s.part, s.parts = s.parts[0], s.parts[1:]
	}
	n := copy(p, s.part)
	s.part = s.part[n:]
	s.read += n
	return n, nil
}

// Write implements net.Conn.
func (s *script) Write(p []byte) (int, error) { return s.out.Write(p) }

// mark says that who has the first at bytes of a stream can have the first due
// bytes of the messages in it.
type mark struct{ at, due int }

// chopped is what a peer sends of a few messages in many frames.
type chopped struct {
	// sent are the bytes of its frames, and want those of its messages, one
	// after the other.
	sent, want []byte
	messages   int64
	// fragments has a mark for the end of each of them in sent.
	fragments []mark
}

// chop makes messages of text and of bytes, with fragments that end at random
// and pings between some of them. A compressed message is due up to where its
// sender flushed.
func chop(t *testing.T, rnd *rand.Rand, client, zips bool) *chopped {
	t.Helper()
	c := &chopped{messages: 1 + rnd.Int64N(3)}
	for range c.messages {
		first := byte(text)
		if rnd.IntN(2) == 0 {
			first = binry
		}
		var payload bytes.Buffer
		zip, err := flate.NewWriter(&payload, flate.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		start, flushed := len(c.want), []mark{{0, len(c.want)}}
		for range rnd.IntN(5) {
			some := noise(rnd.IntN(256), []int{1, 3, 300, 5000, pieceSize}[rnd.IntN(5)])
			if first == text {
				some = []byte(strings.Repeat([]string{"a", "é", "世", "👋"}[rnd.IntN(4)], len(some)/4+1))
			}
			c.want = append(c.want, some...)
			if !zips {
				payload.Write(some)
				continue
			}
			if _, err := zip.Write(some); err != nil {
				t.Fatal(err)
			}
			if err := zip.Flush(); err != nil {
				t.Fatal(err)
			}
			flushed = append(flushed, mark{payload.Len(), len(c.want)})
		}
		rest := payload.Bytes()
		if zips {
			first |= rsv1
			if rest = bytes.TrimSuffix(rest, []byte(inflateTail[:tailSize])); len(rest) == 0 {
				rest = []byte{0}
			}
		}
		var ends []int
		for range rnd.IntN(8) {
			ends = append(ends, rnd.IntN(len(rest)+1))
			if m := flushed[rnd.IntN(len(flushed))]; m.at <= len(rest) {
				ends = append(ends, m.at)
			}
		}
		slices.Sort(ends)
		at := 0
		for _, end := range ends {
			due := start + end
			if zips {
				for _, m := range flushed {
					if m.at <= end {
						due = m.due
					}
				}
			}
			c.add(first, rest[at:end], client, due)
			at, first = end, cont
			if rnd.IntN(4) == 0 {
				c.sent = append(c.sent, wspeer.Encode(fin|ping, nil, client)...)
			}
		}
		c.add(first|fin, rest[at:], client, len(c.want))
	}
	return c
}

// add adds a fragment, with which the first due bytes of the messages are there.
func (c *chopped) add(first byte, payload []byte, client bool, due int) {
	c.sent = append(c.sent, wspeer.Encode(first, payload, client)...)
	c.fragments = append(c.fragments, mark{len(c.sent), due})
}

// parts cuts the frames into what comes at a time: at random, and behind some of
// the fragments.
func (c *chopped) parts(rnd *rand.Rand) [][]byte {
	ends := []int{len(c.sent)}
	for _, m := range c.fragments {
		if rnd.IntN(3) == 0 {
			ends = append(ends, m.at)
		}
	}
	for range rnd.IntN(4) {
		ends = append(ends, 1+rnd.IntN(len(c.sent)))
	}
	slices.Sort(ends)
	var parts [][]byte
	at := 0
	for _, end := range slices.Compact(ends) {
		parts = append(parts, c.sent[at:end])
		at = end
	}
	return parts
}

// TestRelayHoldsNothingBack checks messages in fragments that end anywhere and
// come together or not, compressed or not, with pings between them: whenever the
// Node waits for their sender, all that its whole fragments hold is on its way to
// the other peer.
func TestRelayHoldsNothingBack(t *testing.T) {
	for seed := range 1000 {
		rnd := rand.New(rand.NewPCG(uint64(seed), 0)) //nolint:gosec // G404: the same cases in every run.
		client, zips := seed&1 != 0, seed&2 != 0
		c := chop(t, rnd, client, zips)
		src, dst := newScript(c.parts(rnd)...), newScript()
		e, plain, zipped := NewEngine(clocktest.New(epoch())), pipeSettings(), pipeSettings()
		zipped.Compression = zips
		var from, to *Conn
		if client {
			from, to = clientHopOver(t, e, zipped, src), upstreamHopOver(t, e, plain, 0, dst)
		} else {
			window := 0
			if zips {
				window = 15
			}
			from, to = upstreamHopOver(t, e, plain, window, src), clientHopOver(t, e, plain, dst)
		}
		var got []byte
		src.waits = func() {
			for _, f := range frames(t, dst.out.Bytes()) {
				got = append(got, f.Payload...)
			}
			dst.out.Reset()
			due := 0
			for _, m := range c.fragments {
				if m.at <= src.read {
					due = m.due
				}
			}
			if len(got) < due {
				t.Errorf("seed %d, client %t, compressed %t: the Node waits with %d bytes passed on, want the %d that came", seed, client, zips, len(got), due)
			}
		}
		r := &relay{from: from, to: to}
		r.run(t.Context())
		if !bytes.Equal(got, c.want) || r.count != c.messages {
			t.Errorf("seed %d, client %t, compressed %t: %d messages of %d bytes arrive, want %d of %d", seed, client, zips, r.count, len(got), c.messages, len(c.want))
		}
		from.Dismiss()
		to.Dismiss()
	}
}

// allocated returns the bytes f allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// zeros is an endless stream of them.
type zeros struct{}

// Read implements io.Reader.
func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// TestRelayHoldsNoMessage checks a message far larger than any buffer, and than
// limits.maxChunkBytes, that no Policy sees: it passes, and costs the memory of a
// small one.
func TestRelayHoldsNoMessage(t *testing.T) {
	const size = 8 << 20
	r := newRig(t)
	for way, p := range r.ways() {
		// The first message fills the pools.
		p[0].Feed(wspeer.Encode(fin|binry, make([]byte, 100_000), p[0].Client()))
		p[1].Message()
		head := []byte{fin | binry, 127, 0, 0, 0, 0, 0, size >> 16, 0, 0}
		if p[0].Client() {
			head[1] |= 0x80
			head = append(head, 0, 0, 0, 0)
		}
		sentAll := make(chan error, 1)
		got := int64(0)
		n := allocated(func() {
			go func() {
				_, err := io.Copy(p[0].Conn(), io.MultiReader(bytes.NewReader(head), io.LimitReader(zeros{}, size)))
				sentAll <- err
			}()
			for last := false; !last; {
				first, n := p[1].Skip()
				got += n
				last = first&fin != 0
			}
		})
		if err := await(t, sentAll, "end of the message"); err != nil {
			t.Fatal(err)
		}
		if got != size {
			t.Errorf("%d bytes %s, want %d", got, way, size)
		}
		if n > 1<<20 {
			t.Errorf("a message of %d MiB %s took %d KiB", size>>20, way, n>>10)
		}
	}
}

// counted counts the bytes read off a connection.
type counted struct {
	net.Conn
	read atomic.Int64
}

// Read implements net.Conn.
func (c *counted) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// TestRelayPushesBack checks that a peer that takes nothing stops the reads of
// the other: beyond the message in hand no more leaves its connection than a
// buffer holds.
func TestRelayPushesBack(t *testing.T) {
	const size = 2000
	for _, p := range []policies{nil, func(filter.Chunk) error { return nil }} {
		var up counted
		r := newRig(t, subscribed(64*kib, p), func(o *rigOptions) {
			o.upstream = func(near net.Conn) net.Conn { up.Conn = near; return &up }
		})
		var burst []byte
		for i := range 100 {
			burst = append(burst, wspeer.Encode(fin|binry, noise(i, size), false)...)
		}
		r.upstream.Feed(burst)
		// The write to the client is blocked once its bound is armed, and nothing
		// moves from then on.
		r.waitTimer(30 * time.Second)
		if n := up.read.Load(); n > readBuffer+size {
			t.Errorf("%d bytes left the Upstream's connection while the client takes nothing, want one message and a buffer at most", n)
		}
		for i := range 100 {
			if op, got, _ := r.client.Message(); op != binry || !bytes.Equal(got, noise(i, size)) {
				t.Fatalf("message %d of the burst arrives as %d other bytes", i, len(got))
			}
		}
	}
}

// TestRelayCompression checks that each hop compresses for itself: a message
// arrives as it was whatever the two agreed on, through a Policy or not, and goes
// out compressed only on a hop that did.
func TestRelayCompression(t *testing.T) {
	long := strings.Repeat("a message of some length, ", 5000)
	for _, tt := range []struct {
		client bool
		window int
	}{{true, 0}, {false, 15}, {true, 15}, {true, 8}} {
		for _, pol := range []policies{nil, func(filter.Chunk) error { return nil }} {
			r := newRig(t, subscribed(1<<20, pol), func(o *rigOptions) { o.Compression, o.window = tt.client, tt.window })
			for way, p := range r.ways() {
				fromZips, toZips := tt.client, tt.window > 0
				if !p[0].Client() {
					fromZips, toZips = toZips, fromZips
				}
				first, payload := byte(fin|text), []byte(long)
				if fromZips {
					first, payload = first|rsv1, deflated(t, payload)
				}
				p[0].Feed(wspeer.Encode(first, payload, p[0].Client()))
				f := p[1].Next()
				got, zipped := f.Payload, f.First&rsv1 != 0
				for f.First&fin == 0 {
					f = p[1].Next()
					got = append(got, f.Payload...)
				}
				if zipped != toZips {
					t.Errorf("%+v, %s: the message goes out compressed: %t", tt, way, zipped)
				}
				if zipped {
					got = inflated(t, got)
				}
				if string(got) != long {
					t.Errorf("%+v, %s: %d bytes arrive, want %d", tt, way, len(got), len(long))
				}
			}
		}
	}
}

// bomb returns the payload of a compressed message of n MiB of zeros, a
// thousandth of that.
func bomb(t *testing.T, n int) []byte {
	t.Helper()
	// Each MiB ends at a byte, so they follow each other.
	one := append(deflated(t, make([]byte, 1<<20)), 0, 0, 0xff, 0xff)
	return bytes.TrimSuffix(bytes.Repeat(one, n), []byte{0, 0, 0xff, 0xff})
}

// TestRelayBomb checks a small message that decompresses to a large one:
// limits.maxChunkBytes counts what it decompresses to, so a Policy's cap ends the
// session before more than that is held; without a Policy it passes like any
// other.
func TestRelayBomb(t *testing.T) {
	const mib = 1024
	payload := bomb(t, mib)
	if len(payload) > 3<<20 {
		t.Fatalf("the bomb takes %d bytes", len(payload))
	}
	r := newRig(t, subscribed(1<<20, func(filter.Chunk) error { t.Error("a Policy saw the bomb"); return nil }), func(o *rigOptions) { o.Compression = true })
	frame := wspeer.Encode(fin|rsv1|binry, payload, true)
	goodbye := wspeer.Encode(fin|closes, wspeer.ClosePayload(1009, ""), true)
	n := allocated(func() {
		r.client.Said()
		r.client.Feed(append(frame, goodbye...))
		r.client.wantGoodbye(Close{Code: CodeTooLarge})
		r.upstream.wantGoodbye(Close{Code: CodeTooLarge})
		r.wantEnd(CodeTooLarge, "RZ-RT-013")
	})
	if n > 16<<20 {
		t.Errorf("a bomb of %d MiB took %d KiB", mib, n>>10)
	}

	r = newRig(t, func(o *rigOptions) { o.Compression = true })
	r.client.Feed(wspeer.Encode(fin|rsv1|binry, bomb(t, 8), true))
	if _, got, _ := r.upstream.Message(); len(got) != 8<<20 {
		t.Errorf("%d bytes arrive of a message no Policy sees, want 8 MiB", len(got))
	}
}

// TestRelayPolicies checks what the onChunk Policies of a session do with a
// message: each sees it whole, whatever frames it came in, with its direction, and
// what they leave goes on as a message of the same kind.
func TestRelayPolicies(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	r := newRig(t, subscribed(64*kib, func(c filter.Chunk) error {
		mu.Lock()
		defer mu.Unlock()
		way := "up "
		if c.ToClient() {
			way = "down "
		}
		seen = append(seen, way+string(c.Data()))
		switch s := string(c.Data()); s {
		case "empty me":
			return c.Replace(nil)
		case "bytes":
			return c.Replace([]byte("\xff\xfe"))
		case "grow":
			return c.Replace(bytes.Repeat([]byte("g"), pieceSize+1))
		case "replace me":
			return c.Replace([]byte("replaced"))
		}
		return nil
	}))
	for _, p := range r.ways() {
		mu.Lock()
		seen = nil
		mu.Unlock()
		p[0].Feed(wireBytes(p[0].Client(),
			part{text, "in ", 0}, part{fin | ping, "", 0}, part{cont, "three ", 0}, part{fin | cont, "parts", 0},
			part{fin | binry, "bytes", 0}, part{fin | text, "", 0}, part{fin | text, "empty me", 0}, part{fin | text, "replace me", 0}, part{fin | text, "grow", 0}))
		p[0].Want(fin|pong, "")
		p[1].Want(fin|text, "in three parts")
		p[1].Want(fin|binry, "\xff\xfe")
		p[1].Want(fin|text, "")
		p[1].Want(fin|text, "")
		p[1].Want(fin|text, "replaced")
		if op, got, sizes := p[1].Message(); op != text || len(got) != pieceSize+1 || len(sizes) != 2 {
			t.Errorf("a message a Policy made larger arrives as %d bytes in %d frames", len(got), len(sizes))
		}
		way := "up "
		if !p[0].Client() {
			way = "down "
		}
		mu.Lock()
		want := []string{way + "in three parts", way + "bytes", way, way + "empty me", way + "replace me", way + "grow"}
		if !slices.Equal(seen, want) {
			t.Errorf("the Policies saw %q, want %q", seen, want)
		}
		mu.Unlock()
	}
}

// TestRelayEndsBehindTheLastMessage checks a Policy that ends the session on a
// message: that message still goes out, as the Policy left it, and none behind it
// does.
func TestRelayEndsBehindTheLastMessage(t *testing.T) {
	r := newRig(t, subscribed(kib, func(c filter.Chunk) error {
		c.End("")
		return c.Replace([]byte("goodbye"))
	}))
	r.client.Said()
	r.client.Feed(wireBytes(true, part{fin | text, "one", 0}, part{fin | text, "two", 0}, part{fin | closes, string(wspeer.ClosePayload(1000, "")), 0}))
	r.upstream.Want(fin|text, "goodbye")
	r.client.wantGoodbye(Close{Code: CodeNormal})
	r.upstream.wantGoodbye(Close{Code: CodeNormal})
	r.wantEnd(CodeNormal, "")
	if r.in.count != 1 {
		t.Errorf("%d messages came from the client, want 1", r.in.count)
	}
}

// TestRelayCutMessage checks a message whose sender vanishes inside it: no Policy
// sees a part of it, and nothing of it goes out where they would have.
func TestRelayCutMessage(t *testing.T) {
	r := newRig(t, subscribed(kib, func(filter.Chunk) error { t.Error("a Policy saw a part of a message"); return nil }))
	r.upstream.Send(text, "never ")
	r.upstream.Leave()
	r.client.wantGoodbye(Close{Code: CodeInternal})
	r.wantEnd(CodeInternal, codeUpstream)
	if r.out.count != 0 {
		t.Errorf("%d messages came from the Upstream, want none", r.out.count)
	}
}
