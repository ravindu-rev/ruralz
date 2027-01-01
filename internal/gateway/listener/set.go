// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package listener

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clientaddr"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/reuseport"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Linger is how long a socket replaced on the same port keeps accepting
// after its reuseport group was steered to the new socket, so handshakes
// begun before the steering and one SYN-ACK retransmission still land
// (target): the linger before closing a TCP listener of
// docs/adr/0015-zero-downtime-upgrades-so-reuseport.md.
const Linger = 3 * time.Second

// codeBind is the RZ code of an activation that cannot bind a listener's
// port; the active Revision keeps serving.
const codeBind = "RZ-CFG-039"

// Set errors.
var (
	// ErrStopped reports a call after StopAccepting, Shutdown or Close.
	ErrStopped = errors.New("listener: the set stopped accepting")
	// ErrPending reports a Prepare while another Plan is neither committed
	// nor aborted.
	ErrPending = errors.New("listener: another plan is pending")
	// ErrPlanDone reports a Plan already committed or aborted.
	ErrPlanDone = errors.New("listener: the plan was committed or aborted")
	// ErrOptions reports unusable Options.
	ErrOptions = errors.New("listener: invalid options")
)

// Options configure a Set.
type Options struct {
	// Handler serves every request of every client listener; required.
	Handler http.Handler
	// Devices serves every connection of the mqtt and mqtts listeners. A Set
	// without it refuses a Revision that has one.
	Devices Devices
	// Conns is the Node-wide client connection ceiling shared by every
	// client listener (admission.DefaultConnections); required.
	Conns *admission.ConnLimiter
	// Clock times lingers and accept retries, PROXY v2 header deadlines
	// and handshake durations; nil means clock.Real(). It must track wall
	// time, since the PROXY v2 deadline goes to the socket
	// (clientaddr.ListenerOptions).
	Clock clock.Clock
	// ConnStripe returns the stripe of a new connection
	// (retire.Holder.ConnStripe); nil gives stripe 0.
	ConnStripe func() emit.Stripe
	// ErrorLog receives Server.ErrorLog and accept-error records: the
	// telemetry error-log bridge for component "listener", rate limited;
	// nil discards them.
	ErrorLog slog.Handler
	// Logger receives listener lifecycle records; nil discards them.
	Logger *slog.Logger
	// Status, when set, receives the number of http and mqtt listeners, the
	// cleartext client hops (ruralz_security_cleartext_hops{hop="client"}).
	Status emit.NodeStatus
	// Hosts are the hosts every listener binds, one socket per host on the
	// listener's port, each an IP literal: none binds every interface with
	// one socket, as ruralzd binds by default, and RURALZ_BIND_LOOPBACK
	// passes LoopbackHosts (docs/architecture/03-data-plane.md "Listeners
	// and protocols"). Tests bind loopback.
	Hosts []string
	// Steer is set in the process holding the data-directory lock: each
	// port's reuseport group is pinned to the socket serving it after every
	// bind, and each port the Set does not serve yet is first probe-bound
	// without SO_REUSEPORT (ADR-0015 "Pinning"). A handover successor
	// leaves it unset, so it skips the probe of ports the holder's sockets
	// listen on, and calls Pin once it holds the lock.
	Steer bool
}

// Set runs the client listeners of a Node. Its methods are safe for
// concurrent use; Prepare and its Plan's Commit or Abort run one at a
// time, as the loader activates one Revision at a time.
type Set struct {
	opts   Options
	clk    clock.Clock
	log    *slog.Logger
	errLog *slog.Logger
	errH   slog.Handler

	// running are the goroutines of the Set.
	running goroutine.Group

	// hosts are the hosts each listener binds, Options.Hosts or the one
	// empty host of every interface.
	hosts []string
	// turn counts the connections every client listener dispatched:
	// connection n of the Node goes to shard n modulo Shards of its
	// listener, so shard i of every listener, the i-th wave of a Drain,
	// holds an equal share of the Node's connections, however they spread
	// over the listeners.
	turn atomic.Uint64
	// handshakes counts the QUIC handshakes under way, on every listener.
	handshakes atomic.Int64
	// serveDevice has Options.Devices serve a connection, until it ended or
	// cutDevices was called, which ends all of them at once.
	serveDevice func(rec *Conn, conn net.Conn)
	cutDevices  context.CancelFunc

	mu     sync.Mutex
	active map[snapshot.ListenerKey]*endpoint
	ports  map[int]*endpoint             // the endpoint serving each bound port
	groups map[groupKey]*reuseport.Group // per bound host and port with a listening socket
	// udpGroups are the reuseport groups of the UDP sockets, which are apart
	// from those of the TCP sockets on the same host and port.
	udpGroups map[groupKey]*reuseport.Group
	// quics are the HTTP/3 sides whose sockets are not closed yet: those
	// serving and those whose connections finish or linger.
	quics     map[*quicEndpoint]struct{}
	lingering map[*endpoint]struct{}
	// unlingered is closed, and cleared, once no socket lingers; nil until
	// WaitLingers waits.
	unlingered chan struct{}
	servers    map[*server]struct{} // every Server shard not stopped yet
	pending    *Plan
	steer      bool
	stopped    bool
	closed     bool
}

// groupKey names one reuseport group of the Set: the sockets bound to one
// host and port. The kernel groups sockets by address, so 127.0.0.1 and
// ::1 on one port are two groups, each pinned and steered on its own.
type groupKey struct {
	host string
	port int
}

// String returns the group's address.
func (k groupKey) String() string { return net.JoinHostPort(k.host, strconv.Itoa(k.port)) }

// New returns a Set serving no listener.
func New(o Options) (*Set, error) {
	switch {
	case o.Handler == nil:
		return nil, fmt.Errorf("%w: Handler is required", ErrOptions)
	case o.Conns == nil:
		return nil, fmt.Errorf("%w: Conns is required", ErrOptions)
	}
	hosts, err := checkHosts(o.Hosts)
	if err != nil {
		return nil, err
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	errH := o.ErrorLog
	if errH == nil {
		errH = slog.DiscardHandler
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Set{
		opts:      o,
		clk:       o.Clock,
		log:       log,
		errLog:    slog.New(errH),
		errH:      errH,
		hosts:     hosts,
		active:    make(map[snapshot.ListenerKey]*endpoint),
		ports:     make(map[int]*endpoint),
		groups:    make(map[groupKey]*reuseport.Group),
		udpGroups: make(map[groupKey]*reuseport.Group),
		quics:     make(map[*quicEndpoint]struct{}),
		lingering: make(map[*endpoint]struct{}),
		servers:   make(map[*server]struct{}),
		steer:     o.Steer,
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cutDevices = cancel
	s.serveDevice = func(rec *Conn, conn net.Conn) { o.Devices.Serve(ctx, rec, conn) }
	return s, nil
}

// checkHosts returns the hosts a Set or the admin port binds: hosts, each
// an IP literal named once, or the one empty host of every interface when
// there are none.
func checkHosts(hosts []string) ([]string, error) {
	if len(hosts) == 0 {
		return []string{""}, nil
	}
	seen := make(map[netip.Addr]bool, len(hosts))
	for _, h := range hosts {
		a, err := netip.ParseAddr(h)
		if err != nil || a.Zone() != "" {
			return nil, fmt.Errorf("%w: host %q is not an IP literal without a zone", ErrOptions, h)
		}
		if seen[a] {
			return nil, fmt.Errorf("%w: host %q is named twice", ErrOptions, h)
		}
		seen[a] = true
	}
	return slices.Clone(hosts), nil
}

// Run returns when ctx ends, and panics as soon as a goroutine of the Set did,
// such as an accept loop, whose listener then takes no connection any more: the
// supervisor drains the Node (docs/architecture/03-data-plane.md
// "Goroutines"). A panic in the work on one connection ends that connection
// and goes no further.
func (s *Set) Run(ctx context.Context) error {
	s.running.Watch(ctx)
	return nil
}

// stripe returns the stripe of a new connection.
func (s *Set) stripe() emit.Stripe {
	if s.opts.ConnStripe != nil {
		return s.opts.ConnStripe()
	}
	return 0
}

// Plan is a Hot Reload of the listeners prepared before the snapshot swap.
type Plan struct {
	s     *Set
	added []*endpoint // bound, not serving
	kept  []update
	gone  []*endpoint
	done  bool // committed or released; guarded by Set.mu
}

// update is what a Hot Reload changes on an endpoint it keeps.
type update struct {
	ep      *endpoint
	metrics *emit.ListenerMetrics
	mqtt    *snapshot.ListenerMQTT // nil on a listener of HTTP
	tls     *tlsState              // nil when the TLS settings did not change
	// http3 is whether the listener serves HTTP/3 from now on; quic is its
	// HTTP/3 side, bound and not serving, when it did not before.
	http3 bool
	quic  *quicEndpoint
}

// Prepare readies the listeners of next before the snapshot swap: an
// endpoint whose listener identity is unchanged is kept (with a new TLS
// state when its TLS settings changed); every other listener binds a new
// socket on its port for each of Options.Hosts, or one on every
// interface, each after a probe bind when the Set steers and does not
// serve that host and port yet. A listener that sets http3, kept or not,
// binds its UDP sockets the same way unless it has them. Two listeners
// on one port, a listener on the admin port, a port another process
// listens on and a port that cannot be bound are RZ-CFG-039; a TLS state
// that cannot be built carries its tlsconf code (RZ-CFG-026 for
// certificates). On error nothing changes. secrets is the Revision's
// resolved secret table.
func (s *Set) Prepare(ctx context.Context, next *snapshot.Snapshot, secrets secret.Store) (*Plan, error) {
	if next == nil {
		return nil, errors.New("listener: prepare: no snapshot")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.stopped:
		return nil, ErrStopped
	case s.pending != nil:
		return nil, ErrPending
	}
	if err := checkPorts(next); err != nil {
		return nil, err
	}
	p := &Plan{s: s}
	keep := make(map[snapshot.ListenerKey]bool, len(next.Listeners))
	for _, l := range next.Listeners {
		key := l.Key()
		if ep, ok := s.active[key]; ok {
			u, err := s.newUpdateLocked(ctx, ep, l, secrets)
			if err != nil {
				p.releaseLocked()
				return nil, err
			}
			p.kept = append(p.kept, u)
			keep[key] = true
			continue
		}
		ep, err := s.newEndpoint(ctx, l, secrets)
		if err != nil {
			p.releaseLocked()
			return nil, err
		}
		p.added = append(p.added, ep)
	}
	for key, ep := range s.active {
		if !keep[key] {
			p.gone = append(p.gone, ep)
		}
	}
	slices.SortFunc(p.gone, func(a, b *endpoint) int { return cmp.Compare(a.key.Name, b.key.Name) })
	s.pending = p
	return p, nil
}

// newUpdateLocked returns what l changes on ep, which keeps its sockets.
func (s *Set) newUpdateLocked(ctx context.Context, ep *endpoint, l *snapshot.Listener, secrets secret.Store) (update, error) {
	u := update{ep: ep, metrics: metricsOf(l), mqtt: l.MQTT, http3: l.HTTP3}
	if ep.mqtt.Load() != nil && l.MQTT == nil {
		return update{}, noDevices(l)
	}
	if cur := ep.tls.Load(); ep.overTLS && !cur.same(l.TLS) {
		st, err := newTLSState(l, secrets)
		if err != nil {
			return update{}, fmt.Errorf("listener %q: %w", l.Name, err)
		}
		u.tls = st
	}
	if l.HTTP3 && ep.quic == nil {
		q, err := s.newQUICLocked(ctx, ep)
		if err != nil {
			if u.tls != nil {
				u.tls.close()
			}
			return update{}, bindError(ctx, label(l.Name), err)
		}
		u.quic = q
	}
	return u, nil
}

// bindError returns the error of what, a listener or the admin port, that
// cannot be bound: ctx's error when ctx ended, else RZ-CFG-039.
func bindError(ctx context.Context, what string, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return errcode.Wrap(codeBind, fmt.Errorf("%s: %w", what, err))
}

// label names a listener in an error.
func label(name string) string { return "listener " + strconv.Quote(name) }

// checkPorts refuses two listeners on one port and a listener on the
// admin port; port 0, which binds a free port, is exempt.
func checkPorts(next *snapshot.Snapshot) error {
	byPort := make(map[int]string, len(next.Listeners))
	for _, l := range next.Listeners {
		if l.Port == 0 {
			continue
		}
		if l.Port == next.Gateway.AdminPort {
			return errcode.Errorf(codeBind, "listener %q: port %d is the admin port", l.Name, l.Port)
		}
		if other, dup := byPort[l.Port]; dup {
			return errcode.Errorf(codeBind, "listeners %q and %q: both use port %d", other, l.Name, l.Port)
		}
		byPort[l.Port] = l.Name
	}
	return nil
}

// freePortAttempts bounds the binds of a listener on port 0, a free port:
// the kernel picks a port free for TCP on the first host, which a later host
// or the UDP sockets may find taken, and the listener then binds again on
// another free port. Windows picks the next port each time and may reserve
// several hundred in a row for one protocol, which the attempts walk through.
const freePortAttempts = 1024

// noDevices returns the error of a listener of devices that nobody serves, or that
// says nothing of how.
func noDevices(l *snapshot.Listener) error {
	return errcode.Errorf(codeSchema, "listener %q: protocol %q needs mqtt, and a Node that serves devices", l.Name, l.Protocol)
}

// newEndpoint builds the endpoint of l: its TLS state on https and mqtts, then one
// socket per host of the Set, each bound without listening where the
// platform can (Linux), else listening. In the lock holder (steer) a host
// and port with none of the Set's sockets is first probe-bound without
// SO_REUSEPORT, so a port another process listens on, such as a ruralzd
// with another RURALZ_DATA_DIR, refuses the Revision instead of joining
// that process's reuseport group (docs/architecture/03-data-plane.md
// "Listeners and protocols"); port 0 needs no probe on its first host,
// which binds a free port that every later host then binds. A listener that
// sets http3 then binds its UDP sockets on the same port. The caller holds
// s.mu.
func (s *Set) newEndpoint(ctx context.Context, l *snapshot.Listener, secrets secret.Store) (*endpoint, error) {
	ep := &endpoint{s: s, key: l.Key(), stopped: make(chan struct{}), unlinger: make(chan struct{})}
	ep.metrics.Store(metricsOf(l))
	switch l.Protocol {
	case v1alpha1.ListenerProtocolHTTP, v1alpha1.ListenerProtocolHTTPS:
	case v1alpha1.ListenerProtocolMQTT, v1alpha1.ListenerProtocolMQTTS:
		if s.opts.Devices == nil || l.MQTT == nil {
			return nil, noDevices(l)
		}
		ep.mqtt.Store(l.MQTT)
	default:
		return nil, errcode.Errorf(codeSchema, "listener %q: protocol %q is not http, https, mqtt or mqtts", l.Name, l.Protocol)
	}
	if hub.OverTLS(l.Protocol) {
		st, err := newTLSState(l, secrets)
		if err != nil {
			return nil, fmt.Errorf("listener %q: %w", l.Name, err)
		}
		ep.overTLS = true
		ep.tls.Store(st)
		ep.tlsCfg = tlsconf.Server(tlsconf.ServerOptions{State: ep.handshakeState})
	}
	for attempt := 1; ; attempt++ {
		err := s.bindLocked(ctx, ep, l.Port)
		if err == nil && l.HTTP3 {
			ep.quic, err = s.newQUICLocked(ctx, ep)
		}
		if err == nil {
			return ep, nil
		}
		ep.closeSockets()
		if l.Port != 0 || attempt == freePortAttempts || ctx.Err() != nil {
			ep.discard()
			return nil, bindError(ctx, label(l.Name), err)
		}
	}
}

// bindLocked binds ep's sockets on port, one per host of the Set, each
// after its probe bind in the lock holder; on port 0 every host after the
// first binds the port the first one got. On error the sockets bound so
// far stay in ep.socks for the caller to close.
func (s *Set) bindLocked(ctx context.Context, ep *endpoint, port int) error {
	ep.socks = make([]*socket, 0, len(s.hosts))
	for _, host := range s.hosts {
		addr := net.JoinHostPort(host, strconv.Itoa(port))
		if s.steer && port != 0 && s.groups[groupKey{host: host, port: port}] == nil {
			if err := reuseport.Probe(ctx, addr); err != nil {
				return fmt.Errorf("probe bind: %w", err)
			}
		}
		sk := &socket{ep: ep, host: host}
		sock, err := reuseport.Bind(ctx, addr)
		if errors.Is(err, errors.ErrUnsupported) {
			var tcp *net.TCPListener
			if tcp, err = reuseport.Listen(ctx, addr); err == nil {
				sk.tcp, sk.local = tcp, tcp.Addr()
			}
		} else if err == nil {
			sk.sock, sk.local = sock, sock.Addr()
		}
		if err != nil {
			return err
		}
		ep.socks = append(ep.socks, sk)
		if port == 0 {
			port = portOfAddr(sk.local)
		}
	}
	ep.bound = port
	return nil
}

// portOfAddr returns the port of a bound TCP address, 0 for another
// address.
func portOfAddr(a net.Addr) int {
	if t, ok := a.(*net.TCPAddr); ok {
		return t.Port
	}
	return 0
}

// Commit applies the plan right after the snapshot swap: new sockets
// listen and serve and their ports are steered to them, kept endpoints
// take the new snapshot's metric handles, mqtt settings and TLS states and start
// or stop serving HTTP/3, removed listeners stop accepting and their Servers shut
// down, and sockets replaced on the same port linger first. The connections of
// devices are Options.Devices' to end, a removed listener's too. A socket that
// fails to listen is closed and its error returned, RZ-CFG-039; the rest of
// the plan still applies, the TCP side of a listener whose HTTP/3 side fails
// included.
func (p *Plan) Commit() error {
	s := p.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.done {
		if s.stopped {
			return ErrStopped
		}
		return ErrPlanDone
	}
	p.done = true
	s.pending = nil
	var errs []error
	for _, ep := range p.added {
		if err := s.startLocked(ep); err != nil {
			errs = append(errs, err)
		}
	}
	for _, u := range p.kept {
		if err := s.updateLocked(u); err != nil {
			errs = append(errs, err)
		}
	}
	for _, ep := range p.gone {
		delete(s.active, ep.key)
		if ep.quic != nil {
			s.leaveQUICLocked(context.Background(), ep.quic)
			ep.quic = nil
		}
		if cur := s.ports[ep.port()]; cur != nil && cur != ep {
			s.lingerLocked(ep)
			continue
		}
		s.stopLocked(context.Background(), ep, true)
	}
	s.reportHopsLocked()
	return errors.Join(errs...)
}

// Abort releases what Prepare bound and built when the activation fails
// before the swap; the running listeners never changed.
func (p *Plan) Abort() {
	s := p.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.done {
		return
	}
	p.done = true
	if s.pending == p {
		s.pending = nil
	}
	p.releaseLocked()
}

// releaseLocked closes the plan's new sockets and TLS states; the caller
// holds Set.mu.
func (p *Plan) releaseLocked() {
	for _, ep := range p.added {
		ep.discard()
	}
	for _, u := range p.kept {
		if u.tls != nil {
			u.tls.close()
		}
		if u.quic != nil {
			p.s.closeQUICLocked(u.quic)
		}
	}
}

// startLocked makes ep listen and serve: every socket listens, takes the
// ceiling and PROXY v2 wrappers and its place in its reuseport group; then
// ep's first group of Server shards, which a listener of devices has none of, and
// one dispatching accept loop per
// socket start, and its HTTP/3 side does. A socket that cannot listen closes
// every socket of ep.
func (s *Set) startLocked(ep *endpoint) error {
	for _, sk := range ep.socks {
		if sk.tcp != nil {
			continue
		}
		tcp, err := sk.sock.Listen()
		if err != nil {
			ep.discard()
			s.log.Error("listener cannot listen", catalog.KeyListener, ep.key.Name, catalog.KeyError, err.Error())
			return errcode.Wrap(codeBind, fmt.Errorf("%s: %w", label(ep.key.Name), err))
		}
		sk.tcp, sk.sock = tcp, nil
	}
	for i, sk := range ep.socks {
		acc := s.opts.Conns.Wrap(sk.tcp)
		if ep.key.ProxyProtocol {
			pl, err := clientaddr.NewListener(acc, clientaddr.ListenerOptions{Clock: s.clk})
			if err != nil {
				for _, done := range ep.socks[:i] {
					_ = done.acc.Close()
				}
				_ = acc.Close()
				ep.discard()
				return fmt.Errorf("listener %q: %w", ep.key.Name, err)
			}
			acc = pl
		}
		sk.acc = acc
	}
	s.active[ep.key] = ep
	port := ep.port()
	s.ports[port] = ep
	for _, sk := range ep.socks {
		key := sk.groupKey()
		g := s.groups[key]
		if g == nil {
			g = new(reuseport.Group)
			s.groups[key] = g
		}
		g.Add(sk.tcp)
	}
	if s.steer {
		s.pinLocked(port)
	}
	if ep.mqtt.Load() == nil {
		ep.group.Store(s.newGroupLocked(ep))
	}
	for _, sk := range ep.socks {
		s.running.Go(sk.acceptLoop)
	}
	s.log.Info("listener serving", catalog.KeyListener, ep.key.Name)
	if ep.quic != nil {
		return s.serveQUICLocked(ep, ep.quic)
	}
	return nil
}

// serveQUICLocked makes q the HTTP/3 side of ep, which serves already; when
// q cannot start, ep serves without one.
func (s *Set) serveQUICLocked(ep *endpoint, q *quicEndpoint) error {
	ep.quic = q
	if err := s.startQUICLocked(q); err != nil {
		ep.quic = nil
		s.log.Error("HTTP/3 listener cannot start", catalog.KeyListener, ep.key.Name, catalog.KeyError, err.Error())
		return errcode.Wrap(codeBind, fmt.Errorf("%s: %w", label(ep.key.Name), err))
	}
	return nil
}

// updateLocked applies a kept endpoint's update. A changed client
// certificate request mode starts a new group of Server shards on the
// socket and shuts the previous group down, so connections negotiated
// under the old mode end (Security and identity, "Mutual TLS"); the HTTP/3
// shards change the same way. An endpoint that serves HTTP/3 no more keeps
// its TCP sockets and connections. One of devices has no shards: the change is
// one of the listener, over which Options.Devices ends its connections.
func (s *Set) updateLocked(u update) error {
	ep := u.ep
	ep.metrics.Store(u.metrics)
	if u.mqtt != nil {
		ep.mqtt.Store(u.mqtt)
	}
	if !u.http3 && ep.quic != nil {
		s.leaveQUICLocked(context.Background(), ep.quic)
		ep.quic = nil
	}
	if u.tls != nil {
		if old := ep.tls.Swap(u.tls); old != nil {
			old.close()
			if old.mtls != u.tls.mtls && ep.group.Load() != nil {
				s.replaceGroupsLocked(ep)
			}
		}
	}
	if u.quic != nil {
		return s.serveQUICLocked(ep, u.quic)
	}
	return nil
}

// replaceGroupsLocked starts new groups of Server shards on ep's sockets and
// shuts the previous ones down.
func (s *Set) replaceGroupsLocked(ep *endpoint) {
	prev := ep.group.Swap(s.newGroupLocked(ep))
	s.shutdownGroupLocked(context.Background(), prev)
	if ep.quic != nil {
		prev = ep.quic.group.Swap(s.newQUICGroupLocked(ep.quic))
		s.shutdownGroupLocked(context.Background(), prev)
	}
}

// lingerLocked keeps a replaced socket accepting for the Linger, then
// stops it.
func (s *Set) lingerLocked(ep *endpoint) {
	s.lingering[ep] = struct{}{}
	t := s.clk.NewTimer(Linger)
	s.running.Go(func() {
		defer t.Stop()
		select {
		case <-t.C():
		case <-ep.unlinger:
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.stopLocked(context.Background(), ep, true)
	})
}

// stopLocked closes ep's sockets once, which closes their dispatching
// listeners, updates their reuseport groups (pinning each group to the
// socket now serving its port) and, with shutdown, shuts ep's current
// Server shards down under ctx so their connections finish.
func (s *Set) stopLocked(ctx context.Context, ep *endpoint, shutdown bool) {
	ep.stopOnce.Do(func() {
		delete(s.lingering, ep)
		s.unlingeredLocked()
		port := ep.port()
		repin := false
		for _, sk := range ep.socks {
			if sk.acc != nil {
				_ = sk.acc.Close()
			}
			key := sk.groupKey()
			if g := s.groups[key]; g != nil && sk.tcp != nil {
				g.Remove(sk.tcp)
				if g.Len() == 0 {
					delete(s.groups, key)
				} else {
					repin = true
				}
			}
		}
		if s.ports[port] == ep {
			delete(s.ports, port)
		}
		if repin && s.steer {
			s.pinLocked(port)
		}
		if st := ep.tls.Load(); st != nil {
			st.close()
		}
		close(ep.stopped)
		s.log.InfoContext(ctx, "listener stopped accepting", catalog.KeyListener, ep.key.Name)
	})
	if shutdown {
		if g := ep.group.Load(); g != nil {
			s.shutdownGroupLocked(ctx, g)
		}
	}
}

// lingersLocked reports whether a socket that another one replaced on its
// port is still open.
func (s *Set) lingersLocked() bool {
	if len(s.lingering) > 0 {
		return true
	}
	for q := range s.quics {
		if q.steered {
			return true
		}
	}
	return false
}

// unlingeredLocked wakes WaitLingers once no socket lingers.
func (s *Set) unlingeredLocked() {
	if s.unlingered != nil && !s.lingersLocked() {
		close(s.unlingered)
		s.unlingered = nil
	}
}

// pinLocked steers each of port's groups, one per host, to the socket of
// the endpoint serving the port.
func (s *Set) pinLocked(port int) {
	ep := s.ports[port]
	if ep == nil {
		return
	}
	for _, sk := range ep.socks {
		g := s.groups[sk.groupKey()]
		if g == nil || sk.tcp == nil {
			continue
		}
		if err := g.Pin(sk.tcp); err != nil && !errors.Is(err, errors.ErrUnsupported) {
			s.log.Warn("listener steering failed", catalog.KeyListener, ep.key.Name, catalog.KeyError, err.Error())
		}
	}
}

// newGroupLocked starts the Shards Server shards of ep, which share the
// handler.
func (s *Set) newGroupLocked(ep *endpoint) *shardGroup {
	g := &shardGroup{}
	for i := range g.shards {
		sv := &server{
			ep:    ep,
			shard: i,
			http:  newHTTPServer(ep.key.Protocol, s.opts.Handler, s.errH),
			ln:    newShardListener(ep),
			done:  make(chan struct{}),
		}
		g.shards[i] = sv
		s.servers[sv] = struct{}{}
		s.running.Go(func() { s.serve(sv) })
	}
	return g
}

// shutdownGroupLocked starts the graceful shutdown of every shard of g.
func (s *Set) shutdownGroupLocked(ctx context.Context, g *shardGroup) {
	for _, sv := range g.shards {
		s.shutdownLocked(ctx, sv)
	}
}

// serve runs one Server shard until it closes. Its channel-fed listener
// closes with it, so the dispatching listener never waits on a shard that
// stopped serving.
func (s *Set) serve(sv *server) {
	defer func() { _ = sv.ln.Close() }()
	if err := sv.http.Serve(sv.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		s.log.Error("listener server stopped", catalog.KeyListener, sv.ep.key.Name, catalog.KeyError, err.Error())
	}
}

// shutdownLocked starts sv's graceful shutdown, once: HTTP/2 and HTTP/3
// GOAWAY, idle connections closed, Connection: close on busy HTTP/1.1 ones,
// then it waits for every connection to end. The end of ctx, Shutdown's
// deadline or Close cuts it short, closing the remaining connections. After
// Close it closes sv at once. The last HTTP/3 shard of a side that is
// leaving takes its UDP sockets along.
func (s *Set) shutdownLocked(ctx context.Context, sv *server) {
	if sv.shutting {
		return
	}
	sv.shutting = true
	srv := sv.server()
	if s.closed {
		_ = srv.Close()
		return
	}
	if sv.http != nil {
		// The HTTP/1.1 half of Shutdown at once, before the goroutine runs it:
		// idle connections close and every later response carries Connection:
		// close, so a response written as the shutdown starts cannot keep its
		// connection alive.
		sv.http.SetKeepAlivesEnabled(false)
	}
	ctx, cancel := context.WithCancel(ctx)
	sv.cancel = cancel
	s.running.Go(func() {
		defer close(sv.done)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.servers, sv)
		if sv.quic != nil {
			sv.quic.live--
			s.settleQUICLocked(sv.quic)
		}
	})
}

// reportHopsLocked reports the http and mqtt listeners as cleartext client hops.
func (s *Set) reportHopsLocked() {
	if s.opts.Status == nil {
		return
	}
	n := 0
	for _, ep := range s.active {
		if !ep.overTLS {
			n++
		}
	}
	s.opts.Status.SetCleartextHops(catalog.HopClient, n)
}

// Addr returns the bound address of the serving listener named name, the
// socket of its first host, or nil.
func (s *Set) Addr(name string) net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, ep := range s.active {
		if key.Name == name {
			return ep.addr()
		}
	}
	return nil
}

// Addrs returns the bound addresses of the serving listener named name,
// one per host in Options.Hosts order, or nil.
func (s *Set) Addrs(name string) []net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, ep := range s.active {
		if key.Name == name {
			return ep.addrs()
		}
	}
	return nil
}

// Pin pins each port's reuseport group to the socket serving the port, and
// every group after later binds, probing the ports it does not serve yet:
// the lock holder's pinning of ADR-0015. A handover successor calls it
// once it holds the lock, when the previous holder's sockets are closed;
// a holder calls it to re-pin each group to its own sockets when the
// successor it steered to is lost during the linger, and keeps serving: new
// QUIC connections too, while those it had before the steering end.
// Off Linux it returns errors.ErrUnsupported.
func (s *Set) Pin() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steer = true
	var errs []error
	for _, ep := range s.ports {
		for _, sk := range ep.socks {
			if err := s.groups[sk.groupKey()].Pin(sk.tcp); err != nil {
				errs = append(errs, fmt.Errorf("listener %q: %w", ep.key.Name, err))
			}
		}
		if ep.quic != nil {
			if err := s.pinQUIC(ep.quic); err != nil {
				errs = append(errs, fmt.Errorf("listener %q: HTTP/3: %w", ep.key.Name, err))
			}
			s.takeBackQUICLocked(ep.quic)
		}
	}
	return errors.Join(errs...)
}

// WaitLingers waits until no socket a Hot Reload replaced on its port
// lingers, so each port's reuseport group holds only the socket serving
// it; it returns ctx's error when ctx ends first. The kernel moves the
// last socket of a group into the place of one that closes, so a socket
// closing while a handover successor's socket is in its group would move
// the successor's socket to a position the Set's groups do not mirror: a
// holder waits before it accepts a handover, holding activations, so no
// socket of its own closes until its linger's end.
func (s *Set) WaitLingers(ctx context.Context) error {
	for {
		s.mu.Lock()
		if !s.lingersLocked() {
			s.mu.Unlock()
			return nil
		}
		if s.unlingered == nil {
			s.unlingered = make(chan struct{})
		}
		done := s.unlingered
		s.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// SteerToSuccessor steers every port's reuseport group to the socket a
// handover successor added after this process's sockets (ADR-0015
// "Steering") and stops pinning; the sockets keep accepting until
// StopAccepting. The datagrams of the open QUIC connections go to the
// successor too, which does not know them, so each connection gets GOAWAY
// and is closed at the latest by StopAccepting. Off Linux it returns
// errors.ErrUnsupported.
func (s *Set) SteerToSuccessor() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steer = false
	var errs []error
	for key, g := range s.groups {
		if err := g.SteerTo(g.Len()); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
	}
	for _, ep := range s.active {
		if ep.quic == nil {
			continue
		}
		var failed error
		for _, u := range ep.quic.socks {
			g := s.udpGroups[u.groupKey()]
			if err := g.SteerTo(g.Len()); err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: HTTP/3: %w", u.groupKey(), err))
			}
		}
		if failed != nil {
			errs = append(errs, failed)
			continue
		}
		s.handQUICLocked(ep.quic)
	}
	return errors.Join(errs...)
}

// Bound reports whether a client listener socket is bound and accepting:
// a serving or lingering one not closed yet. A Plan's socket, bound but
// not serving, does not count. A Node that never answered /readyz with 200
// and has none skips the Drain's accept window
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain
// timeline defaults").
func (s *Set) Bound() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ep := range s.endpointsLocked() {
		select {
		case <-ep.stopped:
		default:
			return true
		}
	}
	return false
}

// StopAccepting closes every socket, lingering ones included, and so
// every dispatching listener, while the Server shards keep serving their
// connections, and Options.Devices those of devices; a pending Plan is aborted
// and Prepare then fails. A UDP
// socket carries its connections, so it refuses new ones and closes after
// its last shard, but at once, with its connections, when its port was
// steered to another socket. StopAccepting is the Drain's stop-accepting
// step, and a handover's holder calls it at the linger's end. It is
// idempotent.
func (s *Set) StopAccepting() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopAllLocked(context.Background(), false)
}

// ShutdownShard starts the graceful shutdown of Server shard i of every
// client listener, lingering and removed ones included: Server.Shutdown
// sends one HTTP/2 or HTTP/3 GOAWAY (NO_ERROR) on each of the shard's
// connections, closes its idle HTTP/1.1 ones and gives each busy HTTP/1.1
// one Connection: close on its next response. Its HTTP/1.1 part is done
// when it returns, so a response written after it carries Connection:
// close; it does not wait for the shard's connections, which finish in the
// background until Shutdown or Close cuts them short. A shard already
// shutting down is left as it is, and an i outside [0, Shards) shuts down
// nothing. The Drain calls it for each i across its jitter window, after
// StopAccepting, so clients reconnect in Shards waves; on a Set still
// accepting, the dispatching listener passes a shut down shard's turn to
// the next shard still serving. A device hears of the Drain from
// Options.Devices, each at a time of its own in the same window.
func (s *Set) ShutdownShard(i int) {
	if i < 0 || i >= Shards {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for sv := range s.servers {
		if sv.shard == i {
			s.shutdownLocked(context.Background(), sv)
		}
	}
}

// stopAllLocked stops accepting for good; with shutdown, the endpoints'
// Servers shut down under ctx.
func (s *Set) stopAllLocked(ctx context.Context, shutdown bool) {
	s.stopped = true
	if p := s.pending; p != nil {
		p.done = true
		s.pending = nil
		p.releaseLocked()
	}
	for _, ep := range s.endpointsLocked() {
		ep.endLinger()
		s.stopLocked(ctx, ep, shutdown)
	}
	for q := range s.quics {
		if q.steered || q.handed {
			s.cutQUICLocked(q) //nolint:contextcheck // a cut ends every connection at once and waits for nothing.
			continue
		}
		q.refusing.Store(true)
		q.leaving = true
		if shutdown {
			s.shutdownGroupLocked(ctx, q.group.Load())
		}
		s.settleQUICLocked(q)
	}
}

// endpointsLocked returns the serving and lingering endpoints.
func (s *Set) endpointsLocked() []*endpoint {
	eps := make([]*endpoint, 0, len(s.active)+len(s.lingering))
	for _, ep := range s.active {
		eps = append(eps, ep)
	}
	for ep := range s.lingering {
		eps = append(eps, ep)
	}
	return eps
}

// Shutdown is the Drain deadline's listener step: every socket closes,
// every Server shard not shutting down yet shuts down (HTTP/2 GOAWAY,
// idle connections closed, Connection: close on busy HTTP/1.1 ones), and so do
// the connections of devices (Devices.Shutdown), and
// it waits until every connection has ended or ctx is done; then it closes
// the remaining connections and returns ctx's error.
func (s *Set) Shutdown(ctx context.Context) error {
	done, err := s.shutdownAll(ctx)
	if err != nil {
		return err
	}
	// The shards shut down meanwhile, each on a goroutine of its own.
	if s.opts.Devices != nil {
		if err = s.opts.Devices.Shutdown(ctx); err != nil {
			s.cutDevices()
		}
	}
	for _, d := range done {
		select {
		case <-d:
		case <-ctx.Done():
			s.mu.Lock()
			for sv := range s.servers {
				if sv.cancel != nil {
					sv.cancel()
				}
			}
			s.mu.Unlock()
			for _, d := range done {
				<-d
			}
			return ctx.Err()
		}
	}
	return err
}

// shutdownAll closes every socket, starts the shutdown of every Server shard
// and returns the channel of each that is closed when it stopped; ErrStopped
// after Close.
func (s *Set) shutdownAll(ctx context.Context) ([]chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrStopped
	}
	s.stopAllLocked(ctx, true)
	done := make([]chan struct{}, 0, len(s.servers))
	for sv := range s.servers {
		s.shutdownLocked(ctx, sv)
		done = append(done, sv.done)
	}
	return done, nil
}

// Close stops everything at once: sockets close, Servers close with their
// connections, as do the connections of devices, and Close waits for every
// goroutine the Set started, a
// handshake still running included (net/http bounds it by
// ReadHeaderTimeout). It is idempotent.
func (s *Set) Close() error {
	s.closeAll()
	s.running.Wait()
	return nil
}

// closeAll is Close without its wait.
func (s *Set) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.cutDevices()
	s.stopAllLocked(context.Background(), false)
	for sv := range s.servers {
		if sv.cancel != nil {
			sv.cancel()
		}
		_ = sv.server().Close()
	}
	for q := range s.quics {
		s.cutQUICLocked(q)
	}
	if s.opts.Status != nil {
		s.opts.Status.SetCleartextHops(catalog.HopClient, 0)
	}
}
