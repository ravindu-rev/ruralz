// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// tally asks the broker node for the ends of some logs.
type tally struct {
	node  int32
	req   *kmsg.ListOffsetsRequest
	lanes map[spot]counted
}

// counted is a partition whose end the consumer asks for, with its round then: the
// answer says nothing about a partition that begins at another place meanwhile.
type counted struct {
	l     *lane
	round int
}

// count asks at a fixed pace for the ends of those logs of which no fetch has said them
// lately, since nothing is fetched there now. That is apart from the fetches, which never
// wait for it, and a broker that does not answer does not hold up the others.
func (c *consumer) count(ctx context.Context) {
	var asks sync.WaitGroup
	defer asks.Wait()
	// busy are the brokers that have not answered yet. The mutex guards it.
	busy := map[int32]bool{}
	for c.clk.Sleep(ctx, ingress.LagPace) == nil {
		for _, q := range c.uncounted(busy) {
			asks.Go(func() {
				defer goroutine.Catch(c.caught)
				defer c.with(func() { delete(busy, q.node) })
				// There may be no connection for it.
				resp, err := c.net.askFor(ctx, q.node, q.req, c.net.patience())
				if m, ok := resp.(*kmsg.ListOffsetsResponse); ok && err == nil {
					c.counted(q, m)
				}
			})
		}
	}
}

// uncounted returns the questions for the ends that nobody has said for half a pace, one
// for each broker that leads such partitions and is not in busy, and puts those there.
// What a leader keeps the Node from, it would not count for it either.
func (c *consumer) uncounted(busy map[int32]bool) []*tally {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.away != nil || c.closing {
		return nil
	}
	now, asks := c.clk.Now(), map[int32]*tally{}
	var all []*tally
	for _, l := range c.sorted() {
		at := l.place()
		if at.leader == noNode || at.stale || busy[at.leader] || l.leaving || l.position() < 0 ||
			l.trouble.why != nil && !l.stuck || now.Sub(l.told) < ingress.LagPace/2 {
			continue
		}
		q := asks[at.leader]
		if q == nil {
			q = &tally{node: at.leader, req: newOffsetsRequest(0), lanes: map[spot]counted{}}
			asks[at.leader], all = q, append(all, q)
		}
		q.lanes[l.spot] = counted{l: l, round: l.round}
		askOffset(q.req, l.spot, at.epoch, timeOfEnd)
	}
	for _, q := range all {
		busy[q.node] = true
	}
	return all
}

// counted takes the answer to q. A partition of which the broker does not say the end is
// asked for again at the next turn, and its number gets too old meanwhile.
func (c *consumer) counted(q *tally, m *kmsg.ListOffsetsResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clk.Now()
	for _, t := range m.Topics {
		for _, p := range t.Partitions {
			if x := q.lanes[spot{topic: t.Topic, part: p.Partition}]; x.l != nil && x.round == x.l.round && p.ErrorCode == 0 {
				x.l.ends(p.Offset, now)
			}
		}
	}
}

// newOffsetsRequest returns a question for offsets, in which the records of open
// transactions count as isolation says.
func newOffsetsRequest(isolation int8) *kmsg.ListOffsetsRequest {
	req := kmsg.NewPtrListOffsetsRequest()
	req.ReplicaID, req.IsolationLevel = noNode, isolation
	return req
}

// askOffset adds to req the question for the offset that the log of a partition has for a
// time.
func askOffset(req *kmsg.ListOffsetsRequest, at spot, epoch int32, when int64) {
	part := kmsg.NewListOffsetsRequestTopicPartition()
	part.Partition, part.CurrentLeaderEpoch, part.Timestamp = at.part, epoch, when
	i := slices.IndexFunc(req.Topics, func(t kmsg.ListOffsetsRequestTopic) bool { return t.Topic == at.topic })
	if i < 0 {
		t := kmsg.NewListOffsetsRequestTopic()
		t.Topic = at.topic
		i, req.Topics = len(req.Topics), append(req.Topics, t)
	}
	req.Topics[i].Partitions = append(req.Topics[i].Partitions, part)
}

// ends takes what a leader says now of where the log of l ends, less than zero for
// nothing.
func (l *lane) ends(end int64, now time.Time) {
	if end >= 0 {
		l.tail, l.told = end, now
	}
}

// logEnd returns where the log of l ends, or -1 where no leader has said so lately.
func (l *lane) logEnd(now time.Time) int64 {
	if now.Sub(l.told) > ingress.LagAge {
		return -1
	}
	return l.tail
}

// position returns the offset of the first record that Work is not done with, or -1 while
// the consumer does not know where the group is.
func (l *lane) position() int64 {
	switch {
	case l.done >= 0:
		return l.done
	case l.step < settling:
		return -1
	case len(l.queue) > 0: // Work has a record from before the partition began at another place.
		return l.queue[0].from
	default:
		return l.next
	}
}

// Lag implements ingress.Consumer. It is the sum of what the tools of Kafka say of these
// partitions, so an offset without a record counts too, as in a compacted log.
func (c *consumer) Lag() (messages int64, known bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.away != nil || c.closing || !c.group.in && len(c.lanes) == 0 {
		return 0, false
	}
	for _, f := range c.feeds {
		if len(f.places) == 0 || f.trouble.why != nil && firm(f.trouble.why) {
			return 0, false // The group cannot have shared out what waits there.
		}
	}
	now := c.clk.Now()
	for _, l := range c.lanes {
		next, end := l.position(), l.logEnd(now)
		if next < 0 || end < 0 {
			return 0, false
		}
		messages += min(max(0, end-next), math.MaxInt64-messages)
	}
	return messages, true
}

// Partitions implements ingress.Consumer.
func (c *consumer) Partitions() []ingress.Partition {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clk.Now()
	all := make([]ingress.Partition, 0, len(c.lanes))
	for _, l := range c.sorted() {
		p := ingress.Partition{Topic: l.topic, Number: l.part, Next: l.position(), End: l.logEnd(now), Offset: -1}
		if p.Stopped, p.Since = c.stopped(l, now); p.Stopped != nil {
			p.Offset = l.next
		}
		all = append(all, p)
	}
	return all
}

// stopped returns why the consumer gets no records of l, and since when, with what the
// state would say if nothing else were in the way; nil where that is nothing.
func (c *consumer) stopped(l *lane, now time.Time) (why *messaging.Error, since time.Time) {
	if l.leaving {
		return nil, time.Time{}
	}
	meet := func(other *messaging.Error, begun time.Time) {
		if other != nil && c.lasts(other, begun, now) && (why == nil || firm(other) && !firm(why)) {
			why, since = other, begun
		}
	}
	if l.step < reading {
		meet(l.filing.why, l.filing.since)
	}
	for _, other := range c.blocked(l) {
		meet(other, l.out)
	}
	return why, since
}
