// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

const (
	// lasts is how long a request for messages waits at the server (target). The Node
	// waits for its end also when it closes, so that is short.
	lasts = time.Second
	// After barren requests in a row without a message one asks for a single message
	// and waits for lastsIdle (target).
	barren    = 30
	lastsIdle = 30 * time.Second
	// overdue is how long after its time the Node waits for the end of a request
	// until it takes the request for lost (target).
	overdue = 2 * time.Second
	// calmly is how long the Node waits before it asks again where asking at once
	// could go round and round (target).
	calmly = time.Second
	// mostTold is how many messages that Work has returned may wait for an answer
	// of the server until the Node asks for no more (target).
	mostTold = 1024
	// never is later than any turn.
	never = 100 * 365 * 24 * time.Hour
)

// phase is how far a session is.
type phase int

const (
	// looking asks what the durable consumer is, and creating creates it.
	looking phase = iota
	creating
	// trying sends a first request for messages, whose answer or end says whether the
	// Node may have any.
	trying
	// taking gets messages.
	taking
	// resting waits before the next look.
	resting
)

// pull is a request for messages.
type pull struct {
	Batch    int           `json:"batch"`
	Expires  time.Duration `json:"expires,omitempty"`
	MaxBytes int64         `json:"max_bytes,omitempty"`
	NoWait   bool          `json:"no_wait,omitempty"`
}

// request is the one that is open at the server.
type request struct {
	id string
	// left is how many messages may still come.
	left int
	// alone says that it asks for one message of any size, and idle that it waits for
	// lastsIdle.
	alone, idle bool
	// early is the time before which the server should not end it without a
	// message. It is lost when its end has not come by due.
	early, due time.Time
}

// session reads over one connection, and over the next one when its server shuts
// down. One request for messages is open at a time, for as many as Work can begin
// with at once: what the server has beyond them waits there, for any Node.
type session struct {
	*reader
	c     *wire.Consumer[*lease]
	in    chan *nats.Msg
	news  chan struct{}
	timer clock.Timer
	feed  *feed
	// old is the connection before, until its last request is over and the last message
	// has come. oldEnds is when the Node waits for that no longer, zero while the request
	// is open.
	old     *feed
	oldEnds time.Time

	// beside is what runs beside the session: a try to connect to the next
	// server, which ends in dialed, and the end of old. again is when to try the
	// next time, after tried tries.
	beside sync.WaitGroup
	dialed chan dialed
	again  time.Time
	tried  int

	now   time.Time
	phase phase
	// due is when the phase has lasted long enough.
	due time.Time
	// question is the token of what the JetStream API was asked last, and looked
	// says that another Node was quicker to create the durable consumer. probe is
	// the token of a word that only tries whether anybody hears the Node, unheard
	// says that nobody does, and deaf counts the looks since the Node took messages
	// that found a durable consumer to which that applies.
	question, probe string
	looked, unheard bool
	deaf            int
	// tally is how many messages wait, counts the token of the last question about
	// that alone, and turn when to ask the next one.
	tally  tally
	counts string
	turn   clock.Timer
	// known says that the durable consumer is the one that gave the leases, so that
	// it can hear of them over this connection.
	known bool
	// empty is how many requests in a row have ended without a message. larger says
	// that the next message is larger than what was asked for, and retry is when to ask
	// in the usual way all the same. hold is until when the Node asks for nothing.
	empty       int
	larger      bool
	retry, hold time.Time

	// up says that the source counts as connected. since is when it began to take
	// messages and trouble when it took no more; tries spreads the looks.
	up             bool
	since, trouble time.Time
	tries          messaging.Tries

	paused, closing bool
	atWork          int
	// kept says that messages wait to go back until release.
	kept bool
	// out is what goes out next, and err why the session ends.
	out []byte
	err error
}

// dialed is how a try to connect to the next server ended.
type dialed struct {
	feed *feed
	err  error
}

// run reads until the connection ends or nothing is left to do.
func (s *session) run(ctx context.Context) error {
	s.now = s.s.Clock.Now()
	s.look()
	leaves := s.feed.leaves
	for {
		if err := s.advance(ctx); err != nil || s.over() {
			return err
		}
		s.arm()
		var gone <-chan struct{}
		if s.old != nil {
			gone = s.old.wire.Done()
		}
		select {
		case m := <-s.in:
			s.take(m)
		case <-s.news:
		case <-s.c.Changed():
		case <-s.timer.C():
		case <-s.turn.C():
			s.count()
		case <-s.feed.beat.C():
			s.feed.ping()
		case <-s.feed.wire.Done():
			if why := s.feed.Why(); why != nil {
				return why
			}
			return nil
		case <-leaves:
			leaves = nil
			s.ring.Learn(s.dialer.reachable(s.feed.cluster()))
			s.again = s.s.Clock.Now()
		case d := <-s.dialed:
			if d.err == nil {
				s.swap(d.feed)
				leaves = s.feed.leaves
			} else {
				s.tried++
				s.again = s.s.Clock.Now().Add(pace(d.err).Pause(s.tried, wire.Draw(s.s.Rand)))
			}
		case <-gone:
			s.leave()
		}
	}
}

// advance does what is due, and returns why the session ends.
func (s *session) advance(ctx context.Context) error {
	s.heed()
	v := s.c.Look()
	s.paused, s.closing, s.atWork = v.Paused, v.Closing, v.Working
	if err := s.returned(v.Returned, s.now); err != nil {
		return err
	}
	if !s.due.IsZero() && !s.now.Before(s.due) {
		s.late()
	}
	if s.feed.open != nil && !s.now.Before(s.feed.open.due) {
		s.lost()
	}
	if s.old != nil {
		s.abandon()
	}
	if !s.again.IsZero() && !s.now.Before(s.again) && (s.old == nil || s.old.open == nil) {
		s.move(ctx)
	}
	s.release()
	if s.known {
		s.speak()
	}
	s.ask()
	s.flush()
	s.feed.retire()
	return s.err
}

// lost gives up the open request, whose end has not come.
func (s *session) lost() {
	s.feed.drop()
	if s.phase == trying {
		// Nothing refuses the request. A message has come just before it, and the
		// durable consumer has as many without an acknowledgment as it may have.
		s.settle()
	}
}

// abandon ends the connection before once it brings nothing any more.
func (s *session) abandon() {
	if o := s.old.open; o != nil && s.now.Before(o.due) {
		return
	}
	if s.oldEnds.IsZero() {
		s.old.drop()
		s.oldEnds = s.now.Add(s.s.ConnectTimeout)
	}
	s.old.retire()
	if s.old.calm() && len(s.in) == 0 || !s.now.Before(s.oldEnds) {
		s.leave()
	}
}

// heed takes what the user of the Node may not do. The server says so before it
// answers anything that went out later.
func (s *session) heed() {
	s.now = s.s.Clock.Now()
	if err := s.feed.unheard(); err != nil && s.err == nil {
		s.err = err
	}
	if why := s.feed.trouble(); why != nil {
		s.fail(why)
	}
}

// late ends a phase that has lasted long enough.
func (s *session) late() {
	s.due = time.Time{}
	switch s.phase {
	case looking, creating:
		s.fail(&messaging.Error{Kind: resilience.KindTimeout, Err: errNoReply})
	case resting:
		s.look()
	case trying, taking:
	}
}

// over reports whether the source closes and the server has heard all that it has
// to.
func (s *session) over() bool {
	return s.closing && s.atWork == 0 && s.leases.next() == nil && s.old == nil && s.feed.over() && len(s.in) == 0
}

// arm sets the timer to what is due next.
func (s *session) arm() {
	next := s.due
	soon := func(t time.Time) {
		if t.After(s.now) && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	switch o := s.feed.open; {
	case o != nil:
		soon(o.due)
	case s.phase == trying, s.phase == taking:
		soon(s.retry)
		soon(s.hold)
	}
	if l := s.leases.next(); l != nil && s.known {
		soon(l.turn)
	}
	soon(s.again)
	if s.old != nil {
		soon(s.oldEnds)
		if s.old.open != nil {
			soon(s.old.open.due)
		}
	}
	if next.IsZero() {
		s.timer.Stop()
		return
	}
	s.timer.ResetAt(next)
}

// settle says that the source takes messages, or would but for a pause.
func (s *session) settle() {
	s.phase, s.due, s.trouble, s.looked, s.deaf = taking, time.Time{}, time.Time{}, false, 0
	s.up, s.since = true, s.now
	s.c.Up()
	s.waits()
}

// fail takes why no messages come over a connection that lasts. A moment without
// them, as when the durable consumer changes its leader, is no news. Else the
// session ends, and the next one looks at another server, unless the server has
// still to hear of a message.
func (s *session) fail(why *messaging.Error) {
	if s.phase == resting && !s.up {
		return // That is known, and the next look is due.
	}
	if s.feed.open != nil {
		s.feed.drop()
	}
	s.question, s.looked = "", false
	if s.trouble.IsZero() {
		s.trouble = s.now
	}
	pace := wire.Again(why)
	passes := why.Kind == resilience.KindTimeout || why.Reason == messaging.ReasonBusy
	switch {
	case s.up && passes && s.now.Sub(s.trouble) < s.s.ConnectTimeout:
		pace = messaging.Reconnect()
	case s.leases.next() == nil:
		s.phase, s.due, s.up, s.err = resting, time.Time{}, false, why
		return
	default:
		s.up = false
		s.c.Down(why)
	}
	held := time.Duration(0)
	if !s.since.IsZero() {
		held = s.now.Sub(s.since)
	}
	s.since = time.Time{}
	s.phase, s.due = resting, s.now.Add(s.tries.Next(pace, held, wire.Draw(s.s.Rand)))
}

// ask sends the next request for messages when none is open and Work can begin
// with one.
func (s *session) ask() {
	if s.halts() {
		s.feed.part()
	}
	free := s.s.MaxInFlight - s.held
	if s.phase == trying && s.feed.open == nil && !s.closing && (s.paused || free <= 0) {
		s.settle()
	}
	if s.phase != trying && s.phase != taking || s.halts() || s.feed.open != nil || free <= 0 || s.leases.told >= mostTold || s.now.Before(s.hold) {
		return
	}
	if s.old != nil && s.old.open != nil {
		return // Its messages come over the connection before.
	}
	if s.larger && s.large != nil {
		// Work has such a message already. Another Node may take this one.
		switch {
		case s.retry.IsZero():
			s.retry = s.now.Add(calmly)
			return
		case s.now.Before(s.retry):
			return
		}
		s.larger = false
	}
	q := pull{Batch: free, Expires: lasts, MaxBytes: int64(free) * s.room}
	switch {
	case s.larger:
		q.Batch, q.MaxBytes = 1, 0
	case s.phase == taking && s.empty >= barren:
		q.Expires = lastsIdle
	}
	if most := s.limits.MaxBatch; most > 0 {
		q.Batch = min(q.Batch, most)
	}
	if most := s.limits.MaxExpires; most > 0 {
		q.Expires = min(q.Expires, most)
	}
	idle := q.Expires > lasts
	if idle {
		q.Batch = 1 // It ends with the first message, so none is open while messages come.
	}
	if most := s.limits.MaxBytes; most > 0 {
		q.MaxBytes = min(q.MaxBytes, most)
	}
	due := q.Expires + overdue
	if s.phase == trying && s.tally.ahead == 0 {
		// No message waits, and the server says so at once. Nothing but a message would
		// end the request otherwise, so it is for one.
		q.Batch, q.NoWait, q.Expires, due = 1, true, 0, s.s.ConnectTimeout
	}
	body, err := json.Marshal(q)
	if err != nil {
		s.err = err
		return
	}
	s.requests++
	s.feed.open = &request{
		id: strconv.FormatUint(s.requests, 36), left: q.Batch, alone: s.larger, idle: idle,
		early: s.now.Add(q.Expires / 2), due: s.now.Add(due),
	}
	s.larger, s.retry = false, time.Time{}
	s.feed.ask("$JS.API.CONSUMER.MSG.NEXT."+s.s.Stream+"."+s.s.Group, s.feed.open.id, body)
}

// halts reports whether Work begins with no message now.
func (s *session) halts() bool { return s.paused || s.closing }

// feeds returns the connection of the session and the one before, nil without one.
func (s *session) feeds() [2]*feed { return [2]*feed{s.feed, s.old} }

// settled reports whether the consumer has no request that the Node does not want any
// more. It would give out for that one again what goes back.
func (s *session) settled() bool {
	return s.feed.calm() && (s.feed.open == nil || !s.halts()) && (s.old == nil || s.old.over())
}

// release lets those messages go back that had to wait until the session is settled.
func (s *session) release() {
	if !s.kept || !s.settled() {
		return
	}
	s.kept = false
	for _, l := range s.leases.all() {
		if l.says == back && len(l.asked) == 0 {
			s.leases.later(l, s.now)
		}
	}
}

// take takes what came to a subscription.
func (s *session) take(m *nats.Msg) {
	s.heed()
	switch {
	case m.Sub == s.feed.answers || s.old != nil && m.Sub == s.old.answers:
		switch token := tokenOf(m.Subject); token {
		case s.question:
			s.question = ""
			s.hear(m)
		case s.probe:
			s.unheard = nobody(m)
		case s.counts:
			s.weigh(m)
		default:
			s.answered(token, m)
		}
	case m.Reply == "":
		s.status(m)
	default:
		s.deliver(m)
	}
}

// asked returns the feed with the open request that m came for, and nil where that has
// ended already.
func (s *session) asked(m *nats.Msg) *feed {
	for _, f := range s.feeds() {
		if f != nil && f.open != nil && m.Sub == f.pulls {
			return f
		}
	}
	return nil
}

// status takes what the server says of a request in place of a message.
func (s *session) status(m *nats.Msg) {
	f := s.asked(m)
	if f == nil || tokenOf(m.Subject) != f.open.id {
		return
	}
	code, text := m.Header.Get("Status"), m.Header.Get("Description")
	if f == s.old {
		if code != "100" {
			f.open = nil // Whatever it says, the Node asks the other server next.
		}
		return
	}
	cause := fmt.Errorf("the durable consumer says %s %s", wire.Quote(code), wire.Quote(text))
	conflict := code == "409"
	switch {
	case code == "100":
	case code == "404", code == "408", conflict && strings.EqualFold(text, "Batch Completed"):
		if s.now.Before(f.open.early) {
			s.hold = s.now.Add(calmly)
		}
		if s.phase == taking && !f.open.early.IsZero() {
			s.empty++
		}
		s.ended()
	case conflict && strings.EqualFold(text, "Message Size Exceeds MaxBytes"):
		s.larger = true
		s.ended()
	case conflict && strings.EqualFold(text, "Exceeded MaxWaiting"):
		s.fail(messaging.Refused(messaging.ReasonQuota, cause))
	case conflict && strings.EqualFold(text, "Consumer Deleted"):
		s.void()
		s.fail(messaging.Refused(messaging.ReasonBusy, cause))
	case conflict || nobody(m):
		// It has another leader or other settings now, or none of both.
		s.fail(messaging.Refused(messaging.ReasonBusy, cause))
	default:
		s.fail(messaging.Refused(messaging.ReasonConsumer, cause))
	}
}

// ended takes the end of the open request.
func (s *session) ended() {
	s.feed.open = nil
	if s.phase == trying {
		s.settle()
	}
}

// deliver takes a message. One that comes while Work can begin with none, as for the last
// request of a source that closes, goes back.
func (s *session) deliver(m *nats.Msg) {
	meta, err := m.Metadata()
	if err != nil {
		return // No durable consumer sent it.
	}
	s.tally.came(meta)
	alone := false
	if f := s.asked(m); f != nil {
		alone = s.came(f)
	}
	waiting := 0
	for _, f := range s.feeds() {
		if f != nil && f.open != nil {
			waiting += f.open.left
		}
	}
	s.waits()
	l := &lease{seq: meta.Sequence.Stream, reply: m.Reply, until: s.now.Add(s.wait), share: 1}
	if was := s.leases.bySeq[l.seq]; was != nil {
		if was.says != back {
			s.repeat(was, l)
			return
		}
		// The server has heard that the Node gave it back.
		s.leases.forget(was)
	}
	if s.halts() || s.held+waiting >= s.s.MaxInFlight {
		s.leases.add(l, back, s.now)
		return
	}
	size := int64(m.Size())
	if alone && size > s.room {
		s.large = l
	} else {
		l.share = int(max(1, (size+s.room-1)/s.room))
	}
	l.job = s.c.Take(message(m, meta), l)
	if l.job == nil {
		s.large = nil
		s.leases.add(l, back, s.now)
		return
	}
	s.held += l.share
	l.alarm = s.s.Clock.AfterFuncAt(l.until, l.job.Stop)
	s.leases.add(l, working, s.now.Add(s.wait/3))
}

// came takes a message for the open request of f, and reports whether that asked for
// one of any size.
func (s *session) came(f *feed) (alone bool) {
	o := f.open
	o.left--
	o.early, s.empty = time.Time{}, 0
	switch {
	case f == s.old:
		if o.left == 0 {
			f.open = nil
		}
	case o.left == 0:
		s.ended()
	case s.phase == trying:
		s.settle()
	}
	return o.alone
}

// repeat takes a message that came again although the Node had it: it heard of
// that too late, or the Node did not hear the server. Work does it once.
func (s *session) repeat(was, l *lease) {
	was.reply = l.reply
	if was.says == done {
		s.leases.say(was, done, s.now)
		return
	}
	was.until = l.until
	was.alarm.ResetAt(was.until)
	s.leases.say(was, working, s.now.Add(s.wait/3))
}

// speak says of each message what is due.
func (s *session) speak() {
	for l := s.leases.next(); l != nil && !l.turn.After(s.now); l = s.leases.next() {
		switch l.says {
		case working:
			if !s.now.Before(l.until) {
				// Another Node may have it, and Work knows that.
				s.leases.later(l, s.now.Add(never))
				continue
			}
			s.tell(l)
			s.leases.later(l, s.now.Add(s.wait/3))
		case done:
			if l.last.IsZero() {
				l.last = s.now.Add(s.wait)
			}
			if !s.now.Before(l.last) {
				// Nobody says that it arrived. The message may come again.
				s.leases.forget(l)
				continue
			}
			s.tell(l)
			s.leases.later(l, s.now.Add(s.wait/3))
		case back:
			// Once: another Node may have it by now, and would have it taken away.
			if len(l.asked) > 0 || !s.now.Before(l.until) {
				s.leases.forget(l)
				continue
			}
			if !s.settled() {
				s.leases.later(l, l.until)
				s.kept = true
				continue
			}
			s.tell(l)
			s.leases.later(l, l.until)
		}
	}
}

// tell says of l what there is to say. The server answers once that has arrived.
func (s *session) tell(l *lease) {
	token := s.token()
	l.asked[token] = s.now
	s.leases.byToken[token] = l
	s.publish(l.reply, s.feed.answer(token), []byte(l.says))
}

// answered takes an answer to what the Node said of a message.
func (s *session) answered(token string, m *nats.Msg) {
	l := s.leases.byToken[token]
	if l == nil {
		return // It has said something else of it since.
	}
	said := l.asked[token]
	delete(l.asked, token)
	delete(s.leases.byToken, token)
	switch {
	case nobody(m):
		// The durable consumer has no leader for a moment, or is gone. Without an
		// open request nothing else says so.
		l.tries++
		s.leases.later(l, s.now.Add(min(s.wait/3, messaging.Reconnect().Pause(l.tries, wire.Draw(s.s.Rand)))))
		if s.phase == taking {
			s.fail(s.nobodyHears())
		}
	case l.says != working:
		if l.says == done {
			s.tally.confirmed()
			s.waits()
		}
		s.leases.forget(l)
	default:
		l.tries = 0
		if until := said.Add(s.wait); until.After(l.until) {
			l.until = until
			l.alarm.ResetAt(until)
		}
		if turn := said.Add(s.wait / 3); turn.Before(l.turn) {
			s.leases.later(l, turn)
		}
	}
}

// token returns what ends the reply subject of the next question.
func (s *session) token() string {
	s.tokens++
	return strconv.FormatUint(s.tokens, 36)
}

// publish adds a message to what goes out next. All that it takes is a part of a
// line of the protocol already, or a name that checkName allows.
func (s *session) publish(subject, reply string, body []byte) {
	s.out = append(append(append(s.out, "PUB "...), subject...), ' ')
	if reply != "" {
		s.out = append(append(s.out, reply...), ' ')
	}
	s.out = append(strconv.AppendInt(s.out, int64(len(body)), 10), "\r\n"...)
	s.out = append(append(s.out, body...), "\r\n"...)
}

// flush sends what publish gathered. It goes out beneath the library, which takes
// a server that reads slowly for a broken one much sooner.
func (s *session) flush() {
	if len(s.out) > 0 {
		s.feed.wire.Send(func() {}, s.out)
		s.out = nil
	}
}

// move connects to the next server beside the connection that is there, since
// that one shuts down.
func (s *session) move(ctx context.Context) {
	s.again = time.Time{}
	s.beside.Go(func() {
		var d dialed
		defer func() { s.dialed <- d }()
		defer goroutine.Catch(func(f goroutine.Fault) { d.err = s.s.Panicked(f) })
		d.feed, d.err = s.connect(ctx, s.in, s.news)
	})
}

// swap goes on over f. What is on its way over the connection before comes still.
func (s *session) swap(f *feed) {
	s.now = s.s.Clock.Now()
	if s.old != nil {
		s.leave()
	}
	s.old, s.oldEnds = s.feed, time.Time{}
	s.old.part()
	s.ring.Learn(s.dialer.reachable(s.old.cluster()))
	s.feed, s.known, s.tried = f, false, 0
	s.look()
}

// leave closes the connection before. That can take a moment, which the messages
// of the other one do not wait.
func (s *session) leave() {
	old := s.old
	s.old = nil
	s.beside.Go(func() {
		defer goroutine.Catch(func(f goroutine.Fault) { old.Cut(s.s.Panicked(f)) })
		old.close()
	})
}

// end closes the connections. What the server said before counts.
func (s *session) end() {
	select {
	case d := <-s.dialed:
		if d.feed != nil {
			d.feed.close()
		}
	default:
	}
	if s.old != nil {
		s.old.close()
	}
	s.feed.close()
	s.ring.Learn(s.dialer.reachable(s.feed.cluster()))
	s.phase, s.up, s.feed.open = resting, false, nil
	for len(s.in) > 0 {
		s.take(<-s.in)
	}
	s.cut()
}
