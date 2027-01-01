// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"container/list"
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// maxOverhead is the longest time that the library takes for a write.
const maxOverhead = 15 * time.Minute

var (
	errRecordTooLarge = errors.New("the record is larger than any request to a broker")
	errTimeout        = errors.New("the broker did not confirm the message in time")
	errNoAnswer       = errors.New("no broker has answered yet")
)

// publisher is the client of a kafka Upstream. Its mutex guards what it knows of
// topics, brokers and messages and is never held while anything waits, while a
// batch is made or while a message is released.
type publisher struct {
	set        messaging.Producer
	idempotent bool
	c          *client
	clk        clock.Clock
	rand       rand.Source
	link       *messaging.Link
	// pack compresses batches; nil for none.
	pack kgo.Compressor

	// start runs a sender, and cancel ends the senders and the session, which
	// tasks counts. asks wakes the session.
	start  func(s *sender)
	cancel context.CancelFunc
	tasks  sync.WaitGroup
	asks   chan struct{}
	stop   sync.Once
	// idle is closed once a closing client has no message and no Publish left.
	idle chan struct{}

	mu sync.Mutex
	// all are the messages under way, and under counts them and the calls of
	// Publish until each has been released or has returned. closing refuses new
	// ones, and ended starts no more senders.
	all            map[*record]struct{}
	under          int
	closing, ended bool
	// freed are the messages that unlock releases.
	freed []func()
	// abort ends the session with a cause.
	abort context.CancelCauseFunc
	view

	// hash gives keyed the partition that Kafka's own clients give its key.
	hash  kgo.TopicPartitioner
	keyed kgo.Record
}

// view is what a client knows of its cluster and has to do there.
type view struct {
	// topics are those that the client remembers, due the ones to ask for, known
	// those with partitions and strange the names without any, each with the one
	// used last in front.
	topics         map[string]*topic
	due            map[*topic]struct{}
	known, strange *list.List
	// work are the partitions with messages, and maybe some without.
	work []*partition
	// senders are the brokers that lead a partition.
	senders map[int32]*sender
	id      producer

	// kept is the broker that the session asks. looked is when a broker answered
	// last and looks when one has to answer again. vain is how many questions in a
	// row got no answer, and gap the earliest time of the next one. spent is when
	// all the questions about topics that may come at once may do so again.
	kept          int32
	looked, looks time.Time
	vain          int
	gap, spent    time.Time
}

// newView returns the view of a client that has heard from no broker.
func newView() view {
	return view{
		topics:  map[string]*topic{},
		due:     map[*topic]struct{}{},
		known:   list.New(),
		strange: list.New(),
		senders: map[int32]*sender{},
		id:      producer{begin: noNumbers()},
		kept:    noNode,
	}
}

// Open is the messaging.Open of Kafka.
func Open(set messaging.Producer) (messaging.Publisher, error) {
	pack, err := compressor(set.Compression)
	if err != nil {
		return nil, err
	}
	set.Rand = newSource(set.Rand)
	p := &publisher{
		set:        set,
		idempotent: set.Acks == v1alpha1.MessagingAcksAll || set.Acks == "",
		clk:        set.Clock,
		rand:       set.Rand,
		pack:       pack,
		asks:       make(chan struct{}, 1),
		idle:       make(chan struct{}),
		all:        map[*record]struct{}{},
		abort:      func(error) {},
		view:       newView(),
		hash:       kgo.StickyKeyPartitioner(nil).ForTopic(""),
	}
	p.c, err = newClient(&p.set.Connection, watch{wrote: p.wrote, lost: p.lost}, p.options()...)
	if err != nil {
		return nil, err
	}
	p.link = messaging.NewLink(&p.set.Connection)
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.start = func(s *sender) { p.tasks.Go(func() { p.send(ctx, s) }) }
	p.mu.Lock()
	p.enlist()
	p.mu.Unlock()
	p.tasks.Go(func() { p.link.Keep(ctx, p.stretch) })
	return p, nil
}

// options are the settings of the library for a client that publishes.
func (p *publisher) options() []kgo.Opt {
	acks := kgo.AllISRAcks()
	switch p.acks() {
	case 0:
		acks = kgo.NoAck()
	case 1:
		acks = kgo.LeaderAck()
	}
	opts := []kgo.Opt{
		kgo.RequiredAcks(acks),
		// The client numbers its batches itself.
		kgo.DisableIdempotentWrite(),
		kgo.BrokerMaxWriteBytes(maxRecordBytes + maxRequestBytes),
		// The time to write a request, which a large one may need in full.
		kgo.RequestTimeoutOverhead(min(max(p.patience(), signInTimeout), maxOverhead)),
	}
	if p.set.Compression == v1alpha1.MessagingCompressionZstd {
		// The first version of a produce request in which a broker takes zstd, from
		// 2.1 on.
		oldest := kversion.V0_11_0()
		oldest.SetMaxKeyVersion(int16(kmsg.Produce), 7)
		opts = append(opts, kgo.MinVersions(oldest))
	}
	if p.acks() == 0 {
		// The library stops reading from a connection without answers after about
		// this long, and then the client needs another one.
		opts = append(opts, kgo.ProduceRequestTimeout(24*time.Hour))
	}
	return opts
}

// unlock releases what was freed under the lock, outside of it. The goroutine may be
// one of the library, or work for other messages than these, so a panic of a release
// ends nothing else.
func (p *publisher) unlock() {
	freed := p.freed
	p.freed = nil
	p.mu.Unlock()
	if len(freed) == 0 {
		return
	}
	defer p.leaves(len(freed))
	for _, release := range freed {
		_ = p.set.Try(func() error { release(); return nil })
	}
}

// leaves says that n calls or messages have ended.
func (p *publisher) leaves(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.under -= n
	p.settle()
}

// settle says that a closing client has nothing left, when that is so.
func (p *publisher) settle() {
	if p.closing && p.under == 0 {
		select {
		case <-p.idle:
		default:
			close(p.idle)
		}
	}
}

// enters counts one more call, unless the client closes.
func (p *publisher) enters() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return false
	}
	p.under++
	return true
}

func closedError() *messaging.Error {
	return &messaging.Error{Kind: resilience.KindConnect, Err: messaging.ErrClosed}
}

// Publish implements messaging.Publisher.
func (p *publisher) Publish(ctx context.Context, m *messaging.Message, release func()) (messaging.Receipt, error) {
	if !p.enters() {
		release()
		return messaging.Receipt{}, closedError()
	}
	defer p.leaves(1)
	r := &record{m: m, release: release, at: p.clk.Now(), size: sizeOf(m), done: make(chan struct{})}
	r.anywhere = m.Key == nil || p.set.Partitioner == v1alpha1.MessagingPartitionerRoundRobin
	if why := p.add(r); why != nil {
		release()
		return messaging.Receipt{}, why
	}
	return p.await(ctx, r)
}

// add lets r wait for its topic or its broker, behind those that came before, or
// returns why it cannot.
func (p *publisher) add(r *record) *messaging.Error {
	if r.size > maxRecordBytes {
		return messaging.Refused(messaging.ReasonTooLarge, errRecordTooLarge)
	}
	p.mu.Lock()
	defer p.unlock()
	now := p.clk.Now()
	switch {
	case p.ended:
		return closedError()
	case p.idempotent && p.id.refused != nil && now.Before(p.id.until):
		return p.id.refused
	}
	t := p.topicOf(r.m.Topic, now)
	if t.refused != nil && now.Before(t.until) {
		return t.refused
	}
	t.refused, p.id.refused = nil, nil
	p.all[r] = struct{}{}
	p.under++
	t.under++
	r.topic = t
	p.enlist()
	p.place(r)
	if r.part != nil {
		p.rouse(r.part)
	}
	if r.part == nil || now.Sub(t.asked) > topicAge {
		p.want(t)
	}
	return nil
}

// await returns how r ended.
func (p *publisher) await(ctx context.Context, r *record) (messaging.Receipt, error) {
	// end is when the time of r is over, and check when it may have waited too long
	// for something that is missing.
	var end time.Time
	if p.set.Timeout > 0 {
		end = r.at.Add(p.set.Timeout)
	}
	check := r.at.Add(p.set.ConnectTimeout)
	due := func() time.Time {
		if !end.IsZero() && end.Before(check) {
			return end
		}
		return check
	}
	t := p.clk.NewTimerAt(due())
	defer t.Stop()
	for {
		select {
		case <-r.done:
			return r.receipt, r.err
		case <-ctx.Done():
			p.quit(r, func(time.Time) error { return context.Cause(ctx) })
			<-r.done
			return r.receipt, r.err
		case <-t.C():
		}
		p.quit(r, func(now time.Time) error {
			switch {
			case !end.IsZero() && !now.Before(end):
				return p.why(r, now)
			case now.Before(check):
				return nil
			}
			var over bool
			if check, over = p.check(r, now); over {
				return p.why(r, now)
			}
			return nil
		})
		t.ResetAt(due())
	}
}

// check returns when r may next have waited too long for something that is
// missing, or true where it has. The caller holds p.mu, as for the functions
// that follow.
func (p *publisher) check(r *record, now time.Time) (time.Time, bool) {
	why, since := p.missing(r, now)
	if why == nil {
		// What goes missing from now on is not missing for too long before that.
		return now.Add(p.set.ConnectTimeout), false
	}
	if at := later(r.at, since).Add(p.set.ConnectTimeout); at.After(now) {
		return at, false
	}
	if r.anywhere && r.part != nil && r.batch == nil && p.move(r, now) {
		return now.Add(p.set.ConnectTimeout), false
	}
	return time.Time{}, true
}

// move puts r in the queue of a partition that another broker leads and takes
// messages for, if there is one.
func (p *publisher) move(r *record, now time.Time) bool {
	from := r.part
	to := p.pick(r, from.leader)
	if to.leader == from.leader || !p.takes(to, now) {
		return false
	}
	p.unqueue(r)
	r.part = to
	to.queue = append(to.queue, r)
	p.list(to)
	p.rouse(to)
	return true
}

// missing returns what r waits for other than its turn, and since when.
func (p *publisher) missing(r *record, now time.Time) (*messaging.Error, time.Time) {
	part := r.part
	if part == nil {
		return p.unsaid(r.topic.why, errNotAsked), r.at
	}
	if b := part.batch; b != nil && b.on {
		return nil, time.Time{}
	}
	if part.leader == noNode || part.stale || !part.lost.IsZero() {
		return p.unsaid(part.why, errNoLeader), part.lost
	}
	s := p.senders[part.leader]
	switch {
	case !s.stuck.IsZero():
		return s.why, s.stuck
	case s.quota.After(now):
		return messaging.Refused(messaging.ReasonQuota, errThrottled), s.held
	case p.idempotent && p.id.begin.id < 0 && part.batch == nil:
		return p.unsaid(p.id.why, errNoProducerID), p.id.since
	}
	return nil, time.Time{}
}

// unsaid returns why the client still has to hear something from a broker: that
// none answers, else why, which the last answer said, else err.
func (p *publisher) unsaid(why *messaging.Error, err error) *messaging.Error {
	switch s := p.link.State(); {
	case s.Connected && why != nil:
		return why
	case s.Connected:
		return messaging.Refused(messaging.ReasonBusy, err)
	case s.Err != nil:
		return s.Err
	}
	return &messaging.Error{Kind: resilience.KindConnect, Err: errNoAnswer}
}

// why returns the error of r, whose time is over: what its last request met where
// the broker may have it, else what it waits for, what its last request met, or
// that there was no answer.
func (p *publisher) why(r *record, now time.Time) error {
	if r.batch != nil && r.batch.on {
		return &messaging.Error{Kind: resilience.KindTimeout, Err: errTimeout}
	}
	if r.batch != nil && r.batch.maybe && r.why != nil {
		return r.why
	}
	if why, _ := p.missing(r, now); why != nil {
		return why
	}
	if r.why != nil {
		return r.why
	}
	return &messaging.Error{Kind: resilience.KindTimeout, Err: errTimeout}
}

// quit ends r with what why returns, unless that is nil or r has ended already. A
// message that is in no batch never goes out then, and no broker has it. One in a
// batch stays there until the batch ends, and a batch that nobody waits for does
// not go again.
func (p *publisher) quit(r *record, why func(now time.Time) error) {
	p.mu.Lock()
	defer p.unlock()
	if r.left {
		return
	}
	err := why(p.clk.Now())
	if err == nil {
		return
	}
	if r.batch == nil && !r.seen && messaging.Reached(err) {
		err = messaging.Unsent(err)
	}
	p.leave(r, err)
	switch b := r.batch; {
	case b == nil:
		p.unqueue(r)
		p.free(r)
	case !b.on && !b.waited():
		p.loosen(b)
	}
}

// unqueue takes r out of the queue that it waits in.
func (p *publisher) unqueue(r *record) {
	queue := &r.topic.waiting
	if r.part != nil {
		queue = &r.part.queue
	}
	if i := slices.Index(*queue, r); i >= 0 {
		*queue = slices.Delete(*queue, i, i+1)
	}
}

// leave tells the Publish of r that it failed, while the client may still need
// the message. A refusal says so where the broker may have the message all the same,
// from this request or from an earlier one.
func (p *publisher) leave(r *record, err error) {
	if r.left {
		return
	}
	if said := (*messaging.Error)(nil); r.batch != nil && r.batch.maybe && errors.As(err, &said) && said.Kind == resilience.KindRefused {
		kept := *said
		kept.Kept = true
		err = &kept
	}
	r.left, r.err = true, err
	close(r.done)
}

// fail ends r with why and releases its message.
func (p *publisher) fail(r *record, why *messaging.Error) {
	p.leave(r, why)
	p.free(r)
}

// confirm ends r, which the broker has at that place.
func (p *publisher) confirm(r *record, at messaging.Receipt) {
	if !r.left {
		r.left, r.receipt = true, at
		close(r.done)
	}
	p.free(r)
}

// free releases the message of r, which has ended.
func (p *publisher) free(r *record) {
	delete(p.all, r)
	r.topic.under--
	p.freed = append(p.freed, r.release)
}

// wrote is told by the library that a part of a produce request went out to node.
func (p *publisher) wrote(node int32) {
	defer goroutine.Catch(p.told)
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.senders[node]; s != nil {
		s.wrote, s.stuck, s.why = true, time.Time{}, nil
	}
}

// Close implements messaging.Publisher.
func (p *publisher) Close(ctx context.Context) {
	p.mu.Lock()
	p.closing = true
	p.settle()
	p.mu.Unlock()
	select {
	case <-p.idle:
	case <-ctx.Done():
	}
	p.stop.Do(p.end)
}

// end fails what is still under way and returns once nothing of the client is
// left.
func (p *publisher) end() {
	p.mu.Lock()
	p.ended = true
	p.mu.Unlock()
	p.cancel()
	p.tasks.Wait()
	p.mu.Lock()
	for r := range p.all {
		why := closedError()
		if r.batch != nil {
			// The broker may have it.
			why.Kind = resilience.KindReset
		}
		p.fail(r, why)
	}
	p.unlock()
	p.c.close()
	<-p.idle
}

// source makes a source safe for concurrent use.
type source struct {
	mu   sync.Mutex
	from rand.Source
}

// newSource returns from as such a source, or a random one where from is nil.
func newSource(from rand.Source) *source {
	if from == nil {
		from = rand.NewPCG(rand.Uint64(), rand.Uint64()) //nolint:gosec // G404: a pause and the choice of a partition need a uniform draw, not an unpredictable one.
	}
	return &source{from: from}
}

// Uint64 implements rand.Source.
func (s *source) Uint64() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.from.Uint64()
}
