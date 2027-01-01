// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// spot names a partition: its topic by the name, or in the answer to a fetch by
// the bytes of its ID.
type spot struct {
	topic string
	part  int32
}

// step is how far a lane is on its way to its records.
type step uint8

const (
	// unplaced: the group has not told its position yet.
	unplaced step = iota
	// seeking: the group has none, or the log does not have it, and the leader has
	// to say where the records are.
	seeking
	// settling: the group has to have the position before Work gets a record.
	settling
	// reading: the consumer fetches from the position next.
	reading
)

// lane is a partition that the group has given to the Node, until the consumer has
// handed it back or lost it. It has one record after the other for Work. The mutex
// of the consumer guards it.
type lane struct {
	spot
	feed *feed
	step step
	// quest is what the leader has to say while the lane seeks.
	quest quest

	// stop is closed once Work shall give the record back, for which halted stands.
	// leaving says that the partition goes to another Node, which takes until what
	// is done is committed. gone says that the Node does not have it any more, and
	// that nothing of it is committed.
	stop                  chan struct{}
	halted, leaving, gone bool
	// due is when the consumer waits no longer for what leaving takes.
	due time.Time

	// next is the offset to fetch from, and seen the epoch of the leader that took
	// the record before it, -1 where nobody knows that. checked is the epoch of the
	// last leader that has confirmed next. stamp is the time of the last record
	// that came, in milliseconds. era changes whenever next moves other than by an
	// answer to a fetch, which then is too late.
	next          int64
	seen, checked int32
	stamp         int64
	era           int
	// done is the offset behind all that Work is done with, and kept the one that
	// the group has. Each is -1 where there is none. filing is why the group does
	// not take it.
	done, kept int64
	filing     trouble
	// tail is the offset behind the last record of the log, -1 where no leader has said
	// it, and told when one did so last, or when the Node got the partition.
	tail int64
	told time.Time

	// queue are the records that came, and queued their bytes. round changes when
	// the partition begins at another place, after which the record at Work says
	// nothing about the position.
	queue  []*item
	queued int64
	round  int
	// low is how much there is in the queue when the lane needs more.
	low int64
	// work is the record at Work, since begun. paused says that Work has stopped
	// at it. end ends the context of Work, which late does after a while.
	work   *item
	begun  time.Time
	paused bool
	end    context.CancelFunc
	late   clock.Timer

	// held is what its records take, and want the room that it waits for or that is
	// kept for it; nil for none.
	held int64
	want *want
	// sated says that the next record does not fit beside those that the lane has,
	// so that it fetches nothing until it has none any more.
	sated bool
	// swell is how many bytes one byte of the last compressed batch became, and
	// weight how much room its records took for each byte that came; zero while
	// none came.
	swell, weight float64
	// huge is the offset of a batch that never fits; -1 for none.
	huge int64

	// served orders the lanes of a broker: the one that got records last has the
	// largest number.
	served uint64
	// asked says that a fetch has asked for its records, and flows that a leader has
	// answered one without an error, so that the Node may read them.
	asked, flows bool
	// trouble is why the partition does not go on: an answer of its leader, or a
	// batch that the consumer cannot read, for stuck. cuts counts the answers in a
	// row that had only a part of a batch.
	trouble trouble
	stuck   bool
	cuts    int
	// out is since when something has kept the consumer from its records, whatever
	// that was; zero while nothing does.
	out time.Time
}

// item is a record in the queue of a lane or at Work.
type item struct {
	raw
	// from is the offset from which the record is read again, and next the one
	// behind it and behind what follows it that is for nobody.
	from, next int64
	// cost is what it takes of the room.
	cost  int64
	round int
}

func newLane(fd *feed, part int32) *lane {
	return &lane{
		spot: spot{topic: fd.name, part: part}, feed: fd, stop: make(chan struct{}),
		next: -1, seen: -1, checked: -1, stamp: -1, done: -1, kept: -1, tail: -1, huge: -1,
	}
}

// place returns where the partition is, as far as the consumer knows.
func (l *lane) place() place {
	if at := l.feed.at(l.part); at != nil {
		return *at
	}
	return place{leader: noNode, epoch: -1}
}

// absent reports whether the topic does not have the partition, as far as the brokers
// have told of the topic.
func (l *lane) absent() bool { return len(l.feed.places) > 0 && l.feed.at(l.part) == nil }

// idle reports whether Work has no record of l and will get none soon.
func (l *lane) idle() bool { return l.work == nil && len(l.queue) == 0 }

// stands reports whether Work has stopped at its record, or has it for longer than
// that.
func (l *lane) stands(now time.Time, longer time.Duration) bool {
	return l.work != nil && (l.paused || now.Sub(l.begun) > longer)
}

// unsure reports whether another leader has taken over since the last record, so
// that the records before next may not be in its log.
func (l *lane) unsure() bool {
	return l.step == reading && l.seen >= 0 && l.place().epoch > max(l.seen, l.checked)
}

// unsaved reports whether the group has to hear of a position.
func (l *lane) unsaved() bool { return !l.gone && l.done >= 0 && l.done != l.kept }

// cut drops the records of the queue from the one with that number on.
func (l *lane) cut(i int) {
	l.next = l.queue[i].from
	l.era++
	clear(l.queue[i:])
	l.queue = l.queue[:i]
}

// pass moves the position on to next, past offsets that have no record for Work.
func (l *lane) pass(next int64) {
	l.next = next
	switch {
	case len(l.queue) > 0:
		l.queue[len(l.queue)-1].next = next
	case l.work == nil:
		l.done = next
	case l.work.round == l.round:
		l.work.next = next
	}
}

// begin makes next the position of a lane that has none. Work may still have a
// record from before.
func (l *lane) begin(next int64, seen int32) {
	l.next, l.seen, l.checked = next, seen, -1
	l.fresh()
	if l.idle() {
		l.done = next
	}
}

// skip moves the position on to next, before which the log has no record any more.
// What is in the queue is from before that.
func (l *lane) skip(next int64) {
	l.pass(next)
	l.fresh()
}

// rewind moves the position back to end, where the log ends now. The log never had
// some of what came from it, as far as its leader knows, and may have other records
// there. The queue is empty.
func (l *lane) rewind(end int64) {
	if l.next > end {
		l.next = end
		l.done = min(l.done, end)
		l.round++
		if l.idle() {
			l.done = end
		}
	}
	l.fresh()
}

// restart forgets the position in a topic that has been deleted and created anew.
// The queue is empty.
func (l *lane) restart() {
	l.round++
	l.next, l.done, l.kept, l.tail, l.seen, l.checked, l.stamp = -1, -1, -1, -1, -1, -1, -1
	l.step, l.quest = seeking, newQuest(seekFirst, -1)
	l.fresh()
}

// fresh forgets what the consumer knows of the batch at the position before.
func (l *lane) fresh() {
	l.era++
	l.huge, l.cuts, l.sated = -1, 0, false
	l.calm()
}

// returned takes it, which Work has given back, done or not.
func (l *lane) returned(it *item, done bool) {
	l.work, l.paused = nil, false
	if done && it.round == l.round {
		l.done = it.next
	}
	if l.idle() && (done || it.round != l.round) && l.step >= settling {
		l.done = l.next
	}
}

// calm says that the partition goes on.
func (l *lane) calm() { l.trouble, l.stuck = trouble{}, false }

// seek is a way to find a position that the group does not have.
type seek uint8

const (
	// seekFirst is the first record that the log has.
	seekFirst seek = iota
	// seekEnd is behind the last one.
	seekEnd
	// seekSince is the first record since a time, or behind the last one.
	seekSince
	// seekNear is the one that is nearest to a position that the log does not have.
	seekNear
)

// The offsets that a leader tells for these times.
const (
	timeOfEnd   = -1
	timeOfFirst = -2
)

// quest is what a lane asks its leader: for the offset of each of these times, in
// this order, and what it heard until now.
type quest struct {
	seek  seek
	times []int64
	told  []int64
	// epoch is the one of the last answer.
	epoch int32
}

func newQuest(s seek, since int64) quest {
	q := quest{seek: s, epoch: -1}
	switch s {
	case seekFirst:
		q.times = []int64{timeOfFirst}
	case seekEnd:
		q.times = []int64{timeOfEnd}
	case seekSince:
		// The end first: a record that comes between the two answers counts.
		q.times = []int64{timeOfEnd, since}
	case seekNear:
		q.times = []int64{timeOfFirst, timeOfEnd}
		if since >= 0 {
			q.times = append(q.times, since)
		}
	}
	return q
}

// trouble is what keeps a part of the consumer from its work, and how it goes on.
type trouble struct {
	// why is the reason for the state, and since is when something began to be in the
	// way. others is since when none but other reasons have come; zero while the last
	// one was this.
	why           *messaging.Error
	since, others time.Time
	// tries counts what failed in a row at that pace, and next is when to try again.
	tries int
	pace  messaging.Pace
	next  time.Time
}

// meet counts one more failure at now and sets the next try, for one uniform draw.
//
// What is wrong with a broker shows in more than one way: a connection ends, the next
// one does not come about, and another request has no answer. Until the state has a
// reason the last one counts. From then on a reason that may pass by itself takes the
// place of another one only when that has not come for as long as an election takes, so
// that the state does not change with each try.
func (t *trouble) meet(why *messaging.Error, now time.Time, draw uint64) {
	pace := paceOf(why)
	if t.why == nil || t.pace != pace {
		t.pace, t.tries = pace, 0
	}
	t.tries++
	t.next = now.Add(pace.Pause(t.tries, draw))
	switch {
	case t.why == nil:
		t.why, t.since = why, now
	case firm(why), alike(why, t.why), now.Sub(t.since) < electionTime:
		t.why, t.others = why, time.Time{}
	case t.others.IsZero():
		t.others = now
	case now.Sub(t.others) >= electionTime:
		t.why, t.others = why, time.Time{}
	}
}

// wait sets the next try of something that only takes its time. The more of them in a
// row, the later.
func (t *trouble) wait(now time.Time, draw uint64) {
	t.tries++
	t.next = now.Add(askAgain().Pause(t.tries, draw))
}

// hasten brings the next try forward, since the broker is there again. It may fail for
// the same reason as before, so that the tries still have a pause between them.
func (t *trouble) hasten(now time.Time, draw uint64) {
	if at := now.Add(askAgain().Pause(t.tries, draw)); at.Before(t.next) {
		t.next = at
	}
}

// alike reports whether the state has the same for a and b; nil is like none.
func alike(a, b *messaging.Error) bool {
	return a != nil && b != nil && a.Kind == b.Kind && a.Reason == b.Reason
}

// firm reports whether only somebody who runs the broker can end it, so that
// nobody has to wait whether it passes.
func firm(why *messaging.Error) bool {
	return why.Kind == resilience.KindRefused && why.Reason != messaging.ReasonBusy
}

// paceOf returns the pace at which the consumer tries again.
func paceOf(why *messaging.Error) messaging.Pace {
	switch {
	case firm(why):
		return messaging.SignInAgain()
	case why.Kind == resilience.KindRefused:
		return askAgain()
	}
	return messaging.Reconnect()
}
