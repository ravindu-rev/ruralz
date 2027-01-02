// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// maxRequestBytes bounds the records of one produce request (target). A larger
	// record goes alone.
	maxRequestBytes = 1 << 20
	// proofAge is how long nothing may have used a connection before the client
	// makes sure that it still works, so that no message goes out over one that a
	// firewall has dropped, or whose broker went away without a word (target).
	proofAge = 10 * time.Second
	// requestTimeout is how long a broker has for a request where the Upstream
	// sets no time (target).
	requestTimeout = 30 * time.Second
	// freeRestarts is how often in a row a partition begins anew before that uses
	// up a repeat.
	freeRestarts = 2
	// maxFew is how many records a batch may have while the client looks for an
	// invalid one; with more it no longer looks.
	maxFew = 1024
)

var (
	errConnecting = errors.New("the broker has not answered yet")
	errThrottled  = errors.New("the broker holds the messages back")
	errNoVerdict  = errors.New("the broker's answer leaves the partition out")
)

// sender sends to one broker, one request at a time: a broker reads the next
// request of a connection only once it has answered the one before. Messages that
// come meanwhile go out with the next request, so no message waits for a batch.
// Its goroutine lives only while there is something to send or to find out.
type sender struct {
	node int32
	// leads is how many partitions it leads that the client knows.
	leads int
	// on says that the goroutine runs; wake makes it look again.
	on   bool
	wake chan struct{}

	// open says that the connection worked when the client used it last, at used,
	// and opened is since when it is there.
	open         bool
	opened, used time.Time
	// next is the earliest time to connect again after tries in a row, pause the
	// last pause and pace how fast they follow each other. again says that the
	// next try follows a connection that ended just now: the library may still
	// hand out that one, so a failure says nothing.
	next  time.Time
	tries int
	pause time.Duration
	pace  messaging.Pace
	again bool
	// down is why the last try to connect failed; nil after one that worked.
	down *messaging.Error
	// stuck is since when nothing has gone out that should, and why what keeps it.
	stuck time.Time
	why   *messaging.Error
	// quota is until when the broker holds the client back, and held since when.
	quota, held time.Time

	// batches are those of the current request, and wrote says that a part of it
	// went out.
	batches []*batch
	wrote   bool
}

// away reports whether the client waits before it connects to s again, or could
// not the last time.
func (s *sender) away(now time.Time) bool { return s.down != nil || s.next.After(now) }

// lead makes node the leader of part.
func (p *publisher) lead(part *partition, node int32) {
	if part.leader == node {
		return
	}
	if old := p.senders[part.leader]; old != nil {
		if old.leads--; old.leads == 0 && old.on {
			p.wake(old)
		}
		p.dismiss(old)
	}
	part.leader = node
	if node == noNode {
		return
	}
	s := p.senders[node]
	if s == nil {
		s = &sender{node: node, wake: make(chan struct{}, 1), pace: messaging.Reconnect()}
		p.senders[node] = s
	}
	s.leads++
}

// dismiss forgets s once it leads nothing and its goroutine has ended.
func (p *publisher) dismiss(s *sender) {
	if s.leads == 0 && !s.on {
		delete(p.senders, s.node)
	}
}

// wake makes s look for what it has to do.
func (p *publisher) wake(s *sender) {
	if !s.on && !p.ended {
		s.on = true
		p.start(s)
		return
	}
	s.stir()
}

// stir has the goroutine of s look again.
func (s *sender) stir() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// send is the goroutine of s.
func (p *publisher) send(ctx context.Context, s *sender) {
	defer goroutine.Catch(func(f goroutine.Fault) { _ = p.fell(s, f) })
	t := p.clk.NewTimer(time.Hour)
	defer t.Stop()
	for {
		do, at := p.next(s)
		switch do {
		case rest:
			return
		case wait:
			t.ResetAt(at)
			select {
			case <-ctx.Done():
			case <-s.wake:
			case <-t.C():
			}
		case connect:
			p.connected(ctx, s, p.connect(ctx, s))
		case produce:
			p.produce(ctx, s)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// task is what a sender does next.
type task uint8

const (
	// rest: nothing, the goroutine ends.
	rest task = iota
	// wait: nothing before some time.
	wait
	connect
	produce
)

// next returns what s has to do: to produce its batches, or the time until which
// it waits.
func (p *publisher) next(s *sender) (task, time.Time) {
	p.mu.Lock()
	defer p.unlock()
	if p.senders[s.node] != s {
		return rest, time.Time{}
	}
	now := p.clk.Now()
	ready, later := p.ready(s, now)
	switch {
	case !ready && later.IsZero() && (s.down == nil || s.leads == 0):
		s.on = false
		if s.open {
			s.stuck = time.Time{}
		}
		p.dismiss(s)
		return rest, time.Time{}
	case !ready && s.down == nil:
		return wait, later
	case ready && s.quota.After(now):
		return wait, s.quota
	case s.open && now.Sub(s.used) < proofAge:
		p.load(s, now)
		return produce, time.Time{}
	case s.next.After(now):
		return wait, s.next
	}
	if ready && s.stuck.IsZero() {
		s.stuck, s.why = now, &messaging.Error{Kind: resilience.KindConnect, Err: errConnecting}
	}
	return connect, time.Time{}
}

// ready reports whether s has a batch that can go now, and else when one can, as
// far as that is a matter of time.
func (p *publisher) ready(s *sender, now time.Time) (bool, time.Time) {
	var later time.Time
	for _, part := range p.work {
		switch {
		case part.leader != s.node || !p.sendable(part):
		case !part.next.After(now):
			return true, time.Time{}
		case later.IsZero() || part.next.Before(later):
			later = part.next
		}
	}
	return false, later
}

// sendable reports whether part has a batch for its leader, or messages to make
// one of.
func (p *publisher) sendable(part *partition) bool {
	switch {
	case part.stale:
		return false
	case part.batch != nil:
		return !part.batch.on
	}
	return len(part.queue) > 0 && (!p.idempotent || p.id.begin.id >= 0)
}

// load takes the batches of the next request to s. The partitions that it takes
// go behind the others.
func (p *publisher) load(s *sender, now time.Time) {
	var (
		moved []*partition
		room  = maxRequestBytes
	)
	s.batches, s.wrote = nil, false
	p.work = slices.DeleteFunc(p.work, func(part *partition) bool {
		if !part.busy() {
			part.listed = false
			return true
		}
		if part.leader != s.node || !p.sendable(part) || part.next.After(now) {
			return false
		}
		if part.batch == nil {
			part.batch = p.cut(part, room, len(s.batches) == 0)
		} else if len(s.batches) > 0 && part.batch.size > room {
			return false
		}
		if part.batch == nil {
			return false
		}
		part.batch.on = true
		room -= part.batch.size
		s.batches = append(s.batches, part.batch)
		moved = append(moved, part)
		return true
	})
	p.work = append(p.work, moved...)
}

// cut makes a batch of the first messages of part, for which there is room. The
// first batch of a request may be larger.
func (p *publisher) cut(part *partition, room int, first bool) *batch {
	if !first && part.queue[0].size > room {
		return nil
	}
	b := &batch{part: part, numbers: noNumbers()}
	limit := min(room, part.topic.limit)
	n := 0
	for n < len(part.queue) && (n == 0 || b.size+part.queue[n].size <= limit && n != part.few) {
		b.size += part.queue[n].size
		n++
	}
	b.records = slices.Clone(part.queue[:n])
	part.queue = slices.Delete(part.queue, 0, n)
	for _, r := range b.records {
		r.batch = b
	}
	if p.idempotent {
		p.number(b)
	}
	if t := part.topic; t.sticky == part {
		t.sticky = nil
	}
	return b
}

// connect makes sure that the library has a connection to s that takes produce
// requests. One that is there already has less time to show it, so that a message
// can still wait for the next.
func (p *publisher) connect(ctx context.Context, s *sender) error {
	most := p.c.patience()
	if s.open {
		most = min(answerTimeout, p.set.ConnectTimeout/2)
	}
	ctx, done := p.c.within(ctx, most)
	defer done()
	err := late(ctx, p.c.lib.EnsureProduceConnectionIsOpen(ctx, s.node))
	if tooOld(err) {
		// The library says so of a broker that it is connected to, and will of each
		// request, at once.
		return nil
	}
	return err
}

// connected takes how a try to connect to s ended.
func (p *publisher) connected(ctx context.Context, s *sender, err error) {
	p.mu.Lock()
	defer p.unlock()
	now := p.clk.Now()
	if err == nil {
		if !s.open {
			s.open, s.opened = true, now
		}
		s.used, s.down, s.again = now, nil, false
		return
	}
	why := connectFailure(ctx, err)
	switch {
	case s.open:
		p.parted(s, why, now)
		return
	case s.again:
		s.again = false
		return
	}
	s.down, s.why = why, why
	pace := messaging.Reconnect()
	if why.Reason == messaging.ReasonSignIn {
		pace = messaging.SignInAgain()
	}
	if pace != s.pace {
		s.pace, s.tries = pace, 0
	}
	p.slow(s, now)
	p.avoid(s)
	// The state of the client may have another reason by now.
	p.look(now)
}

// avoid has the messages for s, which takes none for a while, go to other
// partitions where any will do, and asks who leads those of the rest.
func (p *publisher) avoid(s *sender) {
	for _, part := range slices.Clone(p.work) {
		if part.leader == s.node && part.busy() {
			p.flee(part)
			p.rouse(part)
		}
	}
}

// slow puts off the next try to connect to s.
func (p *publisher) slow(s *sender, now time.Time) {
	s.tries++
	s.pause = s.pace.Pause(s.tries, p.rand.Uint64())
	s.next = now.Add(s.pause)
}

// parted says that the connection to s ended, and why the messages wait that did
// not go out over it. The next one follows at once after one that lasted.
func (p *publisher) parted(s *sender, why *messaging.Error, now time.Time) {
	lasted := now.Sub(s.opened) > max(s.pause, s.pace.Least)
	s.open, s.again = false, true
	if s.stuck.IsZero() {
		s.stuck = now
	}
	s.why = why
	if lasted {
		s.tries, s.pause, s.next = 0, 0, now
	} else {
		p.slow(s, now)
		p.avoid(s)
	}
	p.look(now)
}

// produce sends the batches of s and takes the answer.
func (p *publisher) produce(ctx context.Context, s *sender) {
	req := kmsg.NewPtrProduceRequest()
	req.Acks = p.acks()
	req.TimeoutMillis = int32(min(p.patience()*9/10, time.Duration(1<<31-1)*time.Millisecond) / time.Millisecond) //nolint:gosec // G115: bounded just now.
	topics := map[string]int{}
	for _, b := range s.batches {
		if b.wire == nil {
			b.wire = b.encode(p.pack)
		}
		name := b.part.topic.name
		i, ok := topics[name]
		if !ok {
			i = len(req.Topics)
			topics[name] = i
			t := kmsg.NewProduceRequestTopic()
			t.Topic = name
			req.Topics = append(req.Topics, t)
		}
		x := kmsg.NewProduceRequestTopicPartition()
		x.Partition, x.Records = b.part.id, b.wire
		req.Topics[i].Partitions = append(req.Topics[i].Partitions, x)
	}
	rctx, done := p.c.within(ctx, p.patience())
	defer done()
	resp, err := p.c.lib.Broker(int(s.node)).Request(rctx, req)
	err = late(rctx, err)
	p.mu.Lock()
	defer p.unlock()
	switch {
	case p.senders[s.node] != s:
		// A panic elsewhere has ended the messages already.
		for _, b := range s.batches {
			for _, r := range b.records {
				p.free(r)
			}
		}
	case err == nil:
		// The answer is always of the request's own kind.
		p.answered(s, resp.(*kmsg.ProduceResponse))
	default:
		p.unanswered(s, requestFailure(ctx, err, s.wrote), s.wrote || errors.Is(err, errSlow))
	}
	s.batches = nil
}

// acks returns what a produce request calls Producer.Acks.
func (p *publisher) acks() int16 {
	switch p.set.Acks {
	case v1alpha1.MessagingAcksLeader:
		return 1
	case v1alpha1.MessagingAcksNone:
		return 0
	default:
		return -1
	}
}

// patience is how long a broker has for a produce request: no longer than any of
// its messages may take, so that a broker that says nothing does not hold up the
// next ones when nobody waits for the answer any more.
func (p *publisher) patience() time.Duration {
	most := requestTimeout
	if p.set.RequestTimeout > 0 {
		most = p.set.RequestTimeout
	}
	if p.set.Timeout > 0 {
		most = min(most, p.set.Timeout)
	}
	return most
}

// unanswered takes the request of s that got no answer. went says that the broker
// may have got it.
func (p *publisher) unanswered(s *sender, why *messaging.Error, went bool) {
	known := why.Reason == messaging.ReasonUnsupported
	for _, b := range s.batches {
		b.on = false
		switch {
		case known:
			// The library sent nothing, as the broker had told what it knows.
			p.refuse(b, why)
		case went:
			b.went()
			b.maybe = true
			p.failed(b, why)
		default:
			p.keep(b)
		}
	}
	if known {
		return
	}
	if went {
		// Only the batches of the request may have arrived.
		why = &messaging.Error{Kind: resilience.KindConnect, Err: why.Err}
	}
	p.parted(s, why, p.clk.Now())
}

// answered takes the answer to the request of s.
func (p *publisher) answered(s *sender, resp *kmsg.ProduceResponse) {
	now := p.clk.Now()
	s.used, s.stuck, s.why = now, time.Time{}, nil
	if ms, after := resp.Throttle(); ms > 0 && after {
		s.quota, s.held = now.Add(time.Duration(ms)*time.Millisecond), now
	}
	type place struct {
		topic string
		part  int32
	}
	told := make(map[place]*kmsg.ProduceResponseTopicPartition, len(s.batches))
	for i := range resp.Topics {
		t := &resp.Topics[i]
		for j := range t.Partitions {
			told[place{t.Topic, t.Partitions[j].Partition}] = &t.Partitions[j]
		}
	}
	for _, b := range s.batches {
		b.on = false
		b.went()
		switch x := told[place{b.part.topic.name, b.part.id}]; {
		case p.set.Acks == v1alpha1.MessagingAcksNone:
			p.take(b, -1)
		case x == nil:
			b.maybe = true
			p.pace(b.part, now)
			p.failed(b, &messaging.Error{Kind: resilience.KindReset, Err: errNoVerdict})
		default:
			p.judged(b, x, now)
		}
	}
	if s.quota.After(now) {
		p.avoid(s)
	}
}

// judged takes what the leader of b said about it.
func (p *publisher) judged(b *batch, x *kmsg.ProduceResponseTopicPartition, now time.Time) {
	part := b.part
	rule := judge(x.ErrorCode)
	why := rule.failure(x.ErrorCode, x.ErrorMessage)
	if rule.do != elsewhere {
		part.lost, part.why = time.Time{}, nil
	}
	switch rule.do {
	case split, sift, renumber:
		// The leader has no batch like this one, whatever became of it before. Its
		// next number may be another one than the client takes it for.
		if b.maybe || rule.do == renumber {
			p.restart(part)
		}
		b.maybe = false
	case elsewhere:
		// A leader that waits for the replicas says so too when it loses the
		// partition: it has stored the batch, and so may have the next one.
		b.maybe = b.maybe || p.idempotent
	default:
		b.maybe = b.maybe || rule.maybe
	}
	switch rule.do {
	case taken:
		at := x.BaseOffset
		if x.ErrorCode != 0 {
			// The broker has had the batch for so long that it cannot tell where.
			at = -1
		}
		p.take(b, at)
	case split:
		if len(b.records) == 1 {
			p.refuse(b, why)
			return
		}
		part.topic.limit = b.size / 2
		p.loosen(b)
	case sift:
		if rule.damaged && len(b.records) == 1 {
			p.pace(part, now)
			p.failed(b, why)
			return
		}
		p.sift(b, x.ErrorRecords, why)
	case refuse:
		p.refuse(b, why)
		if why.Reason == messaging.ReasonNotAllowed && !part.gone {
			p.reject(part.topic, why, now)
		}
	case renumber:
		if part.restarts++; part.restarts > freeRestarts {
			p.pace(part, now)
			p.failed(b, why)
			return
		}
		p.loosen(b)
	case elsewhere:
		if part.lost.IsZero() {
			part.lost = now
		}
		part.why, part.stale = why, true
		for _, r := range b.records {
			r.why = why
		}
		p.pace(part, now)
		p.keep(b)
	case repeat:
		p.pace(part, now)
		p.failed(b, why)
		if why.Reason == messaging.ReasonBusy && !part.gone {
			// A broker in such trouble may hand over its partitions.
			p.want(part.topic)
		}
	}
}

// pace puts off the next batch of part.
func (p *publisher) pace(part *partition, now time.Time) {
	part.tries++
	part.next = now.Add(askAgain().Pause(part.tries, p.rand.Uint64()))
}

// take ends b, which the broker has from offset on, or from nobody knows where
// if that is negative.
func (p *publisher) take(b *batch, offset int64) {
	part := b.part
	part.batch, part.tries, part.restarts, part.next = nil, 0, 0, time.Time{}
	part.numbers = b.numbers.after(len(b.records))
	if part.few *= 2; part.few > maxFew {
		part.few = 0
	}
	for i, r := range b.records {
		var at messaging.Receipt
		if offset >= 0 {
			at = messaging.Receipt{Stored: true, Partition: part.id, Offset: offset + int64(i)}
		}
		p.confirm(r, at)
	}
	if part.gone {
		p.rehouse(part.queue)
		part.queue = nil
	}
}

// refuse ends b for good.
func (p *publisher) refuse(b *batch, why *messaging.Error) {
	b.part.batch = nil
	if b.maybe {
		p.restart(b.part)
	}
	for _, r := range b.records {
		p.fail(r, why)
	}
}

// sift ends the records of b that the broker finds invalid and lets the others
// go again. A broker before 2.4 does not say which they are, and then the client
// looks for them in ever smaller batches.
func (p *publisher) sift(b *batch, listed []kmsg.ProduceResponseTopicPartitionErrorRecord, why *messaging.Error) {
	if len(b.records) == 1 {
		b.part.few = 0
		p.refuse(b, why)
		return
	}
	found := false
	for _, e := range listed {
		if i := int(e.RelativeOffset); i >= 0 && i < len(b.records) {
			cause := why.Err
			if e.ErrorMessage != nil && *e.ErrorMessage != "" {
				cause = fmt.Errorf("%w: %s", cause, *e.ErrorMessage)
			}
			p.leave(b.records[i], messaging.Refused(why.Reason, cause))
			found = true
		}
	}
	if !found {
		b.part.few = len(b.records) / 2
	}
	p.loosen(b)
}

// failed takes one more try of b that failed. Who used up the repeats of its
// message, or its time, waits no longer.
func (p *publisher) failed(b *batch, why *messaging.Error) {
	now := p.clk.Now()
	for _, r := range b.records {
		r.why = why
		if r.tries++; r.tries > p.set.Repeats || p.set.Timeout > 0 && now.Sub(r.at) >= p.set.Timeout {
			p.leave(r, why)
		}
	}
	p.keep(b)
}

// keep lets b go again: as it is where the broker may have it, so that it can
// tell, and else as messages that go out with what came meanwhile.
func (p *publisher) keep(b *batch) {
	if !b.maybe || !b.waited() || b.part.gone {
		p.loosen(b)
		return
	}
	p.rouse(b.part)
}

// loosen ends b, which its broker does not have, and puts its messages in front
// of the others.
func (p *publisher) loosen(b *batch) {
	part := b.part
	again := p.unpack(b)
	if part.gone {
		p.rehouse(append(again, part.queue...))
		part.queue = nil
		return
	}
	part.queue = slices.Insert(part.queue, 0, again...)
	p.rouse(part)
}

// rehouse finds a place for the messages of a partition that is gone.
func (p *publisher) rehouse(rs []*record) {
	now := p.clk.Now()
	for _, r := range rs {
		t := r.topic
		if t.refused != nil && now.Before(t.until) {
			p.fail(r, t.refused)
			continue
		}
		p.place(r)
		if r.part == nil {
			p.want(t)
		} else {
			p.rouse(r.part)
		}
	}
}
