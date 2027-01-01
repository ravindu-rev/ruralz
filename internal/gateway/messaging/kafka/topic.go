// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"container/list"
	"errors"
	"slices"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// maxTopics is how many topics the client remembers, and how many names without
	// one, beside those that a message waits for (target). A computed topic may
	// name any number.
	maxTopics = 1000
	// topicIdle is how long it remembers a topic that no message names (target).
	topicIdle = 5 * time.Minute
	// topicAge is how old the leaders of a topic in use get before the client
	// asks for them again (target).
	topicAge = 5 * time.Minute
	// unknownTries is how many answers in a row have to say that there is no such
	// topic: a broker may not have heard yet of one that was just created.
	unknownTries = 3
	// refusalAge is how long the client refuses the messages for a topic by
	// itself after the brokers did (target).
	refusalAge = 5 * time.Second
	// oldTries is how many answers in a row may name a leader of an earlier epoch
	// or fewer partitions than the client knows, before it believes them: a broker
	// may lag behind.
	oldTries = 3

	// maxBatchBytes bounds the records of a batch before their compression
	// (target). A larger record goes alone. It lies below the default of
	// max.message.bytes.
	maxBatchBytes = 1_000_000

	// noNode is the leader of a partition that has none.
	noNode = int32(-1)
)

// askAgain is the pace for an answer that did not help, and for a broker that
// does not take a batch now (target).
func askAgain() messaging.Pace {
	return messaging.Pace{Least: 100 * time.Millisecond, Most: time.Second}
}

var (
	errNotAsked     = errors.New("no broker has said yet where the topic is")
	errNoLeader     = errors.New("the partition has no leader")
	errNoPartitions = errors.New("the broker does not list the partitions of the topic")
	errNotListed    = errors.New("the broker's answer leaves the topic out")
)

// topic is what the client knows of a topic.
type topic struct {
	name string
	// id changes when somebody deletes the topic and creates it again; brokers
	// before 2.8 tell none.
	id [16]byte
	// parts are its partitions by their number, nil while nobody has told them,
	// and waiting the messages that came meanwhile.
	parts   []*partition
	waiting []*record
	// under is how many messages are under way, used when the last one came, and
	// place where that puts the topic in the list that it is in.
	under int
	used  time.Time
	place *list.Element
	in    *list.List

	// due is when to ask for the topic; zero for not now. asked is when the
	// newest answer with its partitions came, tries how many answers in a row did
	// not help, unknown how many of those said that there is no such topic, and
	// why what the last one said.
	due, asked     time.Time
	tries, unknown int
	why            *messaging.Error
	// refused is why the client refuses its messages until then.
	refused *messaging.Error
	until   time.Time

	// limit bounds the records of a batch: half of the last one that the broker
	// found too large.
	limit int
	// sticky is the partition of the messages without a key, until a batch of it
	// goes out, and turn the next one in turn.
	sticky *partition
	turn   int
}

// partition is what the client knows of one partition.
type partition struct {
	topic *topic
	id    int32
	// gone says that the topic has it no more, and void that its records are gone
	// too, since somebody has deleted the topic.
	gone, void bool

	// leader is the broker that takes its records, of an epoch where the brokers
	// tell one. stale says that it does not lead any more, as far as it knows, so
	// that the next answer has to say who does.
	leader, epoch int32
	stale         bool
	// lost is since when no leader takes its records, and why what the last
	// answer said about that.
	lost time.Time
	why  *messaging.Error

	// queue are the messages that wait for the next batch, and batch the one that
	// is under way or goes again. listed says that it is in publisher.work, where
	// it is as long as it has one of them.
	queue  []*record
	batch  *batch
	listed bool

	// next is the earliest time for the next batch, after a broker did not take
	// tries in a row.
	next  time.Time
	tries int
	// restarts is how often in a row the partition began anew because the broker
	// did not expect its numbers.
	restarts int
	// few is the largest number of records in a batch while the client looks for
	// the one that the broker finds invalid; zero for any.
	few int
	// numbers are those of the next batch.
	numbers numbers
}

// busy reports whether part has messages.
func (part *partition) busy() bool { return part.batch != nil || len(part.queue) > 0 }

// topicOf returns the topic of that name, which the client remembers from now on.
func (p *publisher) topicOf(name string, now time.Time) *topic {
	t := p.topics[name]
	if t == nil {
		t = &topic{name: name, limit: maxBatchBytes}
		p.topics[name] = t
	}
	t.used = now
	p.rank(t)
	return t
}

// rank puts t before those that were used earlier: the topics with partitions in
// one list and the names without any in the other, so that no number of wrong
// names takes the place of a topic that is there.
func (p *publisher) rank(t *topic) {
	to := p.strange
	if len(t.parts) > 0 {
		to = p.known
	}
	if t.in == to {
		to.MoveToFront(t.place)
		return
	}
	if t.in != nil {
		t.in.Remove(t.place)
	}
	p.trim(to, maxTopics-1)
	t.in, t.place = to, to.PushFront(t)
}

// trim forgets the topics of l used longest ago until it has at most n, but none
// that a message waits for.
func (p *publisher) trim(l *list.List, n int) {
	var next *list.Element
	for e := l.Back(); e != nil && l.Len() > n; e = next {
		next = e.Prev()
		if t := e.Value.(*topic); t.under == 0 {
			p.forget(t)
		}
	}
}

// tidy forgets the topics that no message has named for a while, and those over
// the limit.
func (p *publisher) tidy(now time.Time) {
	for _, l := range []*list.List{p.known, p.strange} {
		p.trim(l, maxTopics)
		var next *list.Element
		for e := l.Back(); e != nil; e = next {
			next = e.Prev()
			t := e.Value.(*topic)
			if now.Sub(t.used) < topicIdle {
				break
			}
			if t.under == 0 {
				p.forget(t)
			}
		}
	}
}

// forget drops t, for which no message is under way.
func (p *publisher) forget(t *topic) {
	t.in.Remove(t.place)
	delete(p.topics, t.name)
	delete(p.due, t)
	p.disband(t.parts, false)
	t.parts = nil
}

// place gives r to a partition, or lets it wait until those of its topic are
// known.
func (p *publisher) place(r *record) {
	r.part = p.pick(r, noNode)
	if r.part == nil {
		r.topic.waiting = append(r.topic.waiting, r)
		return
	}
	r.part.queue = append(r.part.queue, r)
	p.list(r.part)
}

// list puts part among those with messages.
func (p *publisher) list(part *partition) {
	if !part.listed {
		part.listed = true
		p.work = append(p.work, part)
	}
}

// pick returns the partition for r: the one of its key, or one whose broker takes
// messages and is not the one called not, if there is one.
func (p *publisher) pick(r *record, not int32) *partition {
	t := r.topic
	n := len(t.parts)
	switch {
	case n == 0:
		return nil
	case !r.anywhere:
		p.keyed.Key = r.m.Key
		i := p.hash.Partition(&p.keyed, n)
		p.keyed.Key = nil
		return t.parts[i]
	}
	now := p.clk.Now()
	takes := func(part *partition) bool { return part.leader != not && p.takes(part, now) }
	if p.set.Partitioner == v1alpha1.MessagingPartitionerRoundRobin {
		for i := range n {
			if part := t.parts[(t.turn+i)%n]; takes(part) {
				t.turn = (t.turn + i + 1) % n
				return part
			}
		}
		part := t.parts[t.turn%n]
		t.turn = (t.turn + 1) % n
		return part
	}
	if t.sticky == nil || !takes(t.sticky) {
		t.sticky = p.draw(t.parts, takes)
	}
	return t.sticky
}

// draw returns any of the partitions for which ok holds, or any at all where it
// holds for none.
func (p *publisher) draw(parts []*partition, ok func(*partition) bool) *partition {
	var n uint64
	for _, part := range parts {
		if ok(part) {
			n++
		}
	}
	if n == 0 {
		return parts[p.rand.Uint64()%uint64(len(parts))]
	}
	for i := p.rand.Uint64() % n; ; parts = parts[1:] {
		if !ok(parts[0]) {
			continue
		}
		if i == 0 {
			return parts[0]
		}
		i--
	}
}

// takes reports whether the broker of part takes messages now, as far as the
// client knows.
func (p *publisher) takes(part *partition, now time.Time) bool {
	if part.leader == noNode || part.stale {
		return false
	}
	s := p.senders[part.leader]
	return !s.away(now) && !s.quota.After(now)
}

// flee moves the messages that any partition will do for away from part, if
// there is a partition whose broker takes them.
func (p *publisher) flee(part *partition) {
	now := p.clk.Now()
	if !slices.ContainsFunc(part.topic.parts, func(other *partition) bool { return p.takes(other, now) }) {
		return
	}
	queue := part.queue
	part.queue = nil
	for _, r := range queue {
		if !r.anywhere {
			part.queue = append(part.queue, r)
			continue
		}
		p.place(r)
		p.rouse(r.part)
	}
}

// stuck reports whether part needs to hear who leads it.
func (p *publisher) stuck(part *partition) bool {
	return part.leader == noNode || part.stale || p.senders[part.leader].away(p.clk.Now())
}

// rouse makes those work that part waits for: the broker that leads it, or the
// session where nobody does.
func (p *publisher) rouse(part *partition) {
	if p.stuck(part) {
		p.want(part.topic)
	}
	if part.leader != noNode {
		p.wake(p.senders[part.leader])
	}
}

// want has the session ask for t: at once, or a while later if the last answers
// did not help.
func (p *publisher) want(t *topic) {
	if !t.due.IsZero() {
		return
	}
	t.due = p.clk.Now()
	if t.tries > 0 {
		t.due = t.due.Add(askAgain().Pause(t.tries, p.rand.Uint64()))
	}
	p.due[t] = struct{}{}
	p.poke()
}

// learn takes the answer to a question about topics. brokers are the ones that
// the library can reach.
func (p *publisher) learn(asked []*topic, m *kmsg.MetadataResponse, brokers []kmsg.MetadataResponseBroker) {
	p.mu.Lock()
	defer p.unlock()
	now := p.clk.Now()
	told := make(map[string]*kmsg.MetadataResponseTopic, len(m.Topics))
	for i := range m.Topics {
		if t := &m.Topics[i]; t.Topic != nil {
			told[*t.Topic] = t
		}
	}
	open := make(map[*topic]bool, len(asked))
	for _, t := range asked {
		t.due = time.Time{}
		delete(p.due, t)
		if p.topics[t.name] == t {
			p.hear(t, told[t.name], brokers, now)
			open[t] = len(t.waiting) > 0
		}
	}
	for _, part := range p.work {
		if needs, ok := open[part.topic]; ok && !needs && part.busy() && p.stuck(part) {
			open[part.topic] = true
		}
	}
	for t, needs := range open {
		if !needs {
			t.tries = 0
			continue
		}
		t.tries++
		p.want(t)
	}
	for _, part := range slices.Clone(p.work) {
		if _, ok := open[part.topic]; ok && part.busy() {
			if !p.takes(part, now) {
				p.flee(part)
			}
			p.rouse(part)
		}
	}
}

// hear takes what an answer says about t, which is nil when it says nothing.
func (p *publisher) hear(t *topic, a *kmsg.MetadataResponseTopic, brokers []kmsg.MetadataResponseBroker, now time.Time) {
	if a == nil {
		t.why = messaging.Refused(messaging.ReasonBusy, errNotListed)
		return
	}
	said := brokerError(a.ErrorCode, nil)
	switch {
	case a.ErrorCode == 0 && p.update(t, a, brokers, now):
		t.asked, t.unknown, t.why = now, 0, nil
		// The topic may take larger batches by now.
		t.limit = min(2*t.limit, maxBatchBytes)
	case a.ErrorCode == 0:
		t.why = messaging.Refused(messaging.ReasonBusy, errNoPartitions)
	case a.ErrorCode == kerr.InvalidTopicException.Code:
		p.reject(t, messaging.Refused(messaging.ReasonUnknownTopic, said), now)
	case a.ErrorCode == kerr.UnknownTopicOrPartition.Code:
		t.why = messaging.Refused(messaging.ReasonUnknownTopic, said)
		if t.unknown++; t.unknown == unknownTries {
			p.reject(t, t.why, now)
		}
	case notPermitted(a.ErrorCode):
		p.reject(t, messaging.Refused(messaging.ReasonNotAllowed, said), now)
	default:
		t.why = messaging.Refused(messaging.ReasonBusy, said)
	}
}

// update makes the partitions of t those of a. It returns false for an answer
// that does not have all of them.
func (p *publisher) update(t *topic, a *kmsg.MetadataResponseTopic, brokers []kmsg.MetadataResponseBroker, now time.Time) bool {
	n := len(a.Partitions)
	told := make([]*kmsg.MetadataResponseTopicPartition, n)
	for i := range a.Partitions {
		x := &a.Partitions[i]
		if x.Partition < 0 || int(x.Partition) >= n || told[x.Partition] != nil {
			return false
		}
		told[x.Partition] = x
	}
	if n == 0 {
		return false
	}
	// Without both IDs nobody knows whether this is still the same topic.
	var none [16]byte
	known := t.id != none && a.TopicID != none
	again := known && t.id != a.TopicID
	if n < len(t.parts) && known && !again && t.tries < oldTries {
		// A topic loses no partition: this broker has not heard of the last ones.
		return false
	}
	if a.TopicID != none {
		t.id = a.TopicID
	}
	homeless := t.waiting
	t.waiting = nil
	if n < len(t.parts) {
		homeless = append(homeless, p.disband(t.parts[n:], again)...)
		t.parts = slices.Delete(t.parts, n, len(t.parts))
		t.sticky = nil
	}
	for _, x := range told[len(t.parts):] {
		t.parts = append(t.parts, &partition{topic: t, id: x.Partition, leader: noNode, epoch: -1, numbers: noNumbers()})
	}
	for i, x := range told {
		part := t.parts[i]
		if x.LeaderEpoch >= 0 && x.LeaderEpoch < part.epoch && !again && t.tries < oldTries {
			continue
		}
		p.follow(part, x, brokers, now)
	}
	p.rank(t)
	for _, r := range homeless {
		p.place(r)
	}
	return true
}

// follow makes the leader of part the one that x tells.
func (p *publisher) follow(part *partition, x *kmsg.MetadataResponseTopicPartition, brokers []kmsg.MetadataResponseBroker, now time.Time) {
	node := x.Leader
	if x.ErrorCode == kerr.LeaderNotAvailable.Code || x.ErrorCode == kerr.ListenerNotFound.Code ||
		!slices.ContainsFunc(brokers, func(b kmsg.MetadataResponseBroker) bool { return b.NodeID == node }) {
		node = noNode
	}
	part.stale = false
	moved := node != part.leader || x.LeaderEpoch > part.epoch
	part.epoch = x.LeaderEpoch
	switch {
	case node == noNode:
		p.lead(part, noNode)
		if part.lost.IsZero() {
			part.lost = now
		}
		why := errNoLeader
		if x.ErrorCode != 0 {
			why = brokerError(x.ErrorCode, nil)
		}
		part.why = messaging.Refused(messaging.ReasonBusy, why)
	case moved:
		p.lead(part, node)
		part.lost, part.why, part.next, part.tries = time.Time{}, nil, time.Time{}, 0
		if s := p.senders[node]; s.away(now) {
			// The cluster has heard from this broker since the client did.
			s.next, s.tries = now, 0
			p.wake(s)
		}
	}
}

// reject fails the messages of t, and those of a moment to come.
func (p *publisher) reject(t *topic, why *messaging.Error, now time.Time) {
	t.refused, t.until = why, now.Add(refusalAge)
	homeless := t.waiting
	homeless = append(homeless, p.disband(t.parts, why.Reason == messaging.ReasonUnknownTopic)...)
	t.waiting, t.parts, t.sticky = nil, nil, nil
	t.tries, t.unknown, t.why = 0, 0, nil
	p.rank(t)
	for _, r := range homeless {
		p.fail(r, why)
	}
}

// disband ends partitions that their topic has no more and returns the messages
// that can go elsewhere. Of a batch that is under way its sender takes care.
func (p *publisher) disband(parts []*partition, void bool) []*record {
	var (
		homeless []*record
		numbered bool
	)
	for _, part := range parts {
		part.gone, part.void = true, void
		p.lead(part, noNode)
		if part.batch != nil && !part.batch.on {
			homeless = append(homeless, p.unpack(part.batch)...)
		}
		homeless = append(homeless, part.queue...)
		part.queue = nil
		numbered = numbered || part.numbers.id == p.id.begin.id && part.numbers.id >= 0
	}
	if numbered {
		// A partition of that name that comes back begins at the first number, which
		// needs an epoch that the broker has not seen.
		p.raise()
	}
	return homeless
}

// unpack ends b, which its broker has not taken, and returns the messages that
// can go again. Those of a batch that a broker may have all the same end with
// what the last request with them met, unless the topic is deleted and the batch
// with it.
func (p *publisher) unpack(b *batch) []*record {
	b.part.batch = nil
	var again []*record
	for _, r := range b.records {
		if r.left || b.maybe && !b.part.void {
			p.fail(r, r.why)
			r.batch = nil
			continue
		}
		r.batch = nil
		again = append(again, r)
	}
	if b.maybe {
		p.restart(b.part)
	}
	return again
}
