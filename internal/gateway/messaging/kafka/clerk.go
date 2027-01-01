// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// commitGap is the time between two commits (target).
	commitGap = time.Second
	// renewEvery is how often the group hears its positions again although none has
	// moved (target): a broker before 2.1 forgets one that is a day old. renewSoon is
	// when it does after an answer that did not come: the broker may have taken that
	// commit after a later one.
	renewEvery = time.Hour
	renewSoon  = 10 * time.Second

	// mayBegin is how long after it first saw that somebody has to a Node begins a
	// topic for the group, beginTime how long it waits then for the ends of the
	// partitions, and beginLate after how long it commits them no more. beginAlone is
	// when the other Nodes do not wait for that one any longer (targets).
	mayBegin   = 5 * time.Second
	beginTime  = 4 * time.Second
	beginLate  = beginTime + answerTimeout + time.Second
	beginAlone = mayBegin + beginLate + answerTimeout

	// noteVersion begins every note.
	noteVersion = "ruralz/1"
)

// note is what the group writes down with each of its positions in a topic, so that
// every Node knows later how the group began there.
type note struct {
	// id is the topic's; zero where brokers tell none.
	id [16]byte
	// parts is how many partitions the topic had when the group began there, at that
	// time and at that end of them. A partition that came later begins at its first
	// record.
	parts int32
	at    time.Time
	start v1alpha1.EventStart
}

func (n note) String() string {
	id := "-"
	if n.id != [16]byte{} {
		id = base64.RawURLEncoding.EncodeToString(n.id[:])
	}
	return fmt.Sprintf("%s %s %d %d %s", noteVersion, n.start, n.parts, n.at.UnixMilli(), id)
}

// noteIn returns the note in s, or nil where that is the text of another program.
func noteIn(s *string) *note {
	if s == nil {
		return nil
	}
	f := strings.Split(*s, " ")
	if len(f) != 5 || f[0] != noteVersion {
		return nil
	}
	n := &note{start: v1alpha1.EventStart(f[1])}
	parts, err := strconv.ParseInt(f[2], 10, 32)
	if err != nil {
		return nil
	}
	at, err := strconv.ParseInt(f[3], 10, 64)
	if err != nil {
		return nil
	}
	if f[4] != "-" {
		id, err := base64.RawURLEncoding.DecodeString(f[4])
		if err != nil || len(id) != len(n.id) {
			return nil
		}
		copy(n.id[:], id)
	}
	n.parts, n.at = int32(parts), time.UnixMilli(at)
	return n
}

// of reports whether n may be about the topic with that ID.
func (n *note) of(id [16]byte) bool {
	var none [16]byte
	return n.id == id || n.id == none || id == none
}

// beginning is how the group begins at the end of a topic: one Node reads the ends
// of all of its partitions and commits them in one request. So a partition without a
// position is one that came later, whichever Node gets it.
type beginning struct {
	note note
	ends []*probe
}

// probe is the end of one partition at a beginning.
type probe struct {
	spot
	next  time.Time
	told  bool
	end   int64
	epoch int32
}

// probes returns what the broker has to say for beginnings.
func (c *consumer) probes(node int32) []*probe {
	var all []*probe
	for _, name := range c.names {
		f := c.feeds[name]
		if f.start == nil {
			continue
		}
		for _, p := range f.start.ends {
			if at := f.at(p.part); !p.told && at != nil && at.by(node) {
				all = append(all, p)
			}
		}
	}
	return all
}

// position is what the group has for a partition; offset is -1 for none.
type position struct {
	offset int64
	epoch  int32
	note   *note
}

// found is what the group has for the partitions of a topic, by their number, or why it
// does not say that.
type found struct {
	all []position
	why *messaging.Error
}

// keepBooks reads and commits the positions of the group, one request at a time.
func (c *consumer) keepBooks(ctx context.Context) { c.toil(ctx, c.files, c.paperwork) }

func (c *consumer) paperwork() (func(context.Context), time.Time) {
	c.mu.Lock()
	defer c.unlock()
	now := c.clk.Now()
	next := now.Add(time.Hour)
	if g := &c.group; g.node == noNode || g.gen < 0 || g.syncing {
		return nil, next // The member wakes the clerk.
	}
	if c.filing.next.After(now) {
		return nil, c.filing.next
	}
	// due reports whether the time has come, and else has the clerk wait no longer
	// than that.
	due := func(at time.Time) bool {
		if at.After(now) && at.Before(next) {
			next = at
		}
		return !at.After(now)
	}
	// again is due for what the group did not take or tell of a partition the last time.
	again := func(l *lane) bool { return !l.filing.next.After(now) || due(l.filing.next.Add(gatherTime)) }
	if due(c.renewal) {
		for _, l := range c.lanes {
			l.kept = -1
		}
		c.renewal = now.Add(renewEvery)
	}
	var unsaved []*lane
	hurry := c.closing
	for _, l := range c.lanes {
		if l.unsaved() && again(l) {
			unsaved = append(unsaved, l)
			hurry = hurry || l.leaving || l.step == settling && l.filing.why == nil
		}
	}
	if len(unsaved) > 0 && (due(c.saved.Add(commitGap)) || hurry) {
		return c.commit(unsaved), time.Time{}
	}
	open := map[*feed]bool{}
	for _, l := range c.lanes {
		if l.open() && again(l) {
			open[l.feed] = true
		}
	}
	var some []*feed
	for _, name := range c.names {
		f := c.feeds[name]
		switch {
		case !open[f]:
			f.start = nil
		case f.start != nil:
			if f.start.known() || due(f.start.note.at.Add(beginTime)) {
				return c.begin(f), time.Time{}
			}
		case due(f.due):
			some = append(some, f)
		}
	}
	if len(some) > 0 {
		return c.find(some), time.Time{}
	}
	return nil, next
}

// known reports whether the ends of all partitions are known.
func (b *beginning) known() bool {
	return !slices.ContainsFunc(b.ends, func(p *probe) bool { return !p.told })
}

// saving is a position that the group shall have.
type saving struct {
	spot
	offset int64
	epoch  int32
	note   note
}

// committing returns the request that commits all.
func (c *consumer) committing(all []saving) *kmsg.OffsetCommitRequest {
	req := kmsg.NewPtrOffsetCommitRequest()
	req.Group, req.Generation, req.MemberID = c.set.Group, c.group.gen, c.group.id
	for _, s := range all {
		part := kmsg.NewOffsetCommitRequestTopicPartition()
		part.Partition, part.Offset, part.LeaderEpoch = s.part, s.offset, s.epoch
		if !c.brief {
			part.Metadata = kmsg.StringPtr(s.note.String())
		}
		i := slices.IndexFunc(req.Topics, func(t kmsg.OffsetCommitRequestTopic) bool { return t.Topic == s.topic })
		if i < 0 {
			t := kmsg.NewOffsetCommitRequestTopic()
			t.Topic = s.topic
			i, req.Topics = len(req.Topics), append(req.Topics, t)
		}
		req.Topics[i].Partitions = append(req.Topics[i].Partitions, part)
	}
	return req
}

// commit tells the group how far the lanes are.
func (c *consumer) commit(lanes []*lane) func(context.Context) {
	sent := make(map[spot]*lane, len(lanes))
	all := make([]saving, len(lanes))
	slices.SortFunc(lanes, before)
	for i, l := range lanes {
		sent[l.spot] = l
		all[i] = saving{spot: l.spot, offset: l.done, epoch: l.seen, note: l.feed.note}
	}
	req := c.committing(all)
	return func(ctx context.Context) {
		told := c.committed(ctx, req)
		if told == nil {
			return
		}
		c.mu.Lock()
		defer c.unlock()
		for _, s := range all {
			l, why := sent[s.spot], told[s.spot]
			switch {
			case l.gone:
			case why != nil:
				c.unkept(l, why)
			default:
				if l.filing.why != nil {
					l.filing, c.changed = trouble{}, true
				}
				l.kept = s.offset
				if l.step == settling && !l.unsaved() {
					l.step, c.changed = reading, true
					c.stir(l)
				}
			}
		}
		poke(c.sits) // It may wait for a partition that leaves, and Close for all.
		poke(c.ends)
	}
}

// committed sends req and returns why the group did not take the position of each
// partition, nil for one that it did take. It returns no map where the group took nothing
// because of who the Node is or where it asks.
func (c *consumer) committed(ctx context.Context, req *kmsg.OffsetCommitRequest) map[spot]*messaging.Error {
	resp, err := c.consult(ctx, req)
	c.mu.Lock()
	defer c.unlock()
	now := c.clk.Now()
	c.saved = now
	if err != nil {
		c.renewAt(now.Add(renewSoon))
		c.astray(ctx, &c.filing, err)
		return nil
	}
	told := map[spot]*messaging.Error{}
	for _, t := range req.Topics {
		for _, p := range t.Partitions {
			told[spot{topic: t.Topic, part: p.Partition}] = messaging.Refused(messaging.ReasonBusy, errNotListed)
		}
	}
	for _, t := range resp.(*kmsg.OffsetCommitResponse).Topics { // The answer is always of the request's own kind.
		for _, p := range t.Partitions {
			why := ofTopic(p.ErrorCode)
			switch code := p.ErrorCode; {
			case code == 0, why != nil:
				told[spot{topic: t.Topic, part: p.Partition}] = why
			case code == kerr.OffsetMetadataTooLarge.Code && !c.brief:
				// The cluster allows no note of this size. The group does without.
				c.brief = true
				c.filing.next = now
				return nil
			default:
				// It is the same for all of them.
				c.turnedAway(&c.filing, code, req.Generation)
				return nil
			}
		}
	}
	c.settled(&c.filing)
	return told
}

// renewAt has the clerk commit every position again at that time.
func (c *consumer) renewAt(at time.Time) {
	if at.Before(c.renewal) {
		c.renewal = at
	}
}

// ofTopic returns the error for a code that the group has for one topic alone, or nil for
// one that holds for a whole request.
func ofTopic(code int16) *messaging.Error {
	switch code {
	case kerr.TopicAuthorizationFailed.Code:
		return messaging.Refused(messaging.ReasonNotReadable, brokerError(code, nil))
	case kerr.UnknownTopicOrPartition.Code, kerr.UnknownTopicID.Code, kerr.InvalidCommitOffsetSize.Code:
		return messaging.Refused(messaging.ReasonBusy, brokerError(code, nil))
	}
	return nil
}

// unkept says that the group does not take or tell the position of l because of why. That
// of a partition which leaves is lost then.
func (c *consumer) unkept(l *lane, why *messaging.Error) {
	if l.leaving {
		l.kept = l.done
		return
	}
	c.meet(&l.filing, why)
	c.lookSoon(c.clk.Now())
}

// positions returns the request for the positions of the group in all partitions of
// the feeds.
func (c *consumer) positions(feeds []*feed) *kmsg.OffsetFetchRequest {
	req := kmsg.NewPtrOffsetFetchRequest()
	// A position in an open transaction may change yet.
	req.Group, req.RequireStable = c.set.Group, true
	group := kmsg.NewOffsetFetchRequestGroup()
	group.Group = c.set.Group
	for _, f := range feeds {
		parts := make([]int32, len(f.places))
		for i := range parts {
			parts[i] = int32(i)
		}
		// An older version asks for one group, and the newer ones for some.
		old := kmsg.NewOffsetFetchRequestTopic()
		old.Topic, old.Partitions = f.name, parts
		req.Topics = append(req.Topics, old)
		t := kmsg.NewOffsetFetchRequestGroupTopic()
		t.Topic, t.Partitions = f.name, parts
		group.Topics = append(group.Topics, t)
	}
	req.Groups = append(req.Groups, group)
	return req
}

// located sends req and returns what the group has of each topic, or nil where it
// does not say that now.
func (c *consumer) located(ctx context.Context, req *kmsg.OffsetFetchRequest) map[string]*found {
	var gen int32
	c.with(func() { gen = c.group.gen })
	resp, err := c.consult(ctx, req)
	c.mu.Lock()
	defer c.unlock()
	if err != nil {
		c.astray(ctx, &c.filing, err)
		return nil
	}
	m := resp.(*kmsg.OffsetFetchResponse) // See committed.
	code := m.ErrorCode
	got := make(map[string]*found, len(req.Topics))
	for _, t := range req.Topics {
		x := &found{all: make([]position, len(t.Partitions))}
		for i := range x.all {
			x.all[i].offset = -2 // The answer has to say something of each.
		}
		got[t.Topic] = x
	}
	take := func(topic string, part int32, offset int64, epoch int32, words *string, failed int16) {
		x := got[topic]
		if x == nil || part < 0 || int(part) >= len(x.all) {
			return
		}
		x.all[part] = position{offset: max(offset, -1), epoch: epoch, note: noteIn(words)}
		if why := ofTopic(failed); why != nil {
			x.why = why // The others go on.
		} else if failed != 0 {
			code = failed
		}
	}
	for _, t := range m.Topics {
		for _, p := range t.Partitions {
			take(t.Topic, p.Partition, p.Offset, p.LeaderEpoch, p.Metadata, p.ErrorCode)
		}
	}
	for _, g := range m.Groups {
		if g.ErrorCode != 0 {
			code = g.ErrorCode
		}
		for _, t := range g.Topics {
			for _, p := range t.Partitions {
				take(t.Topic, p.Partition, p.Offset, p.LeaderEpoch, p.Metadata, p.ErrorCode)
			}
		}
	}
	if code != 0 {
		c.turnedAway(&c.filing, code, gen)
		return nil
	}
	for _, x := range got {
		if x.why == nil && slices.ContainsFunc(x.all, func(p position) bool { return p.offset == -2 }) {
			x.why = messaging.Refused(messaging.ReasonBusy, errNotListed)
		}
	}
	c.settled(&c.filing)
	return got
}

// find asks the group where it is in the feeds.
func (c *consumer) find(feeds []*feed) func(context.Context) {
	req := c.positions(feeds)
	ids := make([][16]byte, len(feeds))
	for i, f := range feeds {
		ids[i] = f.id
	}
	return func(ctx context.Context) {
		got := c.located(ctx, req)
		if got == nil {
			return
		}
		c.mu.Lock()
		defer c.unlock()
		for i, f := range feeds {
			switch x := got[f.name]; {
			case f.id != ids[i]: // It is another topic by now.
			case x.why != nil:
				for _, l := range c.open(f) {
					c.unkept(l, x.why)
				}
			default:
				c.placed(f, x.all)
			}
		}
		c.man()
		c.changed = true
	}
}

// begunIn takes the positions of a topic that has been deleted out of all, and returns
// what the group has written down about f, and whether it has begun there.
func begunIn(f *feed, all []position) (n *note, begun bool) {
	for i := range all {
		p := &all[i]
		if p.offset < 0 {
			continue
		}
		begun = true
		switch {
		case p.note == nil:
		case !p.note.of(f.id):
			p.offset = -1
		case n == nil:
			n = p.note
		}
	}
	return n, begun
}

// placed gives the lanes of f that have no position yet the one of the group. Where
// it has none in the topic it begins there. Where it has some, a partition without
// one has come after the beginning, or its end could not be read then.
func (c *consumer) placed(f *feed, all []position) {
	now := c.clk.Now()
	n, begun := begunIn(f, all)
	if !begun {
		c.beginIn(f, int32(len(all)), now) //nolint:gosec // G115: a topic has fewer.
		return
	}
	f.none, f.start = time.Time{}, nil
	if n != nil {
		f.note = *n
	} else if f.note.at.IsZero() {
		f.note = note{id: f.id, at: now, start: v1alpha1.EventStartEarliest}
	}
	for _, l := range c.open(f) {
		l.filing = trouble{}
		switch {
		case int(l.part) >= len(all): // It came after the question.
			f.due = now.Add(askAgain().Pause(1, c.rand.Uint64()))
		case all[l.part].offset >= 0:
			l.step, l.kept = reading, all[l.part].offset
			l.begin(l.kept, all[l.part].epoch)
		case n != nil && n.start == v1alpha1.EventStartLatest && l.part < n.parts:
			l.step, l.quest = seeking, newQuest(seekSince, max(0, n.at.Add(-rewindTime).UnixMilli()))
		default:
			l.step, l.quest = seeking, newQuest(seekFirst, -1)
		}
	}
}

// open reports whether the group has to say where l is. It can for a partition that
// the topic has.
func (l *lane) open() bool { return l.step == unplaced && !l.leaving && l.feed.at(l.part) != nil }

// open returns the lanes of f without a position.
func (c *consumer) open(f *feed) []*lane {
	var all []*lane
	for _, l := range c.lanes {
		if l.feed == f && l.open() {
			all = append(all, l)
		}
	}
	return all
}

// beginIn begins for the group in f, which has n partitions, where it has no
// position at all. The Node with partition 0 does so for all of them, and the others
// wait for it. They begin with their own ones only when that takes so long that it
// cannot be under way any more.
func (c *consumer) beginIn(f *feed, n int32, now time.Time) {
	if f.none.IsZero() {
		f.none = now
	}
	lanes := c.open(f)
	waited := now.Sub(f.none)
	begin := note{id: f.id, parts: n, at: now, start: c.set.Start}
	if f.young {
		// The group is older than the topic.
		begin.start = v1alpha1.EventStartEarliest
	}
	alone := func(s seek) {
		f.note, f.none, f.due = begin, time.Time{}, now
		for _, l := range lanes {
			if l.part < n {
				l.step, l.quest = seeking, newQuest(s, -1)
			}
		}
	}
	switch {
	case c.set.Start != v1alpha1.EventStartLatest || f.young && waited >= beginAlone:
		// Every Node finds the same first record.
		alone(seekFirst)
	case waited >= beginAlone:
		alone(seekEnd)
		// The request of another Node that took its time may still overwrite them.
		c.renewAt(now.Add(renewSoon))
	case waited <= mayBegin && slices.ContainsFunc(lanes, func(l *lane) bool { return l.part == 0 }):
		f.start = &beginning{note: begin}
		for i := range n {
			// The first offset of a new topic is zero.
			f.start.ends = append(f.start.ends, &probe{spot: spot{topic: f.name, part: i}, epoch: -1, told: f.young})
		}
	default:
		f.due = now.Add(askAgain().Pause(3, c.rand.Uint64()))
	}
}

// begin commits the ends of the partitions of f, if the group still has no position
// there.
func (c *consumer) begin(f *feed) func(context.Context) {
	start := f.start
	f.start = nil
	// Whatever comes of it, the group says next where its positions are.
	f.due = c.clk.Now()
	n := start.note
	var all []saving
	for _, p := range start.ends {
		if p.told {
			all = append(all, saving{spot: p.spot, offset: p.end, epoch: p.epoch, note: n})
		}
	}
	look := c.positions([]*feed{f})
	return func(ctx context.Context) {
		got := c.located(ctx, look)
		if got == nil || len(all) == 0 || got[f.name].why != nil {
			return
		}
		var req *kmsg.OffsetCommitRequest
		c.with(func() {
			_, begun := begunIn(f, got[f.name].all)
			if late := c.clk.Since(n.at) > beginLate; !begun && !late && f.id == n.id {
				req = c.committing(all)
			}
		})
		if req == nil {
			return
		}
		told := c.committed(ctx, req)
		c.with(func() {
			for _, l := range c.open(f) {
				if why := told[l.spot]; why != nil {
					c.unkept(l, why) // Else it would begin anew at once.
				}
			}
		})
	}
}

// before orders lanes by their place.
func before(a, b *lane) int {
	if n := strings.Compare(a.topic, b.topic); n != 0 {
		return n
	}
	return int(a.part) - int(b.part)
}

// sorted returns the lanes that the Node has in their order.
func (c *consumer) sorted() []*lane { return slices.SortedFunc(maps.Values(c.lanes), before) }
