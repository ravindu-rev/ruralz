// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// errSilent is the end of a stream that brought nothing for too long.
var errSilent = errors.New("no message from Ruralz Control for three heartbeat intervals")

// ending is how a stream, or the attempt to open one, ended.
type ending struct {
	// established is set once Ruralz Control sent a message on it, lasted
	// how long ago it did.
	established bool
	lasted      time.Duration
	// err is why it ended, nil when Ruralz Control ended it without an
	// error.
	err error
	// reconnect is the message that asked the Node to dial again.
	reconnect *controlv1.Reconnect
	// left is set when the Node ended it itself, to open the next one under
	// a new identity.
	left bool
	// id is the identity it was opened under, nil when the Node has none
	// and opened nothing, and at the place of its address.
	id *enrollment.Identity
	at int
}

// dial opens one stream after another until ctx ends or Stop, waiting for
// the first Enrollment while the Node holds no identity.
func (s *Session) dial(ctx context.Context) {
	b := controlstream.Backoff{Rand: s.cfg.Rand}
	var reasons [maxAddresses]string
	for ctx.Err() == nil && !s.stopping() {
		e := s.serve(ctx)
		if ctx.Err() != nil || s.stopping() {
			return
		}
		if e.id == nil {
			s.enroll(wantIdentity)
			s.wait(ctx, nil)
			continue
		}
		s.lost(e)
		s.cfg.Addresses.ended(e.outcome())
		reasons[e.at] = s.report(ctx, e, reasons[e.at])
		t := s.clk.NewTimer(s.cfg.Addresses.wait(s.pause(&b, e)))
		s.wait(ctx, t.C())
		t.Stop()
	}
}

// wait returns once fire does or a redial is due at once: after a new
// identity, or a SIGHUP.
func (s *Session) wait(ctx context.Context, fire <-chan time.Time) {
	select {
	case <-ctx.Done():
	case <-s.stopped:
	case <-s.redial:
	case <-fire:
	}
}

// pause returns how long to wait before the dial after e. A Reconnect names
// the least wait, to which the Node adds up to as much again, so the Nodes
// of a drained or shedding replica do not come back at once; anything else
// waits by the redial backoff, which starts over after a stream that
// outlived a heartbeat interval.
func (s *Session) pause(b *controlstream.Backoff, e ending) time.Duration {
	if e.established && e.lasted >= controlstream.HeartbeatInterval {
		b.Reset()
	}
	if e.reconnect != nil {
		after := min(max(e.reconnect.GetRetryAfter().AsDuration(), 0), maxRetryAfter)
		return after + b.Jitter(max(after, controlstream.RedialBase))
	}
	if refused(e.err) && s.replaced(e.id) {
		return 0
	}
	return b.Next()
}

// refused reports whether Ruralz Control refused the Node's identity.
func refused(err error) bool {
	code, _ := errcode.CodeOf(err)
	return code == controlstream.CodeIdentity
}

// replaced reports whether the Node holds another certificate than id's by
// now: a refusal of id says nothing about it.
func (s *Session) replaced(id *enrollment.Identity) bool {
	cur := s.cfg.Store.Current()
	return cur != nil && !bytes.Equal(cur.Certificate().Certificate[0], id.Certificate().Certificate[0])
}

// report logs how a stream ended, a reason other than last, the one before
// it at the same address, at WARN and the same again at DEBUG, and asks for an
// Enrollment when Ruralz Control refused the identity. It returns the reason:
// the innermost error, since what wraps it may name the port of one connection.
func (s *Session) report(ctx context.Context, e ending, last string) string {
	if e.left {
		return ""
	}
	why := "Ruralz Control ended it"
	switch {
	case e.reconnect != nil:
		why = "Ruralz Control asked the Node to dial again: " + reconnectReason(e.reconnect)
	case e.err != nil:
		why = e.err.Error()
	}
	reason := why
	for err := e.err; err != nil; err = errors.Unwrap(err) {
		reason = err.Error()
	}
	if refused(e.err) && !s.replaced(e.id) {
		s.enroll(wantAccepted)
	}
	address := s.cfg.Addresses.list[e.at].HostPort
	switch {
	case e.established && e.reconnect != nil:
		s.log.InfoContext(ctx, "the Control Stream ended", catalog.KeyAddress, address, catalog.KeyReason, why)
		return ""
	case e.established:
		s.log.WarnContext(ctx, "the Control Stream ended; the Node keeps serving its active Revision", catalog.KeyAddress, address, catalog.KeyReason, why)
	case reason != last:
		s.log.WarnContext(ctx, "the Control Stream could not be opened; the Node keeps serving its active Revision", catalog.KeyAddress, address, catalog.KeyReason, why)
	default:
		s.log.DebugContext(ctx, "the Control Stream could not be opened", catalog.KeyAddress, address, catalog.KeyReason, why)
	}
	return reason
}

// reconnectReason names the reason of a Reconnect as the protocol's table
// does.
func reconnectReason(r *controlv1.Reconnect) string {
	return strings.ToLower(strings.TrimPrefix(r.GetReason().String(), "RECONNECT_REASON_"))
}

// serve opens a stream under the Node's identity and serves it until it
// ends. An identity that expired is dialed with all the same: the Node
// then enrolls again, and Ruralz Control answers when it is reachable.
func (s *Session) serve(ctx context.Context) ending {
	var cs controlstream.ClientStream
	defer func() {
		if cs != nil {
			cs.Close()
		}
	}()
	work, ctx := goroutine.NewGroup(ctx)
	defer work.Stop() // nothing sends on a closed stream
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st := s.next(ctx, cancel)
	if st == nil {
		return ending{}
	}
	defer s.noStream()
	if st.id.Expired(s.clk.Now()) {
		s.enroll(wantAccepted)
	}
	work.Go(func() { st.send(ctx) })
	if st.at == second {
		work.Go(func() { st.askFirst(ctx) })
	}
	open, err := s.cfg.Addresses.list[st.at].Client.Open(ctx, s.hello(st.id))
	if err != nil {
		return st.ended(err)
	}
	cs = open
	st.opened <- cs
	return st.receive(ctx, cs)
}

// next makes the stream about to be opened under the identity the Node holds
// now, nil without one. An Enrollment that ends meanwhile finds either the
// stream or a dial that starts later: the wish to dial at once that came
// before this one is met.
func (s *Session) next(ctx context.Context, cancel context.CancelFunc) *stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	drain(s.redial)
	id := s.cfg.Store.Current()
	if id == nil {
		return nil
	}
	s.stream = newStream(s, id, s.cfg.Addresses.next(ctx), cancel)
	return s.stream
}

// noStream notes that the stream ended.
func (s *Session) noStream() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stream = nil
}

// established notes the first message Ruralz Control sent on a stream: the
// Node is attached, and its identity accepted.
func (s *Session) established(ctx context.Context, st *stream) {
	again, since := s.attach(st)
	if again {
		count(s.cfg.Metrics.Reconnected)
	}
	s.log.InfoContext(ctx, "the Node is attached to Ruralz Control", catalog.KeyAddress, s.cfg.Addresses.list[st.at].HostPort,
		catalog.KeyNodeID, st.id.NodeID.String(), catalog.KeyCluster, st.id.Cluster, "after", s.clk.Since(since).String())
	s.loader.SourceAnswered()
	notify(st.owed)
}

// attach notes that Ruralz Control answered on st. It returns whether a stream
// or an attempt came before it, and since when the Node was not attached.
func (s *Session) attach(st *stream) (again bool, since time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	again, since = s.retrying, s.since
	s.attached, s.retrying, s.since = true, false, time.Time{}
	if s.want == wantAccepted {
		s.want = wantNone
	}
	s.degradedLocked(false)
	s.reachedLocked(st)
	s.cfg.Addresses.established()
	return again, since
}

// reachedLocked drops the wish to dial at once that a SIGHUP left while st
// was being opened, now that Ruralz Control answered on it: left behind, it
// would cut short the wait after st, which a Reconnect may have named. The
// wish of an Enrollment is for the stream after st and stays. The caller
// holds mu.
func (s *Session) reachedLocked(st *stream) {
	if !st.left.Load() {
		drain(s.redial)
	}
}

// lost notes a stream that ended, or an attempt that established none.
func (s *Session) lost(e ending) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retrying = s.retrying || !e.left || e.established
	if s.attached {
		s.attached, s.since = false, s.clk.Now()
		if !s.waiting {
			s.degradedLocked(true)
		}
	}
	if !e.established && !e.left {
		count(s.cfg.Metrics.Failed)
	}
}

// count adds one to c, when there is one.
func count(c emit.Counter) {
	if c != nil {
		c.Add(0, 1)
	}
}

// ended returns the ending of a stream whose Open or Receive returned err.
func (st *stream) ended(err error) ending {
	e := ending{id: st.id, at: st.at, left: st.left.Load(), err: err}
	if !st.since.IsZero() {
		e.established, e.lasted = true, st.s.clk.Since(st.since)
	}
	switch cause := st.cause.Load(); {
	case cause != nil:
		e.err = *cause
	case errors.Is(err, io.EOF):
		e.err = nil
	}
	return e
}

// hello returns the first message of a stream opened under id.
func (s *Session) hello(id *enrollment.Identity) *controlv1.Hello {
	state := s.loader.State()
	h := &controlv1.Hello{
		ActiveDigest: wireDigest(state.Active.Digest), LkgDigest: wireDigest(state.LastKnownGood),
		BinaryVersion: s.cfg.Version, SchemaLevels: s.cfg.SchemaLevels,
		AnchorSetVersion: controlstream.Timestamp(id.AnchorSetVersion()), RevocationSeq: s.revocationSeq(),
	}
	s.mu.Lock()
	h.LastNonce = s.lastNonce
	s.mu.Unlock()
	if m := id.Assigned(); m != nil {
		epoch, seq := m.StoreEpoch, m.Sequence
		// The pair is saved before the Revision activates. A crash in
		// between leaves the signed objects of an older assignment of the
		// same Revision, and naming the newer pair would answer for signed
		// objects the Node does not hold: it names the pair it holds, and
		// Ruralz Control sends the newer ones again.
		if a := state.Assignment; !state.Active.Digest.IsZero() && state.Active.Digest.String() == m.Digest && a.Digest == m.Digest {
			epoch, seq = a.StoreEpoch, a.AssignmentSeq
		}
		h.StoreEpoch, h.AssignmentSeq = controlstream.Timestamp(nanos(epoch)), seq
	}
	for _, r := range id.Retired() {
		h.RetirementRecords = append(h.RetirementRecords, controlstream.Signed(r.Signed))
	}
	return h
}

// wireDigest returns a digest's wire form, empty for none.
func wireDigest(d revision.Digest) string {
	if d.IsZero() {
		return ""
	}
	return d.String()
}

// nanos returns a verified storeEpoch as Unix nanoseconds.
func nanos(t signed.Time) uint64 {
	n, _ := t.Nanos() // a signed object with another time was refused
	return n
}
