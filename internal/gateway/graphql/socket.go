// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
)

// ackTimeout is how long a service has to acknowledge the connection of a subscription
// (target; docs/architecture/07-multi-protocol.md "Subscriptions").
const ackTimeout = 5 * time.Second

// operationID is the id of the operation of a connection, which has no other one.
const operationID = "1"

// What a service has of the operation.
const (
	// nothing is what one has that has not acknowledged the connection.
	nothing int32 = iota
	// some is said of an operation that is on its way.
	some
	// all is what a service has that may run it.
	all
)

// The close codes with which a client of graphql-transport-ws leaves a service that
// does not keep to the protocol.
const (
	// codeBadResponse is for a message that the protocol does not allow.
	codeBadResponse websocket.Code = 4004
	// codeNoAck is for a connection that was not acknowledged in time.
	codeNoAck websocket.Code = 4504
)

// errBinary is a message of a peer that is no text.
const errBinary gql.Misread = "the message is binary"

// What is wrong with a message of a service, beside what a client can get wrong too. The
// texts are fixed, and the service gets them as the reason of the close frame.
var (
	errFirst   = errors.New("the first message is no connection_ack")
	errType    = errors.New("a service sends no message of this type")
	errStrange = errors.New("the message is for an operation that nobody asked for")
	errPayload = errors.New("the payload of the message is no object")
	errList    = errors.New("the payload of the error message is no list of errors")
)

// Why a connection does not go on.
var (
	errUnacknowledged = errors.New("the service did not acknowledge the connection in time")
	errStalled        = errors.New("the service took nothing in time")
)

// socket is the connection of a feed to a service that speaks graphql-transport-ws, as
// its client. The goroutine of the feed reads what the service says, and answers it. The
// session of the connection, which ends it in good order, runs on others: so the client
// learns how its subscription ended while the service still has a goodbye to take.
type socket struct {
	f       *feed
	conn    *websocket.Conn
	session *websocket.Session
	// works hands the context of the session to the goroutine of the feed, and ends
	// how the feed wants the connection to end to the session.
	works chan context.Context
	ends  chan *verdict
	// over is closed once the connection has ended, and nothing of the session runs any
	// more. fault is a panic of that.
	over  chan struct{}
	fault *snapshot.Fault
	// acked is closed once the service has acknowledged the connection, and asked once the
	// Node is through with sending the operation. sent is what the service has of that.
	acked, asked chan struct{}
	sent         atomic.Int32
	// left is done once: the goodbye to an operation that goes on.
	left sync.Once

	// mu guards why the subscription ended, once that is settled.
	mu      sync.Mutex
	settled bool
	err     error
}

// alone is the websocket.Owner of a connection that nothing but its feed ends.
type alone struct{}

// GoingAway implements websocket.Owner.
func (alone) GoingAway() <-chan string { return nil }

// Ended implements websocket.Owner.
func (alone) Ended() string { return "" }

// verdict is how a subscription ended: how its connection does, and why. leaves is set
// where the service still runs the operation, and has to hear that nobody waits for it.
type verdict struct {
	end    websocket.End
	leaves bool
	err    error
}

// overSocket runs the subscription on conn, a connection of its own.
func (f *feed) overSocket(ctx context.Context, conn *websocket.Conn) error {
	if err := f.listen(); err != nil {
		conn.Dismiss()
		return err
	}
	s := &socket{
		f: f, conn: conn, works: make(chan context.Context, 1), ends: make(chan *verdict, 1),
		over: make(chan struct{}), acked: make(chan struct{}), asked: make(chan struct{}),
	}
	s.session = f.sockets.NewSession(nil, conn, alone{})
	// The time of the service begins before the first word to it.
	late := f.clk.NewTimer(ackTimeout)
	f.hop = s
	go s.serve(ctx, late)
	select {
	case work := <-s.works:
		return s.talk(ctx, work)
	case <-s.over:
		// A fault has ended the session before it began. The feed raises it (close).
		return errFault
	}
}

// serve runs the session of the connection, which late ends unless the service has
// acknowledged it. ctx is that of the operation, whose end the service is told in the words
// of the protocol, so the session does not follow it.
func (s *socket) serve(ctx context.Context, late clock.Timer) {
	defer close(s.over)
	defer late.Stop()
	defer goroutine.Catch(func(f goroutine.Fault) { s.fault = &f })
	s.session.Run(context.WithoutCancel(ctx), s.hold, func(work context.Context) websocket.End { return s.watch(ctx, work, late) })
}

// hold is the Task of the session that stands for the goroutine of the feed. A goodbye to
// the operation goes out here, since a service may take its time for that. One that has no
// operation gets no time: whoever asked for that waits for the end.
func (s *socket) hold(work context.Context) websocket.End {
	s.works <- work
	v := <-s.ends
	if v.leaves {
		return s.leave(work)
	}
	v.end.Hasty = v.end.Hasty || s.sent.Load() != all
	return v.end
}

// watch is the Task that ends the connection of a service which does not acknowledge it
// before timer, or of an operation whose ctx is over.
func (s *socket) watch(ctx, work context.Context, timer clock.Timer) websocket.End {
	acked, late := s.acked, timer.C()
	for {
		select {
		case <-acked:
			timer.Stop()
			acked, late = nil, nil
		case <-late:
			late = nil
			select {
			case <-s.acked:
				continue
			default:
			}
			if first, _ := s.settle(errcode.Wrap(resilience.CodeTimeout, errUnacknowledged)); !first {
				return websocket.End{}
			}
			return websocket.End{Upstream: websocket.Close{Code: codeNoAck, Reason: "Connection acknowledgement timeout"}, Status: codeNoAck, Hasty: true}
		case <-ctx.Done():
			why := context.Cause(ctx)
			first, _ := s.settle(why)
			late, gone := errors.Is(why, context.DeadlineExceeded), s.f.o.Gone
			switch {
			case !late && !errors.Is(why, errLeft) && (gone == nil || !gone()):
				// The Node itself is ending, and has no time for a goodbye.
				return websocket.End{Status: websocket.CodeLost}
			case first && late && s.sent.Load() == some:
				// The client waits for the error, which comes once the service is not sent
				// the operation any more.
				return websocket.End{Status: websocket.CodeLost}
			case first:
				return s.leave(work)
			default:
				// The subscription was over before, and the other Task ends the connection.
				return websocket.End{}
			}
		case <-work.Done():
			return websocket.End{}
		}
	}
}

// settle has err be why the subscription ended, unless something else was before. It
// reports whether that is so, and returns why it ended.
func (s *socket) settle(err error) (first bool, why error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if first = !s.settled; first {
		s.settled, s.err = true, err
	}
	return first, s.err
}

// leave tells the service that nobody waits for the operation any more, once and behind
// that, and returns the end of the connection. A service that does not take the two in
// time is cut off, and one that has no operation gets no time for its goodbye.
func (s *socket) leave(work context.Context) websocket.End {
	end := normal()
	if s.sent.Load() == nothing {
		end.Hasty = true
		return end
	}
	s.left.Do(func() {
		timer := s.f.clk.AfterFunc(websocket.CloseTimeout, func() { s.session.End(websocket.End{Status: websocket.CodeLost}) })
		defer timer.Stop()
		select {
		case <-s.asked:
			_ = write(work, s.conn, &gql.Message{Type: gql.MessageComplete, ID: operationID})
		case <-work.Done():
		}
	})
	return end
}

// normal is the end of a connection that did what it was for.
func normal() websocket.End {
	return websocket.End{Upstream: websocket.Close{Code: websocket.CodeNormal}, Status: websocket.CodeNormal}
}

// write sends m on c, its payload from where it is.
func write(ctx context.Context, c *websocket.Conn, m *gql.Message) error {
	if m.Payload == nil {
		return c.Write(ctx, true, m.Append(nil))
	}
	return c.WriteParts(ctx, true, m.AppendHead(nil), m.Payload, []byte(gql.MessageTail))
}

// talk has the service run the operation and returns how that ended, before the
// connection has. ctx is that of the operation, and work that of the session.
func (s *socket) talk(ctx, work context.Context) error {
	// A fault of the Node cuts the connection.
	v := &verdict{end: websocket.End{Status: websocket.CodeLost}}
	defer func() { s.ends <- v }()
	v = s.converse(ctx, work)
	_, why := s.settle(v.err)
	return why
}

// converse says what a client of the protocol says, and hands the events on.
func (s *socket) converse(ctx, work context.Context) *verdict {
	if v := s.greet(work); v != nil {
		return v
	}
	if err := s.ask(work); err != nil {
		return s.broken(work, err)
	}
	if err := s.f.begin(ctx); err != nil {
		return quit(err)
	}
	for {
		m, err := s.conn.Next(work)
		if err != nil {
			return s.broken(work, err)
		}
		if !s.f.hold.enter() {
			return quit(errLeft)
		}
		text, err := m.Hold(work, s.f.half)
		switch {
		case err == nil:
		case errors.Is(err, stream.ErrClosed):
			return quit(errLeft)
		default:
			return s.broken(work, err)
		}
		if v := s.take(ctx, work, m.Text, text); v != nil {
			return v
		}
		s.f.half.Done()
		s.f.hold.leave()
	}
}

// ask sends the service the operation.
func (s *socket) ask(work context.Context) error {
	defer close(s.asked)
	s.sent.Store(some)
	err := write(work, s.conn, &gql.Message{Type: gql.MessageSubscribe, ID: operationID, Payload: s.f.o.Body.Buffered()})
	if err == nil {
		s.sent.Store(all)
	}
	return err
}

// quit ends an operation that the service still runs because of err, which is no fault
// of its.
func quit(err error) *verdict { return &verdict{leaves: true, err: err} }

// greet makes the connection one of the protocol: with a connection_init, and with the
// connection_ack of the service. The first has no payload, since what the service has to
// know of the client stood in the header section of the handshake. The time that the
// service takes is no time of the Node.
func (s *socket) greet(work context.Context) *verdict {
	if ex := s.f.o.Excluder; ex != nil {
		ex.Enter(s.f.clk.Now())
		defer func() { ex.Leave(s.f.clk.Now()) }()
	}
	if err := write(work, s.conn, &gql.Message{Type: gql.MessageInit}); err != nil {
		return s.broken(work, err)
	}
	for {
		if acked, v := s.welcome(work); acked || v != nil {
			return v
		}
	}
}

// welcome reads a message of a service that has not acknowledged the connection yet, and
// reports whether this one does. No stream has room for the message then, so it is
// reserved beside them.
func (s *socket) welcome(work context.Context) (acked bool, v *verdict) {
	m, err := s.conn.Next(work)
	if err != nil {
		return false, s.broken(work, err)
	}
	text, err := body.ReadGate(work, m, -1, s.f.most, s.f.budget, s.f.o.Stripe)
	switch {
	case err == nil:
	case errors.Is(err, filter.ErrBudget):
		return false, &verdict{end: normal(), err: errRoom}
	case errors.Is(err, filter.ErrTooLarge):
		return false, s.broken(work, errcode.Wrap(stream.CodeTooLarge, err))
	default:
		return false, s.broken(work, err)
	}
	defer text.Release()
	acct := s.f.beside()
	defer acct.ReleaseAll()
	got, err := heard(m.Text, text.Bytes(), acct)
	switch bad := gql.Misread(""); {
	case errors.As(err, &bad):
		return false, breach(bad)
	case err != nil:
		return false, &verdict{end: normal(), err: errRoom}
	case got.Type == gql.MessagePing || got.Type == gql.MessagePong:
		return false, s.answer(work, &got)
	case got.Type != gql.MessageAck:
		return false, breach(errFirst)
	case got.Payload != nil && !got.HasObject():
		return false, breach(errPayload)
	}
	close(s.acked)
	return true, nil
}

// heard reads b, a message of a peer, with the memory of m. Its error is a gql.Misread, or
// that of m.
func heard(text bool, b []byte, m gql.Memory) (gql.Message, error) {
	if !text {
		return gql.Message{}, errBinary
	}
	return gql.ReadMessage(b, m)
}

// answer answers a ping with its payload in a pong. A pong gets no answer.
func (s *socket) answer(work context.Context, m *gql.Message) *verdict {
	if m.Payload != nil && !m.HasObject() {
		return breach(errPayload)
	}
	if m.Type == gql.MessagePong {
		return nil
	}
	if err := write(work, s.conn, &gql.Message{Type: gql.MessagePong, Payload: m.Payload}); err != nil {
		return s.broken(work, err)
	}
	return nil
}

// take acts on b, a message of a service that has the operation. It returns how the
// subscription ended, nil where it goes on.
func (s *socket) take(ctx, work context.Context, text bool, b []byte) *verdict {
	m, err := heard(text, b, &memory{half: s.f.half})
	if bad := gql.Misread(""); errors.As(err, &bad) {
		return breach(bad)
	}
	if err != nil {
		return quit(err)
	}
	switch m.Type {
	case gql.MessagePing, gql.MessagePong:
		return s.answer(work, &m)
	case gql.MessageNext, gql.MessageError, gql.MessageComplete:
	default:
		return breach(errType)
	}
	switch {
	case m.ID != operationID:
		return breach(errStrange)
	case m.Type == gql.MessageComplete:
		return &verdict{end: normal()}
	case m.Type == gql.MessageError && m.HasErrors():
		return &verdict{end: normal(), err: &planner.Errors{List: m.Payload}}
	case m.Type == gql.MessageError:
		return breach(errList)
	}
	if err := s.f.event(ctx, m.Payload); err != nil {
		return quit(err)
	}
	return nil
}

// breach ends the connection of a service that does not keep to the protocol.
func breach(why error) *verdict {
	return &verdict{
		end: websocket.End{Upstream: websocket.Close{Code: codeBadResponse, Reason: why.Error()}, Status: codeBadResponse},
		err: &gql.Error{Code: gql.CodeResult, Message: "the service does not keep to the protocol of the subscription", Cause: why},
	}
}

// broken returns how the subscription ends whose connection failed with err: the service
// is gone, or closed it before the operation was over, or it broke the rules of
// WebSocket, or sent a message over the limit. The service gets what answers that. Where
// the session is over already, why is settled, unless the service has not taken a message
// in time.
func (s *socket) broken(work context.Context, err error) *verdict {
	code, late := resilience.CodeReset, resilience.CodeTimeout
	if s.f.opened {
		code, late = resilience.CodeAfterCommit, resilience.CodeAfterCommit
	}
	e := websocket.UpstreamEnd(err)
	switch {
	case e.Status == 0 || work.Err() != nil:
		return &verdict{err: errcode.Wrap(late, errStalled)}
	case e.Code == "":
		// Its reason is for the log of the service, not for ours.
		err = fmt.Errorf("the service closed the connection with the code %d", e.Status)
	case e.Code != resilience.CodeAfterCommit:
		code = e.Code
	default:
		err = fmt.Errorf("the connection to the service broke: %w", err)
	}
	return &verdict{end: websocket.End{Upstream: e.Upstream, Status: e.Status, Code: e.Code}, err: errcode.Wrap(code, err)}
}
