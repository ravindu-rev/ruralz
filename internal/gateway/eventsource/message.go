// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The times of a message (docs/architecture/07-multi-protocol.md "How a message ends"),
// each a target.
const (
	// pausedFor is the time from one try to the next of a message that the source is
	// paused at.
	pausedFor = time.Minute
	// longestRetryAfter bounds the time that an answer asks to wait for.
	longestRetryAfter = time.Minute
	// longestHold is how long a message of JetStream is held before it goes back, for a
	// Node that has room for it.
	longestHold = time.Minute
)

// Codes of what a message waits for that is held beside an attempt: a fault of the Node, and
// room in the buffer budget.
const (
	codeFault  = "RZ-RT-025"
	codeNoRoom = "RZ-RT-004"
)

// failurePace is between the attempts of a message, and holdPace between the tries of one
// that is held.
func failurePace() messaging.Pace {
	return messaging.Pace{Least: time.Second, Most: 30 * time.Second}
}

func holdPace() messaging.Pace {
	return messaging.Pace{Least: 250 * time.Millisecond, Most: 10 * time.Second}
}

// message is a message that a consumer has handed over, for as long as the source works
// on it. One goroutine does that.
type message struct {
	c *consumer
	d *ingress.Delivery

	// room is what the message takes of the Node's memory, nil while it asks for none.
	// ready is set once it has that.
	room  *room
	ready bool

	// tried counts the attempts that it had, and letter is set once it is to become a
	// dead letter.
	tried  int
	letter *ingress.Letter

	// holds counts the tries of the hold that goes on, which has begun at since and which
	// held has counted. It is zero without one. lacks is what the log has of it.
	holds int
	since time.Time
	held  emit.Gauge
	lacks fate

	// resume ends the count of the source as one that is paused at this message; nil
	// while it is not. why is what it is paused for, and pausedAt when that began.
	resume   func()
	why      messageKind
	pausedAt time.Time
}

// next is what comes after a try of a message. The zero value is another try at once.
type next struct {
	// done is a message to confirm, and back one that returns to its broker.
	done, back bool
	// after is the pause before the next try, and with revised the next Revision ends it
	// too. Without a pause only that one does.
	after   time.Duration
	revised bool
	// expires is when the message goes back unless it was tried before; zero is never.
	expires time.Time
}

// work implements ingress.Work. Whatever goes wrong here ends this message alone, and
// gives back what it had.
func (c *consumer) work(ctx context.Context, d *ingress.Delivery) (done bool) {
	m := &message{c: c, d: d}
	c.s.notes.atWork.Add(1)
	defer c.s.notes.atWork.Add(-1)
	defer func() {
		f := goroutine.Recovered(recover())
		m.leave()
		if f == nil {
			return
		}
		c.s.log.fault(*f)
		if c.takesBack() {
			return
		}
		c.s.notes.stop(m, halt{cause: adminapi.StoppedFault, since: c.s.e.c.Clock.Now(), end: messageKind{code: codeFault}})
		defer c.s.notes.goOn(m)
		select {
		case <-ctx.Done():
		case <-d.Stop:
		}
	}()
	return m.run(ctx)
}

// takesBack reports whether the broker takes a message back before the consumer asks for
// it. MQTT does so by the end of the connection, which a consumer has anew then; to Kafka a
// message goes back only with its partition.
func (c *consumer) takesBack() bool { return c.reads.protocol != v1alpha1.UpstreamProtocolKafka }

// run tries the message until it is done, or until it goes back: when the consumer wants
// it, when ctx ends, after the longest hold, or when the source reads something else. That
// the consumer closes is no reason by itself, since one of MQTT lets its messages go on
// then. Stop and ctx alone say when a message has to go back.
func (m *message) run(ctx context.Context) (done bool) {
	for !m.stopped(ctx) {
		revision := m.c.s.e.revision()
		n := m.try(ctx)
		if n.done || n.back {
			return n.done
		}
		if !m.wait(ctx, n, revision) {
			return false
		}
	}
	return false
}

// stopped reports whether no further try of the message may begin.
func (m *message) stopped(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	case <-m.d.Stop:
		return true
	default:
		return false
	}
}

// wait returns once the next try is due by n, where revision is closed by the Revision
// that came after the last one had begun. It reports false when the message goes back
// instead. One that the active Revision has no place for does so with its consumer, which
// begins to close then, and not before, since the consumer would get it again.
func (m *message) wait(ctx context.Context, n next, revision <-chan struct{}) bool {
	if n == (next{}) {
		return true
	}
	clk := m.c.s.e.c.Clock
	var due, expired <-chan time.Time
	if n.after > 0 {
		t := clk.NewTimer(n.after)
		defer t.Stop()
		due = t.C()
	}
	if !n.expires.IsZero() {
		t := clk.NewTimerAt(n.expires)
		defer t.Stop()
		expired = t.C()
	}
	for {
		var leaves <-chan struct{}
		if m.c.takesBack() && m.source() == nil {
			leaves = m.c.leaves
		}
		select {
		case <-ctx.Done():
			return false
		case <-m.d.Stop:
			return false
		case <-leaves:
			return false
		case <-expired:
			m.c.s.metrics.Load().HoldExpiries.Add(m.c.stripe, 1)
			return false
		case <-due:
			return true
		case <-revision:
			if n.revised {
				return true
			}
			revision = m.c.s.e.revision()
		}
	}
}

// try does what the message needs next. After a fault of the Node it is held, and the same
// is done again.
func (m *message) try(ctx context.Context) (n next) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		m.c.s.log.fault(f)
		m.tell(ingress.Progress{Attempts: m.tried, Held: true, Last: ingress.Ending{Status: http.StatusInternalServerError, Code: codeFault}})
		n = m.hold(codeFault, true)
	})
	switch {
	case m.letter != nil:
		return m.publish(ctx)
	case !m.admit(m.cutShort() || m.tooLarge()):
		return m.hold(codeNoRoom, true)
	case m.cutShort():
		return m.refuse()
	default:
		return m.attempt(ctx)
	}
}

// admit reports whether the next step of the message may begin, for which its bytes have
// to be in the buffer budget. Those of a record of Kafka are in the memory of its consumer
// for as long as that waits for Work, so only its dead letter needs them there, which a
// client may still read after that.
//
// Two kinds of messages would wait for room in vain and go on without it: one that is
// poison however much room there is, until the Node has said so, and one that the budget
// could not hold even if nobody else took of it. A source has one of them at a time, and the
// next one waits like any other message. Each step asks for the room anew.
func (m *message) admit(poison bool) bool {
	if m.ready || m.letter == nil && m.c.reads.protocol == v1alpha1.UpstreamProtocolKafka {
		return true
	}
	if m.room == nil {
		m.room = newRoom(m.c)
	}
	size := sizeOf(m.d.Message)
	switch {
	case m.room.bytes.Reserve(size) == nil:
		m.room.yield()
		m.ready = true
		return true
	case !poison && m.c.s.e.c.Budget.Holds(size):
		m.room.yield()
	case m.room.without():
		return true
	}
	m.tellHold(heldForRoom, &ingress.Ending{}, nil)
	p := ingress.Progress{Attempts: m.tried, Held: true}
	if p.Last = (ingress.Ending{Status: http.StatusServiceUnavailable, Code: body.CodeBudget}); m.letter != nil {
		p.Last, p.Letter = m.letter.Ending, &ingress.LetterEnding{Result: ingress.LetterHeld, Err: errcode.Wrap(body.CodeBudget, body.ErrBudget)}
	}
	m.tell(p)
	return false
}

// empty gives back the room that the message has, which a client that still reads it keeps
// until it is done with that.
func (m *message) empty() {
	if m.room != nil {
		m.room.release()
		m.room, m.ready = nil, false
	}
}

// cutShort reports whether the message may have had more headers than the consumer handed
// over. It is poison then, since its request would say less than the message, and nobody
// would notice.
func (m *message) cutShort() bool { return len(m.d.Headers) >= ingress.MaxHeaders }

// refuse ends a message that is cut short, without an attempt.
func (m *message) refuse() next {
	src := m.source()
	if src == nil {
		return m.superseded()
	}
	m.endHold()
	return m.poison(src, &ingress.Letter{
		Arrival: m.arrival(m.tried), Ending: ingress.Ending{Status: http.StatusRequestHeaderFieldsTooLarge, Code: "RZ-RT-002"},
	})
}

// tooLarge reports whether the value is over limits.maxRequestBodyBytes, so that the
// message is poison.
func (m *message) tooLarge() bool {
	snap := m.c.s.e.c.Snapshots.Active()
	return snap != nil && int64(len(m.d.Value)) > snap.Gateway.Limits.MaxRequestBodyBytes
}

// sizeOf returns what a message takes in memory, as far as its sender decides on that.
func sizeOf(m *ingress.Message) int64 {
	n := len(m.Topic) + len(m.Key) + len(m.Value) + len(m.ContentType) + len(m.Position)
	for _, h := range m.Headers {
		n += len(h.Name) + len(h.Value)
	}
	return int64(n) + messaging.HeaderBytes(len(m.Headers))
}

// arrival returns the attempt n of the message.
func (m *message) arrival(n int) *ingress.Arrival {
	return &ingress.Arrival{Message: m.d.Message, Listener: m.c.s.name, Scheme: string(m.c.reads.protocol), Attempt: n, Fits: m.c.fits}
}

// attempt runs the message as a request. Once the consumer wants the message back only a
// success counts.
func (m *message) attempt(ctx context.Context) next {
	a := m.arrival(m.tried + 1)
	end := m.request(ctx, a)
	result := end.Result()
	switch {
	case result == ingress.Succeeded:
		m.tell(ingress.Progress{Attempts: a.Attempt, Last: end, Outcome: ingress.Done})
		return m.finish(emit.IngressDone)
	case m.stopped(ctx):
		return next{back: true}
	case result == ingress.Held:
		m.tell(ingress.Progress{Attempts: m.tried, Last: end, Held: true})
		return m.hold(end.Code, true)
	case result == ingress.Superseded:
		return m.superseded()
	}
	m.endHold()
	m.tried++
	src := m.source()
	if src == nil {
		return m.superseded()
	}
	if result == ingress.Failed && m.tried < src.Attempts && !m.staysPaused(src) {
		m.goOn()
		m.tell(ingress.Progress{Attempts: m.tried, Last: end})
		return next{after: m.between(&end)}
	}
	return m.poison(src, &ingress.Letter{Arrival: a, Ending: end})
}

// between returns the pause after an attempt that end has ended.
func (m *message) between(end *ingress.Ending) time.Duration {
	e := m.c.s.e
	switch {
	case e.c.Between > 0:
		return e.c.Between
	case end.RetryAfter > 0:
		return min(end.RetryAfter, longestRetryAfter)
	default:
		return e.pause(failurePace(), m.tried)
	}
}

// staysPaused reports whether the source is paused at the message for something that src
// still has, so that only a success ends the pause: the message is poison, whatever number
// of attempts it had until then.
func (m *message) staysPaused(src *snapshot.EventSource) bool {
	return m.resume != nil && (src.OnPoison == v1alpha1.EventPoisonActionPause ||
		src.OnPoison == v1alpha1.EventPoisonActionDeadLetter && m.why.fate == letterRefused)
}

// request runs one attempt. One that panics is a request that ended with a fault of the
// Node, and may have reached an Upstream.
func (m *message) request(ctx context.Context, a *ingress.Arrival) (end ingress.Ending) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		m.c.s.log.fault(f)
		end = ingress.Ending{Status: http.StatusInternalServerError, Code: codeFault, Reached: true}
	})
	return m.c.s.e.c.Runner.Run(ctx, a)
}

// superseded is what comes after a try that a Revision had no place for. The consumer is
// about to close then, and the message goes back with it, unless another Revision has come
// that has the place again and so keeps the consumer.
func (m *message) superseded() next {
	m.endHold()
	return next{revised: true}
}

// source returns the source as the active Revision has it, whose attempts and onPoison
// hold for the message. It is nil when that has no place for the message.
func (m *message) source() *snapshot.EventSource {
	snap := m.c.s.e.c.Snapshots.Active()
	if snap == nil || !m.c.fits(snap) {
		return nil
	}
	return snap.EventSources[m.c.s.name]
}

// poison does with the message, whose last attempt is l, what src has for one that cannot
// succeed.
func (m *message) poison(src *snapshot.EventSource, l *ingress.Letter) next {
	m.withdraw()
	switch src.OnPoison {
	case v1alpha1.EventPoisonActionSkip:
		m.c.s.log.message(skipped, m, &l.Ending, nil)
		m.tell(ingress.Progress{Attempts: m.tried, Last: l.Ending, Outcome: ingress.Skipped})
		return m.finish(emit.IngressSkip)
	case v1alpha1.EventPoisonActionDeadLetter:
		m.letter = l
		return next{}
	default:
		m.tell(ingress.Progress{Attempts: m.tried, Last: l.Ending, Outcome: ingress.Paused})
		return m.pause(paused, &l.Ending, nil)
	}
}

// withdraw has the message be no dead letter any more. Those bytes of a record of Kafka that
// only the letter needed are not reserved after that.
func (m *message) withdraw() {
	m.letter = nil
	if m.c.reads.protocol == v1alpha1.UpstreamProtocolKafka {
		m.empty()
	}
}

// publish publishes the message as a dead letter, which needs room in the buffer budget
// like an attempt. Where its Upstream cannot take that for now the message is held, for as
// long as it takes: on another Node it would be poison as well.
func (m *message) publish(ctx context.Context) next {
	src := m.source()
	if src == nil {
		return m.superseded()
	}
	if src.OnPoison != v1alpha1.EventPoisonActionDeadLetter {
		m.endHold()
		return m.poison(src, m.letter)
	}
	if !m.admit(false) {
		return m.hold(codeNoRoom, true)
	}
	m.letter.Hold, m.letter.Take = m.room.hold, m.d.Take
	end := m.c.s.e.c.Letters.Send(ctx, m.letter)
	last := m.letter.Ending
	switch {
	case end.Result == ingress.LetterSent:
		m.tell(ingress.Progress{Attempts: m.tried, Last: last, Outcome: ingress.DeadLettered})
		return m.finish(emit.IngressDeadLetter)
	case m.stopped(ctx):
		return next{back: true}
	case end.Result == ingress.LetterSuperseded:
		return m.superseded()
	case end.Result == ingress.LetterRefused:
		m.withdraw()
		m.endHold()
		m.tell(ingress.Progress{Attempts: m.tried, Last: last, Outcome: ingress.Paused, Letter: &end})
		return m.pause(letterRefused, &last, &end)
	}
	m.tell(ingress.Progress{Attempts: m.tried, Last: last, Held: true, Letter: &end})
	m.tellHold(letterHeld, &last, &end)
	code, _ := errcode.CodeOf(end.Err)
	return m.hold(code, false)
}

// tell says how far the message is to a consumer that asks for it.
func (m *message) tell(p ingress.Progress) {
	if m.d.Tell != nil {
		m.d.Tell(p)
	}
}

// finish ends the message with one of the emit.Event results. A source that was paused at
// it goes on.
func (m *message) finish(result int) next {
	m.goOn()
	m.c.s.metrics.Load().Messages[result].Add(m.c.stripe, 1)
	return next{done: true}
}

// pause has the source stop at the message, which is tried again after a while and with
// the next Revision. The log has each cause of a pause once: f, the end of the last attempt
// and that of its dead letter, which is nil without one.
func (m *message) pause(f fate, end *ingress.Ending, letter *ingress.LetterEnding) next {
	s := m.c.s
	if m.resume == nil {
		m.d.Pause(true)
		m.resume, m.why, m.pausedAt = s.pause(m.c.reads.protocol), messageKind{}, s.e.c.Clock.Now()
	}
	h := halt{cause: adminapi.StoppedPoison, since: m.pausedAt, end: messageKindOf(f, end)}
	if letter != nil {
		h.cause, h.letter = adminapi.StoppedDeadLetter, letter
	}
	s.notes.stop(m, h)
	if m.why != h.end {
		m.why = h.end
		s.log.message(f, m, end, letter)
	}
	return next{after: pausedFor, revised: true}
}

// goOn ends the pause of the source at the message, if there is one.
func (m *message) goOn() {
	if m.resume == nil {
		return
	}
	m.endPause()
	m.d.Pause(false)
	m.c.s.log.message(goesOn, m, &ingress.Ending{}, nil)
}

// endPause has the source count as paused at the message no more.
func (m *message) endPause() {
	if m.resume != nil {
		m.resume()
		m.resume = nil
		m.c.s.notes.goOn(m)
	}
}

// hold has the message wait for what code says. That is one hold until an attempt is none,
// whose pauses get longer. With expires a message of JetStream goes back after the longest
// one, unless the source is paused at it.
func (m *message) hold(code string, expires bool) next {
	s := m.c.s
	s.notes.hold(m, code)
	if m.holds == 0 {
		metrics := s.metrics.Load()
		metrics.Holds.Add(m.c.stripe, 1)
		metrics.Held.Add(m.c.stripe, 1)
		m.since, m.held = s.e.c.Clock.Now(), metrics.Held
	}
	m.holds++
	n := next{after: s.e.pause(holdPace(), m.holds)}
	if expires && m.resume == nil && m.c.reads.protocol == v1alpha1.UpstreamProtocolNATS {
		n.expires = m.since.Add(longestHold)
	}
	return n
}

// tellHold logs what the message is held for, once until that changes.
func (m *message) tellHold(f fate, end *ingress.Ending, letter *ingress.LetterEnding) {
	if m.lacks != f {
		m.lacks = f
		m.c.s.log.message(f, m, end, letter)
	}
}

// endHold ends the hold that goes on, if there is one.
func (m *message) endHold() {
	if m.holds > 0 {
		m.holds, m.lacks = 0, 0
		m.held.Add(m.c.stripe, -1)
		m.c.s.notes.release(m)
	}
}

// leave gives back what the message had, however it ended.
func (m *message) leave() {
	m.endHold()
	m.endPause()
	m.empty()
}

// room is what a message takes of the Node's memory: its bytes in the buffer budget, or the
// place of the one message of its source that goes on without. It lasts as long as the
// source works on the message or a client still reads that, whoever needs it longer.
type room struct {
	s     *source
	bytes body.Account
	// beside is set while the message has that place.
	beside  bool
	holders atomic.Int32
}

// newRoom returns a room for a message of c, which holds it.
func newRoom(c *consumer) *room {
	r := &room{s: c.s}
	r.bytes.Bind(c.s.e.c.Budget, body.Gate, c.stripe)
	r.holders.Store(1)
	return r
}

// hold is ingress.Letter.Hold.
func (r *room) hold() (release func()) {
	r.holders.Add(1)
	return r.release
}

// release gives the room back once nobody else holds it.
func (r *room) release() {
	if r.holders.Add(-1) == 0 {
		r.yield()
		r.bytes.ReleaseAll()
	}
}

// without takes the place of the one message of the source that goes on without room, and
// reports whether the message has it.
func (r *room) without() bool {
	r.beside = r.beside || r.s.unreserved.CompareAndSwap(false, true)
	return r.beside
}

// yield gives that place up.
func (r *room) yield() {
	if r.beside {
		r.beside = false
		r.s.unreserved.Store(false)
	}
}
