// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// initTimeout is how long the client of a session has to say connection_init (target;
// docs/architecture/07-multi-protocol.md "Messages of a session").
const initTimeout = 3 * time.Second

// heldFactor is how many operations of a session may hold something of the Node, for each
// that its client may have at once (target; docs/architecture/07-multi-protocol.md
// "Subscriptions").
const heldFactor = 2

// The close codes of graphql-transport-ws for a client that does not keep to the
// protocol.
const (
	// codeInvalid is for a message that the protocol does not allow.
	codeInvalid websocket.Code = 4400
	// codeUnauthorized is for an operation before the connection was acknowledged.
	codeUnauthorized websocket.Code = 4401
	// codeUnspoken is for a session without a subprotocol that the Node speaks.
	codeUnspoken websocket.Code = 4406
	// codeInitLate is for a client that does not say connection_init in time, and
	// codeInitAgain for one that says it twice.
	codeInitLate  websocket.Code = 4408
	codeInitAgain websocket.Code = 4429
	// codeSubscriber is for an operation with the id of one that goes on.
	codeSubscriber websocket.Code = 4409
)

// What is wrong with a message of a client, beside what a service can get wrong too. The
// texts are fixed, and the client gets them.
var (
	errStranger = errors.New("a client sends no message of this type")
	errNameless = errors.New("the message has no id of an operation")
)

// closing returns the End of a session that the Node closes with code, because of what
// its client did, for the reason.
func closing(code websocket.Code, reason string) *websocket.End {
	return &websocket.End{Client: websocket.Close{Code: code, Reason: reason}, Status: code}
}

// runner is what runs the operations of a Route: a PassThrough or a Federated.
type runner interface {
	// decode reads the operation of the request of x (reader.decode).
	decode(ctx context.Context, x filter.Exchange, events bool) (*request, error)
	// subscribe runs the subscription of the request of o for t, and answer its query or
	// mutation. Both return once nothing of it is left.
	subscribe(ctx context.Context, o *snapshot.Outbound, t taker)
	answer(ctx context.Context, o *snapshot.Outbound, t *operation)
}

var (
	_ runner = (*PassThrough)(nil)
	_ runner = (*Federated)(nil)
)

// sessions is the snapshot.Server of a Route on which clients send operations over
// WebSocket (docs/architecture/07-multi-protocol.md "Subscriptions"). The request Phases
// and the response Phases of the handshake admit a session, and each of its operations is
// then admitted like a request of its own. It is immutable and safe for concurrent use.
type sessions struct {
	on       runner
	policies []policy
	feeds    feeds
}

var _ snapshot.Server = (*sessions)(nil)

// Sessions returns the Server of the Route's WebSocket sessions.
func (p *PassThrough) Sessions() snapshot.Server {
	return &sessions{on: p, policies: p.policies, feeds: p.feeds}
}

// Sessions returns the Server of the Route's WebSocket sessions.
func (f *Federated) Sessions() snapshot.Server {
	return &sessions{on: f, policies: f.policies, feeds: f.feeds}
}

// session is one session of a client. One goroutine, the Task listen, reads what the
// client says and begins the operations; each of these runs on a goroutine of its own;
// and the Task reap breaks the silence of a session and has all of them end with it.
type session struct {
	of   *sessions
	c    snapshot.Call
	conn *websocket.Conn
	loop *websocket.Session
	// speak has the words of the protocol that the client has chosen, and known is false
	// for a client that has chosen none.
	speak dialect
	known bool
	// counts are the handles of the Route for what becomes of the operations, and stripe is
	// that of the session.
	counts *emit.SessionOperationMetrics
	stripe emit.Stripe
	// header is the header section of each operation, which is what the request Phases
	// have left of that of the session, and bounds what the client may have on it.
	header http.Header
	bounds gql.Session

	// These are the Task's that listens: where the message at hand is, how many there
	// were, and how fast operations may begin.
	inbox *stream.Half
	in    int64
	pace  pace
	// acked is set once the connection is acknowledged, and initial ends a session whose
	// client does not say connection_init in time.
	acked   atomic.Bool
	initial clock.Timer

	// out counts the messages to the client, and spoke is when the Node began to write the
	// last one, as the time.Duration since began.
	out   atomic.Int64
	began time.Time
	spoke atomic.Int64
	// held has an element for each operation that still holds something of the Node, and
	// has no more room than heldFactor allows. One that is over counts no more among those
	// that the client has at once, while its last message and the goodbye of its service
	// take their time.
	held chan struct{}

	// mu guards the operations that go on or that end, by their ids, whether the session
	// is over, when none begins any more, and the first fault of a goroutine.
	mu         sync.Mutex
	operations map[string]*operation
	over       bool
	fault      *snapshot.Fault
	// running are the goroutines of the operations. One is added under mu only, while
	// the session is not over.
	running sync.WaitGroup
	// cut ends the context of every operation, whose service then gets no goodbye.
	cut context.CancelFunc
}

// Serve implements snapshot.Server.
func (on *sessions) Serve(ctx context.Context, c snapshot.Call) {
	r, ok := websocket.Admit(ctx, c, websocket.DefaultWriteTimeout, phase.OnRequestHeaders, phase.OnRoute)
	if !ok {
		return
	}
	messages, err := c.Stream(snapshot.StreamConfig{Bare: true})
	if err != nil {
		websocket.Fail(ctx, c, err)
		return
	}
	defer messages.Close()
	x := c.Exchange()
	s := &session{
		of: on, c: c, header: operationHeader(x.Header()), inbox: messages.Half(stream.ToUpstream), counts: &x.RouteMetrics().Operations, stripe: x.Stripe(),
		bounds: gql.SessionBy(applying(on.policies, x.Vars())...), operations: map[string]*operation{},
	}
	s.pace, s.held = paceOf(s.bounds.PerSecond), make(chan struct{}, heldFactor*s.bounds.Operations)
	u := &snapshot.UpstreamResponse{Status: http.StatusSwitchingProtocols, Header: http.Header{}, Live: true}
	if p := spoken(r.Header); p != "" {
		u.Header[handshake.FieldProtocol] = []string{p}
	}
	if s.conn, ok = on.feeds.sockets.Welcome(ctx, c, r, u, websocket.SettingsOf(nil)); !ok {
		return
	}
	c.CountAs(emit.ProtoGraphQL)
	s.speak, s.known = dialectOf(s.conn.Subprotocol())
	end := s.run(ctx)
	c.End(int(end.Status), end.Code)
}

// operationHeader returns the header section of the operations of a session whose request
// has the fields client: these, without the ones that make it a handshake, in the place of
// those that a POST with an operation has beside them.
func operationHeader(client http.Header) http.Header {
	h := outgoingHeader(client, 0, accepted)
	for _, k := range [...]string{
		handshake.FieldConnection, handshake.FieldUpgrade, handshake.FieldKey, handshake.FieldVersion, handshake.FieldProtocol, handshake.FieldExtensions,
	} {
		delete(h, k)
	}
	return h
}

// run runs the session until it is over, and returns how it ended. Nothing of it runs any
// more then, and none of its operations is left. A fault in one of these ends the session,
// and is raised here.
func (s *session) run(ctx context.Context) websocket.End {
	defer func() {
		s.c.Messages(s.in, s.out.Load())
		s.c.Count(s.conn.Traffic())
	}()
	running, cut := context.WithCancel(ctx)
	defer cut()
	s.cut = cut
	s.loop, s.began = s.of.feeds.sockets.NewSession(s.conn, nil, s.c), s.of.feeds.clk.Now()
	if s.known && !s.speak.legacy {
		initial := s.of.feeds.clk.AfterFunc(initTimeout, func() { s.loop.End(*closing(codeInitLate, "Connection initialisation timeout")) })
		defer initial.Stop()
		s.initial = initial
	}
	end := s.loop.Run(ctx, func(work context.Context) websocket.End { return s.listen(running, work) }, s.reap)
	if s.fault != nil {
		s.fault.Raise()
	}
	return end
}

// listen is the Task that reads the messages of the client. ctx is that of the
// operations, which end in good order behind work.
func (s *session) listen(ctx, work context.Context) websocket.End {
	if !s.known {
		return *closing(codeUnspoken, "Subprotocol not acceptable")
	}
	for {
		m, err := s.conn.Next(work)
		if err != nil {
			return websocket.ClientEnd(err)
		}
		b, err := m.Hold(work, s.inbox)
		if err != nil {
			return websocket.ClientEnd(err)
		}
		s.in++
		end, err := s.take(ctx, work, m.Text, b)
		if err != nil {
			return websocket.ClientEnd(err)
		}
		if end != nil {
			return *end
		}
		s.inbox.Done()
	}
}

// reap is the Task that ends the operations with the session, whose silence it breaks until
// then. It waits for them whatever happens to it.
func (s *session) reap(work context.Context) websocket.End {
	// A client that takes no sign of life holds up keepAlive, and none of the operations.
	left := make(chan struct{})
	context.AfterFunc(work, func() {
		defer close(left)
		defer goroutine.Catch(func(f goroutine.Fault) {
			// Not every operation may have heard that it has to end.
			s.cut()
			s.broke(f)
		})
		s.leave()
	})
	defer s.running.Wait()
	defer func() { <-left }()
	defer goroutine.Catch(s.broke)
	s.keepAlive(work)
	return websocket.End{}
}

// leave lets go of the operations that go on as if their client had said so, so their
// services get a goodbye, unless the Node has no time for that. None begins any more.
func (s *session) leave() {
	s.mu.Lock()
	s.over = true
	left := slices.Collect(maps.Values(s.operations))
	s.mu.Unlock()
	goodbye := s.c.Ended() == ""
	for _, o := range left {
		if o.count(emit.OperationCanceled); goodbye {
			o.op.Cancel()
		}
	}
}

// keepAlive says something without content to the client each time that the session has been
// silent toward it for as long as it may, until work is over or the session has to go away.
//
// The client library of graphql-ws ends a session once it misses the ka that it expects after
// each one, whatever else it hears. So there each interval has one from the first silence on
// (docs/architecture/07-multi-protocol.md "Silence toward a client").
func (s *session) keepAlive(work context.Context) {
	every, clk := s.bounds.KeepAlive, s.of.feeds.clk
	if every == 0 || !s.known {
		return
	}
	silence := clk.NewTimerAt(s.began.Add(every))
	defer silence.Stop()
	for beats := false; ; {
		var now time.Time
		select {
		case <-work.Done():
			return
		case now = <-silence.C():
		}
		if due := s.began.Add(time.Duration(s.spoke.Load()) + every); !beats && now.Before(due) {
			// The client has heard something since.
			silence.ResetAt(due)
			continue
		}
		// graphql-transport-ws begins with the acknowledgment.
		if s.speak.legacy || s.acked.Load() {
			if !s.loop.Enter() {
				return
			}
			_ = s.say(work, s.speak.sign())
			s.loop.Leave()
			beats = s.speak.legacy
		}
		silence.ResetAt(now.Add(every))
	}
}

// broke keeps the first fault of a goroutine of the session, and ends the session.
func (s *session) broke(fault goroutine.Fault) {
	s.mu.Lock()
	if s.fault == nil {
		s.fault = &fault
	}
	s.mu.Unlock()
	s.loop.End(websocket.Both(websocket.CodeInternal, codeFault))
}

// say writes the message w to the client. That a write fails does not tell how the
// connection has ended, so whoever reads it finds that out.
func (s *session) say(ctx context.Context, w words) error {
	s.spoke.Store(int64(s.of.feeds.clk.Since(s.began)))
	err := s.conn.WriteParts(ctx, true, w...)
	if err == nil {
		s.out.Add(1)
	}
	return err
}

// take acts on b, a message of the client. It returns how the session ends, nil for one
// that goes on, and the error of a session that ends before there was memory for it.
func (s *session) take(ctx, work context.Context, text bool, b []byte) (*websocket.End, error) {
	mem := &patient{half: s.inbox, work: func(n int64) error { return s.inbox.Work(work, n) }}
	m, err := heard(text, b, mem)
	if bad := gql.Misread(""); errors.As(err, &bad) {
		return s.wrong(work, "", bad), nil
	}
	if err == nil {
		// The id stands in an answer, too.
		err = mem.Reserve(sizeOf(m.ID))
	}
	if err != nil {
		return nil, err
	}
	return s.act(ctx, work, &m), nil
}

// patient is the graphql.Memory of a message that the Node has read of a client: that of the
// way the message came. It waits until there is some, as the read of the message has done,
// since the session has nothing to say of a message that it does not know yet.
type patient struct {
	half *stream.Half
	// work has half take so many bytes beside those of the message (stream.Half.Work), and
	// held is how many it does.
	work func(n int64) error
	held int64
}

var _ gql.Memory = (*patient)(nil)

// Reserve implements gql.Memory.
func (p *patient) Reserve(n int64) error {
	if err := p.work(p.held + n); err != nil {
		return err
	}
	p.held += n
	return nil
}

// Release implements gql.Memory.
func (p *patient) Release(n int64) {
	p.held -= n
	p.half.Free(n)
}

// act acts on m, a message of the client.
func (s *session) act(ctx, work context.Context, m *gql.Message) *websocket.End {
	switch m.Type {
	case gql.MessageInit:
		return s.greet(work, m)
	case s.speak.start:
		return s.start(ctx, work, m)
	case s.speak.stop:
		if m.ID == "" && !s.speak.legacy {
			return s.wrong(work, "", errNameless)
		}
		if o, _ := s.find(m.ID); o != nil {
			s.drop(o)
		}
		return nil
	default:
	}
	switch {
	case s.speak.legacy && m.Type == gql.MessageTerminate:
		return closing(websocket.CodeNormal, "")
	case s.speak.legacy, m.Type != gql.MessagePing && m.Type != gql.MessagePong:
		return s.wrong(work, m.ID, errStranger)
	case m.Payload != nil && !m.HasObject():
		return s.wrong(work, "", errPayload)
	case m.Type == gql.MessagePing:
		_ = s.say(work, answerTo(m))
	}
	return nil
}

// answerTo returns the pong that answers the ping m, with its payload.
func answerTo(m *gql.Message) words {
	if m.Payload == nil {
		return words{(&gql.Message{Type: gql.MessagePong}).Append(nil)}
	}
	return message(gql.MessagePong, "", m.Payload)
}

// wrong answers a message that the protocol does not allow, for the operation id or for
// none: graphql-transport-ws closes the connection, and graphql-ws says so and goes on.
func (s *session) wrong(work context.Context, id string, why error) *websocket.End {
	if !s.speak.legacy {
		return closing(codeInvalid, why.Error())
	}
	_ = s.say(work, mistaken(id, why))
	return nil
}

// greet acknowledges the connection. Nothing of what the client says of itself in the
// payload goes anywhere: who it is, the Policies have found out from its handshake.
func (s *session) greet(work context.Context, m *gql.Message) *websocket.End {
	if !s.speak.legacy {
		switch {
		case m.Payload != nil && !m.HasObject():
			return s.wrong(work, "", errPayload)
		case s.acked.Load():
			return closing(codeInitAgain, "Too many initialisation requests")
		}
		s.initial.Stop()
	}
	_ = s.say(work, words{(&gql.Message{Type: gql.MessageAck}).Append(nil)})
	s.acked.Store(true)
	return nil
}

// find returns the operation with the id, nil for none, and whether it has nothing left
// to say but its last message.
func (s *session) find(id string) (o *operation, ending bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o = s.operations[id]; o != nil {
		ending = o.ending
	}
	return o, ending
}

// drop lets go of o as its client has said. Nothing of it goes out any more once this
// returns, so the id is free for another operation.
func (s *session) drop(o *operation) {
	o.count(emit.OperationCanceled)
	s.forget(o)
	o.hush()
	o.op.Cancel()
}

// settle has o count no more among the operations that go on: its client may begin another
// one as soon as it knows that this one is over.
func (s *session) settle(o *operation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o.ending = true
}

// forget has the session know nothing of o any more, unless its id is another one's.
func (s *session) forget(o *operation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.operations[o.id] == o {
		delete(s.operations, o.id)
	}
}

// count has the metrics of the Route know what became of an operation, by the
// emit.Operation* result. Each one that a client asks for counts once.
func (s *session) count(result int) { s.counts.Results[result].Add(s.stripe, 1) }

// start begins the operation that m asks for. One that the bounds of the session or of
// the Node do not allow gets its error, and leaves the session and its other operations
// alone.
func (s *session) start(ctx, work context.Context, m *gql.Message) *websocket.End {
	asked := s.of.feeds.clk.Now()
	switch {
	case m.ID == "":
		return s.wrong(work, "", errNameless)
	case !m.HasObject():
		return s.wrong(work, m.ID, errPayload)
	case !s.speak.legacy && !s.acked.Load():
		return closing(codeUnauthorized, "Unauthorized")
	}
	switch o, ending := s.find(m.ID); {
	case o == nil:
	case ending:
		// Its last message is on the way, behind which its client has the id again.
		select {
		case <-o.gone:
		case <-work.Done():
			s.count(emit.OperationCanceled)
			return nil
		}
	case s.speak.legacy:
		s.drop(o)
	default:
		return closing(codeSubscriber, "Subscriber for "+m.ID+" already exists")
	}
	err := s.bounded()
	if err == nil {
		select {
		case s.held <- struct{}{}:
		case <-work.Done():
			s.count(emit.OperationCanceled)
			return nil
		}
	}
	if !s.loop.Enter() {
		// The session goes away, and nothing begins any more.
		if err == nil {
			<-s.held
		}
		s.count(emit.OperationCanceled)
		return nil
	}
	if err == nil {
		err = s.begin(ctx, work, m, asked)
	}
	if err != nil {
		s.count(emit.OperationRefused)
		s.of.feeds.failed(ctx, "", err)
		for _, w := range s.speak.refused(m.ID, s.of.feeds.refusal(err)) {
			_ = s.say(work, w)
		}
		s.loop.Leave()
	}
	return nil
}

// bounded returns the error of an operation that the bounds of the session do not allow,
// nil for one that may begin now.
func (s *session) bounded() error {
	switch {
	case s.active() >= s.bounds.Operations:
		return s.bounds.TooMany()
	case !s.pace.allow(s.of.feeds.clk.Now()):
		return s.bounds.TooFast()
	default:
		return nil
	}
}

// begin admits the operation that m has asked for at that time to the Node, and has it run.
// It has its place in held, which finish gives back. The error is why there is none.
func (s *session) begin(ctx, work context.Context, m *gql.Message, asked time.Time) error {
	h := maps.Clone(s.header)
	h["Content-Length"] = []string{strconv.Itoa(len(m.Payload))}
	opCtx, op, err := s.c.Operation(ctx, h, m.Payload)
	if err != nil {
		<-s.held
		return err
	}
	// Its id is a copy that stays, and stands in its messages, too.
	if err := op.Exchange().Reserve(jsonval.StringSize(int64(len(m.ID))) + s.speak.size(m.ID)); err != nil {
		s.finish(opCtx, op, http.StatusServiceUnavailable, stream.CodeBudget)
		return err
	}
	o := &operation{
		s: s, id: m.ID, op: op, half: op.Stream().Half(stream.ToClient), asked: asked, gone: make(chan struct{}), inHand: true,
		head: (&gql.Message{Type: s.speak.result, ID: m.ID}).AppendHead(nil),
		cut:  func() bool { return ctx.Err() != nil || work.Err() != nil },
		say:  func(w words) error { return s.say(work, w) },
	}
	if !s.add(opCtx, o) {
		s.count(emit.OperationCanceled)
		s.finish(opCtx, op, 0, "")
		s.loop.Leave()
	}
	return nil
}

// finish ends op, whose context is ctx, as the Policies learn it, once nothing of it runs
// any more. It holds nothing of the Node from then on.
func (s *session) finish(ctx context.Context, op snapshot.SessionOperation, status int, code string) {
	defer func() { <-s.held }()
	op.End(ctx, status, code)
}

// active returns how many operations go on.
func (s *session) active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, o := range s.operations {
		if !o.ending {
			n++
		}
	}
	return n
}

// add runs o, whose context is ctx, on a goroutine of the session's. It reports false for
// a session that is over.
func (s *session) add(ctx context.Context, o *operation) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return false
	}
	s.operations[o.id] = o
	s.running.Go(func() { o.run(ctx) })
	return true
}

// pace is how fast the operations of a session begin: a token bucket that holds as many
// as may begin in a second. The zero value has none.
type pace struct {
	// every is the time in which one more may begin, and full that in which the empty
	// bucket is full.
	every, full time.Duration
	// at is when the bucket is full again.
	at time.Time
}

// paceOf returns the pace of n operations in a second, one or more.
func paceOf(n int) pace {
	every := time.Second / time.Duration(n)
	return pace{every: every, full: every * time.Duration(n)}
}

// allow takes the token of an operation that begins now, and reports whether there is one.
func (p *pace) allow(now time.Time) bool {
	at := p.at
	if at.Before(now) {
		at = now
	}
	if at = at.Add(p.every); at.Sub(now) > p.full {
		return false
	}
	p.at = at
	return true
}
