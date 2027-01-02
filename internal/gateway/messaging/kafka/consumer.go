// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

const (
	// electionTime is how long a partition or the group may be without a broker
	// before the consumer says so (target): an election takes less.
	electionTime = 15 * time.Second
	// pulse is how often the consumer looks at what passes with time alone.
	pulse = time.Second

	// workTime, savingTime and farewellTime are the parts of ingress.LeaveTime: for
	// the Work that had to end, for the last commit, and for the goodbye.
	workTime     = 500 * time.Millisecond
	savingTime   = 700 * time.Millisecond
	farewellTime = 500 * time.Millisecond
)

// errNoSource is the error for a source that lacks what it cannot be without.
var errNoSource = errors.New("a consumer of Kafka needs topics, a group and room for records")

// consumer is the client of an event source of Kafka. Its mutex guards what it knows
// of the cluster, the group and the records, and is never held while anything waits
// or while a batch is read.
type consumer struct {
	set  ingress.Subscription
	log  *slog.Logger
	net  *client
	clk  clock.Clock
	rand *source
	// link is what OnState hears, and telling has one goroutine at a time tell it
	// what judge has found last.
	link    *messaging.Link
	telling sync.Mutex
	press   press

	// hand runs Work with the record of a lane on a goroutine of its own, which works
	// counts, and quit ends the context of all. tasks counts the goroutine that runs
	// the others, and cancel ends it.
	hand   func(l *lane, it *item)
	works  sync.WaitGroup
	quit   context.CancelFunc
	tasks  sync.WaitGroup
	cancel context.CancelFunc
	stop   sync.Once
	// asks wakes the goroutine that asks for the topics, sits the one that keeps the
	// Node in its group, and files the one that commits. ends wakes Close.
	asks, sits, files, ends chan struct{}
	// faults has what a goroutine panicked with last.
	faults chan error

	mu   sync.Mutex
	room *room
	scene
	// lanes are the partitions that the Node has, and busy those whose record is at
	// Work, maybe since before the Node got the partition again.
	lanes, busy map[spot]*lane
	// serves counts the batches, and brief says that the group takes no notes.
	serves uint64
	brief  bool
	// closing hands out no more records.
	closing bool

	// away is why no broker answers, and fell what a goroutine panicked with.
	// changed has unlock judge the state, which is state then.
	away, fell *messaging.Error
	changed    bool
	state      messaging.State
}

// scene is what a consumer knows of its cluster and its group.
type scene struct {
	// names are the topics of the source, in their order, and feeds the topics.
	names []string
	feeds map[string]*feed
	// node is the broker that the session asks, back is when one answered after none
	// did, and known has the brokers that the library can reach.
	node  int32
	back  time.Time
	known map[int32]bool
	// looked is when a broker told of the topics last, looks when one has to do so
	// again, and rest until when nobody asks one, whatever happens. vain is how many
	// answers in a row did not help.
	looked, looks, rest time.Time
	vain                int

	group membership
	// plan is how many partitions each topic had when the Node shared them out in
	// the group; nil where another member did.
	plan map[string]int32
	// filing is why the group does not take or tell positions, saved when it took
	// some last, and renewal when it hears them all again.
	filing         trouble
	saved, renewal time.Time

	// fetchers are the brokers that lead a partition of the Node, and spawn runs one
	// of them.
	fetchers map[int32]*fetcher
	spawn    func(f *fetcher)
}

func newScene(topics []string, now time.Time) scene {
	s := scene{
		names: slices.Compact(slices.Sorted(slices.Values(topics))), feeds: map[string]*feed{},
		node: noNode, group: outsider(), renewal: now.Add(renewEvery), fetchers: map[int32]*fetcher{},
	}
	for _, name := range s.names {
		s.feeds[name] = &feed{name: name}
	}
	return s
}

func (c *consumer) newRoom() *room {
	return newRoom(c.set.MaxFetchBytes, func(l *lane) bool { return c.reads(l, c.clk.Now()) }, c.stir)
}

func newFetcher(node int32) *fetcher {
	return &fetcher{node: node, stir: make(chan struct{}, 1), buf: bufio.NewReaderSize(nil, scanBytes)}
}

// OpenConsumer returns a client that reads the topics of set as a member of the group
// set.Group; it is an ingress.Open. It fails for settings that no broker could take.
func OpenConsumer(set ingress.Subscription) (ingress.Consumer, error) {
	if len(set.Topics) == 0 || set.Group == "" || set.MaxFetchBytes <= 0 {
		return nil, errNoSource
	}
	c := newConsumer(set)
	net, err := newClient(&c.set.Connection, watch{lost: c.lost, answers: c.answers}, consuming()...)
	if err != nil {
		return nil, err
	}
	c.net = net
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.tasks.Go(func() {
		defer goroutine.Catch(c.link.Fail)
		c.run(ctx)
	})
	return c, nil
}

// newConsumer returns a consumer without a client, which nothing runs yet.
func newConsumer(set ingress.Subscription) *consumer {
	from := newSource(set.Rand)
	set.Rand = from
	c := &consumer{
		set: set, log: set.Logger, clk: set.Clock, rand: from,
		asks: make(chan struct{}, 1), sits: make(chan struct{}, 1), files: make(chan struct{}, 1), ends: make(chan struct{}, 1),
		faults: make(chan error, 1),
		scene:  newScene(set.Topics, set.Clock.Now()),
		lanes:  map[spot]*lane{}, busy: map[spot]*lane{},
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	c.room = c.newRoom()
	c.press.set = &c.set.Connection
	c.link = messaging.NewLink(&c.set.Connection)
	work, quit := context.WithCancel(context.Background())
	c.quit = quit
	c.hand = func(l *lane, it *item) {
		ctx, end := context.WithCancel(work)
		l.end = end
		c.works.Go(func() {
			defer end()
			c.attempt(ctx, l, it)
		})
	}
	return c
}

// consuming are the settings of the library for a client that consumes.
func consuming() []kgo.Opt {
	newest := kversion.Stable()
	// The next version of these has the IDs of the topics in place of their names. A
	// group keeps its positions by the name, and the notes tell which topic they are
	// about.
	newest.SetMaxKeyVersion(int16(kmsg.OffsetCommit), 9)
	newest.SetMaxKeyVersion(int16(kmsg.OffsetFetch), 9)
	oldest := kversion.V0_11_0()
	// Before this version a broker tells it to other brokers alone.
	oldest.SetMaxKeyVersion(int16(kmsg.OffsetForLeaderEpoch), 2)
	return []kgo.Opt{kgo.MaxVersions(newest), kgo.MinVersions(oldest)}
}

// toil runs what next returns, one after the other until ctx ends. Where there is
// nothing to do it waits until the time that next returns, or for stir.
func (c *consumer) toil(ctx context.Context, stir <-chan struct{}, next func() (func(context.Context), time.Time)) {
	t := c.clk.NewTimer(time.Hour)
	defer t.Stop()
	for ctx.Err() == nil {
		do, at := next()
		if do != nil {
			do(ctx)
			continue
		}
		t.ResetAt(at)
		select {
		case <-ctx.Done():
		case <-stir:
		case <-t.C():
		}
	}
}

// run keeps the consumer at work until ctx ends. A panic on one of its goroutines may
// have left any of it half done, so that the consumer begins anew then, at the pace
// of a broker that is away. After one of run itself nobody would begin anew, so that
// goes to messaging.Link.Fail.
func (c *consumer) run(ctx context.Context) {
	for tries := 1; ; tries++ {
		begun := c.clk.Now()
		why := c.live(ctx)
		if ctx.Err() != nil {
			return
		}
		pause := messaging.Reconnect().Pause(tries, c.rand.Uint64())
		if c.clk.Since(begun) > 2*pause {
			tries = 0
		}
		c.reset(why)
		if c.clk.Sleep(ctx, pause) != nil {
			return
		}
	}
}

// live runs the goroutines of the consumer until ctx ends, or one of them panics,
// and returns why once all have ended.
func (c *consumer) live(ctx context.Context) error {
	var tasks sync.WaitGroup
	defer tasks.Wait()
	ctx, abort := context.WithCancelCause(ctx)
	defer abort(nil)
	start := func(f func(ctx context.Context)) {
		tasks.Go(func() {
			defer goroutine.Catch(c.caught)
			f(ctx)
		})
	}
	c.with(func() {
		c.spawn = func(f *fetcher) { start(func(ctx context.Context) { c.fetch(ctx, f) }) }
	})
	reach := messaging.NewLink(&messaging.Connection{Clock: c.clk, Rand: c.rand, OnState: c.reachable})
	start(func(ctx context.Context) { reach.Keep(ctx, c.survey) })
	start(c.attend)
	start(c.keepBooks)
	start(c.count)
	start(c.beat)
	select {
	case <-ctx.Done():
	case why := <-c.faults:
		abort(why)
	}
	tasks.Wait()
	return context.Cause(ctx)
}

// reset forgets all that the consumer knows, after a panic that may have left any of
// it half done. Work may still have records, of which nothing is committed.
func (c *consumer) reset(why error) {
	defer goroutine.Catch(c.caught)
	c.mu.Lock()
	defer c.unlock()
	lanes, id := c.lanes, c.group.id
	c.lanes, c.room, c.scene = map[spot]*lane{}, c.newRoom(), newScene(c.set.Topics, c.clk.Now())
	c.group.id = id // It is the same member still.
	c.fell = &messaging.Error{Kind: resilience.KindReset, Err: why}
	c.changed = true
	for _, l := range lanes {
		l.queue, l.queued, l.held, l.want, l.gone = nil, 0, 0, nil, true
		c.halt(l)
	}
	for _, l := range c.busy {
		l.held, l.want = 0, nil
		c.room.add(l)
		c.room.hold(l, l.work.cost)
	}
	c.room.settle()
}

// beat does what passes with time.
func (c *consumer) beat(ctx context.Context) {
	for c.clk.Sleep(ctx, pulse) == nil {
		c.with(func() {
			c.room.advance(c.clk.Now())
			c.changed = true
		})
	}
}

// reachable is told whether a broker answers.
func (c *consumer) reachable(s messaging.State) {
	c.mu.Lock()
	defer c.unlock()
	c.away, c.changed = s.Err, true
	if s.Connected {
		c.back = c.clk.Now()
	} else {
		c.node = noNode
	}
}

// lost is told that a connection to node has ended.
func (c *consumer) lost(node int32) {
	defer goroutine.Catch(c.caught)
	c.mu.Lock()
	defer c.unlock()
	now := c.clk.Now()
	if f := c.fetchers[node]; f != nil {
		// It may be either of the two that there are.
		f.heard, f.spoke = time.Time{}, time.Time{}
	}
	if g := &c.group; g.node == node {
		g.warm, g.beat = time.Time{}, now
		poke(c.sits)
	}
	c.lookSoon(now)
}

// answers reads the answer to a fetch.
func (c *consumer) answers(node int32, version int16, from *io.LimitedReader) (err error) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		err = c.set.Panicked(f)
		c.fail(err)
	})
	var take func(version int16, from *io.LimitedReader) error
	c.with(func() {
		if f := c.fetchers[node]; f != nil {
			take = f.take
		}
	})
	if take == nil {
		return errFrame
	}
	return take(version, from)
}

// with runs f while it holds the mutex.
func (c *consumer) with(f func()) {
	c.mu.Lock()
	defer c.unlock()
	f()
}

// unlock judges the state where something has changed, and tells it once the mutex
// is free.
func (c *consumer) unlock() {
	if c.judged() {
		c.tell()
	}
}

// judged lets the mutex go whatever happens, and returns whether there is a state to
// tell. The goroutine may be one on which nobody else would notice a panic, or one
// that panics already.
func (c *consumer) judged() (tell bool) {
	defer c.mu.Unlock()
	if !c.changed {
		return false
	}
	c.changed = false
	defer goroutine.Catch(func(f goroutine.Fault) {
		tell = false
		c.caught(f)
	})
	c.judge(c.clk.Now())
	return true
}

// fail has the consumer begin anew because of why.
func (c *consumer) fail(why error) {
	select {
	case c.faults <- why:
	default: // It does so already.
	}
}

// caught, with goroutine.Catch, makes a panic on a goroutine one after which the
// consumer begins anew.
func (c *consumer) caught(f goroutine.Fault) { c.fail(c.set.Panicked(f)) }

// tell has OnState hear the state that holds now.
func (c *consumer) tell() {
	c.telling.Lock()
	defer c.telling.Unlock()
	var s messaging.State
	func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		s = c.state
	}()
	switch {
	case s.Connected:
		c.link.Up()
	case s.Err != nil:
		c.link.Down(s.Err)
	}
}

// judge says whether the source takes messages. It does once the Node is in its
// group, knows the position of each of its partitions, and has an answer from each
// leader that it may read there. It does not any more once something is in the way that
// only somebody who runs the brokers can end, or that lasts longer than an election, for
// which the time without any broker does not count: nobody could ask anything again.
// Until then, and while the group shares out its partitions, the state stays as it was.
func (c *consumer) judge(now time.Time) {
	if c.closing {
		return
	}
	var (
		worst   *messaging.Error
		place   string
		pending bool
	)
	// Of more than one reason the state has one that needs somebody, and keeps the one
	// that it has as long as that is in the way. at is the topic or the partition that
	// why is about, or empty for the group.
	meet := func(at string, why *messaging.Error, since time.Time) {
		if why == nil {
			return
		}
		pending = true
		if !c.lasts(why, since, now) {
			return
		}
		if worst == nil || firm(why) && !firm(worst) || firm(why) == firm(worst) && alike(why, c.state.Err) && !alike(worst, c.state.Err) {
			worst, place = why, at
		}
	}
	if c.group.in {
		c.fell = nil
	}
	meet("", c.group.trouble.why, c.group.trouble.since)
	meet("", c.filing.why, c.filing.since)
	for _, name := range c.names {
		f := c.feeds[name]
		meet(name, f.trouble.why, f.trouble.since)
		// Until a broker knows the topic, or so many do not, nobody can tell.
		pending = pending || len(f.places) == 0 || f.unknown > 0
	}
	var some []*lane
	for _, l := range c.lanes {
		if l.leaving {
			continue
		}
		pending = pending || l.step < reading || !l.flows
		switch blocked := c.blocked(l); {
		case len(blocked) == 0:
			l.out = time.Time{}
		case l.out.IsZero():
			l.out = now
		}
		if !l.out.IsZero() || l.filing.why != nil {
			some = append(some, l)
		}
	}
	slices.SortFunc(some, before)
	for _, l := range some {
		at := l.topic + "/" + strconv.Itoa(int(l.part))
		meet(at, l.filing.why, l.filing.since)
		for _, why := range c.blocked(l) {
			meet(at, why, l.out)
		}
	}
	switch {
	case c.away != nil:
		worst, place = c.away, ""
	case c.fell != nil:
		worst, place = c.fell, ""
	}
	switch g := &c.group; {
	case g.in || worst != nil || c.node == noNode:
		g.waits = time.Time{}
	case g.waits.IsZero():
		g.waits = now
	case now.Sub(g.waits) >= shareTime:
		worst, place = messaging.Refused(messaging.ReasonBusy, errNotShared), ""
	}
	switch {
	case worst != nil && place != "":
		c.state = messaging.State{Err: &messaging.Error{Kind: worst.Kind, Reason: worst.Reason, Err: fmt.Errorf("%s: %w", place, worst.Err)}}
	case worst != nil:
		c.state = messaging.State{Err: worst}
	case !pending && c.group.in && c.node != noNode:
		c.state = messaging.State{Connected: true}
	}
}

// lasts reports whether the state has why, which has been in the way since then: at once
// where only somebody who runs the brokers can end it, and else once an election would be
// over, for which the time without any broker does not count. A partition that the topic
// does not have gets that time too, since the group may be about to take it back.
func (c *consumer) lasts(why *messaging.Error, since, now time.Time) bool {
	return firm(why) && !errors.Is(why.Err, errNoPartition) || now.Sub(later(since, c.back)) >= electionTime
}

// blocked returns what keeps the consumer from the records of l. What its leader has
// answered comes last: where it does not answer now, it may be another one.
func (c *consumer) blocked(l *lane) []*messaging.Error {
	var all []*messaging.Error
	at := l.place()
	switch f := c.fetchers[at.leader]; {
	case l.absent():
		all = append(all, messaging.Refused(messaging.ReasonConsumer, errNoPartition))
	case at.trouble.why != nil:
		all = append(all, at.trouble.why)
	case f != nil && f.trouble.why != nil:
		all = append(all, f.trouble.why)
	}
	if l.trouble.why != nil {
		all = append(all, l.trouble.why)
	}
	return all
}

// reads reports whether nothing keeps l from its next fetch.
func (c *consumer) reads(l *lane, now time.Time) bool {
	at := l.place()
	f := c.fetchers[at.leader]
	return l.step == reading && !l.halted && f != nil && at.by(f.node) &&
		!later(later(f.rest, f.trouble.next), l.trouble.next).After(now)
}

// start gives Work the next record of l, if Work has none of that partition.
func (c *consumer) start(l *lane) {
	if c.closing || l.halted || l.work != nil || len(l.queue) == 0 || c.busy[l.spot] != nil {
		return
	}
	it := l.queue[0]
	l.queue[0] = nil
	l.queue = l.queue[1:]
	l.queued -= it.cost
	l.work, l.begun, l.paused = it, c.clk.Now(), false
	c.busy[l.spot] = l
	c.hand(l, it)
}

// attempt has Work do what the record of l asks for, until it is done with it or has
// to give it back.
func (c *consumer) attempt(ctx context.Context, l *lane, it *item) {
	defer goroutine.Catch(c.caught)
	done := false
	defer func() { c.finished(l, it, done) }()
	d := &ingress.Delivery{Message: it.message(l.topic, l.part), Stop: l.stop, Pause: func(paused bool) { c.pause(l, it, paused) }}
	done = c.try(ctx, d)
	for tries := 1; !done && ctx.Err() == nil && !isClosed(l.stop); tries++ {
		// Work has given it back although nobody wants it.
		t := c.clk.NewTimer(messaging.Reconnect().Pause(tries, c.rand.Uint64()))
		select {
		case <-ctx.Done():
		case <-l.stop:
		case <-t.C():
			done = c.try(ctx, d)
		}
		t.Stop()
	}
}

// try calls Work, whose panic is one that gives the record back.
func (c *consumer) try(ctx context.Context, d *ingress.Delivery) (done bool) {
	_ = c.set.Try(func() error {
		done = c.set.Work(ctx, d)
		return nil
	})
	return done
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// finished takes back the record of l that Work had.
func (c *consumer) finished(l *lane, it *item, done bool) {
	c.mu.Lock()
	defer c.unlock()
	delete(c.busy, l.spot)
	if l.late != nil {
		l.late.Stop()
	}
	l.returned(it, done)
	c.release(l, it.cost)
	if l.unsaved() {
		poke(c.files)
	}
	if l.leaving {
		poke(c.sits)
	}
	poke(c.ends)
	// The Node may have got the partition again meanwhile.
	if next := c.lanes[l.spot]; next != nil {
		c.start(next)
		if len(next.queue) == 0 || next.queued < next.low {
			c.stir(next)
		}
	}
}

// pause says that Work stops at its record of l, or goes on with it.
func (c *consumer) pause(l *lane, it *item, paused bool) {
	defer goroutine.Catch(c.caught)
	c.mu.Lock()
	defer c.unlock()
	if l.work != it || l.paused == paused {
		return
	}
	l.paused, l.begun = paused, c.clk.Now()
	if paused {
		c.room.shed(l, l.queued)
		c.room.advance(l.begun)
	} else {
		c.stir(l)
	}
}

// Close implements ingress.Consumer.
func (c *consumer) Close(ctx context.Context) { c.stop.Do(func() { c.end(ctx) }) }

func (c *consumer) end(ctx context.Context) {
	func() {
		defer goroutine.Catch(c.caught)
		c.mu.Lock()
		defer c.unlock()
		c.closing = true
		for _, l := range c.lanes {
			c.recall(l)
		}
	}()
	idle := func() bool { return len(c.busy) == 0 }
	c.await(ctx, idle)
	// From now on nobody waits long for anything.
	c.quit()
	c.with(func() { c.group.trouble.next, c.filing.next = time.Time{}, time.Time{} })
	poke(c.sits)
	// Each thing that is left has a time of its own, also once ctx has ended.
	rest := context.WithoutCancel(ctx)
	brief := func(ctx context.Context, d time.Duration, ok func() bool) {
		ctx, done := c.net.within(ctx, d)
		defer done()
		c.await(ctx, ok)
	}
	brief(rest, workTime, idle)
	poke(c.files)
	brief(rest, savingTime, func() bool {
		for _, l := range c.lanes {
			if l.unsaved() && (l.filing.why == nil || !firm(l.filing.why)) {
				return false
			}
		}
		return true
	})
	c.cancel()
	c.tasks.Wait()
	c.farewell(rest)
	c.link.Close()
	c.net.close()
	c.press.close()
	back := false
	c.with(func() {
		back = idle()
		clear(c.lanes)
	})
	if back {
		// The goroutines of Work have nothing left to do but to end. One whose Work
		// does not heed the end of its context is not waited for.
		c.works.Wait()
	}
}

// await returns once ok holds, which the mutex guards, or ctx has ended.
func (c *consumer) await(ctx context.Context, ok func() bool) {
	for {
		over := false
		c.with(func() { over = ok() })
		if over {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-c.ends:
		}
	}
}

// poke wakes what waits for c.
func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}
