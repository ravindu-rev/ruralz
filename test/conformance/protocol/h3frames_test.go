// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/quicvarint"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// HTTP/3 limits of the client listeners
// (docs/architecture/03-data-plane.md "Bounded resources").
const (
	h3MaxStreams    = 32
	h3MaxUniStreams = 3
	h3ConnWindow    = 1 << 20
	h3StreamWindow  = 256 << 10
	// h3UnreadMemory is what the unread request data of a connection takes at
	// most, and h3PacketMemory what the data of one packet takes of it, from
	// 128 bytes on whatever its size.
	h3UnreadMemory = 4 << 20
	h3PacketMemory = 96 + 64 + 1536
	// h3HeaderCeiling is the largest header section served over HTTP/3, 512
	// bytes below processHeaderCeiling.
	h3HeaderCeiling = processHeaderCeiling - 512
	// h3ConnMemory is what a QUIC connection holds at most before a handler
	// runs: the header sections of its streams, its receive window, and
	// 256 KiB of buffers.
	h3ConnMemory = h3MaxStreams*processHeaderCeiling + h3ConnWindow + 256<<10
	// h3Flood is the number of requests of the rapid-reset flood.
	h3Flood = 2000
)

// TestHTTP3Frames checks the HTTP/3 rows of
// docs/architecture/03-data-plane.md "Bounded resources" and the settings the
// Node advertises, each at its limit, with a client on QUIC alone. The
// deadlines are in TestTimeouts, which runs in real time, the GOAWAY of a
// Drain is in TestDrain, and the resets of a stream in both directions are in
// TestAborts.
func TestHTTP3Frames(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, http3Item())
	g := startGateway(t, bundleOptions{})
	for _, c := range []struct {
		row string
		run func(t *testing.T, g *gateway)
	}{
		{"what the Node advertises", caseH3Settings},
		{"the 33rd concurrent stream held back", caseH3Streams},
		{"the fourth unidirectional stream held back", caseH3UniStreams},
		{"the receive windows", caseH3Windows},
		{"the memory of unread request data", caseH3UnreadMemory},
		{"the header section", caseH3HeaderSection},
		{"rapid-reset flood", caseH3RapidReset},
		{"per-connection memory", caseH3Memory},
		{"a client that moves to another address", caseH3Migration},
	} {
		t.Run(c.row, func(t *testing.T) {
			t.Logf("rule: %s, %s", boundedDoc, c.row)
			c.run(t, g)
		})
	}
}

// caseH3Settings checks the Node's QUIC transport parameters and its HTTP/3
// SETTINGS: 32 requests and three unidirectional streams at once, 1 MiB of
// unread request data per connection and 256 KiB per stream, IdleTimeout, and
// the header section ceiling. The Node uses no dynamic QPACK table and takes
// no datagrams, and opens no stream but its control stream.
func caseH3Settings(t *testing.T, g *gateway) {
	c := g.dialH3(t)
	defer c.close()
	p := c.log.parameters()
	for _, tt := range []struct {
		name      string
		got, want int64
	}{
		{"initial_max_streams_bidi", p.InitialMaxStreamsBidi, h3MaxStreams},
		{"initial_max_streams_uni", p.InitialMaxStreamsUni, h3MaxUniStreams},
		{"initial_max_data", int64(p.InitialMaxData), h3ConnWindow},
		{"initial_max_stream_data_bidi_remote", int64(p.InitialMaxStreamDataBidiRemote), h3StreamWindow},
		{"initial_max_stream_data_uni", int64(p.InitialMaxStreamDataUni), h3StreamWindow},
		{"max_idle_timeout in seconds", int64(p.MaxIdleTimeout / time.Second), int64(idleTimeout / time.Second)},
	} {
		if tt.got != tt.want {
			t.Errorf("%s = %d, want %d", tt.name, tt.got, tt.want)
		}
	}
	if n := p.MaxDatagramFrameSize; n > 0 {
		t.Errorf("max_datagram_frame_size = %d, want none", n)
	}
	const (
		qpackMaxTableCapacity = 0x1
		qpackBlockedStreams   = 0x7
		h3Datagram            = 0x33
	)
	for id, want := range map[uint64]uint64{
		h3SettingMaxFieldSectionSize: h3HeaderCeiling, qpackMaxTableCapacity: 0, qpackBlockedStreams: 0, h3Datagram: 0,
	} {
		if got := c.settings[id]; got != want {
			t.Errorf("SETTINGS parameter %#x = %d, want %d", id, got, want)
		}
	}
	wantOK(t, c.roundTrip(guard(t, exchangeGuard), request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}))
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Equal(c.uniStreams, []uint64{h3StreamControl}) {
		t.Errorf("the Node opened unidirectional streams of the types %v, want its control stream alone", c.uniStreams)
	}
}

// streamLimited reports whether err says that the peer allows no further
// stream.
func streamLimited(err error) bool {
	_, ok := errors.AsType[*quic.StreamLimitReachedError](err)
	return ok
}

// holdH3 sends as many requests on c as the Node takes at once and returns
// their streams once the origin holds them all, as those of case id.
func (g *gateway) holdH3(ctx context.Context, t testing.TB, c *h3Conn, id string) []*h3Stream {
	t.Helper()
	streams := make([]*h3Stream, h3MaxStreams)
	for i := range streams {
		streams[i] = c.mustOpen(ctx)
		streams[i].send(request{Target: upH1.path(bHold), Header: withCase(id)})
	}
	if _, err := g.origin.waitRequests(ctx, id, h3MaxStreams); err != nil {
		t.Fatal(err)
	}
	return streams
}

// caseH3Streams checks MaxIncomingStreams: with 32 requests under way the
// client gets no 33rd stream until one of them ended, the 32 complete, and
// the request that waited is served.
func caseH3Streams(t *testing.T, g *gateway) {
	c := g.dialH3(t)
	defer c.close()
	ctx := guard(t, holdWait)
	id := g.origin.newCase()
	streams := g.holdH3(ctx, t, c, id)
	if _, err := c.qc.OpenStream(); !streamLimited(err) {
		t.Fatalf("stream %d opened (%v), want the client held back", h3MaxStreams+1, err)
	}
	waited := make(chan *response, 1)
	c.wg.Go(func() {
		waited <- c.roundTrip(ctx, request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())})
	})
	f, err := c.log.waitFrame(ctx, func(f quicFrame) bool { _, ok := f.Frame.(qlog.StreamsBlockedFrame); return ok && f.Sent })
	if err != nil {
		t.Fatalf("the client was not held back: %v", err)
	}
	if got := f.Frame.(qlog.StreamsBlockedFrame).StreamLimit; got != h3MaxStreams {
		t.Errorf("the client was held back at %d streams, want %d", got, h3MaxStreams)
	}
	g.origin.releaseCase(id)
	for _, s := range streams {
		wantOK(t, s.collect(ctx))
	}
	wantOK(t, <-waited)
}

// caseH3UniStreams checks MaxIncomingUniStreams: beside its control stream
// the client may open two streams, for QPACK, and no fourth.
func caseH3UniStreams(t *testing.T, g *gateway) {
	c := g.dialH3(t)
	defer c.close()
	for _, typ := range []byte{h3StreamEncoder, h3StreamDecoder} {
		str, err := c.qc.OpenUniStream()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := str.Write([]byte{typ}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.qc.OpenUniStream(); !streamLimited(err) {
		t.Errorf("unidirectional stream %d opened (%v), want the client held back", h3MaxUniStreams+1, err)
	}
	wantOK(t, c.roundTrip(guard(t, exchangeGuard), request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}))
}

// caseH3Windows checks the receive windows: while no handler reads the
// bodies, a stream carries 256 KiB and a connection 1 MiB, every stream byte
// counted, and the client gets no credit for more. The bodies stay unread
// because every attempt waits on the blackhole Upstream's TLS handshake, whose
// timeout runs on the Node clock the test holds still.
func caseH3Windows(t *testing.T, g *gateway) {
	needsTestClock(t)
	// stuff opens a request and sends content until the Node gives no more
	// credit, or until twice the stream window went out.
	stuff := func(ctx context.Context, c *h3Conn) *h3Stream {
		s := c.mustOpen(ctx)
		s.must(s.writeHead(request{Method: http.MethodPost, Target: "/blackhole/" + bOK}))
		c.wg.Go(func() { _ = s.writeFrame(h3FrameData, make([]byte, 2*h3StreamWindow)) })
		return s
	}
	t.Run("stream", func(t *testing.T) {
		c := g.dialH3(t)
		defer c.close()
		ctx := guard(t, exchangeGuard)
		s := stuff(ctx, c)
		f, err := c.log.waitFrame(ctx, func(f quicFrame) bool { _, ok := f.Frame.(qlog.StreamDataBlockedFrame); return ok && f.Sent })
		if err != nil {
			t.Fatalf("the stream never ran out of credit: %v", err)
		}
		if b := f.Frame.(qlog.StreamDataBlockedFrame); b.StreamID != s.str.StreamID() || b.MaximumStreamData != h3StreamWindow {
			t.Errorf("the client was blocked by %+v, want stream %d at %d bytes", b, s.id(), h3StreamWindow)
		}
	})
	t.Run("connection", func(t *testing.T) {
		c := g.dialH3(t)
		defer c.close()
		ctx := guard(t, exchangeGuard)
		for range h3ConnWindow/h3StreamWindow + 1 {
			stuff(ctx, c)
		}
		f, err := c.log.waitFrame(ctx, func(f quicFrame) bool { _, ok := f.Frame.(qlog.DataBlockedFrame); return ok && f.Sent })
		if err != nil {
			t.Fatalf("the connection never ran out of credit: %v", err)
		}
		if b := f.Frame.(qlog.DataBlockedFrame); b.MaximumData != h3ConnWindow {
			t.Errorf("the client was blocked at %d bytes of the connection, want %d", b.MaximumData, h3ConnWindow)
		}
	})
}

// caseH3UnreadMemory checks the limit on the memory of unread request data,
// which counts the data of each packet: a connection past it closes with
// H3_EXCESSIVE_LOAD, and not long before, since a packet that the client sends
// again counts twice. Its memory is free again, and the connection beside it
// is served all along. The bodies stay unread as in caseH3Windows.
func caseH3UnreadMemory(t *testing.T, _ *gateway) {
	needsTestClock(t)
	g := startGateway(t, bundleOptions{})
	ctx := guard(t, holdWait)
	other := g.dialH3(t)
	defer other.close()
	serves := func(c *h3Conn) {
		t.Helper()
		wantOK(t, c.roundTrip(ctx, request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}))
	}
	serves(other)
	idle := g.liveHeap(ctx, t)

	c := g.dialH3(t)
	defer c.close()
	streams := make([]*h3Stream, 4)
	for i := range streams {
		streams[i] = c.mustOpen(ctx)
		streams[i].must(streams[i].writeHead(request{Method: http.MethodPost, Target: "/blackhole/" + bOK}))
	}
	// Half a window of small packets takes more than the limit.
	const size, packets, least = 200, h3ConnWindow / 2 / 200, h3UnreadMemory / h3PacketMemory * 3 / 4
	n := 0
	for n < packets && streams[n%len(streams)].writeAlone(ctx, h3FrameData, make([]byte, size)) == nil {
		if n++; n == packets/2 {
			serves(other)
		}
	}
	if code, err := c.waitEnd(ctx); err != nil || code != http3.ErrCodeExcessiveLoad || n < least {
		t.Fatalf("the connection ended with %v, %v after %d packets, want H3_EXCESSIVE_LOAD after at least %d", code, err, n, least)
	}
	serves(other)
	serves(g.dialH3(t))
	for {
		held := g.liveHeap(ctx, t) - idle
		if held < h3UnreadMemory/2 {
			break
		}
		select {
		case <-time.After(topology.PollInterval):
		case <-ctx.Done():
			t.Fatalf("the Node holds %d KiB after the connection closed", held>>10)
		}
	}
}

// paddedRequest returns a request whose field list counts size bytes, as RFC
// 9114 section 4.2.2 counts them.
func (g *gateway) paddedRequest(id string, size int) request {
	req := request{Target: upH1.path(bOK), Header: withCase(id, [2]string{"X-Pad", ""})}
	pad := &req.Header[len(req.Header)-1][1]
	*pad = strings.Repeat("a", size-fieldListSize(h3, req, g.addr(h3)))
	return req
}

// caseH3HeaderSection checks the header section ceiling, which is exact on
// HTTP/3: a section at the ceiling reaches the handler, whose own limit then
// refuses it, 431 RZ-RT-002, one byte more gets quic-go's plain 431, and the
// connection keeps serving.
func caseH3HeaderSection(t *testing.T, g *gateway) {
	c := g.dialH3(t)
	defer c.close()
	id := g.origin.newCase()
	wantProblem(t, c.roundTrip(guard(t, exchangeGuard), g.paddedRequest(id, h3HeaderCeiling)), http.StatusRequestHeaderFieldsTooLarge, "RZ-RT-002")
	wantPlain(t, c.roundTrip(guard(t, exchangeGuard), g.paddedRequest(id, h3HeaderCeiling+1)), http.StatusRequestHeaderFieldsTooLarge)
	if n := len(g.origin.requests(id)); n != 0 {
		t.Errorf("the origin saw %d of the requests, want none", n)
	}
	wantOK(t, c.roundTrip(guard(t, exchangeGuard), request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}))
}

// caseH3RapidReset checks a rapid-reset flood, requests given up as soon as
// they are sent, every other one before its stream ended: another connection
// is served throughout, and the flooding one still has all its 32 streams and
// handlers. A reset cancels the handler, so 32 requests that the origin holds
// end there with their streams.
func caseH3RapidReset(t *testing.T, g *gateway) {
	other := g.dialH3(t)
	defer other.close()
	c := g.dialH3(t)
	defer c.close()
	ctx := guard(t, holdWait)
	flood, held := g.origin.newCase(), g.origin.newCase()
	for i := range h3Flood {
		s := c.mustOpen(ctx)
		s.must(s.writeHead(request{Target: upH1.path(bHold), Header: withCase(flood)}))
		if i%2 == 0 {
			s.must(s.str.Close())
		}
		s.cancel()
		if i == h3Flood/2 {
			wantOK(t, other.roundTrip(ctx, request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}))
		}
	}
	t.Logf("the origin saw %d of %d requests", len(g.origin.requests(flood)), h3Flood)
	for _, s := range g.holdH3(ctx, t, c, held) {
		s.cancel()
	}
	for _, id := range []string{flood, held} {
		if err := g.origin.waitHeld(ctx, id, 0); err != nil {
			t.Errorf("held requests of reset streams did not end: %v", err)
		}
	}
	wantOK(t, c.roundTrip(ctx, request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}))
}

// liveHeap returns the live heap of g's Node after two garbage collections,
// the second of which empties the pools.
func (g *gateway) liveHeap(ctx context.Context, t testing.TB) int64 {
	t.Helper()
	for range 2 {
		if _, err := g.node.Admin(ctx, "/debug/pprof/heap?gc=1"); err != nil {
			t.Fatal(err)
		}
	}
	v, err := g.metrics(ctx, t).Value(catalog.RuntimeHeapBytes, nil)
	if err != nil {
		t.Fatal(err)
	}
	return int64(v)
}

// caseH3Memory checks the per-connection memory before a handler runs: with
// 32 header sections at the ceiling that lack their last byte, a connection
// holds no more than the document gives it. The Node resets the
// streams after ReadHeaderTimeout, so a machine too slow to fill them until
// then gets another try.
func caseH3Memory(t *testing.T, _ *gateway) {
	needsTestClock(t)
	g := startGateway(t, bundleOptions{})
	const conns, tries = 2, 3
	var idle, most, wanted int64
	for range tries {
		cs := make([]*h3Conn, conns)
		for i := range cs {
			cs[i] = g.dialH3(t)
			wantOK(t, cs[i].roundTrip(guard(t, exchangeGuard), request{Target: upH1.path(bOK), Header: withCase(g.origin.newCase())}))
		}
		size := int(cs[0].settings[h3SettingMaxFieldSectionSize]) //nolint:gosec // the ceiling, which caseH3Settings checks
		frame := append(quicvarint.Append([]byte{h3FrameHeaders}, uint64(size)), make([]byte, size-1)...)
		ctx, cancel := context.WithTimeout(t.Context(), readHeaderTimeout)
		idle, most, wanted = g.liveHeap(ctx, t), 0, int64(conns*h3MaxStreams*(size-1))
		var sent sync.WaitGroup
		for _, c := range cs {
			for range h3MaxStreams {
				s := c.mustOpen(ctx)
				sent.Go(func() { _, _ = s.str.Write(frame) })
			}
		}
		// Every write returned: the Node granted credit for all but the last
		// 1 MiB of each connection, and has read that too once its heap grows
		// no more.
		sent.Wait()
		for grows := true; grows; {
			held := g.liveHeap(t.Context(), t) - idle
			grows, most = held > most, max(held, most)
		}
		cancel()
		for _, c := range cs {
			c.close()
		}
		if most >= wanted {
			break
		}
	}
	t.Logf("%d connections with %d unfinished header sections each hold %d KiB each, above an idle heap of %d KiB",
		conns, h3MaxStreams, most/conns>>10, idle>>10)
	switch {
	case most < wanted:
		t.Errorf("the Node held %d bytes, less than the %d the clients sent: nothing was measured", most, wanted)
	case most/conns > h3ConnMemory:
		t.Errorf("a connection holds %d KiB before a handler runs, want at most %d KiB", most/conns>>10, h3ConnMemory>>10)
	}
}

// caseH3Migration checks a client that moves to another address, as a phone
// does from Wi-Fi to cellular: the QUIC connection goes on, and a request
// carries the address the Node validated when it began.
func caseH3Migration(t *testing.T, g *gateway) {
	c := g.dialH3(t)
	defer c.close()
	ctx := guard(t, exchangeGuard)
	from := func() string {
		id := g.origin.newCase()
		wantOK(t, c.roundTrip(ctx, request{Target: upH1.path(bOK), Header: withCase(id)}))
		return g.origin.only(t, id).Header.Get("X-Forwarded-For")
	}
	if got := from(); got != "127.0.0.1" {
		t.Errorf("X-Forwarded-For %q before the move, want 127.0.0.1", got)
	}
	sock, err := (&net.ListenConfig{}).ListenPacket(ctx, "udp4", "127.0.0.2:0")
	if err != nil {
		t.Skipf("the host has no second loopback address: %v", err)
	}
	tr := &quic.Transport{Conn: sock}
	t.Cleanup(func() { _, _ = tr.Close(), sock.Close() })
	path, err := c.qc.AddPath(tr)
	if err != nil {
		t.Fatal(err)
	}
	if err := path.Probe(ctx); err != nil {
		t.Fatalf("the Node does not answer on the new path: %v", err)
	}
	if err := path.Switch(); err != nil {
		t.Fatal(err)
	}
	// The Node follows with the first packet that is no probe and validates the
	// address then, so the first request may still name the old one.
	for got := from(); got != "127.0.0.2"; got = from() {
		if got != "127.0.0.1" || ctx.Err() != nil {
			t.Fatalf("X-Forwarded-For %q after the move, want 127.0.0.2 in the end", got)
		}
	}
}
