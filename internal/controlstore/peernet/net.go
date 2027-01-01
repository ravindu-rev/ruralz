// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package peernet is port 8092 of Ruralz Control as every Control Store
// driver has it: mutual TLS between the processes of a deployment, one class
// per connection, who may open which class, how long one process waits for
// another, how much one sends another per second, and the exchanges of the
// status and the content class
// (docs/architecture/04-control-plane-and-gitops.md "Replica roles",
// docs/adr/0006-control-store-raft-boltdb.md "Transport").
//
// The Raft driver lays the connections of hashicorp/raft on top of it. The
// PostgreSQL driver, whose replicas speak through the database, opens it for
// regional relays alone, and a relay only dials.
package peernet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// TLSSource supplies this process's 8092 credentials, read at every
// handshake so a renewed peer certificate applies to new connections.
type TLSSource interface {
	// Certificate returns the peer certificate, issued by the peer CA with
	// the identity of this process and its advertised host, and its key.
	Certificate() (*tls.Certificate, error)
	// PeerCAs returns the peer CA pool. It never holds the Node CA, so a
	// Node key opens no class (TB-11).
	PeerCAs() *x509.CertPool
}

// StaticTLS is a TLSSource with fixed credentials.
type StaticTLS struct {
	Cert tls.Certificate
	Pool *x509.CertPool
}

// Certificate returns the certificate.
func (s StaticTLS) Certificate() (*tls.Certificate, error) { return &s.Cert, nil }

// PeerCAs returns the pool.
func (s StaticTLS) PeerCAs() *x509.CertPool { return s.Pool }

// ErrClosed reports a closed Net.
var ErrClosed = errors.New("controlstore: 8092 is closed")

// farewell is how long the feed of a relay that the committed state refuses
// still lasts (target). Its handler tells the relay meanwhile why it ends, so
// that a removed relay ends its service at once and not as one that lost its
// replica.
const farewell = 500 * time.Millisecond

// Handlers are the handlers of the classes that a listener serves, by the
// role that may open them here. A caller that joins has the role "".
type Handlers map[controlstore.Role]map[controlstore.Class]controlstore.Handler

// Config configures a Net.
type Config struct {
	// Listener is the bound 8092 listener, which Close closes. A process
	// that only dials has none.
	Listener net.Listener
	// Dial opens the TCP connections to other processes; nil is a
	// net.Dialer.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// AnyReplica is true on a relay. What it dials need not be the address that
	// a replica advertised: a load balancer may lead there to any replica of the
	// deployment, and to another one each time. So the certificate says who
	// answers, and its host is not compared with what was dialed.
	AnyReplica bool
	// TLS supplies the peer certificate and the peer CA pool.
	TLS TLSSource
	// Clock judges the validity of certificates. A connection ends with the
	// certificate that its peer presented.
	Clock clock.Clock
	// PeerClock times the waits for other processes and what they are sent.
	PeerClock clock.Clock
	Logger    *slog.Logger
	// Authorize says why the committed state refuses a peer, which this process
	// dialed at address or which connects from there: nil for one that it
	// admits. The handler of the relay feed asks the state itself, so that it can
	// answer a refused relay within farewell.
	Authorize func(peer controlstore.PeerIdentity, address string) error
	// Changed returns a channel that is closed once the committed state
	// changes. The peers of the open connections are then authorized again.
	// Nil where no state changes what Authorize says.
	Changed func() <-chan struct{}
	// Handlers serve the connections that other processes open.
	Handlers Handlers
}

// Net is this process's side of 8092: TLS 1.3 only, one class per connection
// named by ALPN, every class but Join behind a verified peer certificate, and
// each class authorized by the role of the certificate and by what the
// committed state says of its server ID. Its methods are safe for concurrent
// use.
type Net struct {
	cfg     Config
	log     *slog.Logger
	clk     clock.Clock
	budgets *budgets

	ctx    context.Context
	cancel context.CancelFunc
	// wg is what Close waits for and Run watches. A panic in it is one of the whole
	// process, but one in the service of a connection ends that connection alone.
	wg goroutine.Group

	mu     sync.Mutex
	links  map[net.Conn]*link
	closed bool
	// heard is when each peer was last heard from on a connection of Raft or
	// of the relay feed.
	heard map[controlstore.ServerID]time.Time
}

// link is what is known of an open connection.
type link struct {
	peer    controlstore.PeerIdentity
	address string
	// until is when the certificate that the peer presented ends, and expiry the
	// timer that closes the connection then.
	until  time.Time
	expiry clock.Timer
	// answered is true for a request that the peer forwarded here. It ends
	// with its answer, also once the peer is refused.
	answered bool
	// feed is true for the feed that this process gives a relay, and ending is
	// the timer that closes it once the relay is refused.
	feed   bool
	ending clock.Timer
}

// New returns the Net of cfg. It accepts nothing until Start, so no handler
// runs before what it serves exists.
func New(cfg Config) *Net {
	if cfg.Dial == nil {
		cfg.Dial = (&net.Dialer{}).DialContext
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Net{
		cfg: cfg, log: cfg.Logger, clk: cfg.PeerClock, budgets: newBudgets(cfg.PeerClock, PeerRate), ctx: ctx, cancel: cancel,
		links: map[net.Conn]*link{}, heard: map[controlstore.ServerID]time.Time{},
	}
}

// Start begins to accept connections, and to end those of peers that the
// committed state refuses.
func (n *Net) Start() {
	if n.cfg.Listener != nil {
		n.Go(n.serve)
	}
	if n.cfg.Changed != nil {
		n.Go(n.watch)
	}
}

// Run watches the goroutines of the Net, those that Go started included, until ctx
// ends: a panic of one goes on in Run. They end with Close, not with ctx.
func (n *Net) Run(ctx context.Context) { n.wg.Watch(ctx) }

// Go runs f, which Close waits for; false once closed.
func (n *Net) Go(f func()) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return false
	}
	n.wg.Go(f)
	return true
}

// serverConfig is the per-connection TLS configuration: exactly one class,
// the current certificate and peer CA pool, and a required client certificate
// except for Join.
func (n *Net) serverConfig(hello *tls.ClientHelloInfo) (*tls.Config, error) {
	if len(hello.SupportedProtos) != 1 {
		return nil, fmt.Errorf("controlstore: an 8092 connection names exactly one class, not %d", len(hello.SupportedProtos))
	}
	class := controlstore.Class(hello.SupportedProtos[0])
	if !slices.Contains(controlstore.Classes(), class) {
		return nil, fmt.Errorf("controlstore: unknown 8092 class %q", class)
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		NextProtos: []string{string(class)},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return n.cfg.TLS.Certificate()
		},
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  n.cfg.TLS.PeerCAs(),
		Time:       n.cfg.Clock.Now,
	}
	if class == controlstore.ClassJoin {
		// Only Join takes a token without a client certificate; a given
		// one still verifies against the peer CA.
		cfg.ClientAuth = tls.VerifyClientCertIfGiven
	}
	return cfg, nil
}

// serve accepts connections until the Net closes.
func (n *Net) serve() {
	base := &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, GetConfigForClient: n.serverConfig}
	backoff := time.Duration(0)
	for {
		c, err := n.cfg.Listener.Accept()
		if err != nil {
			if n.ctx.Err() != nil {
				return
			}
			// Accept errors such as a full file table pass; back off as
			// net/http does, from 5 ms to 1 s.
			backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
			n.log.Warn("8092 accept failed", slog.String(catalog.KeyError, err.Error()))
			if n.clk.Sleep(n.ctx, backoff) != nil {
				return
			}
			continue
		}
		backoff = 0
		if !n.track(c, link{}) {
			_ = c.Close()
			return
		}
		n.wg.Go(func() { n.handle(tls.Server(c, base)) })
	}
}

// track registers an open connection, or what became known of one; false once
// closed.
func (n *Net) track(c net.Conn, l link) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return false
	}
	if !l.until.IsZero() {
		l.expiry = n.cfg.Clock.AfterFuncAt(l.until, func() {
			defer goroutine.Catch(func(f goroutine.Fault) { n.faulted(c, f) })
			_ = c.Close()
			n.log.Info("8092 connection closed: the certificate of the peer ended", slog.String(catalog.KeyServerID, string(l.peer.ServerID)))
		})
	}
	n.links[c] = &l
	return true
}

// untrack forgets a closed connection.
func (n *Net) untrack(c net.Conn) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if l := n.links[c]; l != nil {
		for _, t := range []clock.Timer{l.expiry, l.ending} {
			if t != nil {
				t.Stop()
			}
		}
	}
	delete(n.links, c)
}

// endSoon closes the feed of a refused relay after farewell.
func (n *Net) endSoon(c net.Conn) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if l := n.links[c]; l != nil && l.ending == nil {
		l.ending = n.clk.AfterFunc(farewell, func() { _ = c.Close() })
	}
}

// handle completes the handshake, authorizes the class and dispatches. The
// connection is closed once its handler returns or panics.
func (n *Net) handle(tc *tls.Conn) {
	defer goroutine.Catch(func(f goroutine.Fault) { n.faulted(tc, f) })
	defer n.release(tc)
	if err := n.accept(tc); err != nil {
		n.log.Debug("8092 handshake refused", slog.String(catalog.KeyError, err.Error()))
		return
	}
	cs := tc.ConnectionState()
	pc := &controlstore.PeerConn{Conn: tc, Class: controlstore.Class(cs.NegotiatedProtocol)}
	l := link{address: tc.RemoteAddr().String(), answered: pc.Class == controlstore.ClassForward, feed: pc.Class == controlstore.ClassFeed}
	if len(cs.PeerCertificates) > 0 {
		pc.Certificate = cs.PeerCertificates[0]
		id, err := controlstore.PeerIdentityOf(pc.Certificate)
		if err != nil {
			n.log.Warn("8092 connection refused: certificate names no peer", slog.String(catalog.KeyError, err.Error()))
			return
		}
		pc.Peer, l.peer, l.until = id, id, pc.Certificate.NotAfter
	}
	// The peer is known before it is authorized, so a change of the state in
	// between ends the connection.
	if !n.track(tc.NetConn(), l) {
		return
	}
	h, err := n.authorize(pc, l.address)
	if err != nil {
		n.log.Warn("8092 connection refused", slog.String(catalog.KeyReason, err.Error()))
		if h == nil {
			return
		}
		n.endSoon(tc.NetConn())
	}
	if pc.Class != controlstore.ClassJoin {
		// A Join limits its exchange itself.
		pc.Conn = n.link(tc, pc.Class, pc.Peer.ServerID)
	}
	h(n.ctx, pc)
}

// faulted logs the panic f in the service of a connection.
func (n *Net) faulted(c net.Conn, f goroutine.Fault) {
	n.log.Error("8092 connection panicked", append([]any{catalog.KeyAddress, c.RemoteAddr().String()}, faultlog.Attrs(f)...)...)
}

// accept completes the handshake of an accepted connection within
// SilenceLimit.
func (n *Net) accept(tc *tls.Conn) error {
	ctx, cancel := n.Patient(n.ctx)
	defer cancel()
	if err := tc.HandshakeContext(ctx); err != nil {
		return reason(ctx, err)
	}
	return nil
}

// authorize applies the rule of the class on roles and what the state says of
// the peer, and returns the handler. A relay that the state refuses gets the
// handler of its feed beside the error.
func (n *Net) authorize(pc *controlstore.PeerConn, address string) (controlstore.Handler, error) {
	role := pc.Peer.Role
	if !pc.Class.Admits(role) {
		if role == "" {
			return nil, fmt.Errorf("class %s needs a peer certificate", pc.Class)
		}
		return nil, fmt.Errorf("class %s does not admit role %s", pc.Class, role)
	}
	h := n.cfg.Handlers[role][pc.Class]
	if h == nil {
		return nil, fmt.Errorf("this replica serves no class %s to role %q", pc.Class, role)
	}
	if pc.Peer.ServerID != "" {
		if err := n.cfg.Authorize(pc.Peer, address); err != nil {
			if pc.Class == controlstore.ClassFeed {
				return h, err
			}
			return nil, err
		}
	}
	return h, nil
}

// watch authorizes the peers of the open connections again after each change
// of the committed state, so a refused one keeps no connection that it opened
// or answered before.
func (n *Net) watch() {
	for {
		changed := n.cfg.Changed()
		n.endRefused()
		select {
		case <-changed:
		case <-n.ctx.Done():
			return
		}
	}
}

// endRefused closes the connections of refused peers. A request that one of
// them forwarded still gets its answer: it may be the removal itself. The feed
// of a relay lasts for farewell.
func (n *Net) endRefused() {
	open := map[controlstore.PeerIdentity][]net.Conn{}
	addresses := map[controlstore.PeerIdentity]string{}
	feeds := map[net.Conn]bool{}
	n.mu.Lock()
	for c, l := range n.links {
		if l.peer.ServerID != "" && !l.answered && l.ending == nil {
			open[l.peer], addresses[l.peer] = append(open[l.peer], c), l.address
			feeds[c] = l.feed
		}
	}
	n.mu.Unlock()
	for peer, conns := range open {
		err := n.cfg.Authorize(peer, addresses[peer])
		if err == nil {
			continue
		}
		n.log.Warn("8092 connections of a refused peer closed", slog.String(catalog.KeyServerID, string(peer.ServerID)),
			slog.Int(catalog.KeyCount, len(conns)), slog.String(catalog.KeyReason, err.Error()))
		for _, c := range conns {
			if feeds[c] {
				n.endSoon(c)
				continue
			}
			_ = c.Close()
		}
	}
}

// link returns an open connection as its class has it. Raft and the relay feed
// last as long as both sides live, so what they hear of a peer counts for its
// other connections too.
func (n *Net) link(tc *tls.Conn, class controlstore.Class, id controlstore.ServerID) net.Conn {
	switch b := n.budgets.of(id); class {
	case controlstore.ClassRaft:
		return &raftConn{Conn: tc, n: n, peer: id, budget: b}
	case controlstore.ClassFeed:
		return &budgetConn{patientConn: n.feeding(tc, id), ctx: n.ctx, budget: b}
	default:
		return &budgetConn{patientConn: n.awaitedBeside(tc, id), ctx: n.ctx, budget: b}
	}
}

// DialError is the error of a call whose connection did not open, so that
// nothing of the call reached another process.
type DialError struct {
	// Address is what was dialed.
	Address string
	Err     error
}

// Error names the address.
func (e *DialError) Error() string { return "controlstore: dial " + e.Address + ": " + e.Err.Error() }

// Unwrap returns why.
func (e *DialError) Unwrap() error { return e.Err }

// clientConfig is the TLS configuration of a dial to host: the certificate that
// answers there chains to the peer CA and, unless any replica may answer, names
// that host.
func (n *Net) clientConfig(host string, class controlstore.Class) *tls.Config {
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: n.cfg.TLS.PeerCAs(), NextProtos: []string{string(class)}, Time: n.cfg.Clock.Now}
	if n.cfg.AnyReplica {
		cfg = capin.ClientOf(n.cfg.TLS.PeerCAs, n.cfg.Clock.Now, string(class))
	}
	// A load balancer may go by the name too.
	cfg.ServerName, cfg.MaxVersion = host, tls.VersionTLS13
	cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return n.cfg.TLS.Certificate() }
	return cfg
}

// dial opens a connection of one class to the replica at address within
// SilenceLimit, and verifies its certificate against the peer CA pool, its
// role and its server ID. It ends with ctx and with the Net. release closes
// the connection. Its errors are *DialError.
func (n *Net) dial(ctx context.Context, address string, class controlstore.Class) (*tls.Conn, controlstore.PeerIdentity, error) {
	tc, err := n.reach(ctx, address, class)
	if err != nil {
		return nil, controlstore.PeerIdentity{}, &DialError{Address: address, Err: err}
	}
	id, err := n.admit(tc, address, class)
	if err != nil {
		n.release(tc)
		return nil, controlstore.PeerIdentity{}, &DialError{Address: address, Err: err}
	}
	return tc, id, nil
}

// reach connects to address for dial, TLS handshake included.
func (n *Net) reach(ctx context.Context, address string, class controlstore.Class) (*tls.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ctx, cancel := n.Patient(ctx)
	defer cancel()
	defer context.AfterFunc(n.ctx, cancel)() //nolint:contextcheck // the dial ends with the Net too.
	raw, err := n.cfg.Dial(ctx, "tcp", address)
	if err != nil {
		return nil, reason(ctx, err)
	}
	tc := tls.Client(raw, n.clientConfig(host, class))
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, reason(ctx, err)
	}
	return tc, nil
}

// admit returns the replica at the other end of a connection that dial opened, and
// keeps the connection among those that end with their peer.
func (n *Net) admit(tc *tls.Conn, address string, class controlstore.Class) (controlstore.PeerIdentity, error) {
	cs := tc.ConnectionState()
	if controlstore.Class(cs.NegotiatedProtocol) != class || len(cs.PeerCertificates) == 0 {
		return controlstore.PeerIdentity{}, fmt.Errorf("the peer did not accept class %s", class)
	}
	id, err := controlstore.PeerIdentityOf(cs.PeerCertificates[0])
	if err != nil {
		return id, err
	}
	if uris := len(cs.PeerCertificates[0].URIs); n.cfg.AnyReplica && uris != 1 {
		return id, fmt.Errorf("the certificate of the peer has %d names of a URI, and one of a replica has one", uris)
	}
	if id.Role != controlstore.RoleReplica {
		return id, fmt.Errorf("the peer has role %s, not replica", id.Role)
	}
	// As in handle, the peer is known before it is authorized.
	if !n.track(tc.NetConn(), link{peer: id, address: address, until: cs.PeerCertificates[0].NotAfter}) {
		return id, ErrClosed
	}
	return id, n.cfg.Authorize(id, address)
}

// release closes a connection and forgets it.
func (n *Net) release(tc *tls.Conn) {
	_ = tc.Close()
	n.untrack(tc.NetConn())
}

// Dial opens a connection of class raft, forward or feed to the replica at
// address within SilenceLimit, which lasts until the caller closes it. ctx
// bounds the dial alone.
func (n *Net) Dial(ctx context.Context, address string, class controlstore.Class) (net.Conn, controlstore.PeerIdentity, error) {
	tc, id, err := n.dial(ctx, address, class)
	if err != nil {
		return nil, controlstore.PeerIdentity{}, err
	}
	return &dialedConn{Conn: n.link(tc, class, id.ServerID), n: n, tc: tc}, id, nil
}

// HeardFrom records that a peer lives.
func (n *Net) HeardFrom(id controlstore.ServerID) {
	now := n.clk.Now()
	n.mu.Lock()
	n.heard[id] = now
	n.mu.Unlock()
}

// LastHeard returns when a peer was last heard from on a connection of Raft or
// of the relay feed.
func (n *Net) LastHeard(id controlstore.ServerID) (time.Time, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	at, ok := n.heard[id]
	return at, ok
}

// Since returns how long ago at was, on the clock of LastHeard.
func (n *Net) Since(at time.Time) time.Duration { return n.clk.Since(at) }

// Close stops accepting, closes every connection and waits for the handlers
// and for what Go runs. A panic that Run did not hear of goes on once all of them
// ended.
func (n *Net) Close() {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return
	}
	n.closed = true
	conns := make([]net.Conn, 0, len(n.links))
	for c := range n.links {
		conns = append(conns, c)
	}
	n.mu.Unlock()
	n.cancel()
	if n.cfg.Listener != nil {
		_ = n.cfg.Listener.Close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	n.wg.Wait()
}

// dialedConn is a connection that its caller closes.
type dialedConn struct {
	net.Conn
	n    *Net
	tc   *tls.Conn
	once sync.Once
}

// Close closes and forgets the connection once.
func (c *dialedConn) Close() error {
	var err error
	c.once.Do(func() {
		err = c.Conn.Close()
		c.n.untrack(c.tc.NetConn())
	})
	return err
}

// raftConn is a connection of Raft: its writes take the budget of the peer
// before those of any other class, and its reads tell that the peer lives.
type raftConn struct {
	net.Conn
	n      *Net
	peer   controlstore.ServerID
	budget *budget
}

// Read reads and records contact.
func (c *raftConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.n.HeardFrom(c.peer)
	}
	return n, err
}

// Write waits for the peer's budget, before every other class.
func (c *raftConn) Write(p []byte) (int, error) {
	if err := c.budget.wait(c.n.ctx, len(p), true); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

// budgetConn is a connection of any other class: it ends once its peer is
// silent, and its writes take the budget of the peer behind Raft.
type budgetConn struct {
	*patientConn
	ctx    context.Context
	budget *budget
}

// Write waits for the peer's budget.
func (c *budgetConn) Write(p []byte) (int, error) {
	return (&budgetWriter{ctx: c.ctx, w: c.patientConn, budget: c.budget}).Write(p)
}
