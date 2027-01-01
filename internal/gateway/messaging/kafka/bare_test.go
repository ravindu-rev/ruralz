// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// bare is a consumer without a cluster, which a test gives the answers to its
// fetches. It has all partitions of its topics, which broker 1 leads, and reads them
// from their first record.
type bare struct {
	*consumer
	t   testing.TB
	clk *clocktest.Fake
	// works are the records that Work has now, and seen the positions of all that it
	// ever got.
	works  []handed
	seen   []string
	states []messaging.State
	// wakes is when the consumer looks again whether it needs something, if nothing
	// wakes it before.
	wakes time.Time
}

// handed is a record at Work.
type handed struct {
	l  *lane
	it *item
}

// newBare returns a consumer with room for all bytes and topics of n partitions.
func newBare(t testing.TB, all int64, n int32, names ...string) *bare {
	t.Helper()
	b := &bare{t: t, clk: clocktest.New(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC))}
	b.consumer = newConsumer(ingress.Subscription{
		Topics: names, Group: group, Start: v1alpha1.EventStartEarliest, MaxFetchBytes: all,
		Work: func(context.Context, *ingress.Delivery) bool { return true },
		Connection: messaging.Connection{
			Clock: b.clk, Rand: rand.NewPCG(1, 2), OnState: func(s messaging.State) { b.states = append(b.states, s) },
		},
	})
	t.Cleanup(b.quit)
	b.hand = func(l *lane, it *item) {
		b.works = append(b.works, handed{l, it})
		b.seen = append(b.seen, it.message(l.topic, l.part).Position)
	}
	b.spawn = func(*fetcher) {}
	b.node, b.known = 1, map[int32]bool{1: true}
	b.group = membership{node: 1, id: "member", gen: 1, owned: 1, in: true}
	for _, name := range b.names {
		f := b.feeds[name]
		f.id, f.note = idOf(name), note{id: idOf(name), parts: n, start: v1alpha1.EventStartEarliest}
		for i := range n {
			f.places = append(f.places, place{leader: 1})
			l := newLane(f, i)
			l.step = reading
			l.begin(0, -1)
			b.lanes[l.spot] = l
			b.room.add(l)
		}
	}
	b.room.settle()
	b.man()
	return b
}

// lane returns the lane of a partition of the topic "orders".
func (b *bare) lane(part int32) *lane { return b.lanes[spot{topic: "orders", part: part}] }

// fetch has the consumer fetch what it needs now and read the answer from r, size
// bytes in that version. It returns why the client ended the connection.
func (b *bare) fetch(ctx context.Context, version int16, size int, r io.Reader) error {
	b.t.Helper()
	h := b.plan()
	if h == nil {
		return nil
	}
	f := b.fetchers[1]
	err := func() (err error) {
		defer func() {
			if v := recover(); v != nil {
				err = fault(v)
			}
		}()
		in := newIncoming(version, &io.LimitedReader{R: r, N: int64(size)}, f.buf)
		b.take(ctx, h, in)
		return in.err
	}()
	if h.enough {
		err = nil
	}
	b.hauled(f, h, err)
	return err
}

// plan returns the fetch for what the consumer needs now, or nil where that is nothing
// or nobody has said that there is something since the last time.
func (b *bare) plan() (h *haul) {
	now := b.clk.Now()
	if b.wakes.After(now) {
		select {
		case <-b.fetchers[1].stir:
		default:
			return nil
		}
	}
	b.with(func() {
		lanes, _, next := b.ready(b.fetchers[1], now)
		if h = b.haul(lanes, now); h == nil {
			b.wakes = next
		} else {
			b.wakes = time.Time{}
		}
	})
	return h
}

// gets is fetch for the whole answer with these parts. It fails the test where the
// client does not read it to the end.
func (b *bare) gets(parts ...slice) {
	b.t.Helper()
	const version = 18
	answer := answerOf(version, parts...)
	if err := b.fetch(b.t.Context(), version, len(answer), bytes.NewReader(answer)); err != nil {
		b.t.Fatalf("the answer to the fetch: %v", err)
	}
}

// done has Work return what it has, until it has nothing any more.
func (b *bare) done() {
	for len(b.works) > 0 {
		w := b.works[0]
		b.works = b.works[1:]
		b.finished(w.l, w.it, true)
	}
}

// of returns the offsets of the records that Work got of a partition of the topic
// "orders".
func (b *bare) of(part int) []string {
	var all []string
	begin := "orders/" + strconv.Itoa(part) + "/"
	for _, at := range b.seen {
		if len(at) > len(begin) && at[:len(begin)] == begin {
			all = append(all, at[len(begin):])
		}
	}
	return all
}

// balanced checks that the room counts what the partitions have in their queues and
// at Work, and nothing else.
func (b *bare) balanced(when string) {
	b.t.Helper()
	m := b.room
	var held, over int64
	for _, l := range m.lanes {
		want := l.queued
		if l.work != nil {
			want += l.work.cost
		}
		var queued int64
		for _, it := range l.queue {
			queued += it.cost
		}
		if l.held != want || l.queued != queued {
			b.t.Errorf("%s: %s/%d holds %d bytes and %d of them in the queue, which has %d, with %d in all", when, l.topic, l.part, l.held, l.queued, queued, want)
		}
		held += want
		over += m.beyond(l, want)
	}
	if got, want := fmt.Sprint(m.held, m.over, m.coming, m.extra, m.granted, len(m.queue)), fmt.Sprint(held, over, 0, 0, 0, 0); got != want {
		b.t.Errorf("%s: the room has held, over, coming, extra, granted, waiting = %s, want %s", when, got, want)
	}
}

// counting returns the first n numbers, from 0, without those in but.
func counting(n int, but ...int) []string {
	var all []string
	for i := range n {
		if !slices.Contains(but, i) {
			all = append(all, strconv.Itoa(i))
		}
	}
	return all
}
