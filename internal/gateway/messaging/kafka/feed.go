// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// feed is a topic of the source. The mutex of the consumer guards it.
type feed struct {
	name string
	// id changes when somebody deletes the topic and creates it again; brokers
	// before 2.8 tell none.
	id [16]byte
	// places are its partitions by their number, as far as the brokers have told
	// them. young says that the consumer has seen the cluster without the topic, so
	// that the group wants all of its records.
	places []place
	young  bool
	// unknown is how many answers in a row said that there is no such topic, old how
	// many said less than the one before, and short how many did not have a partition
	// that the group has given the Node. trouble is why the topic cannot be used.
	unknown, old, short int
	trouble             trouble

	// note is what the group has written down about its beginning in the topic, and
	// due when the clerk asks the group for the positions there.
	note note
	due  time.Time
	// none is since when the group has no position in the topic, and start its
	// beginning there, while this consumer makes it.
	none  time.Time
	start *beginning
}

// place is where a partition is.
type place struct {
	// leader is the broker that has its records, of an epoch where the brokers tell
	// one. stale says that it does not lead any more, as far as it knows.
	leader, epoch int32
	stale         bool
	// trouble is why it has no leader.
	trouble trouble
}

// by reports whether that broker leads the partition.
func (p place) by(node int32) bool { return p.leader == node && !p.stale }

// at returns the partition of that number, or nil where the topic has none. The
// number may be any one: it comes from the program that shares out the partitions of
// the group, or is from a time when the topic had more of them.
func (f *feed) at(part int32) *place {
	if part < 0 || int(part) >= len(f.places) {
		return nil
	}
	return &f.places[part]
}

// survey is one stretch of time in which a broker answers. It asks that one for the
// topics of the source, and another one when it fails.
func (c *consumer) survey(ctx context.Context, up func()) error {
	node, err := c.net.find(ctx)
	if err != nil {
		return err
	}
	c.reached(node, 0, false)
	up()
	t := c.clk.NewTimer(time.Hour)
	defer t.Stop()
	for tries := 1; ; {
		names, at := c.curious()
		if names == nil {
			t.ResetAt(at)
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-c.asks:
			case <-t.C():
			}
			continue
		}
		var (
			all   []kmsg.MetadataResponseTopic
			moved bool
			vain  error
		)
		for some := range slices.Chunk(names, maxNames) {
			resp, err := c.net.ask(ctx, node, aboutTopics(some))
			m, ok := resp.(*kmsg.MetadataResponse)
			if vain = err; err != nil || !ok {
				break
			}
			moved = moved || c.net.moved(m)
			all = append(all, m.Topics...)
		}
		if vain != nil || moved {
			// The library learns of other brokers from a question of this kind alone.
			if node, err = c.net.find(ctx); err != nil {
				return err
			}
		}
		if vain != nil {
			c.unheard(ctx, vain)
			c.reached(node, messaging.Reconnect().Pause(tries, c.rand.Uint64()), true)
			tries++
			continue
		}
		tries = 1
		c.reached(node, lookEvery, false)
		c.learn(all)
	}
}

// unheard says that a question about the topics got no answer, for those of which no
// broker has told yet.
func (c *consumer) unheard(ctx context.Context, err error) {
	c.mu.Lock()
	defer c.unlock()
	why, now := c.failure(ctx, err), c.clk.Now()
	for _, name := range c.names {
		if f := c.feeds[name]; len(f.places) == 0 {
			f.trouble.meet(why, now, 0)
		}
	}
	c.changed = true
}

// reached says that node answers, and that the next question goes to it after that
// time. vain says that the last one got no answer, so that nothing brings the next one
// forward.
func (c *consumer) reached(node int32, next time.Duration, vain bool) {
	c.mu.Lock()
	defer c.unlock()
	c.node = node
	c.looked = c.clk.Now()
	c.looks, c.rest = c.looked.Add(next), time.Time{}
	if vain {
		c.rest = c.looks
	}
	c.known = map[int32]bool{}
	for _, b := range c.net.brokers {
		c.known[b.NodeID] = true
	}
	poke(c.sits)
}

// curious returns the topics to ask for, or the time until which there is nothing
// to ask: those of the source, and those of the other members that the consumer has
// shared out.
func (c *consumer) curious() ([]string, time.Time) {
	c.mu.Lock()
	defer c.unlock()
	now := c.clk.Now()
	if c.looks.After(now) {
		return nil, c.looks
	}
	names := maps.Clone(c.plan)
	if names == nil {
		names = map[string]int32{}
	}
	for name := range c.feeds {
		names[name] = 0
	}
	// Whatever comes of it, the next question is not at once.
	c.looks = now.Add(lookEvery)
	return slices.Sorted(maps.Keys(names)), time.Time{}
}

// lookSoon has the session ask soon whether the cluster is as it was.
func (c *consumer) lookSoon(now time.Time) { c.lookAt(later(now, c.looked.Add(lookGap))) }

// lookAgain is lookSoon for an answer that did not help: the more of them in a row,
// the later.
func (c *consumer) lookAgain(now time.Time) {
	c.lookAt(now.Add(askAgain().Pause(max(1, c.vain), c.rand.Uint64())))
}

func (c *consumer) lookAt(at time.Time) {
	if at = later(at, c.rest); at.Before(c.looks) {
		c.looks = at
		poke(c.asks)
	}
}

// learn takes what a broker says about the topics.
func (c *consumer) learn(all []kmsg.MetadataResponseTopic) {
	c.mu.Lock()
	defer c.unlock()
	now := c.clk.Now()
	told := byName(all)
	open := false
	for _, name := range c.names {
		if c.hear(c.feeds[name], told[name], now) {
			open = true
		}
	}
	if c.lacking() {
		open = true
	}
	if open {
		c.vain++
		c.lookAgain(now)
	} else {
		c.vain = 0
	}
	for name, n := range c.plan {
		if c.counts(name, told[name]) != n {
			// The one that shared out the partitions of the group does so again.
			c.group.again = true
			poke(c.sits)
		}
	}
	c.changed = true
	c.man()
	poke(c.files)
}

// lacking reports whether the consumer has to ask again soon for a partition that the
// group has given the Node although its topic does not have it: this broker may not
// have heard of it yet.
func (c *consumer) lacking() bool {
	short := map[*feed]bool{}
	for _, l := range c.lanes {
		if !l.leaving && l.absent() {
			short[l.feed] = true
		}
	}
	soon := false
	for _, name := range c.names {
		f := c.feeds[name]
		if !short[f] {
			f.short = 0
			continue
		}
		f.short++
		soon = soon || f.short < unknownTries
	}
	return soon
}

func byName(all []kmsg.MetadataResponseTopic) map[string]*kmsg.MetadataResponseTopic {
	told := make(map[string]*kmsg.MetadataResponseTopic, len(all))
	for i := range all {
		if t := &all[i]; t.Topic != nil {
			told[*t.Topic] = t
		}
	}
	return told
}

// counts returns how many partitions of a topic the Node shares out in the group, of
// which a broker says a. They are as many as before where it does not say it, or where
// it may lag behind, as in hear and update.
func (c *consumer) counts(name string, a *kmsg.MetadataResponseTopic) int32 {
	f, known := c.feeds[name], c.plan[name]
	if f != nil {
		known = int32(len(f.places)) //nolint:gosec // G115: a topic has fewer.
	}
	switch {
	case a == nil:
		return known
	case a.ErrorCode == 0, a.ErrorCode == kerr.UnknownTopicOrPartition.Code:
		n := int32(len(a.Partitions)) //nolint:gosec // G115: see above.
		if f != nil && n < known && !f.another(a) && f.unknown < unknownTries && f.old < oldTries {
			return known
		}
		return n
	case a.ErrorCode == kerr.InvalidTopicException.Code, notPermitted(a.ErrorCode):
		return 0
	}
	return known
}

// another reports whether a is about another topic of the same name, which somebody has
// created after the one that the consumer knows was deleted.
func (f *feed) another(a *kmsg.MetadataResponseTopic) bool {
	var none [16]byte
	return f.id != none && a.TopicID != none && f.id != a.TopicID
}

// hear takes what an answer says about f, which is nil where it says nothing. It
// returns whether the consumer has to ask again soon.
func (c *consumer) hear(f *feed, a *kmsg.MetadataResponseTopic, now time.Time) bool {
	refuse := func(reason messaging.Reason, err error) { f.trouble.meet(messaging.Refused(reason, err), now, 0) }
	if a == nil {
		refuse(messaging.ReasonBusy, errNotListed)
		return true
	}
	said := brokerError(a.ErrorCode, nil)
	switch {
	case a.ErrorCode == 0:
		f.unknown = 0
		open := c.update(f, a, now)
		if len(f.places) == 0 {
			refuse(messaging.ReasonBusy, errNoPartitions)
			return true
		}
		f.trouble = trouble{}
		return open
	case a.ErrorCode == kerr.InvalidTopicException.Code:
		refuse(messaging.ReasonUnknownTopic, said)
	case a.ErrorCode == kerr.UnknownTopicOrPartition.Code:
		if f.unknown++; f.unknown < unknownTries {
			return true
		}
		// The records of a topic that comes from now on are all newer than the group.
		f.young = true
		for i := range f.places {
			f.places[i].stale = true
		}
		refuse(messaging.ReasonUnknownTopic, said)
	case notPermitted(a.ErrorCode):
		refuse(messaging.ReasonNotReadable, said)
	default:
		refuse(messaging.ReasonBusy, said)
		return true
	}
	return false
}

// update makes the partitions of f those of a, and returns whether one of them has
// no leader or the answer was older than the last one.
func (c *consumer) update(f *feed, a *kmsg.MetadataResponseTopic, now time.Time) bool {
	n := len(a.Partitions)
	told := make([]*kmsg.MetadataResponseTopicPartition, n)
	for i := range a.Partitions {
		x := &a.Partitions[i]
		if x.Partition < 0 || int(x.Partition) >= n || told[x.Partition] != nil {
			return true
		}
		told[x.Partition] = x
	}
	again := f.another(a)
	older := n < len(f.places)
	for i := 0; i < min(n, len(f.places)); i++ {
		older = older || told[i].LeaderEpoch >= 0 && told[i].LeaderEpoch < f.places[i].epoch
	}
	if older && !again && f.old < oldTries {
		// A topic loses no partition and no epoch: this broker lags behind.
		f.old++
		return true
	}
	f.old = 0
	if a.TopicID != [16]byte{} {
		f.id = a.TopicID
	}
	if again {
		c.renew(f)
	}
	if f.start != nil && len(f.start.ends) > n {
		// It was for partitions that are gone.
		f.start = nil
	}
	if n != len(f.places) {
		f.due = now // The group may have a position in those that came.
	}
	f.places = f.places[:min(n, len(f.places))]
	for len(f.places) < n {
		f.places = append(f.places, place{leader: noNode, epoch: -1})
	}
	open := false
	for i, x := range told {
		p := &f.places[i]
		node := x.Leader
		if !c.known[node] || x.ErrorCode == kerr.LeaderNotAvailable.Code || x.ErrorCode == kerr.ListenerNotFound.Code {
			node = noNode
		}
		moved := node != p.leader || x.LeaderEpoch > p.epoch
		p.leader, p.epoch, p.stale = node, x.LeaderEpoch, false
		if node != noNode {
			p.trouble = trouble{}
			if s := c.fetchers[node]; moved && s != nil {
				// The cluster has heard from this broker since the consumer did.
				s.trouble.next = now
			}
			continue
		}
		open = true
		why := errNoLeader
		if x.ErrorCode != 0 {
			why = brokerError(x.ErrorCode, nil)
		}
		p.trouble.meet(messaging.Refused(messaging.ReasonBusy, why), now, 0)
	}
	return open
}

// renew begins anew in a topic that somebody has deleted and created again. All of
// its records are newer than the group.
func (c *consumer) renew(f *feed) {
	f.young, f.start, f.none, f.places = true, nil, time.Time{}, nil
	f.note = note{id: f.id, at: c.clk.Now(), start: v1alpha1.EventStartEarliest}
	for _, l := range c.lanes {
		if l.feed == f && !l.leaving {
			c.room.shed(l, l.queued)
			c.room.forgo(l)
			l.restart()
		}
	}
}

// man gives each broker that leads a partition of the Node, or that has to say where
// one ends, a goroutine that reads from it, and wakes those that are there.
func (c *consumer) man() {
	need := map[int32]bool{}
	for _, l := range c.lanes {
		if p := l.place(); !l.leaving && p.leader != noNode && !p.stale {
			need[p.leader] = true
		}
	}
	for _, f := range c.feeds {
		if f.start == nil {
			continue
		}
		for _, p := range f.start.ends {
			if at := f.at(p.part); !p.told && at != nil && at.leader != noNode && !at.stale {
				need[at.leader] = true
			}
		}
	}
	for _, node := range slices.Sorted(maps.Keys(need)) {
		f := c.fetchers[node]
		if f == nil {
			f = newFetcher(node)
			c.fetchers[node] = f
			c.spawn(f)
			continue
		}
		poke(f.stir)
	}
}

// stir wakes what reads from the leader of l.
func (c *consumer) stir(l *lane) {
	if f := c.fetchers[l.place().leader]; f != nil {
		poke(f.stir)
	}
}
