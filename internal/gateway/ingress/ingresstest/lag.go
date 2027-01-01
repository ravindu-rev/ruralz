// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ingresstest

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// Waiting waits until the consumer says that n messages wait at its broker.
func (r *reader) Waiting(t *testing.T, n int64) {
	t.Helper()
	r.pass(t, fmt.Sprintf("sure that %d messages wait", n), func() bool {
		got, known := r.Lag()
		return known && got == n
	})
}

// Unsure waits until the consumer does not know how many messages wait, and fails the
// test if it then says a number.
func (r *reader) Unsure(t *testing.T, when string) {
	t.Helper()
	r.pass(t, "without a number of the messages that wait "+when, func() bool {
		_, known := r.Lag()
		return !known
	})
	time.Sleep(quiet)
	if n, known := r.Lag(); known {
		t.Errorf("the consumer says that %d messages wait %s", n, when)
	}
}

// through has Work do every message that the group has not confirmed.
func (r *reader) through(t *testing.T) {
	t.Helper()
	r.pass(t, "through with all messages", func() bool {
		r.work()
		return r.b.Unconfirmed() == 0
	})
}

func countsWaiting(t *testing.T, b *Bench) {
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	if b.keeps() {
		r.Waiting(t, 0)
	}
	b.publish("1", "2", "3")
	b.Publish(1, &ingress.Message{Topic: b.Topic, Value: []byte("4")})
	for left := int64(4); left > 0; left-- {
		if b.keeps() {
			// What Work has is not done yet.
			r.Waiting(t, left)
		}
		i := r.next(t)
		if n, known := r.Lag(); known && !b.keeps() {
			t.Errorf("the consumer says that %d messages wait, which its broker never does", n)
		}
		i.end(true)
	}
	if b.keeps() {
		r.Waiting(t, 0)
	}
	r.finished(t)
}

func countsTogether(t *testing.T, b *Bench) {
	if !b.keeps() {
		t.Skip("the broker does not say how many messages wait")
	}
	b.atATime(1)
	r1, r2 := open(t, b), open(t, b)
	r1.connected(t)
	r2.connected(t)
	b.publish("1", "2")
	b.Publish(1, &ingress.Message{Topic: b.Topic, Value: []byte("3")})
	both := one(t, r1, r2)
	r1.pass(t, "sure of what waits for the two consumers together", func() bool {
		n1, known1 := r1.Lag()
		n2, known2 := r2.Lag()
		if b.partitioned() {
			// Each has the partition that the other one has not.
			return known1 && known2 && n1 > 0 && n2 > 0 && n1+n2 == 3
		}
		return known1 && known2 && n1 == 3 && n2 == 3
	})
	closed := r1.closing(t.Context())
	r1.Unsure(t, "once it closes")
	both[0].end(true)
	r2.pass(t, "alone", func() bool { return isClosed(closed) })
	r2.Waiting(t, 2)
	both[1].end(true)
	r2.Waiting(t, 1)
	r2.next(t).end(true)
	r2.Waiting(t, 0)
	r2.finished(t)
	r1.Unsure(t, "after Close")
}

func countsAnew(t *testing.T, b *Bench) {
	if !b.keeps() {
		t.Skip("the broker does not say how many messages wait")
	}
	b.atATime(1)
	b.Stop()
	r := open(t, b)
	isAway := func(s messaging.State) bool { return s.Err != nil }
	r.state(t, "away", isAway)
	r.Unsure(t, "at a broker that it has never seen")
	b.Start()
	r.connected(t)
	r.Waiting(t, 0)
	b.publish("1", "2")
	r.Waiting(t, 2)
	b.Stop()
	r.state(t, "away", isAway)
	r.Unsure(t, "at a broker that is away")
	b.Start()
	r.connected(t)
	b.publish("3")
	r.Waiting(t, 3)
	r.through(t)
	r.Waiting(t, 0)
}

func countsNothingHidden(t *testing.T, b *Bench) {
	if b.Hide == nil {
		t.Skip("the broker knows every topic")
	}
	b.atATime(1)
	b.Hide(true)
	r := open(t, b)
	r.state(t, "refused", func(s messaging.State) bool { return s.Err != nil })
	r.Unsure(t, "in a topic that is not there")
	b.Hide(false)
	r.connected(t)
	b.publish("1")
	r.Waiting(t, 1)
	r.through(t)
}

func tellsPartitions(t *testing.T, b *Bench) {
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	if !b.partitioned() {
		if got := r.Partitions(); len(got) != 0 {
			t.Errorf("the consumer has the partitions %+v, of which its broker knows nothing", got)
		}
		return
	}
	var want []ingress.Partition
	r.pass(t, "sure of its partitions", func() bool {
		want = r.Partitions()
		return len(want) == 2 && !slices.ContainsFunc(want, func(p ingress.Partition) bool { return p.Next < 0 || p.End < 0 })
	})
	for n, p := range want {
		if p != (ingress.Partition{Topic: b.Topic, Number: int32(n), Next: p.Next, End: p.Next, Offset: -1}) {
			t.Errorf("partition %d is %+v, want an empty one in which nothing is in the way", n, p)
		}
	}
	are := func(t *testing.T, what string) {
		t.Helper()
		r.pass(t, what, func() bool { return slices.Equal(r.Partitions(), want) })
	}
	b.publish("1", "2", "3")
	b.Publish(1, &ingress.Message{Topic: b.Topic, Value: []byte("4")})
	want[0].End += 3
	want[1].End++
	are(t, "in front of all messages")
	for _, i := range r.some(t, 2) {
		i.end(true)
	}
	want[0].Next++
	want[1].Next++
	are(t, "past the first message of each partition")
	// A partition that moves is one of the other consumer.
	other := open(t, b)
	other.connected(t)
	r.pass(t, "left with one partition", func() bool {
		mine, its := r.Partitions(), other.Partitions()
		return len(mine) == 1 && len(its) == 1 && mine[0].Number != its[0].Number
	})
	other.pass(t, "through with all messages", func() bool {
		r.work()
		other.work()
		return b.Unconfirmed() == 0
	})
	want[0].Next, want[1].Next = want[0].End, want[1].End
	r.pass(t, "through as the other one says it too", func() bool {
		all := append(r.Partitions(), other.Partitions()...)
		slices.SortFunc(all, func(a, b ingress.Partition) int { return int(a.Number - b.Number) })
		return slices.Equal(all, want)
	})
}
