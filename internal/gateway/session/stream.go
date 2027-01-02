// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// errNoAnswer is the end of a question to the first address past askTimeout.
var errNoAnswer = errors.New("no answer within the time limit")

// stream is one stream: receive reads it on the dialing goroutine, and send
// writes it on its own.
type stream struct {
	s *Session
	// id is the identity it is opened under, and at the place of its address.
	id *enrollment.Identity
	at int
	// cancel ends it; cause is why the Node did, and left that it only
	// makes place for the next.
	cancel context.CancelFunc
	cause  atomic.Pointer[error]
	left   atomic.Bool

	// opened hands the open stream to send.
	opened chan controlstream.ClientStream
	// queue holds the answers waiting to be sent.
	queue chan *controlv1.StreamRequest
	// renewed takes the answers to a RenewRequest, paced a changed
	// heartbeat interval, owed a mismatched re-hash and ask a SIGHUP, each
	// the latest.
	renewed          chan *controlv1.RenewResponse
	paced, owed, ask chan struct{}

	// interval is the heartbeat interval in nanoseconds.
	interval atomic.Int64
	// attached is set by the first message Ruralz Control sent.
	attached atomic.Bool

	// since is when that message came, and snapshot the Snapshot being
	// received: both are receive's alone.
	since    time.Time
	snapshot *snapshot
}

// newStream returns a stream about to be opened under id at the address in
// the place at, which cancel ends.
func newStream(s *Session, id *enrollment.Identity, at int, cancel context.CancelFunc) *stream {
	st := &stream{
		s: s, id: id, at: at, cancel: cancel,
		opened: make(chan controlstream.ClientStream, 1), queue: make(chan *controlv1.StreamRequest, answers),
		renewed: make(chan *controlv1.RenewResponse, 1), paced: make(chan struct{}, 1), owed: make(chan struct{}, 1), ask: make(chan struct{}, 1),
	}
	st.interval.Store(int64(controlstream.HeartbeatInterval))
	return st
}

// every returns the heartbeat interval.
func (st *stream) every() time.Duration { return time.Duration(st.interval.Load()) }

// silence returns how long a stream may bring nothing: three heartbeats
// without a reply, and never less than Ruralz Control gives a Node to
// answer, which leaves a slow link the time a chunk takes.
func (st *stream) silence() time.Duration {
	return max(controlstream.MissedHeartbeats*st.every(), controlstream.AckTimeout)
}

// fail ends the stream because of err.
func (st *stream) fail(err error) {
	st.cause.CompareAndSwap(nil, &err)
	st.cancel()
}

// leave ends the stream to open the next one at once.
func (st *stream) leave() {
	st.left.Store(true)
	st.cancel()
}

// askFirst asks the first address from time to time, while the stream keeps
// the Node at the second, whether it serves the Node again, and once it does
// leads the Node back. A SIGHUP has it ask at once.
func (st *stream) askFirst(ctx context.Context) {
	a := st.s.cfg.Addresses
	for {
		t := st.s.clk.NewTimerAt(a.question())
		select {
		case <-ctx.Done():
		case <-st.ask:
		case <-t.C():
		}
		t.Stop()
		if ctx.Err() != nil {
			return
		}
		err := st.question(ctx)
		if ctx.Err() != nil {
			return
		}
		a.answered(err == nil)
		if err == nil {
			st.goBack(ctx)
			return
		}
		st.s.log.DebugContext(ctx, "the first address of RURALZ_CONFIG does not serve the Node again yet",
			catalog.KeyAddress, a.list[first].HostPort, catalog.KeyReason, err.Error())
	}
}

// question asks the first address once, bounded by askTimeout.
func (st *stream) question(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := st.s.clk.AfterFunc(askTimeout, func() { cancel(errNoAnswer) })
	defer t.Stop()
	err := st.s.cfg.Addresses.list[first].Client.Serves(ctx)
	if cause := context.Cause(ctx); err != nil && cause != nil {
		return fmt.Errorf("%w: %w", cause, err)
	}
	return err
}

// goBack ends the stream to open the next one at the first address at once.
func (st *stream) goBack(ctx context.Context) {
	s := st.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream != st {
		return // it ended meanwhile, and the next one goes there anyway
	}
	s.log.InfoContext(ctx, "the first address of RURALZ_CONFIG serves again; the Node goes back to it",
		catalog.KeyAddress, s.cfg.Addresses.list[first].HostPort)
	notify(s.redial)
	st.leave()
}

// receive takes Ruralz Control's messages until the stream ends.
func (st *stream) receive(ctx context.Context, cs controlstream.ClientStream) ending {
	quiet := st.s.clk.AfterFunc(st.silence(), func() { st.fail(errSilent) })
	defer quiet.Stop()
	for {
		m, err := cs.Receive()
		if err != nil {
			return st.ended(err)
		}
		quiet.Stop() // the time this Node takes to apply a message is no silence
		if r := m.GetReconnect(); r != nil {
			st.s.mu.Lock()
			st.s.reachedLocked(st)
			st.s.mu.Unlock()
			e := st.ended(nil)
			e.reconnect = r
			return e
		}
		if st.since.IsZero() {
			st.since = st.s.clk.Now()
			st.attached.Store(true)
			st.s.established(ctx, st)
		}
		if err := st.take(ctx, m); err != nil {
			return st.ended(err)
		}
		quiet.Reset(st.silence())
	}
}

// take handles one message; an error ends the stream.
func (st *stream) take(ctx context.Context, m *controlv1.StreamResponse) error {
	switch v := m.GetMessage().(type) {
	case *controlv1.StreamResponse_Snapshot:
		return st.takeSnapshot(ctx, v.Snapshot)
	case *controlv1.StreamResponse_Delta:
		return st.takeDelta(v.Delta)
	case *controlv1.StreamResponse_TrustUpdate:
		return st.takeTrust(v.TrustUpdate)
	case *controlv1.StreamResponse_HeartbeatReply:
		st.takeReply(ctx, v.HeartbeatReply)
	case *controlv1.StreamResponse_RevocationUpdate:
		return st.takeRevocations(v.RevocationUpdate)
	case *controlv1.StreamResponse_RenewResponse:
		select {
		case st.renewed <- v.RenewResponse:
		default: // the one before it still waits: it answers the same request
		}
	default:
		// A newer minor adds messages an older Node does not know
		// (docs/engineering/04-release-versioning-and-compatibility.md
		// "Control Stream versioning").
		st.s.log.DebugContext(ctx, "Ruralz Control sent a message this version does not know")
	}
	return nil
}

// answer queues a message for the stream it answers. It never blocks, so
// the loader may call it under its lock: nobody waits on a stream that
// ended, and a stream whose queue is full is no longer read, so it ends.
func (st *stream) answer(m *controlv1.StreamRequest) {
	select {
	case st.queue <- m:
	default:
		st.fail(errors.New("the answers waiting to be sent are over the limit"))
	}
}

// send writes the Node's messages after the Hello until the stream ends.
// Its first is a Heartbeat, whose reply shows that Ruralz Control took the
// stream even when it has nothing else to send.
func (st *stream) send(ctx context.Context) {
	s := st.s
	var cs controlstream.ClientStream
	select {
	case cs = <-st.opened:
	case <-s.stopped:
		st.cancel()
		return
	case <-ctx.Done():
		return
	}
	last := s.clk.Now()
	beat := s.clk.NewTimer(st.every())
	defer beat.Stop()
	r := newRenewal(st)
	defer r.timer.Stop()
	err := cs.Send(s.heartbeat(false))
	for err == nil {
		select {
		case <-ctx.Done():
			return
		case <-s.stopped:
			st.goodbye(cs)
			return
		case m := <-st.queue:
			err = cs.Send(m)
		case <-st.owed:
			err = st.sendOwed(cs)
		case <-st.paced:
			beat.ResetAt(last.Add(st.every()))
		case <-beat.C():
			last = s.clk.Now()
			beat.ResetAt(last.Add(st.every()))
			s.cfg.Store.Flush()
			err = cs.Send(s.heartbeat(false))
		case <-r.timer.C():
			err = r.due(ctx, cs)
		case resp := <-st.renewed:
			r.answered(ctx, resp)
		}
	}
	// A stream Ruralz Control ended says why to Receive.
	if !errors.Is(err, controlstream.ErrStreamEnded) {
		st.fail(err)
	}
}

// goodbye sends the answers that wait and the Heartbeat of a Node that
// drains, then ends the Node's side; Ruralz Control ends the stream once it
// read them. Stop bounds it.
func (st *stream) goodbye(cs controlstream.ClientStream) {
	for len(st.queue) > 0 {
		if cs.Send(<-st.queue) != nil {
			st.cancel()
			return
		}
	}
	if cs.Send(st.s.heartbeat(true)) != nil || cs.CloseSend() != nil {
		st.cancel()
	}
}

// sendOwed reports the mismatched re-hashes once the stream is
// established: a Nack without a nonce each, after which the next delivery
// is a Snapshot.
func (st *stream) sendOwed(cs controlstream.ClientStream) error {
	if !st.attached.Load() {
		return nil
	}
	s := st.s
	s.mu.Lock()
	owed := slices.Clone(s.owed)
	s.mu.Unlock()
	for _, d := range owed {
		err := cs.Send(nackMessage(&controlv1.Nack{
			Digest: d.String(), Code: codeDigest, Class: controlv1.NackClass_NACK_CLASS_TRANSIENT,
			Detail: "the canonical form this Node holds no longer hashes to its digest",
		}))
		if err != nil {
			return err
		}
		s.mu.Lock()
		if i := slices.Index(s.owed, d); i >= 0 {
			s.owed = slices.Delete(s.owed, i, i+1)
		}
		s.mu.Unlock()
	}
	return nil
}

// heartbeat returns a Heartbeat of the Node's state now.
func (s *Session) heartbeat(draining bool) *controlv1.StreamRequest {
	state := s.loader.State()
	h := &controlv1.Heartbeat{
		ActiveDigest: wireDigest(state.Active.Digest), LkgDigest: wireDigest(state.LastKnownGood),
		SchemaLevels: s.cfg.SchemaLevels, Ready: !draining && s.cfg.Ready(), Draining: draining,
		ActiveSigningKeyId: state.Record.SigningKeyID(), LkgSigningKeyId: state.LastKnownGoodRecord.SigningKeyID(),
		RevocationSeq: s.revocationSeq(), RevokedKeysServed: s.servedKeys(),
	}
	counts := s.cfg.Rollouts.Counts()
	h.RolloutCounters = make(map[string]*controlv1.RolloutCounters, len(counts))
	for id, c := range counts {
		h.RolloutCounters[id] = &controlv1.RolloutCounters{Requests: c.Requests, ServerErrors: c.ServerErrors, Rejections: c.Rejections}
	}
	return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Heartbeat{Heartbeat: h}}
}

// takeReply applies a HeartbeatReply: the promotion, which every reply
// repeats, the published Node count, and the heartbeat interval.
func (st *stream) takeReply(ctx context.Context, m *controlv1.HeartbeatReply) {
	s := st.s
	if p := m.GetPromotion(); p != nil {
		s.promote(ctx, p)
	}
	if m.ClusterNodeCount != nil && s.cfg.Count != nil {
		s.cfg.Count(m.GetClusterNodeCount())
	}
	if d := m.GetHeartbeatInterval(); d != nil {
		every := min(max(d.AsDuration(), minInterval), maxInterval)
		if st.interval.Swap(int64(every)) != int64(every) {
			notify(st.paced)
		}
	}
}

// promote takes the signed promotion of a HeartbeatReply. A replica that
// fell behind repeats an older one, which changes nothing; any other
// refusal is logged, as nothing answers a HeartbeatReply.
func (s *Session) promote(ctx context.Context, p *controlv1.Signed) {
	env, err := controlstream.Envelope(p)
	if err != nil {
		s.log.WarnContext(ctx, "Ruralz Control sent a malformed promotion", catalog.KeyError, err.Error())
		return
	}
	d, rec, err := s.cfg.Store.AcceptPromotion(env)
	switch {
	case errors.Is(err, enrollment.ErrFenced):
		s.log.DebugContext(ctx, "an older promotion is ignored", catalog.KeyError, err.Error())
	case err != nil:
		s.log.WarnContext(ctx, "the promotion of a HeartbeatReply is refused", catalog.KeyError, err.Error())
	default:
		s.loader.Promote(d, rec)
	}
}

// renewal is the certificate renewal of one stream, send's alone: at two
// thirds of the certificate's lifetime, and again with backoff while
// Ruralz Control cannot answer.
type renewal struct {
	s *Session
	// id is the identity that the stream was opened under: its key proves that
	// the Node asks.
	id      *enrollment.Identity
	timer   clock.Timer
	backoff controlstream.Backoff
	// pending is the request Ruralz Control has not answered, nil without
	// one, and why the reason the last one failed for.
	pending *enrollment.Renewal
	why     string
}

// newRenewal arms the renewal of the certificate st was opened with.
func newRenewal(st *stream) *renewal {
	return &renewal{s: st.s, id: st.id, timer: st.s.clk.NewTimerAt(st.id.RenewalAt()), backoff: controlstream.Backoff{Rand: st.s.cfg.Rand}}
}

// due sends a request, or gives up on one nobody answered and tries again
// later.
func (r *renewal) due(ctx context.Context, cs controlstream.ClientStream) error {
	if r.pending != nil {
		r.again(ctx, "no RenewResponse came")
		return nil
	}
	p, err := r.s.cfg.Store.NewRenewal()
	if err != nil {
		r.again(ctx, err.Error())
		return nil
	}
	proof, err := r.id.SignRenewal(ctx, p.Request, r.s.clk.Now())
	if err != nil {
		r.again(ctx, err.Error())
		return nil
	}
	r.pending = p
	r.timer.Reset(renewTimeout)
	return cs.Send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_RenewRequest{RenewRequest: &controlv1.RenewRequest{
		Csr: p.Request, Proof: controlstream.Signed(proof),
	}}})
}

// again schedules another request, logging a reason that is not the last
// one's at WARN.
func (r *renewal) again(ctx context.Context, why string) {
	r.pending = nil
	r.timer.Reset(r.backoff.Next())
	level := slog.LevelWarn
	if why == r.why {
		level = slog.LevelDebug
	}
	r.why = why
	r.s.log.Log(ctx, level, "the Node certificate was not renewed; the Node asks again",
		catalog.KeyReason, why, catalog.KeyNotAfter, r.s.expiry())
}

// expiry returns when the Node's certificate expires, for a record.
func (s *Session) expiry() string {
	if id := s.cfg.Store.Current(); id != nil {
		return id.Expires().UTC().Format(time.RFC3339)
	}
	return ""
}

// answered takes a RenewResponse. An identity Ruralz Control revoked is
// not renewed: the Node enrolls again. An answer to an earlier request is
// left out, as its certificate is for another key.
func (r *renewal) answered(ctx context.Context, m *controlv1.RenewResponse) {
	if r.pending == nil {
		return
	}
	if e := m.GetError(); e != nil {
		r.again(ctx, e.GetCode()+": "+e.GetDetail())
		if e.GetCode() == controlstream.CodeIdentity {
			r.s.enroll(wantIdentity)
		}
		return
	}
	if err := r.s.cfg.Store.Renew(r.pending, m.GetCertificateChain()); err != nil {
		r.s.log.WarnContext(ctx, "a RenewResponse is refused", catalog.KeyError, err.Error())
		return
	}
	r.pending, r.why = nil, ""
	r.backoff.Reset()
	r.timer.ResetAt(r.s.cfg.Store.Current().RenewalAt())
	r.s.log.InfoContext(ctx, "the Node certificate is renewed", catalog.KeyNotAfter, r.s.expiry())
}
