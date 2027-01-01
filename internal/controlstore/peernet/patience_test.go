// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package peernet

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/contentdir"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
)

const (
	// silenceLimit is how long a replica waits for a silent one (target)
	// (docs/architecture/04-control-plane-and-gitops.md "Replica roles").
	silenceLimit = 10 * time.Second
	// pause is a silence within that limit, and tick the shortest one.
	pause = 9 * time.Second
	tick  = time.Nanosecond
)

// silentAddress is where the peers of these tests are. Nothing dials it: the
// tests connect the replicas themselves.
const silentAddress = "127.0.0.1:8092"

// wire is a connection between the replica under test, at its near end, and
// a peer that does only what the test has it do, at its far end. It is in
// memory and holds nothing back: a write waits until the other end took all
// of it.
type wire struct {
	mu        sync.Mutex
	near, far *wireEnd
}

// wireEnd is one end of a wire. It counts the bytes its writes were given
// and its reads returned, and knows whether a read is under way.
type wireEnd struct {
	net.Conn
	w               *wire
	written, read   int
	reading, closed bool
}

func newWire() *wire {
	a, b := net.Pipe()
	w := &wire{}
	w.near, w.far = &wireEnd{Conn: a, w: w}, &wireEnd{Conn: b, w: w}
	return w
}

// note changes the state of the end.
func (e *wireEnd) note(change func()) {
	e.w.mu.Lock()
	defer e.w.mu.Unlock()
	change()
}

// Read reads what the other end writes.
func (e *wireEnd) Read(p []byte) (int, error) {
	e.note(func() { e.reading = true })
	n, err := e.Conn.Read(p)
	e.note(func() { e.reading, e.read = false, e.read+n })
	return n, err
}

// Write waits until the other end read p.
func (e *wireEnd) Write(p []byte) (int, error) {
	e.note(func() { e.written += len(p) })
	return e.Conn.Write(p)
}

// Close closes the end.
func (e *wireEnd) Close() error {
	e.note(func() { e.closed = true })
	return e.Conn.Close()
}

// waits reports whether the replica waits for the peer: for bytes that the
// peer did not send, or for the peer to take some while it takes none.
func (w *wire) waits() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.near.reading && w.near.read == w.far.written || w.near.written > w.far.read && !w.far.reading
}

// closed reports whether the replica closed the connection.
func (w *wire) closed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.near.closed
}

// patienceRig is a replica whose waits for others run on the clock air and
// whose connections are wires. It is the listener of those it accepts.
type patienceRig struct {
	t       *testing.T
	pki     *peertest.PKI
	air     *clocktest.Fake
	net     *Net
	content *contentdir.Dir
	dir     string
	// wires has the connections the replica dials, each handed over only
	// after connecting let it be.
	wires      chan *wire
	connecting func(ctx context.Context) error
	incoming   chan net.Conn
	done       chan struct{}
	once       sync.Once
	// forwards has the ruralz-forward connections the replica accepted.
	forwards chan net.Conn
}

func newPatienceRig(t *testing.T) *patienceRig {
	t.Helper()
	r := &patienceRig{
		t: t, pki: peertest.NewPKI(t), air: clocktest.New(testStart), dir: t.TempDir(), wires: make(chan *wire, 1),
		connecting: func(context.Context) error { return nil }, incoming: make(chan net.Conn), done: make(chan struct{}),
		forwards: make(chan net.Conn, 1),
	}
	var err error
	if r.content, err = contentdir.Open(r.dir, func(controlstore.Digest) bool { return true }); err != nil {
		t.Fatal(err)
	}
	answer := func(context.Context, controlstore.PeerIdentity, controlstore.StatusRequest) controlstore.StatusResponse {
		return controlstore.StatusResponse{Accepted: true}
	}
	serve := map[controlstore.Class]controlstore.Handler{
		controlstore.ClassStatus: func(ctx context.Context, pc *controlstore.PeerConn) { ServeStatus(ctx, pc, answer) },
		controlstore.ClassContent: func(ctx context.Context, pc *controlstore.PeerConn) {
			ServeContent(ctx, pc, Content{
				Get: func(_ context.Context, d controlstore.Digest) (controlstore.Object, error) { return r.content.Get(d) }, Put: r.content.Write,
			})
		},
	}
	hold := func(ctx context.Context, pc *controlstore.PeerConn) {
		r.forwards <- pc.Conn
		<-ctx.Done()
	}
	serve[controlstore.ClassForward], serve[controlstore.ClassFeed] = hold, hold
	r.net = New(Config{
		Listener: r, TLS: r.pki.Source(r.pki.Replica(t, "here")), Clock: clocktest.New(testStart), PeerClock: r.air, Logger: slog.New(slog.DiscardHandler),
		Authorize: func(controlstore.PeerIdentity, string) error { return nil },
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if err := r.connecting(ctx); err != nil {
				return nil, err
			}
			w := newWire()
			r.wires <- w
			return w.near, nil
		},
		Handlers: Handlers{controlstore.RoleReplica: serve, controlstore.RoleRelay: serve},
	})
	r.net.Start()
	t.Cleanup(r.net.Close)
	return r
}

// Accept returns the next connection a peer opens.
func (r *patienceRig) Accept() (net.Conn, error) {
	select {
	case c := <-r.incoming:
		return c, nil
	case <-r.done:
		return nil, net.ErrClosed
	}
}

// Close ends Accept.
func (r *patienceRig) Close() error {
	r.once.Do(func() { close(r.done) })
	return nil
}

// Addr names the listener.
func (*patienceRig) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8092} }

// peer is the far end of a wire as the replica "there".
type peer struct {
	*tls.Conn
	wire *wire
}

// wire returns the connection the replica dialed.
func (r *patienceRig) wire() *wire {
	r.t.Helper()
	select {
	case w := <-r.wires:
		r.t.Cleanup(func() { _ = w.far.Close() })
		return w
	case <-peertest.Context(r.t).Done():
		r.t.Fatal("the replica dials nobody")
		return nil
	}
}

// answer takes the connection the replica dialed and completes its
// handshake.
func (r *patienceRig) answer() *peer {
	r.t.Helper()
	w := r.wire()
	var classes []string
	for _, c := range controlstore.Classes() {
		classes = append(classes, string(c))
	}
	// Session tickets would wait for the replica to read.
	p := &peer{wire: w, Conn: tls.Server(w.far, &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{r.pki.Replica(r.t, "there")}, NextProtos: classes,
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true,
	})}
	if err := p.HandshakeContext(peertest.Context(r.t)); err != nil {
		r.t.Fatal(err)
	}
	return p
}

// connect has the replica accept a connection.
func (r *patienceRig) connect() *wire {
	r.t.Helper()
	w := newWire()
	select {
	case r.incoming <- w.near:
	case <-peertest.Context(r.t).Done():
		r.t.Fatal("the replica accepts nobody")
	}
	r.t.Cleanup(func() { _ = w.far.Close() })
	return w
}

// call opens a connection of a class to the replica, as a relay where only
// one may, and takes what comes from it until enough did.
func (r *patienceRig) call(class controlstore.Class, enough int64) (p *peer, taken chan struct{}) {
	r.t.Helper()
	role := controlstore.RoleReplica
	if !class.Admits(role) {
		role = controlstore.RoleRelay
	}
	w := r.connect()
	p = &peer{wire: w, Conn: tls.Client(w.far, &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: r.pki.Peer.Pool(), ServerName: "127.0.0.1", NextProtos: []string{string(class)},
		Certificates: []tls.Certificate{r.pki.Cert(r.t, role, "there")}, Time: func() time.Time { return testStart },
	})}
	if err := p.HandshakeContext(peertest.Context(r.t)); err != nil {
		r.t.Fatal(err)
	}
	taken = make(chan struct{})
	go func() {
		defer close(taken)
		_, _ = io.CopyN(io.Discard, p, enough)
	}()
	return p, taken
}

// awaited waits until the replica waits for the peer.
func (r *patienceRig) awaited(w *wire) {
	r.t.Helper()
	peertest.WaitFor(r.t, "the replica to wait for its peer", w.waits)
}

// passes lets d pass, after which the replica still waits on w.
func (r *patienceRig) passes(w *wire, d time.Duration) {
	r.t.Helper()
	r.awaited(w)
	r.air.Advance(d)
	if w.closed() {
		r.t.Fatalf("the replica gave up on its peer after %s", r.air.Since(testStart))
	}
}

// givesUp lets d pass, at whose end, and not before, the replica closes w.
func (r *patienceRig) givesUp(w *wire, d time.Duration) {
	r.t.Helper()
	r.passes(w, d-tick)
	must(r.t, r.air.BlockUntilDue(peertest.Context(r.t), r.air.Now().Add(tick)))
	r.air.Advance(tick)
	peertest.WaitFor(r.t, "the replica to close the connection", w.closed)
}

// lives lets most of a minute pass in which only Raft hears the peer, and
// the replica goes on waiting on w.
func (r *patienceRig) lives(w *wire) {
	r.t.Helper()
	for range 6 {
		r.passes(w, pause)
		r.net.HeardFrom("there")
	}
}

// under starts call, whose result the returned function waits for.
func under(t *testing.T, call func(ctx context.Context) error) (result func() error) {
	t.Helper()
	ctx := peertest.Context(t)
	done := make(chan error, 1)
	go func() { done <- call(ctx) }()
	return func() error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			t.Fatal("the replica still waits for its peer")
			return nil
		}
	}
}

// wantSilent checks that err gives up on the silent replica and names it.
func wantSilent(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, controlstore.ErrSilent) || !strings.Contains(err.Error(), silentAddress) || !strings.Contains(err.Error(), "silent for 10s") {
		t.Errorf("the error is %v, want that %s was silent for 10s", err, silentAddress)
	}
}

// must fails the test on an error of the peer.
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestDialEndsForSilentReplica: a replica has 10 s to take a connection and
// complete its handshake.
func TestDialEndsForSilentReplica(t *testing.T) {
	dialed := func(r *patienceRig) func() error {
		return under(t, func(ctx context.Context) error {
			c, _, err := r.net.Dial(ctx, silentAddress, controlstore.ClassFeed)
			if err == nil {
				_ = c.Close()
			}
			return err
		})
	}
	t.Run("no connection", func(t *testing.T) {
		r := newPatienceRig(t)
		r.connecting = func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}
		result := dialed(r)
		must(t, r.air.BlockUntilDue(peertest.Context(t), testStart.Add(silenceLimit)))
		r.air.Advance(silenceLimit)
		wantSilent(t, result())
	})
	for name, take := range map[string]int{"no handshake": 0, "half a handshake": 64} {
		t.Run(name, func(t *testing.T) {
			r := newPatienceRig(t)
			result := dialed(r)
			w := r.wire()
			_, err := io.ReadFull(w.far, make([]byte, take))
			must(t, err)
			r.givesUp(w, silenceLimit)
			wantSilent(t, result())
		})
	}
}

// TestAcceptEndsForSilentReplica: a replica that connected has 10 s to
// complete the handshake.
func TestAcceptEndsForSilentReplica(t *testing.T) {
	r := newPatienceRig(t)
	r.givesUp(r.connect(), silenceLimit)
}

// TestStatusRequestEndsForSilentReplica: a status request is over 10 s after
// it began, however far it got and however long connecting took.
func TestStatusRequestEndsForSilentReplica(t *testing.T) {
	for _, tc := range []struct {
		name string
		// connected is how long the connection took.
		connected time.Duration
		// serve is what the peer does before it goes silent.
		serve func(t *testing.T, p *peer)
	}{
		{name: "takes no request", serve: func(*testing.T, *peer) {}},
		{name: "answers nothing", serve: func(t *testing.T, p *peer) {
			var req controlstore.StatusRequest
			must(t, frame.ReadHeader(p, &req))
		}},
		{name: "answers half", serve: func(t *testing.T, p *peer) {
			var req controlstore.StatusRequest
			must(t, frame.ReadHeader(p, &req))
			_, err := p.Write([]byte{0, 0})
			must(t, err)
		}},
		{name: "answers nothing after a slow connection", connected: 6 * time.Second, serve: func(t *testing.T, p *peer) {
			var req controlstore.StatusRequest
			must(t, frame.ReadHeader(p, &req))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPatienceRig(t)
			slow := make(chan struct{})
			r.connecting = func(ctx context.Context) error {
				select {
				case <-slow:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			result := under(t, func(ctx context.Context) error {
				_, err := r.net.Ask(ctx, silentAddress, controlstore.StatusRequest{Kind: "report"})
				return err
			})
			must(t, r.air.BlockUntilDue(peertest.Context(t), testStart.Add(silenceLimit)))
			r.air.Advance(tc.connected)
			close(slow)
			p := r.answer()
			tc.serve(t, p)
			r.givesUp(p.wire, silenceLimit-tc.connected)
			wantSilent(t, result())
		})
	}
}

// contentObject is an object of four chunks of one letter.
func contentObject(letter string) controlstore.Object {
	return controlstore.Object{Kind: controlstore.KindRevision, Format: "test.v1", Data: bytes.Repeat([]byte(letter), 4*chunk)}
}

// noTemporaries checks that no part of an object stays in the content
// directory.
func (r *patienceRig) noTemporaries() {
	r.t.Helper()
	err := fs.WalkDir(os.DirFS(r.dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			r.t.Errorf("the content directory still holds %s", p)
		}
		return err
	})
	must(r.t, err)
}

// sentFor returns what one object takes on a content connection: the header
// and the data.
func sentFor(t *testing.T, header any, o controlstore.Object) []byte {
	t.Helper()
	var b bytes.Buffer
	must(t, frame.WriteHeader(&b, header))
	return append(b.Bytes(), o.Data...)
}

// takes reads from the peer's connection what has to be want.
func takes(t *testing.T, p io.Reader, want []byte) {
	t.Helper()
	got := make([]byte, len(want))
	_, err := io.ReadFull(p, got)
	must(t, err)
	if !bytes.Equal(got, want) {
		t.Fatalf("the peer got other bytes than the %d it should", len(want))
	}
}

// putting and getting are the requests to store and to send an object, and
// sending is the answer that comes before one.
func putting(o controlstore.Object) contentRequest {
	return contentRequest{Op: contentPut, Digest: o.Digest(), Kind: o.Kind, Format: o.Format, Size: int64(len(o.Data))}
}

func getting(o controlstore.Object) contentRequest {
	return contentRequest{Op: contentGet, Digest: o.Digest()}
}

func sending(o controlstore.Object) contentResponse {
	return contentResponse{Status: statusOK, Kind: o.Kind, Format: o.Format, Size: int64(len(o.Data))}
}

// pushes starts to store objects on the silent address, and fetches to get
// one from there.
func (r *patienceRig) pushes(objs ...controlstore.Object) (result func() error) {
	r.t.Helper()
	return under(r.t, func(ctx context.Context) error { return r.net.Push(ctx, silentAddress, objs) })
}

func (r *patienceRig) fetches(o controlstore.Object) (result func() error) {
	r.t.Helper()
	return under(r.t, func(ctx context.Context) error {
		return r.net.Fetch(ctx, silentAddress, o.Digest(), func(h controlstore.ObjectHeader, body io.Reader) error { return r.content.Write(o.Digest(), h, body) })
	})
}

// succeeds waits for the transfer that result is of, whose end the peer
// takes notice of.
func (r *patienceRig) succeeds(p *peer, result func() error) {
	r.t.Helper()
	go func() { _, _ = io.Copy(io.Discard, p) }()
	if err := result(); err != nil {
		r.t.Errorf("a transfer that took %s: %v", r.air.Since(testStart), err)
	}
}

// TestContentTransferEndsForSilentReplica: a transfer this replica began
// ends once the other one did nothing for 10 s.
func TestContentTransferEndsForSilentReplica(t *testing.T) {
	o := contentObject("a")
	pushed := sentFor(t, putting(o), o)
	push := func(r *patienceRig) func() error { return r.pushes(o) }
	fetch := func(r *patienceRig) func() error { return r.fetches(o) }
	for _, tc := range []struct {
		name  string
		start func(r *patienceRig) (result func() error)
		// serve is what the peer does, after a pause, before it goes silent.
		serve func(t *testing.T, p *peer)
	}{
		{name: "takes no object", start: push},
		{name: "takes half an object", start: push, serve: func(t *testing.T, p *peer) { takes(t, p, pushed[:len(pushed)/2]) }},
		{name: "confirms no object", start: push, serve: func(t *testing.T, p *peer) { takes(t, p, pushed) }},
		{name: "takes no request", start: fetch},
		{name: "answers no request", start: fetch, serve: func(t *testing.T, p *peer) { takes(t, p, sentFor(t, getting(o), controlstore.Object{})) }},
		{name: "sends half an object", start: fetch, serve: func(t *testing.T, p *peer) {
			takes(t, p, sentFor(t, getting(o), controlstore.Object{}))
			sent := sentFor(t, sending(o), o)
			_, err := p.Write(sent[:len(sent)/2])
			must(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPatienceRig(t)
			result := tc.start(r)
			p := r.answer()
			if tc.serve != nil {
				r.passes(p.wire, silenceLimit-tick)
				tc.serve(t, p)
			}
			r.givesUp(p.wire, silenceLimit)
			wantSilent(t, result())
			r.noTemporaries()
			if r.content.Has(o.Digest()) {
				t.Error("the replica holds an object it never got")
			}
		})
	}
}

// TestSlowContentTransferGoesOn: a transfer lasts as long as it takes while
// a chunk moves every 9 s.
func TestSlowContentTransferGoesOn(t *testing.T) {
	first, second := contentObject("a"), contentObject("b")
	t.Run("push", func(t *testing.T) {
		r := newPatienceRig(t)
		result := r.pushes(first, second)
		p := r.answer()
		for _, o := range []controlstore.Object{first, second} {
			for part := range slices.Chunk(sentFor(t, putting(o), o), chunk) {
				r.passes(p.wire, pause)
				takes(t, p, part)
			}
			r.passes(p.wire, pause)
			must(t, frame.WriteHeader(p, contentResponse{Status: statusOK}))
		}
		r.succeeds(p, result)
	})
	t.Run("fetch", func(t *testing.T) {
		r := newPatienceRig(t)
		result := r.fetches(first)
		p := r.answer()
		r.passes(p.wire, pause)
		takes(t, p, sentFor(t, getting(first), controlstore.Object{}))
		for part := range slices.Chunk(sentFor(t, sending(first), first), chunk) {
			r.passes(p.wire, pause)
			_, err := p.Write(part)
			must(t, err)
		}
		r.succeeds(p, result)
		if o, err := r.content.Get(first.Digest()); err != nil || !bytes.Equal(o.Data, first.Data) {
			t.Errorf("the fetched object has %d bytes, %v", len(o.Data), err)
		}
	})
}

// TestContentTransferWaitsForLivingReplica: while Raft hears the other
// replica, an object that one replica stores on another may rest for longer
// on either side. A replica that fetches one asks the next replica instead.
func TestContentTransferWaitsForLivingReplica(t *testing.T) {
	o := contentObject("a")
	pushed := sentFor(t, putting(o), o)
	t.Run("push that is long in being stored", func(t *testing.T) {
		r := newPatienceRig(t)
		result := r.pushes(o)
		p := r.answer()
		takes(t, p, pushed)
		r.lives(p.wire)
		must(t, frame.WriteHeader(p, contentResponse{Status: statusOK}))
		r.succeeds(p, result)
	})
	t.Run("push whose sender holds it back", func(t *testing.T) {
		r := newPatienceRig(t)
		p, _ := r.call(controlstore.ClassContent, 0)
		_, err := p.Write(pushed[:len(pushed)/2])
		must(t, err)
		r.lives(p.wire)
		_, err = p.Write(pushed[len(pushed)/2:])
		must(t, err)
		var resp contentResponse
		must(t, frame.ReadHeader(p, &resp))
		if resp.Status != statusOK || !r.content.Has(o.Digest()) {
			t.Errorf("the answer is %+v, and the object is held: %t", resp, r.content.Has(o.Digest()))
		}
	})
	t.Run("fetch", func(t *testing.T) {
		r := newPatienceRig(t)
		result := r.fetches(o)
		p := r.answer()
		takes(t, p, sentFor(t, getting(o), controlstore.Object{}))
		r.passes(p.wire, pause)
		r.net.HeardFrom("there")
		r.givesUp(p.wire, silenceLimit-pause)
		wantSilent(t, result())
	})
}

// TestServingEndsForSilentReplica: a connection another replica opened ends
// once that one did nothing for 10 s, whatever the connection was for.
func TestServingEndsForSilentReplica(t *testing.T) {
	const everything = 1 << 30
	pushed, held := contentObject("a"), contentObject("b")
	for _, tc := range []struct {
		name  string
		class controlstore.Class
		// takes is how many bytes the peer takes, and send what it sends,
		// before it goes silent.
		takes int64
		send  func(p io.Writer) error
	}{
		{"asks no status", controlstore.ClassStatus, everything, func(io.Writer) error { return nil }},
		{"asks half a status", controlstore.ClassStatus, everything, func(p io.Writer) error {
			_, err := p.Write([]byte{0, 0})
			return err
		}},
		{"asks for no content", controlstore.ClassContent, everything, func(io.Writer) error { return nil }},
		{"sends half an object", controlstore.ClassContent, everything, func(p io.Writer) error {
			if err := frame.WriteHeader(p, putting(pushed)); err != nil {
				return err
			}
			_, err := p.Write(pushed.Data[:len(pushed.Data)/2])
			return err
		}},
		{"takes half an object", controlstore.ClassContent, 2 * chunk, func(p io.Writer) error { return frame.WriteHeader(p, getting(held)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPatienceRig(t)
			must(t, r.content.Put(held))
			p, taken := r.call(tc.class, tc.takes)
			must(t, tc.send(p))
			if tc.takes != everything {
				<-taken
			}
			r.givesUp(p.wire, silenceLimit)
			peertest.WaitFor(t, "the replica to forget the connection", func() bool {
				r.net.mu.Lock()
				defer r.net.mu.Unlock()
				return len(r.net.links) == 0
			})
			if r.content.Has(pushed.Digest()) {
				t.Error("the replica holds an object it never got")
			}
			must(t, os.Remove(r.content.Path(held.Digest())))
			r.noTemporaries()
		})
	}
}

// TestForwardedRequestWaitsForLivingReplica: a forwarded request lasts as
// long as the other replica is heard from, on its connection or on Raft, and
// ends 10 s after the last word, on the follower that forwards it as on the
// leader that serves it.
func TestForwardedRequestWaitsForLivingReplica(t *testing.T) {
	forwards := func(t *testing.T, r *patienceRig) (net.Conn, *peer) {
		t.Helper()
		var conn net.Conn
		dialed := under(t, func(ctx context.Context) (err error) {
			conn, _, err = r.net.Dial(ctx, silentAddress, controlstore.ClassForward)
			return err
		})
		p := r.answer()
		must(t, dialed())
		return conn, p
	}
	serves := func(t *testing.T, r *patienceRig) (net.Conn, *peer) {
		t.Helper()
		p, _ := r.call(controlstore.ClassForward, 0)
		select {
		case conn := <-r.forwards:
			return conn, p
		case <-peertest.Context(t).Done():
			t.Fatal("the replica serves no forwarded request")
			return nil, nil
		}
	}
	// reads starts to wait for the peer's next byte, and writes for the peer
	// to take data.
	reads := func(t *testing.T, conn net.Conn) func() error {
		t.Helper()
		return under(t, func(context.Context) error {
			_, err := conn.Read(make([]byte, 1))
			return err
		})
	}
	writes := func(t *testing.T, conn net.Conn, data string) func() error {
		t.Helper()
		return under(t, func(context.Context) error {
			_, err := conn.Write([]byte(data))
			return err
		})
	}
	for _, side := range []struct {
		name string
		open func(t *testing.T, r *patienceRig) (net.Conn, *peer)
	}{{"follower", forwards}, {"leader", serves}} {
		for _, tc := range []struct {
			name string
			// waits starts what waits for the peer, and lives lets time pass
			// in which the peer is heard from, all but the last silent of the
			// 10 s.
			waits  func(t *testing.T, conn net.Conn) func() error
			lives  func(t *testing.T, r *patienceRig, conn net.Conn, p *peer)
			silent time.Duration
		}{
			{name: "sends nothing", waits: reads, silent: silenceLimit},
			{name: "takes nothing", waits: func(t *testing.T, conn net.Conn) func() error { return writes(t, conn, "part") }, silent: silenceLimit},
			{
				name: "heard on Raft", waits: reads, silent: silenceLimit,
				lives: func(_ *testing.T, r *patienceRig, _ net.Conn, p *peer) { r.lives(p.wire) },
			},
			{
				name: "another replica heard on Raft", waits: reads, silent: silenceLimit - pause,
				lives: func(_ *testing.T, r *patienceRig, _ net.Conn, p *peer) {
					r.passes(p.wire, pause)
					r.net.HeardFrom("elsewhere")
				},
			},
			{
				name: "takes what goes the other way", waits: reads, silent: silenceLimit,
				lives: func(t *testing.T, r *patienceRig, conn net.Conn, p *peer) {
					for range 6 {
						r.passes(p.wire, pause)
						sent := writes(t, conn, "part")
						takes(t, p, []byte("part"))
						must(t, sent())
					}
				},
			},
		} {
			t.Run(side.name+": "+tc.name, func(t *testing.T) {
				r := newPatienceRig(t)
				conn, p := side.open(t, r)
				result := tc.waits(t, conn)
				if tc.lives != nil {
					tc.lives(t, r, conn, p)
				}
				r.givesUp(p.wire, tc.silent)
				if err := result(); !errors.Is(err, controlstore.ErrSilent) {
					t.Errorf("the wait ends with %v, want %v", err, controlstore.ErrSilent)
				}
				// The connection has ended for good.
				if err := writes(t, conn, "more")(); !errors.Is(err, controlstore.ErrSilent) {
					t.Errorf("a write after that ends with %v, want %v", err, controlstore.ErrSilent)
				}
			})
		}
	}
}

// feed has a peer open the relay feed of the replica, and returns both ends.
// The peer takes everything that is sent to it.
func (r *patienceRig) feed() (net.Conn, *peer) {
	r.t.Helper()
	p, _ := r.call(controlstore.ClassFeed, 1<<30)
	select {
	case conn := <-r.forwards:
		return conn, p
	case <-peertest.Context(r.t).Done():
		r.t.Fatal("the replica serves no feed")
		return nil, nil
	}
}

// TestFeedEndsForSilentRelay: what a replica sends on the relay feed tells
// nothing of the relay, since it may have gone no further than the replica's
// host. Only what the relay says does, and its feed ends 10 s after the last
// word.
func TestFeedEndsForSilentRelay(t *testing.T) {
	r := newPatienceRig(t)
	conn, p := r.feed()
	hears := func() func() error {
		return under(t, func(context.Context) error {
			_, err := conn.Read(make([]byte, 1))
			return err
		})
	}
	sends := func() {
		t.Helper()
		if _, err := conn.Write([]byte("beat")); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		word := hears()
		r.passes(p.wire, pause)
		sends()
		_, err := p.Write([]byte("x"))
		must(t, err)
		must(t, word())
	}
	word := hears()
	r.passes(p.wire, pause)
	sends()
	r.givesUp(p.wire, silenceLimit-pause)
	if err := word(); !errors.Is(err, controlstore.ErrSilent) {
		t.Errorf("the feed ends with %v, want %v", err, controlstore.ErrSilent)
	}
}

// TestFeedTellsThatRelayLives: a relay that is heard on its feed may rest over
// an object for longer than 10 s.
func TestFeedTellsThatRelayLives(t *testing.T) {
	o := contentObject("a")
	r := newPatienceRig(t)
	must(t, r.content.Put(o))
	conn, feed := r.feed()
	fetch, taken := r.call(controlstore.ClassContent, 2*chunk)
	must(t, frame.WriteHeader(fetch, getting(o)))
	<-taken
	for range 6 {
		word := under(t, func(context.Context) error {
			_, err := conn.Read(make([]byte, 1))
			return err
		})
		r.passes(fetch.wire, pause)
		_, err := feed.Write([]byte("x"))
		must(t, err)
		must(t, word())
	}
	r.givesUp(fetch.wire, silenceLimit)
}

// TestContentToFetchAlone: a peer that may store nothing is refused a put,
// and nothing of it stays. It fetches what is there, and learns of the rest
// that it is not.
func TestContentToFetchAlone(t *testing.T) {
	held, stranger := contentObject("a"), contentObject("b")
	r := newPatienceRig(t)
	must(t, r.content.Put(held))
	near, far := net.Pipe()
	t.Cleanup(func() { _ = far.Close() })
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer func() { _ = near.Close() }()
		ServeContent(t.Context(), &controlstore.PeerConn{Conn: near}, Content{
			Get: func(_ context.Context, d controlstore.Digest) (controlstore.Object, error) { return r.content.Get(d) },
		})
	}()
	var resp contentResponse
	must(t, frame.WriteHeader(far, getting(stranger)))
	must(t, frame.ReadHeader(far, &resp))
	if resp != (contentResponse{Status: statusMissing}) {
		t.Errorf("the answer for an object that is not there is %+v", resp)
	}
	must(t, frame.WriteHeader(far, getting(held)))
	resp = contentResponse{}
	must(t, frame.ReadHeader(far, &resp))
	takes(t, far, held.Data)
	if resp != sending(held) {
		t.Errorf("the answer for an object that is there is %+v", resp)
	}
	must(t, frame.WriteHeader(far, putting(stranger)))
	resp = contentResponse{}
	must(t, frame.ReadHeader(far, &resp))
	if resp.Status != statusError {
		t.Errorf("the answer to a put is %+v", resp)
	}
	<-served
	if r.content.Has(stranger.Digest()) {
		t.Error("the replica holds an object that the peer may not store")
	}
}
