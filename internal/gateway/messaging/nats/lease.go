// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"container/heap"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
)

// word is what a Node says of a message to the durable consumer that gave it.
type word string

const (
	// working renews the time that the Node has for the message.
	working word = "+WPI"
	// done confirms the message, and back gives it to another Node at once.
	done word = "+ACK"
	back word = "-NAK"
)

// lease is a message that the server has given to the Node, until the server has
// heard what became of it. It outlives the connection that brought it.
type lease struct {
	// seq is the sequence of the message in the stream, and reply the subject at
	// which the server hears of it.
	seq   uint64
	reply string
	// says is what the Node says of it: working for as long as Work has it.
	says word
	// until is when the server may give it to another Node.
	until time.Time
	// turn is when the Node speaks of it next, and place its place in the queue
	// of the turns.
	turn  time.Time
	place int
	// asked has the token and the time of each word that the server has not
	// answered yet, since says is what it is.
	asked map[string]time.Time
	// tries counts how often nobody heard the Node, and last is when it stops to
	// confirm the message.
	tries int
	last  time.Time

	// job is the message in Work, and alarm stops it at until. They are nil for
	// one that Work never got.
	job   *wire.Job[*lease]
	alarm clock.Timer
	// share is how many of MaxInFlight the message takes.
	share int
	// over says that the server has nothing to hear of it any more.
	over bool
}

// leases are all those of a source.
type leases struct {
	bySeq   map[uint64]*lease
	byToken map[string]*lease
	turns   turns
	// told counts those that Work does not have.
	told int
}

func newLeases() *leases { return &leases{bySeq: map[uint64]*lease{}, byToken: map[string]*lease{}} }

// add takes l, of which the Node says w from now on.
func (b *leases) add(l *lease, w word, turn time.Time) {
	l.asked, l.place = map[string]time.Time{}, len(b.turns)
	b.bySeq[l.seq] = l
	l.turn = turn
	heap.Push(&b.turns, l)
	l.says = w
	if w != working {
		b.told++
	}
}

// say makes w what the Node says of l, once it is its turn. An answer to what it
// said before counts no more.
func (b *leases) say(l *lease, w word, turn time.Time) {
	b.silence(l)
	if l.says == working && w != working {
		b.told++
	}
	l.says, l.tries = w, 0
	b.later(l, turn)
}

// silence forgets what the server has not answered of l.
func (b *leases) silence(l *lease) {
	for token := range l.asked {
		delete(b.byToken, token)
	}
	clear(l.asked)
}

// later gives l its next turn.
func (b *leases) later(l *lease, turn time.Time) {
	l.turn = turn
	heap.Fix(&b.turns, l.place)
}

// forget ends l: the server has nothing to hear of it any more.
func (b *leases) forget(l *lease) {
	b.silence(l)
	heap.Remove(&b.turns, l.place)
	delete(b.bySeq, l.seq)
	if l.says != working {
		b.told--
	}
	if l.alarm != nil {
		l.alarm.Stop()
	}
	l.over = true
}

// next returns the lease whose turn is the next one, and nil without any.
func (b *leases) next() *lease {
	if len(b.turns) == 0 {
		return nil
	}
	return b.turns[0]
}

// all returns the leases, which may change meanwhile.
func (b *leases) all() []*lease { return append([]*lease(nil), b.turns...) }

// turns is a heap of leases by their turn. Those with the same one have the order of the
// stream: the server gives out what goes back to it in the order in which that comes.
type turns []*lease

func (q turns) Len() int { return len(q) }
func (q turns) Less(i, j int) bool {
	if c := q[i].turn.Compare(q[j].turn); c != 0 {
		return c < 0
	}
	return q[i].seq < q[j].seq
}

func (q turns) Swap(i, j int) {
	q[i], q[j] = q[j], q[i]
	q[i].place, q[j].place = i, j
}

// Push implements heap.Interface.
func (q *turns) Push(l any) {
	if l, ok := l.(*lease); ok {
		l.place = len(*q)
		*q = append(*q, l)
	}
}

// Pop implements heap.Interface.
func (q *turns) Pop() any {
	last := len(*q) - 1
	l := (*q)[last]
	(*q)[last] = nil
	*q = (*q)[:last]
	return l
}
