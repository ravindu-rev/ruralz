// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// CloseTimeout is how long the two peers of a session that ends have, together,
// to take their close frames and answer them (target;
// docs/architecture/07-multi-protocol.md "Backpressure and per-message
// Policies"). It also bounds what a session waits for before it ends: the
// messages in hand when it has to go away, and what a peer said before a write
// to it failed.
const CloseTimeout = 5 * time.Second

// RZ codes of a session that the Node ended.
const (
	// codeUpstream is an Upstream that failed after commit.
	codeUpstream = "RZ-UP-009"
	// codeFault is an internal fault.
	codeFault = "RZ-RT-025"
)

// End is how a session ends: what the Node says to each peer and what it
// records.
type End struct {
	// Client and Upstream are the close frames the hops get; none for a peer
	// that is gone, whose connection is just closed.
	Client, Upstream Close
	// Status is the close code the session is recorded with, CodeLost when it
	// ended without a close frame. An End without one is none: what a Task
	// returns that stopped because the session ends.
	Status Code
	// Code is the RZ code of the failure that ended the session, "" when none
	// did.
	Code string
	// Hasty says that the peers get no time to answer their close frames: one that
	// was waited for long enough does not hold up whoever learns of the end.
	Hasty bool

	// early is set for the end of a hop whose peer may have said more than
	// what ended it: a failed write tells nothing of the close frame that
	// came first.
	early bool
	// cause is the RZ code of the signal that asked the session to go away, ""
	// without one. That is no failure, so it is not recorded.
	cause string
}

// Both returns the End of a session whose peers both get code, recorded with
// it and with the RZ code rz, "" for an end that is no failure.
func Both(code Code, rz string) End {
	return End{Client: Close{Code: code}, Upstream: Close{Code: code}, Status: code, Code: rz}
}

// ClientEnd returns how a session ends after err: the error of a Conn that is
// the hop of the client, or of a stream of messages that came from it. A close
// goes on to the Upstream with its code and is echoed; a client that broke the
// protocol gets what answers that, and one that is gone nothing, while the
// Upstream learns that the Node goes away.
func ClientEnd(err error) End {
	p, ok := errors.AsType[*peerError](err)
	if !ok {
		return streamEnd(err)
	}
	away := Close{Code: CodeGoingAway}
	switch p.cause {
	case peerClosed:
		return End{Client: p.close, Upstream: p.close, Status: p.close.Code}
	case peerBroke:
		return End{Client: p.close, Upstream: away, Status: p.close.Code}
	default:
		return End{Upstream: away, Status: CodeLost, early: p.cause == peerRefuses}
	}
}

// UpstreamEnd is ClientEnd for the hop of the Upstream. A close goes on to the
// client; an Upstream that broke the protocol, or is gone, failed the session,
// which the client learns as an internal error.
func UpstreamEnd(err error) End {
	p, ok := errors.AsType[*peerError](err)
	if !ok {
		return streamEnd(err)
	}
	failed := Both(CodeInternal, codeUpstream)
	switch p.cause {
	case peerClosed:
		return End{Client: p.close, Upstream: p.close, Status: p.close.Code}
	case peerBroke:
		failed.Upstream = p.close
	default:
		failed.Upstream, failed.early = Close{}, p.cause == peerRefuses
	}
	return failed
}

// streamEnd returns how a session ends after err, which no peer caused: what
// package stream ends a stream of messages with, or none where the session
// ends already.
func streamEnd(err error) End {
	code, coded := errcode.CodeOf(err)
	switch {
	case coded && code == stream.CodeTooLarge:
		return Both(CodeTooLarge, code)
	case coded:
		return Both(CodeInternal, code)
	case errors.Is(err, stream.ErrEnd):
		return Both(CodeNormal, "")
	case errors.Is(err, errClosing), errors.Is(err, stream.ErrClosed), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return End{}
	default:
		return Both(CodeInternal, codeFault)
	}
}

// Owner is who may end a session from outside: the request it began with, a
// snapshot.Call, or what keeps a connection that carries the sessions of many
// clients.
type Owner interface {
	// GoingAway returns the channel of the one signal that asks the session to
	// end; nil never does.
	GoingAway() <-chan string
	// Ended returns the RZ code of a hard end once ctx ended with one, and ""
	// before and for any other end of ctx.
	Ended() string
}

// Task is a part of a session that runs on a goroutine of its own, such as one
// direction of it. It returns how the session ends, or no End once it has
// nothing left to do. ctx ends when the session does; so does every use of the
// session's hops.
type Task func(ctx context.Context) End

// Session is the loop of one session, whatever its protocol does with the
// messages: its Tasks read and write them, and the loop decides when the
// session ends and closes both hops.
type Session struct {
	e *Engine
	// client and upstream are the hops; one of them may be missing.
	client, upstream *Conn
	owner            Owner
	gate             *gate
	// slow is the RZ code recorded for a client that takes nothing in time, ""
	// where its own pace is no failure.
	slow string
	// decided, unless it is nil, gets the end of the session before the hops say
	// goodbye.
	decided func(End)

	// ended takes what End was called with first, and stalls the hops whose
	// peer took nothing in time, each once.
	ended  chan End
	stalls chan *Conn

	fault *snapshot.Fault
}

// NewSession returns the session of the hops client and upstream, either of
// which may be nil: a session whose messages the Node itself answers has no
// Upstream of its own, and a connection that carries the sessions of many
// clients has no client.
func (e *Engine) NewSession(client, upstream *Conn, o Owner) *Session {
	s := &Session{e: e, client: client, upstream: upstream, owner: o, gate: newGate(), ended: make(chan End, 1), stalls: make(chan *Conn, 2)}
	for _, c := range s.hops() {
		c.in.gate = s.gate
		c.out.bound.stalled = func() { s.stalls <- c }
	}
	return s
}

// hops returns the hops the session has.
func (s *Session) hops() []*Conn {
	hops := make([]*Conn, 0, 2)
	for _, c := range []*Conn{s.client, s.upstream} {
		if c != nil {
			hops = append(hops, c)
		}
	}
	return hops
}

// End ends the session with e, unless something else did. Any goroutine may
// call it.
func (s *Session) End(e End) {
	select {
	case s.ended <- e:
	default:
	}
}

// Enter takes a message in hand that no peer has sent, such as the answer to one
// that takes its time: a session that has to go away waits for it until Leave, as
// long as it does for any other. It reports false once the session is going away,
// when nothing begins any more. Any goroutine may call it.
func (s *Session) Enter() bool { return s.gate.enter() }

// Leave lets go of a message that Enter took.
func (s *Session) Leave() { s.gate.leave() }

// outcome is how a Task ended.
type outcome struct {
	end   End
	fault *snapshot.Fault
}

// Run runs the session until it is over, its Tasks each on a goroutine of its
// own, and returns how it ended. Both hops are closed then, and nothing of the
// session runs any more.
//
// What ends it first counts: an End of a Task or of the method, a peer that
// takes a write for no longer than its bound, the owner's signal, once the
// messages in hand got where they go, a hard end, or ctx: the deadline of the
// Route ends the session as the signal does. A session whose Tasks all ended
// without an End is complete. A Task that panics ends the session as an
// internal fault, and Run raises a panic of the session again as a
// snapshot.Fault once the session is closed.
func (s *Session) Run(ctx context.Context, tasks ...Task) End {
	work, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	done := make(chan outcome, len(tasks))
	for _, t := range tasks {
		go func() { done <- perform(work, t) }()
	}
	end, left := s.wait(ctx, done, len(tasks))
	stop(errClosing)
	s.blame(s.tell(end))
	s.close(ctx, end)
	for ; left > 0; left-- {
		s.blame((<-done).fault)
	}
	for _, c := range s.hops() {
		c.release()
	}
	if s.fault != nil {
		s.fault.Raise()
	}
	return end
}

// blame keeps f, a panic of the session or nil, for Run to raise again: the
// first one, since others may follow from it.
func (s *Session) blame(f *snapshot.Fault) {
	if s.fault == nil {
		s.fault = f
	}
}

// tell has decided get the end and recovers it.
func (s *Session) tell(end End) (fault *snapshot.Fault) {
	defer goroutine.Catch(func(f goroutine.Fault) { fault = &f })
	if s.decided != nil {
		s.decided(end)
	}
	return nil
}

// perform runs t and recovers it.
func perform(ctx context.Context, t Task) (o outcome) {
	defer goroutine.Catch(func(f goroutine.Fault) { o = outcome{fault: &f} })
	return outcome{end: t(ctx)}
}

// farewell closes c with what say says and recovers it: a hop that cannot be
// closed in peace is cut. hasty is that of the End.
func farewell(c *Conn, say Close, hasty bool) (fault *snapshot.Fault) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		fault = &f
		c.cut()
	})
	c.goodbye(say, hasty)
	return nil
}

// wait waits for the end of the session and returns it with the number of
// Tasks that still run, of which there were running. A panic in here ends the
// session as one of a Task does.
func (s *Session) wait(ctx context.Context, done <-chan outcome, running int) (end End, left int) {
	left = running
	defer goroutine.Catch(func(f goroutine.Fault) {
		s.blame(&f)
		end = Both(CodeInternal, codeFault)
	})
	var (
		// last is the end once limit is over, or nobody is left to find a
		// better one.
		last  = Both(CodeNormal, "")
		timer clock.Timer
		limit <-chan time.Time
		// empty is closed once no message is in hand any more.
		empty <-chan struct{}
	)
	settle := func(e End) {
		if timer == nil {
			last, timer = e, s.e.clk.NewTimer(CloseTimeout)
			limit = timer.C()
		}
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	away := s.owner.GoingAway()
	for {
		select {
		case o := <-done:
			left--
			switch {
			case o.fault != nil:
				s.blame(o.fault)
				return Both(CodeInternal, codeFault), left
			case o.end.early:
				settle(o.end)
			case o.end.Status != 0:
				return o.end, left
			}
			if left == 0 {
				return last, left
			}
		case e := <-s.ended:
			return e, left
		case c := <-s.stalls:
			return s.stalled(c), left
		case why := <-away:
			away = nil
			gone := Both(CodeGoingAway, "")
			gone.cause = why
			// Nothing begins any more once its last time runs.
			empty = s.gate.close()
			settle(gone)
		case <-empty:
			return last, left
		case <-limit:
			return last, left
		case <-ctx.Done():
			return s.expired(ctx), left
		}
	}
}

// stalled returns the end of a session of which the peer of c took nothing in
// time. The client may come back later either way. Its own pace is no failure,
// but on a connection that others share, and that of the Upstream is one.
func (s *Session) stalled(c *Conn) End {
	e := End{Client: Close{Code: CodeTryAgain}, Upstream: Close{Code: CodeGoingAway}, Status: CodeTryAgain, Code: s.slow}
	if c.upstream {
		e.Code = codeUpstream
	}
	return e
}

// expired returns the end of a session whose ctx ended: a hard end cuts both
// hops, the Route's deadline says goodbye, and else the client left the
// request that carries the session.
func (s *Session) expired(ctx context.Context) End {
	if code := s.owner.Ended(); code != "" {
		return End{Status: CodeLost, Code: code}
	}
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return Both(CodeGoingAway, "")
	}
	return End{Upstream: Close{Code: CodeGoingAway}, Status: CodeLost}
}

// close closes both hops as end says, at once, and within CloseTimeout. A hard
// end cuts them, also one that came while something else ended the session, and
// so does a panic.
func (s *Session) close(ctx context.Context, end End) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		s.blame(&f)
		s.cut()
	})
	timer := s.e.clk.AfterFunc(CloseTimeout, s.cut)
	defer timer.Stop()
	over := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(over)
		if s.owner.Ended() != "" {
			s.cut()
		}
	})
	defer func() {
		if !stop() {
			<-over
		}
	}()
	var (
		hops  sync.WaitGroup
		fault *snapshot.Fault
	)
	if c := s.upstream; c != nil {
		hops.Go(func() { fault = farewell(c, end.Upstream, end.Hasty) })
	}
	if c := s.client; c != nil {
		s.blame(farewell(c, end.Client, end.Hasty))
	}
	hops.Wait()
	s.blame(fault)
}

// cut ends the connections of both hops at once.
func (s *Session) cut() {
	for _, c := range s.hops() {
		c.cut()
	}
}
