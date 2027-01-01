// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Stream bounds (targets).
const (
	// helloTimeout is how long a Node has to send its Hello.
	helloTimeout = 10 * time.Second
	// sendTimeout is how long a Node may leave a message untaken before its
	// stream is reset.
	sendTimeout = 60 * time.Second
	// endGrace is how long a stream that ends waits for a send the Node does
	// not take, before it is reset.
	endGrace = 500 * time.Millisecond
	// recheck is how often a stream looks again at what announces no
	// change: content that arrived, or a replica that is fresh again.
	recheck = time.Second
)

// reconnectError ends a stream with a Reconnect, on which the Node dials
// again.
type reconnectError struct {
	after  time.Duration
	reason controlv1.ReconnectReason
}

// Error says why the stream ends.
func (e *reconnectError) Error() string { return "reconnect: " + e.reason.String() }

// errSuperseded ends a stream whose Node opened a newer one.
func errSuperseded() error {
	return errcode.Errorf(controlstream.CodeNodeTaken, "a newer stream of the Node took the place of this one")
}

// errCopied refuses a stream of a node.id whose streams keep ending each
// other.
func errCopied() error {
	return errcode.Errorf(controlstream.CodeNodeTaken, "the node.id has another live stream, and streams of it keep ending each other: two Nodes hold one identity")
}

// session is one Node's stream. The goroutine of its handler owns every
// field but the ones mu guards: it alone decides what the Node gets and
// sends it. Another goroutine receives, and any may wake or end the stream.
type session struct {
	s     *Service
	peer  controlstream.Peer
	conn  controlstream.ServerStream
	ender controlstream.StreamEnder
	// stream numbers the replica's streams; local.enter sets it before
	// another goroutine knows the session.
	stream uint64
	// signal holds one wake-up.
	signal chan struct{}
	// watched is what the watcher last saw of the Node, and its alone.
	watched watchKey

	mu    sync.Mutex
	inbox inbox
	// received is when the Node was last heard from.
	received time.Time
	// readErr is why nothing more is received, nil while the stream reads.
	readErr error
	// ending is why the stream ends, the first reason given.
	ending error
	// opening is true until the stream reads on a goroutine of its own.
	opening, over bool
	abort         clock.Timer
	renewed       *renewal

	// st mirrors the Node's status, cs is what its Cluster is served, rec
	// its record.
	st  fleet.NodeStatus
	cs  *clusterState
	rec fleet.Node
	// admitted is what the Node was last admitted by.
	admitted admitKey
	// quarantine and redelivery are the Node's records, with the modify
	// index each was read at.
	quarantine      fleet.Quarantine
	quarantineIndex uint64
	redeliveryIndex uint64
	// interval is the heartbeat interval last sent, and tolerated the longer
	// of the last two, which the Node may still keep.
	interval, tolerated time.Duration
	replyDue            bool
	// due is the earliest time the session has something to do.
	due time.Time
	// unread is why the Node's records last did not read, empty when they
	// did.
	unread string

	config   configuration
	feed     feed
	renewals renewals
	// parts are the goroutines beside the handler's while the stream is open.
	parts *goroutine.Group
}

// admitKey changes whenever Admit may answer otherwise.
type admitKey struct{ node, definition, restore uint64 }

// watchKey is what a session acts on in the Control Store.
type watchKey struct {
	cs                     *clusterState
	admit                  admitKey
	quarantine, redelivery uint64
}

// watchKeyOf reads what a session acts on.
func watchKeyOf(v controlstore.View, cs *clusterState, cluster, node string) watchKey {
	key := fleet.Key(cluster, node)
	return watchKey{
		cs:         cs,
		admit:      admitKey{node: modified(v, fleet.BucketNodes, node), definition: cs.key.definition, restore: modified(v, backup.BucketRecovery, backup.KeyRestore)},
		quarantine: modified(v, fleet.BucketQuarantine, key), redelivery: modified(v, fleet.BucketRedeliveries, key),
	}
}

// newSession returns the session of a stream.
func newSession(s *Service, p controlstream.Peer, conn controlstream.ServerStream) *session {
	ender, ok := conn.(controlstream.StreamEnder)
	if !ok {
		ender = neverBlocks{}
	}
	return &session{
		s: s, peer: p, conn: conn, ender: ender, signal: make(chan struct{}, 1), opening: true,
		interval: controlstream.HeartbeatInterval, tolerated: controlstream.HeartbeatInterval,
		config: configuration{prog: progress{backoff: controlstream.Backoff{Rand: s.o.Rand}}, trustBackoff: controlstream.Backoff{Rand: s.o.Rand}},
	}
}

// neverBlocks is the StreamEnder of a stream without one, whose calls the
// caller of the handler ends itself.
type neverBlocks struct{}

// StopReceiving does nothing.
func (neverBlocks) StopReceiving() {}

// Abort does nothing.
func (neverBlocks) Abort() {}

// wake makes the session look again at what it has to do.
func (x *session) wake() {
	select {
	case x.signal <- struct{}{}:
	default:
	}
}

// end ends the stream with err, unless another reason was given first. A
// stream whose send the Node does not take is reset after endGrace, so a
// revoked or superseded Node never keeps one.
func (x *session) end(err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.ending != nil || x.over {
		return
	}
	x.ending = err
	x.abort = x.s.clk.AfterFunc(endGrace, x.ender.Abort)
	if x.opening {
		x.ender.StopReceiving()
	}
	x.wake()
}

// ended returns why the stream ends, nil while it does not.
func (x *session) ended() error {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.ending
}

// close marks the handler as returned.
func (x *session) close() {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.over = true
	if x.abort != nil {
		x.abort.Stop()
	}
}

// at notes that the session has something to do at t.
func (x *session) at(t time.Time) {
	if x.due.IsZero() || t.Before(x.due) {
		x.due = t
	}
}

// update changes the Node's status, here and in the replica's table; the
// leader hears of it at once when urgent. How far the assignment got is part
// of every change, so the leader never reads an answer of the Node beside
// the state that it ended. fn runs twice.
func (x *session) update(urgent bool, fn func(*fleet.NodeStatus)) {
	state, owed := x.config.state(), x.config.owed()
	change := func(st *fleet.NodeStatus) {
		fn(st)
		st.Delivery, st.Owed = state, owed
		if st.Nack != nil && st.Nack.Assignment != owed && owed != (fleet.AssignmentRef{}) {
			st.Nack = nil
		}
	}
	change(&x.st)
	x.s.local.update(x, urgent, change)
}

// send sends a message, and resets the stream of a Node that takes none of
// it within sendTimeout.
func (x *session) send(m *controlv1.StreamResponse) error {
	guard := x.s.clk.AfterFunc(sendTimeout, x.ender.Abort)
	defer guard.Stop()
	if err := x.conn.Send(m); err != nil {
		if ending := x.ended(); ending != nil {
			return ending
		}
		return fmt.Errorf("stream: send: %w", err)
	}
	return nil
}

// finish ends the stream with err on the handler's goroutine: with a
// Reconnect, after which it ends without an error, or with the error.
func (x *session) finish(err error) error {
	var r *reconnectError
	if !errors.As(err, &r) {
		return err
	}
	return x.send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_Reconnect{Reconnect: &controlv1.Reconnect{
		RetryAfter: durationpb.New(r.after), Reason: r.reason,
	}}})
}

// Stream serves one Node's stream (docs/adr/0007-control-stream-protocol.md
// Figure 2): it admits it, answers its Hello with what the Node lacks, and
// then keeps the Node at what its Cluster is owed until either side ends
// the stream.
func (s *Service) Stream(ctx context.Context, p controlstream.Peer, conn controlstream.ServerStream) error {
	x := newSession(s, p, conn)
	if !s.track(x) {
		return x.finish(s.reconnect(controlv1.ReconnectReason_RECONNECT_REASON_DRAIN))
	}
	defer s.untrack(x)
	if s.retired.Load() {
		return errcode.Wrap(controlstream.CodeNoLeader, errRetired)
	}
	if after, ok := s.opens.take(); !ok {
		s.met.shed()
		if after == 0 {
			return errFull()
		}
		return x.finish(&reconnectError{after: after, reason: controlv1.ReconnectReason_RECONNECT_REASON_SHED})
	}
	err := x.serve(ctx)
	if ending := x.ended(); ending != nil {
		err = ending
	}
	return x.finish(err)
}

// serve opens the stream and runs it. A panic of what the stream does, on any
// goroutine, ends this stream alone and goes on in the RPC's.
func (x *session) serve(ctx context.Context) error {
	hello, err := x.hello()
	if err != nil {
		return err
	}
	if len(hello.retired) > 0 {
		if err := x.s.present(hello.retired, x.peer.NodeID, x.peer.Source); err != nil {
			return err
		}
	}
	if err := x.admit(ctx); err != nil {
		return err
	}
	x.start(hello)
	old, ok := x.s.local.enter(x, x.st)
	if !ok {
		return errCopied()
	}
	defer x.leave(ctx)
	if old != nil {
		old.end(errSuperseded())
	}
	x.s.met.admitted()
	x.s.log.DebugContext(ctx, "Node connected", slog.String(catalog.KeyNodeID, x.peer.NodeID), slog.String(catalog.KeyCluster, x.peer.Cluster))
	x.parts, ctx = goroutine.NewGroup(ctx)
	defer x.parts.Stop()
	defer x.ender.StopReceiving()
	defer x.release()
	x.parts.Go(x.receive)
	return x.run(ctx)
}

// leave records the end of the stream once nothing of it runs any longer.
func (x *session) leave(ctx context.Context) {
	x.mu.Lock()
	seen, unknown := x.received, x.inbox.unknown
	x.mu.Unlock()
	x.s.local.leave(x, seen)
	if unknown > 0 {
		x.s.log.WarnContext(ctx, "the Node sent messages of a kind this release does not know", slog.String(catalog.KeyNodeID, x.peer.NodeID),
			slog.String(catalog.KeyCluster, x.peer.Cluster), slog.Int(catalog.KeyCount, unknown))
	}
}

// hello receives the Node's first message, which is a Hello.
func (x *session) hello() (helloMsg, error) {
	guard := x.s.clk.AfterFunc(helloTimeout, x.ender.StopReceiving)
	defer guard.Stop()
	m, err := x.conn.Receive()
	fired := !guard.Stop()
	switch {
	case x.ended() != nil:
		return helloMsg{}, x.ended()
	case err != nil && fired:
		return helloMsg{}, malformed("no Hello within %s", helloTimeout)
	case errors.Is(err, io.EOF):
		return helloMsg{}, malformed("the stream ended before a Hello")
	case err != nil:
		return helloMsg{}, fmt.Errorf("stream: the Hello: %w", err)
	}
	h, ok := m.GetMessage().(*controlv1.StreamRequest_Hello)
	if !ok {
		return helloMsg{}, malformed("the first message is no Hello")
	}
	return readHello(h.Hello)
}

// admit admits the Node's certificate. A replica that may not have applied
// the Node's enrollment yet waits for it up to catchUp.
func (x *session) admit(ctx context.Context) error {
	limit := x.s.clk.NewTimer(catchUp)
	defer limit.Stop()
	for {
		changed := x.s.o.Store.Changed()
		var admitErr error
		if err := x.s.o.Store.View(func(v controlstore.View) {
			x.rec, admitErr = Admit(v, x.peer)
			x.admitted = admitKey{
				node: modified(v, fleet.BucketNodes, x.peer.NodeID), definition: modified(v, fleet.BucketClusters, x.peer.Cluster),
				restore: modified(v, backup.BucketRecovery, backup.KeyRestore),
			}
		}); err != nil {
			return coded(err)
		}
		if !errors.Is(admitErr, errBehind) {
			return admitErr
		}
		select {
		case <-changed:
		case <-limit.C():
			return admitErr
		case <-x.signal:
			if err := x.ended(); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// start takes over what a Hello says. What the Node is owed is not known
// before the stream first reads it.
func (x *session) start(h helloMsg) {
	x.config.undecided = true
	x.st = fleet.NodeStatus{
		NodeID: x.peer.NodeID, Cluster: x.peer.Cluster, Replica: x.s.o.Store.ServerID(),
		BinaryVersion: h.version, SchemaLevels: h.levels, ActiveDigest: h.active, LKGDigest: h.lkg,
		AnchorSetVersion: h.anchorSet, Delivery: x.config.state(),
	}
	x.config.fence = h.fence
	x.config.hello = fleet.AssignmentRef{Epoch: h.fence.Epoch, Seq: h.fence.Seq, Digest: h.active}
	x.feed.delivered = h.revocation
	x.mu.Lock()
	defer x.mu.Unlock()
	x.received, x.opening = x.s.clk.Now(), false
}

// receive receives the Node's messages until the stream ends.
func (x *session) receive() {
	for more := true; more; {
		more = x.got(x.conn.Receive())
		x.wake()
	}
}

// got leaves what the stream gave for the session, and reports whether there may be
// more.
func (x *session) got(m *controlv1.StreamRequest, err error) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if err == nil {
		x.received = x.s.clk.Now()
		err = x.inbox.put(m)
	}
	x.readErr = err
	return err == nil
}

// pull takes what other goroutines left for the session.
func (x *session) pull() (items []any, renewed *renewal, received time.Time, readErr, ending error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	renewed, x.renewed = x.renewed, nil
	return x.inbox.take(), renewed, x.received, x.readErr, x.ending
}

// run is the stream's loop: it handles what came, looks at what the Node is
// owed, sends the most urgent message, one at a time so a more urgent one
// never waits for more than one, and waits when there is none.
func (x *session) run(ctx context.Context) error {
	timer := x.s.clk.NewTimer(controlstream.HeartbeatInterval)
	defer timer.Stop()
	for {
		items, renewed, received, readErr, ending := x.pull()
		if ending != nil {
			return ending
		}
		now := x.s.clk.Now()
		x.due = time.Time{}
		for _, item := range items {
			if err := x.handle(item, now); err != nil {
				return err
			}
		}
		if renewed != nil {
			x.renewals.took(renewed)
		}
		switch {
		case errors.Is(readErr, io.EOF):
			return nil
		case readErr != nil:
			return readErr
		}
		if err := x.expire(now, received); err != nil {
			return err
		}
		if err := x.refresh(now); err != nil {
			return err
		}
		x.decide(now)
		if x.rebalance() {
			return x.s.reconnect(controlv1.ReconnectReason_RECONNECT_REASON_REBALANCE)
		}
		sent, err := x.step(ctx, now)
		if err != nil {
			return err
		}
		x.publish()
		if sent {
			continue
		}
		timer.ResetAt(x.due)
		select {
		case <-x.signal:
		case <-timer.C():
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// handle handles one message of the Node.
func (x *session) handle(item any, now time.Time) error {
	switch m := item.(type) {
	case ackMsg:
		if x.feed.answers(m.nonce) {
			x.revocationsAcked(m, now)
			return nil
		}
		return x.acked(m, now)
	case nackMsg:
		x.nacked(m, now)
	case beatMsg:
		x.beat(m, now)
	case renewMsg:
		x.renewals.ask(m)
	}
	return nil
}

// expire ends a stream that lasted as long as it may: until the Node has
// missed three heartbeats, or its certificate expires.
func (x *session) expire(now, received time.Time) error {
	silent := received.Add(disconnectAfter(x.tolerated))
	if !now.Before(silent) {
		return errcode.Errorf(controlstream.CodeShed, "no message for %s, three heartbeats", now.Sub(received).Round(time.Second))
	}
	x.at(silent)
	expiry := x.peer.Certificate.NotAfter
	if now.Before(expiry) {
		x.at(expiry)
		return nil
	}
	if x.rec.NotAfter.After(expiry) {
		// The Node holds a renewed certificate: it dials again with that one.
		return x.s.reconnect(controlv1.ReconnectReason_RECONNECT_REASON_UNSPECIFIED)
	}
	return errcode.Errorf(controlstream.CodeIdentity, "the Node certificate expired at %s", expiry.UTC().Format(time.RFC3339))
}

// refresh reads what the Control Store holds for the Node, and ends the
// stream of a Node it no longer admits.
func (x *session) refresh(now time.Time) error {
	var readErr error
	accepted := false
	if err := x.s.o.Store.View(func(v controlstore.View) {
		var cs *clusterState
		if cs, readErr = x.s.states.of(v, x.peer.Cluster); readErr != nil {
			return
		}
		k := watchKeyOf(v, cs, x.peer.Cluster, x.peer.NodeID)
		x.cs = cs
		if k.admit != x.admitted {
			if x.rec, readErr = Admit(v, x.peer); readErr != nil {
				return
			}
			x.admitted = k.admit
		}
		if k.quarantine != x.quarantineIndex {
			if x.quarantine, _, _, readErr = fleet.Get[fleet.Quarantine](v, fleet.BucketQuarantine, fleet.Key(x.peer.Cluster, x.peer.NodeID)); readErr != nil {
				return
			}
			x.quarantineIndex = k.quarantine
		}
		if k.redelivery != x.redeliveryIndex {
			var r fleet.Redelivery
			var ok bool
			if r, _, ok, readErr = fleet.Get[fleet.Redelivery](v, fleet.BucketRedeliveries, fleet.Key(x.peer.Cluster, x.peer.NodeID)); readErr != nil {
				return
			}
			x.redeliveryIndex = k.redelivery
			if ok {
				x.config.redeliver(r.At)
			}
		}
		accepted = x.config.read(v, x.rec.Environment, x.peer.Cluster, x.st.ActiveDigest)
	}); err != nil {
		return coded(err)
	}
	if h := x.config.hello; accepted && x.st.Acked != h {
		// The Hello names an assignment the Node accepted: that is its Ack,
		// whether the Node is owed that one or not.
		x.update(true, func(st *fleet.NodeStatus) { st.Acked = h })
	}
	if readErr == nil {
		x.unread = ""
		return nil
	}
	if _, ok := errcode.CodeOf(readErr); ok || x.cs == nil {
		return readErr
	}
	// A record that does not read serves nobody, and dialing again would not
	// change it: the Node keeps what it runs, and its stream.
	if text := readErr.Error(); text != x.unread {
		x.unread = text
		x.s.log.Error("a stream's records do not read", slog.String(catalog.KeyNodeID, x.peer.NodeID), slog.String(catalog.KeyError, text))
	}
	x.at(now.Add(controlstream.MarkInterval))
	return nil
}

// beat takes over a Heartbeat.
func (x *session) beat(b beatMsg, now time.Time) {
	x.replyDue = true
	x.feed.reported(b.revocation)
	if held := x.feed.verified; held < x.st.RevocationSeq {
		x.update(false, func(st *fleet.NodeStatus) { st.RevocationSeq = held })
	}
	if b.sameStatus(&x.st) {
		x.st.LastSeen, x.st.Counters = now, b.counters
		x.s.local.beat(x, now, b.counters)
		return
	}
	x.update(false, func(st *fleet.NodeStatus) {
		b.apply(st)
		st.LastSeen = now
	})
}

// step sends the most urgent message that is due, and reports whether it
// sent one: revocations first, then what the Node waits for, then
// configuration, a chunk at a time. Each kind holds only its latest state,
// which is the send queue of four.
func (x *session) step(ctx context.Context, now time.Time) (bool, error) {
	for _, next := range []func(context.Context, time.Time) (bool, error){x.sendRevocations, x.sendReply, x.sendRenewal, x.sendConfiguration} {
		if sent, err := next(ctx, now); sent || err != nil {
			return sent, err
		}
	}
	return false, nil
}

// sendReply answers the last Heartbeat.
func (x *session) sendReply(_ context.Context, _ time.Time) (bool, error) {
	if !x.replyDue {
		return false, nil
	}
	x.replyDue = false
	interval := x.s.heartbeat(x.cs)
	reply := &controlv1.HeartbeatReply{HeartbeatInterval: durationpb.New(interval)}
	if !x.cs.hold {
		reply.Promotion, reply.ClusterNodeCount = x.promotion(), x.cs.count
	}
	if err := x.send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_HeartbeatReply{HeartbeatReply: reply}}); err != nil {
		return false, err
	}
	x.tolerated, x.interval = max(x.interval, interval), interval
	x.s.local.tolerate(x, x.tolerated)
	return true, nil
}

// rebalance reports whether a replica that is stale for too long sends the
// Node away: at once when it runs a Revision, else once it was served the
// last committed one, or cannot be.
func (x *session) rebalance() bool {
	if !x.s.rebalancing.Load() {
		return false
	}
	return !x.st.ActiveDigest.IsZero() || !x.config.waiting() && !x.servable()
}

// publish writes how far the Node's assignment got into its status, where no
// answer of the Node did. The leader acts on a Node that lags and on one
// that needs nothing more, as when a Hello was its Ack, so it hears of those
// at once.
func (x *session) publish() {
	state, owed := x.config.state(), x.config.owed()
	if state == x.st.Delivery && owed == x.st.Owed {
		return
	}
	acknowledged := state == fleet.DeliverySettled && owed != (fleet.AssignmentRef{}) && owed == x.st.Acked
	x.update(acknowledged || state == fleet.DeliveryLagging, func(*fleet.NodeStatus) {})
}

// held reports whether a quarantine keeps an assignment from the Node.
func (x *session) held(a *assigned) bool {
	return x.quarantineIndex != 0 && x.quarantine.Holds(a.Fence.Epoch, a.Fence.Seq)
}

// serving reports whether this replica serves Nodes at all.
func (s *Service) serving() error {
	switch {
	case s.retired.Load():
		return errcode.Wrap(controlstream.CodeNoLeader, errRetired)
	case s.draining.Load():
		return errcode.Errorf(controlstream.CodeNoLeader, "the replica is stopping")
	}
	return nil
}

// errFull refuses a new stream of a replica that takes no more of them now.
func errFull() error {
	return errcode.Errorf(controlstream.CodeShed, "the replica takes no more new streams now; try again later")
}

// Serving says why this replica would not keep a new stream of an enrolled Node
// now, nil while it would: it is retired or stopping, it heard no leader for so
// long that it sends its Nodes away, or it sheds new streams.
func (s *Service) Serving() error {
	if err := s.serving(); err != nil {
		return err
	}
	if s.rebalancing.Load() {
		return errcode.Errorf(controlstream.CodeNoLeader, "the replica heard no leader for too long")
	}
	if !s.opens.open() {
		return errFull()
	}
	return nil
}

// reconnect returns the end of a stream whose Node dials again, spread over
// the time the other replicas take to admit this replica's Nodes.
func (s *Service) reconnect(reason controlv1.ReconnectReason) error {
	after := time.Duration(s.local.streams()) * time.Second / openRate
	return &reconnectError{after: min(max(after, time.Second), controlstream.RedialCap), reason: reason}
}

// Heartbeats under load.
const (
	// streamCapacity is how many streams a replica is sized for (hypothesis):
	// past it the heartbeat interval grows with their number, so the
	// replica reads no more heartbeats a second than at its capacity.
	streamCapacity = 5000
	// maxInterval bounds the raised interval (target).
	maxInterval = time.Minute
)

// heartbeat returns the interval the Nodes of a Cluster are told. It never
// rises for a Cluster with an active Rollout, whose gates read the
// heartbeats.
func (s *Service) heartbeat(cs *clusterState) time.Duration {
	n := s.local.streams()
	if n <= streamCapacity || cs.delivers && cs.delivery.Rollout != "" {
		return controlstream.HeartbeatInterval
	}
	raised := controlstream.HeartbeatInterval * time.Duration(n) / streamCapacity
	return min(raised.Round(time.Second), maxInterval)
}

// track registers a stream; false once the replica drains, which takes no
// new one.
func (s *Service) track(x *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining.Load() {
		return false
	}
	s.streams[x] = struct{}{}
	return true
}

// untrack forgets a stream whose handler returns.
func (s *Service) untrack(x *session) {
	x.close()
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.streams, x)
}

// all returns every stream, those still opening included.
func (s *Service) all() []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*session, 0, len(s.streams))
	for x := range s.streams {
		out = append(out, x)
	}
	return slices.Clip(out)
}
