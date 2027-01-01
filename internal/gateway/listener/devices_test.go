// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package listener

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/reuseport"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// device is a connection as Devices got it.
type device struct {
	rec  *Conn
	conn net.Conn
}

// fakeDevices answers each device with what it sends, until the device goes, Shutdown
// is called or its context ends.
type fakeDevices struct {
	served chan device
	// cut has an element for each connection that ended with its context.
	cut chan struct{}
	// faulty has Serve panic, and busy has Shutdown find messages that do not end.
	faulty, busy atomic.Bool

	mu   sync.Mutex
	open map[net.Conn]struct{}
	wg   sync.WaitGroup
}

func newFakeDevices() *fakeDevices {
	return &fakeDevices{served: make(chan device, 64), cut: make(chan struct{}, 64), open: make(map[net.Conn]struct{})}
}

func (d *fakeDevices) Serve(ctx context.Context, rec *Conn, conn net.Conn) {
	if d.faulty.Load() {
		panic("a fault with this device")
	}
	d.wg.Add(1)
	defer d.wg.Done()
	d.mu.Lock()
	d.open[conn] = struct{}{}
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.open, conn)
	}()
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() {
		d.cut <- struct{}{}
		_ = rec.Close()
	})
	defer stop()
	d.served <- device{rec, conn}
	if tc, ok := conn.(*tls.Conn); ok && tc.HandshakeContext(ctx) != nil {
		return
	}
	_, _ = io.Copy(conn, conn)
}

func (d *fakeDevices) Shutdown(ctx context.Context) error {
	if d.busy.Load() {
		<-ctx.Done()
		return ctx.Err()
	}
	d.mu.Lock()
	for c := range d.open {
		_, _ = io.WriteString(c, "bye\n")
		_ = c.Close()
	}
	d.mu.Unlock()
	d.wg.Wait()
	return nil
}

// serving has the Set serve devices with d.
func serving(d Devices) func(*Options) { return func(o *Options) { o.Devices = d } }

// mqttListener returns the mqtt listener devices on a free port, with room for most of them.
func mqttListener(most int) *snapshot.Listener {
	return &snapshot.Listener{
		Name: "devices", Protocol: v1alpha1.ListenerProtocolMQTT, MQTT: &snapshot.ListenerMQTT{MaxConnections: most},
	}
}

// mqttsListener returns an mqtts listener on a free port with room for most devices.
func mqttsListener(name string, most int, mtls bool, certs ...snapshot.Certificate) *snapshot.Listener {
	l := httpsListener(name, mtls, certs...)
	l.Protocol, l.MQTT = v1alpha1.ListenerProtocolMQTTS, &snapshot.ListenerMQTT{MaxConnections: most}
	return l
}

// echo sends line and reports whether the other side answers with it.
func (c *rawConn) echo(t *testing.T, line string) bool {
	t.Helper()
	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, line+"\n"); err != nil {
		return false
	}
	got, err := c.br.ReadString('\n')
	return err == nil && got == line+"\n"
}

// counted fails the test unless m has these connections under mqtt: open ones,
// accepted ones, refused ones and failed TLS handshakes, and none under another
// protocol.
func (f *fakeMetrics) counted(t *testing.T, open, accepted, refused, failed int64) {
	t.Helper()
	got := [4]int64{
		f.openConns(emit.ProtoMQTT), f.count(emit.ProtoMQTT, emit.ConnAccepted),
		f.count(emit.ProtoMQTT, emit.ConnRefused), f.count(emit.ProtoMQTT, emit.ConnTLSFailure),
	}
	if want := [4]int64{open, accepted, refused, failed}; got != want {
		t.Errorf("open, accepted, refused, failed under mqtt = %v, want %v", got, want)
	}
	for p := range emit.NumProtocols {
		if p == emit.ProtoMQTT {
			continue
		}
		if n := f.openConns(p); n != 0 {
			t.Errorf("%d connections are open under protocol %d, want all of them under mqtt", n, p)
		}
		for r := range emit.NumConnResults {
			if n := f.count(p, r); n != 0 {
				t.Errorf("result %d of protocol %d counts %d connections, want all of them under mqtt", r, p, n)
			}
		}
	}
}

// TestDeviceConnection: the connection of an mqtt listener goes to Devices with its
// record, which has what the listener serves devices with. It is open from the
// start, and accepted with its first bytes, or as it closes where none came.
func TestDeviceConnection(t *testing.T) {
	d, m := newFakeDevices(), newFakeMetrics()
	l := mqttListener(10)
	l.Metrics = m.m
	h := newHarness(t, serving(d), func(o *Options) { o.ConnStripe = func() emit.Stripe { return 7 } })
	h.activate(t, snap(l, httpListener("web", 0)), nil)
	addr := h.addr(t, "devices")

	c := dialRaw(t, addr, nil)
	got := recv(t, "the connection of a device", d.served)
	if got.conn != net.Conn(got.rec) {
		t.Errorf("the connection is %T, want the record itself on a listener without TLS", got.conn)
	}
	if got.rec.Listener() != "devices" || got.rec.MQTT() != l.MQTT || got.rec.Stripe() != 7 || got.rec.Metrics() != m.m {
		t.Errorf("record of %q with settings %p, stripe %d, want that of the listener with %p and stripe 7",
			got.rec.Listener(), got.rec.MQTT(), got.rec.Stripe(), l.MQTT)
	}
	if peer := got.rec.Peer().String(); peer != c.LocalAddr().String() {
		t.Errorf("peer = %s, want %s", peer, c.LocalAddr())
	}
	m.counted(t, 1, 0, 0, 0)
	if !c.echo(t, "first") || !c.echo(t, "second") {
		t.Fatal("the device got no answer")
	}
	m.counted(t, 1, 1, 0, 0)
	_ = c.Close()
	waitFor(t, "the connection to leave", func() bool { return m.openConns(emit.ProtoMQTT) == 0 })

	silent := dialRaw(t, addr, nil)
	recv(t, "the connection of a silent device", d.served)
	_ = silent.Close()
	waitFor(t, "the silent connection to leave", func() bool { return m.openConns(emit.ProtoMQTT) == 0 })
	m.counted(t, 0, 2, 0, 0)

	web := dialRaw(t, h.addr(t, "web"), nil)
	if r := web.mustRoundTrip(t); field(r.body, 1) != "web" {
		t.Errorf("the http listener beside it answers %q", r.body)
	}
}

// TestDeviceOverTLS: Devices gets the connection of an mqtts listener before its TLS
// handshake, which has the certificates, the request for one of the client and the
// metrics of an https listener, and agrees on mqtt alone: a client of HTTP does not
// get in.
func TestDeviceOverTLS(t *testing.T) {
	p, d, m := newTestPKI(t), newFakeDevices(), newFakeMetrics()
	l := mqttsListener("devices", 10, true, p.cert(t, "devices", "127.0.0.1"))
	l.Metrics = m.m
	h := newHarness(t, serving(d))
	h.activate(t, snap(l), p.secrets)
	addr := h.addr(t, "devices")

	raw := dialRaw(t, addr, nil)
	got := recv(t, "a connection whose client has said nothing yet", d.served)
	if _, ok := got.conn.(*tls.Conn); !ok {
		t.Fatalf("the connection is %T, want TLS over the record", got.conn)
	}
	m.counted(t, 1, 0, 0, 0)
	cfg := &tls.Config{
		RootCAs: p.roots(), ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12,
		NextProtos: []string{tlsconf.ProtoMQTT}, Certificates: []tls.Certificate{p.client(t)},
	}
	c := overTLS(raw, cfg)
	if !c.echo(t, "hello") {
		t.Fatal("the device got no answer over TLS")
	}
	st := c.Conn.(*tls.Conn).ConnectionState()
	if st.NegotiatedProtocol != tlsconf.ProtoMQTT {
		t.Errorf("ALPN agreed on %q, want mqtt", st.NegotiatedProtocol)
	}
	if !got.rec.ClientCertRequested() || len(got.conn.(*tls.Conn).ConnectionState().PeerCertificates) != 1 {
		t.Error("the handshake did not ask the device for its certificate, want the mode of auth.mtls")
	}
	waitFor(t, "the handshake to count", func() bool { return m.count(emit.ProtoMQTT, emit.ConnAccepted) == 1 })
	if n := m.handshake.n.Load(); n != 1 {
		t.Errorf("handshake observations = %d, want 1", n)
	}
	m.counted(t, 1, 1, 0, 0)

	web := tls.Dialer{Config: &tls.Config{RootCAs: p.roots(), MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}}}
	if c, err := web.DialContext(t.Context(), "tcp", addr); err == nil {
		_ = c.Close()
		t.Error("a client that speaks HTTP alone got in")
	}
	waitFor(t, "the failed handshake to count", func() bool { return m.count(emit.ProtoMQTT, emit.ConnTLSFailure) == 1 })
	waitFor(t, "its connection to leave", func() bool { return m.openConns(emit.ProtoMQTT) == 1 })
	m.counted(t, 1, 1, 0, 1)
}

// overTLS returns the client side of a TLS connection over raw.
func overTLS(raw *rawConn, cfg *tls.Config) *rawConn {
	tc := tls.Client(raw.Conn, cfg)
	c := *raw
	c.Conn = tc
	c.br.Reset(tc)
	return &c
}

// TestDeviceTLSReload: a Hot Reload that changes the certificates of an mqtts
// listener, or whether it asks for one of the client, reaches the handshakes that
// follow. The connections that are open stay: Devices ends them.
func TestDeviceTLSReload(t *testing.T) {
	p, d := newTestPKI(t), newFakeDevices()
	h := newHarness(t, serving(d))
	h.activate(t, snap(mqttsListener("devices", 10, false, p.cert(t, "first", "127.0.0.1"))), p.secrets)
	addr := h.addr(t, "devices")
	cfg := &tls.Config{
		RootCAs: p.roots(), ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12,
		NextProtos: []string{tlsconf.ProtoMQTT}, Certificates: []tls.Certificate{p.client(t)},
	}
	before := overTLS(dialRaw(t, addr, nil), cfg)
	if !before.echo(t, "hello") {
		t.Fatal("no answer before the Hot Reload")
	}
	if recv(t, "the first connection", d.served).rec.ClientCertRequested() {
		t.Error("the listener asked for a certificate, want none without auth.mtls")
	}

	h.activate(t, snap(mqttsListener("devices", 10, true, p.cert(t, "second", "127.0.0.1"))), p.secrets)
	after := overTLS(dialRaw(t, addr, nil), cfg)
	if !after.echo(t, "hello") {
		t.Fatal("no answer after the Hot Reload")
	}
	if !recv(t, "the second connection", d.served).rec.ClientCertRequested() {
		t.Error("the listener asked for no certificate, want one with auth.mtls")
	}
	if cn := after.Conn.(*tls.Conn).ConnectionState().PeerCertificates[0].Subject.CommonName; cn != "second" {
		t.Errorf("certificate after the Hot Reload: %q, want second", cn)
	}
	if !before.echo(t, "still there") {
		t.Error("the Hot Reload ended a connection, want that left to Devices")
	}
}

// TestDevicePlaces: a connection beyond mqtt.maxConnections is closed before its TLS
// handshake and counts as refused. A connection that closes gives its place to the
// next one, and a Hot Reload that changes the number ends none.
func TestDevicePlaces(t *testing.T) {
	p, d, m := newTestPKI(t), newFakeDevices(), newFakeMetrics()
	cert := p.cert(t, "devices", "127.0.0.1")
	with := func(most int) *snapshot.Snapshot {
		l := mqttsListener("devices", most, false, cert)
		l.Metrics = m.m
		return snap(l)
	}
	h := newHarness(t, serving(d))
	h.activate(t, with(2), p.secrets)
	addr := h.addr(t, "devices")
	cfg := &tls.Config{RootCAs: p.roots(), ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12, NextProtos: []string{tlsconf.ProtoMQTT}}
	enter := func(what string) *rawConn {
		t.Helper()
		c := overTLS(dialRaw(t, addr, nil), cfg)
		if !c.echo(t, "hello") {
			t.Fatalf("%s got no answer", what)
		}
		recv(t, what, d.served)
		return c
	}
	refuse := func(what string, n int64) {
		t.Helper()
		if !dialRaw(t, addr, nil).closedByPeer(t) {
			t.Fatalf("%s is still open, want it closed before its handshake", what)
		}
		if got := m.count(emit.ProtoMQTT, emit.ConnRefused); got != n {
			t.Errorf("%s: %d refused, want %d", what, got, n)
		}
	}

	first, second := enter("the first device"), enter("the second device")
	refuse("the third device", 1)
	_ = first.Close()
	waitFor(t, "the first device to leave", func() bool { return m.openConns(emit.ProtoMQTT) == 1 })
	third := enter("a device in the place of the first")

	h.activate(t, with(1), p.secrets)
	if !second.echo(t, "on") || !third.echo(t, "on") {
		t.Error("a lower limit ended a connection")
	}
	refuse("a device above the lower limit", 2)
	_ = second.Close()
	waitFor(t, "the second device to leave", func() bool { return m.openConns(emit.ProtoMQTT) == 1 })
	refuse("a device at the lower limit", 3)

	h.activate(t, with(2), p.secrets)
	enter("a device under the limit as it is again")
	if n := len(d.served); n != 0 {
		t.Errorf("Devices got %d connections that were refused", n)
	}
	waitFor(t, "every handshake to count", func() bool { return m.count(emit.ProtoMQTT, emit.ConnAccepted) == 4 })
	m.counted(t, 2, 4, 3, 0)
}

// TestDeviceProxyProtocol: proxyProtocol gives a device the address that the header
// before its CONNECT has. A connection without the header is refused.
func TestDeviceProxyProtocol(t *testing.T) {
	d, m := newFakeDevices(), newFakeMetrics()
	l := mqttListener(10)
	l.ProxyProtocol, l.Metrics = true, m.m
	h := newHarness(t, serving(d))
	h.activate(t, snap(l), nil)
	addr := h.addr(t, "devices")

	src := netip.MustParseAddrPort("192.0.2.10:4321")
	c := dialRaw(t, addr, proxyV2(src, netip.MustParseAddrPort("198.51.100.1:1883")))
	rec := recv(t, "the connection behind a proxy", d.served).rec
	if !c.echo(t, "hello") {
		t.Error("the device behind a proxy got no answer")
	}
	if got := rec.Peer(); got != src {
		t.Errorf("peer = %v, want the source in the header %v", got, src)
	}
	bare := dialRaw(t, addr, nil)
	if bare.echo(t, "hello, without a header") {
		t.Error("a connection without the header got an answer")
	}
	waitFor(t, "the refusal to count", func() bool { return m.count(emit.ProtoMQTT, emit.ConnRefused) == 1 })
	waitFor(t, "the refused connection to leave", func() bool { return m.openConns(emit.ProtoMQTT) == 1 })
	m.counted(t, 1, 1, 1, 0)
}

// TestDevicesShareTheCeiling: the connections of devices count against the ceiling of
// the Node beside those of HTTP clients, and one at the ceiling waits as theirs do.
func TestDevicesShareTheCeiling(t *testing.T) {
	d, limiter := newFakeDevices(), admission.NewConnLimiter(2)
	h := newHarness(t, serving(d), func(o *Options) { o.Conns = limiter })
	h.activate(t, snap(mqttListener(10), httpListener("web", 0)), nil)
	web := dialRaw(t, h.addr(t, "web"), nil)
	web.mustRoundTrip(t)
	first := dialRaw(t, h.addr(t, "devices"), nil)
	if !first.echo(t, "hello") {
		t.Fatal("the first device got no answer")
	}
	recv(t, "the first device", d.served)
	if n := limiter.Open(); n != 2 {
		t.Fatalf("open connections of the Node = %d, want 2", n)
	}
	second := dialRaw(t, h.addr(t, "devices"), nil)
	answered := make(chan bool, 1)
	go func() { answered <- second.echo(t, "hello") }()
	_ = web.Close()
	if !recv(t, "the answer to the second device", answered) {
		t.Error("the device that waited at the ceiling got no answer once a client had left")
	}
}

// TestDeviceListenerReload: a Hot Reload that keeps the identity of an mqtt listener
// keeps its socket and its connections, whose records keep what they began with. Those
// that follow have the settings and the metrics of the Revision.
func TestDeviceListenerReload(t *testing.T) {
	d := newFakeDevices()
	h := newHarness(t, serving(d))
	old := mqttListener(10)
	h.activate(t, snap(old), nil)
	ep, addr := h.endpoint(t, "devices"), h.addr(t, "devices")
	before := dialRaw(t, addr, nil)
	kept := recv(t, "the first connection", d.served).rec

	next, m := mqttListener(20), newFakeMetrics()
	next.Metrics = m.m
	h.activate(t, snap(next), nil)
	if h.endpoint(t, "devices") != ep {
		t.Fatal("a listener with the same identity got another endpoint")
	}
	if !before.echo(t, "hello") {
		t.Error("the Hot Reload ended a connection")
	}
	if kept.MQTT() != old.MQTT {
		t.Error("the record of an open connection changed with the Hot Reload")
	}
	after := dialRaw(t, addr, nil)
	if got := recv(t, "the second connection", d.served).rec; got.MQTT() != next.MQTT {
		t.Error("a connection after the Hot Reload has the settings from before it")
	}
	if !after.echo(t, "hello") {
		t.Error("no answer after the Hot Reload")
	}
	m.counted(t, 1, 1, 0, 0)
}

// TestRemovedDeviceListener: a listener that a Revision takes away accepts no device
// after the swap. Those that it has are for Devices to end.
func TestRemovedDeviceListener(t *testing.T) {
	d := newFakeDevices()
	h := newHarness(t, serving(d))
	h.activate(t, snap(mqttListener(10), httpListener("web", 0)), nil)
	addr := h.addr(t, "devices")
	c := dialRaw(t, addr, nil)
	recv(t, "the connection", d.served)
	h.activate(t, snap(httpListener("web", 0)), nil)
	if !refused(t, addr) {
		t.Error("the listener accepted a device after it was taken away")
	}
	if !c.echo(t, "hello") {
		t.Error("the Set ended the connection of a device, want that left to Devices")
	}
}

// TestReplacedDeviceListener: an mqtt listener that is replaced on its port accepts
// for the Linger, and its devices keep their connections beyond that, until Devices
// ends them.
func TestReplacedDeviceListener(t *testing.T) {
	if !reuseport.SharedPorts() {
		t.Skip("this platform cannot bind a second socket on a port")
	}
	d := newFakeDevices()
	h := newHarness(t, serving(d), func(o *Options) { o.Steer = reuseport.Steering() })
	first := mqttListener(10)
	h.activate(t, snap(first), nil)
	old, addr := h.endpoint(t, "devices"), h.addr(t, "devices")
	c := dialRaw(t, addr, nil)
	recv(t, "the connection", d.served)

	next := mqttListener(10)
	next.Port, next.ProxyProtocol = portOf(t, addr), true
	h.activate(t, snap(next), nil)
	h.clk.Advance(Linger)
	recv(t, "the replaced socket to close", old.stopped)
	if !c.echo(t, "hello") {
		t.Error("the Linger ended the connection of a device")
	}
	dialRaw(t, addr, proxyV2(netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("192.0.2.2:2")))
	if got := recv(t, "a connection to the new socket", d.served).rec; got.MQTT() != next.MQTT {
		t.Error("the new socket serves with the settings of the old one")
	}
}

// TestDevicesOverADrain: StopAccepting and the waves of a Drain leave the devices
// alone. Shutdown has Devices end them and waits for that. At its deadline it cuts
// those that are left.
func TestDevicesOverADrain(t *testing.T) {
	for _, tt := range []struct {
		name string
		busy bool
	}{{name: "in time"}, {name: "at the deadline", busy: true}} {
		t.Run(tt.name, func(t *testing.T) {
			d, m := newFakeDevices(), newFakeMetrics()
			d.busy.Store(tt.busy)
			l := mqttListener(10)
			l.Metrics = m.m
			h := newHarness(t, serving(d))
			h.activate(t, snap(l), nil)
			addr := h.addr(t, "devices")
			c := dialRaw(t, addr, nil)
			if !c.echo(t, "hello") {
				t.Fatal("no answer before the Drain")
			}
			h.set.StopAccepting()
			for i := range Shards {
				h.set.ShutdownShard(i)
			}
			if !refused(t, addr) {
				t.Error("the listener accepts after StopAccepting")
			}
			if !c.echo(t, "still there") {
				t.Fatal("a wave of the Drain ended the connection of a device")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.busy {
				cancel()
			}
			err := h.set.Shutdown(ctx)
			if !tt.busy {
				if line, rerr := c.br.ReadString('\n'); err != nil || line != "bye\n" || rerr != nil {
					t.Errorf("Shutdown = %v, and the device hears %q, %v, want nil and the goodbye of Devices", err, line, rerr)
				}
				if n := len(d.cut); n != 0 {
					t.Errorf("%d connections were cut, want none in time", n)
				}
			} else {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("Shutdown at the deadline = %v, want context.Canceled", err)
				}
				recv(t, "the connection to be cut", d.cut)
				if !c.closedByPeer(t) {
					t.Error("the connection is open after the deadline")
				}
			}
			waitFor(t, "the connection to leave", func() bool { return m.openConns(emit.ProtoMQTT) == 0 })
		})
	}
}

// TestCloseCutsDevices: Close ends every connection of a device at once and returns
// when Devices is done with them.
func TestCloseCutsDevices(t *testing.T) {
	d := newFakeDevices()
	h := newHarness(t, serving(d))
	h.activate(t, snap(mqttListener(10)), nil)
	c := dialRaw(t, h.addr(t, "devices"), nil)
	recv(t, "the connection", d.served)
	if err := h.set.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	d.mu.Lock()
	left := len(d.open)
	d.mu.Unlock()
	if left != 0 {
		t.Errorf("Devices serves %d connections after Close", left)
	}
	if !c.closedByPeer(t) {
		t.Error("the connection is open after Close")
	}
}

// TestDevicePanicEndsItsConnection: a panic over one device closes its connection,
// gives its place back and leaves the listener serving.
func TestDevicePanicEndsItsConnection(t *testing.T) {
	d, m := newFakeDevices(), newFakeMetrics()
	var log bytes.Buffer
	l := mqttListener(1)
	l.Metrics = m.m
	h := newHarness(t, serving(d), func(o *Options) { o.Logger = slog.New(slog.NewTextHandler(&log, nil)) })
	h.activate(t, snap(l), nil)
	addr := h.addr(t, "devices")
	d.faulty.Store(true)
	if !dialRaw(t, addr, nil).closedByPeer(t) {
		t.Error("the connection outlived the panic")
	}
	waitFor(t, "the connection to leave", func() bool { return m.openConns(emit.ProtoMQTT) == 0 })
	d.faulty.Store(false)
	if !dialRaw(t, addr, nil).echo(t, "hello") {
		t.Error("the next device got no answer")
	}
	_ = h.set.Close()
	if s := log.String(); !strings.Contains(s, "listener device connection panicked") || !strings.Contains(s, "a fault with this device") {
		t.Errorf("the log has no record of the panic: %s", s)
	}
}

// TestDevicesNeeded: a Revision with a listener of devices is refused by a Set that
// has nobody to serve them, and where nothing says how to serve them.
func TestDevicesNeeded(t *testing.T) {
	bare := mqttListener(10)
	bare.MQTT = nil
	for _, tt := range []struct {
		name string
		mod  func(*Options)
		next *snapshot.Listener
	}{
		{name: "nobody serves", mod: func(*Options) {}, next: mqttListener(10)},
		{name: "no settings", mod: serving(newFakeDevices()), next: bare},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.mod)
			_, err := h.set.Prepare(t.Context(), snap(tt.next), nil)
			if code, _ := errcode.CodeOf(err); code != "RZ-CFG-005" {
				t.Errorf("Prepare = %v, want RZ-CFG-005", err)
			}
		})
	}
	t.Run("no settings any more", func(t *testing.T) {
		h := newHarness(t, serving(newFakeDevices()))
		h.activate(t, snap(mqttListener(10)), nil)
		_, err := h.set.Prepare(t.Context(), snap(bare), nil)
		if code, _ := errcode.CodeOf(err); code != "RZ-CFG-005" {
			t.Errorf("Prepare = %v, want RZ-CFG-005", err)
		}
	})
}

// TestDeviceHops: an mqtt listener is a cleartext client hop, as an http listener is,
// and an mqtts listener is none.
func TestDeviceHops(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t, serving(newFakeDevices()))
	h.activate(t, snap(
		mqttListener(10), mqttsListener("secure", 10, false, p.cert(t, "secure", "127.0.0.1")), httpListener("web", 0),
	), p.secrets)
	if n := h.status.hops.Load(); n != 2 {
		t.Errorf("cleartext client hops = %d, want those of the mqtt and the http listener", n)
	}
}
