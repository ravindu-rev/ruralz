// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// errBehind is the error of a leader without a position that it has a moment later.
var errBehind = errors.New("the leader of the partition has not caught up")

const (
	// fetchWait is how long a broker waits for records before it answers a fetch,
	// and fetchSoon how long it does while a partition is left out that may need more
	// at any time (targets).
	fetchWait = 500 * time.Millisecond
	fetchSoon = 100 * time.Millisecond
	// readCommitted leaves out what is in an open transaction, and has the broker
	// say which ones were rolled back.
	readCommitted = 1
	// rewindTime is how much earlier than the last record that came the consumer
	// goes on where it knows no better place, and how much the clocks of producers
	// may differ from that of a Node (target).
	rewindTime = time.Minute
	// gatherTime is how much longer the consumer waits for the next try of a partition,
	// so that one request has those of all partitions that are due about then (target).
	gatherTime = 50 * time.Millisecond
)

// fetcher reads from one broker what it has of the partitions that it leads, on a
// goroutine of its own: one request at a time. The mutex of the consumer guards it.
type fetcher struct {
	node int32
	stir chan struct{}
	// trouble is why its last request got no answer, heard when a fetch got one over
	// a connection that is there still, and spoke the same for the other requests,
	// which the library sends over another one.
	trouble      trouble
	heard, spoke time.Time
	// rest is until when the broker wants no other fetch.
	rest time.Time
	// take reads the answer to the fetch that is under way, into buf.
	take func(version int16, from *io.LimitedReader) error
	buf  *bufio.Reader
}

// fetch has f work for as long as its broker leads a partition of the Node.
func (c *consumer) fetch(ctx context.Context, f *fetcher) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.toil(ctx, f.stir, func() (func(context.Context), time.Time) { return c.errand(f, cancel) })
}

// errand returns what f does next, or until when it waits. It calls end where f is
// not needed any more.
func (c *consumer) errand(f *fetcher, end func()) (func(context.Context), time.Time) {
	c.mu.Lock()
	defer c.unlock()
	now := c.clk.Now()
	ready, probes, next := c.ready(f, now)
	if next.IsZero() {
		delete(c.fetchers, f.node)
		end()
		return nil, now.Add(time.Hour)
	}
	if at := later(f.rest, f.trouble.next); at.After(now) {
		return nil, at
	}
	if some := filter(ready, (*lane).unsure); len(some) > 0 {
		return c.checking(f, some), time.Time{}
	}
	if some := filter(ready, func(l *lane) bool { return l.step == seeking }); len(some) > 0 || len(probes) > 0 {
		return c.asking(f, some, probes), time.Time{}
	}
	if h := c.haul(ready, now); h != nil && !c.closing {
		return func(ctx context.Context) { c.haulIn(ctx, f, h) }, time.Time{}
	}
	return nil, next
}

// ready returns the lanes that the broker of f leads, in their turn, and the probes, as
// far as nothing keeps them from a request, and the time when that may end for the
// others. Without a time the broker leads nothing.
func (c *consumer) ready(f *fetcher, now time.Time) (lanes []*lane, probes []*probe, next time.Time) {
	waits := func(until time.Time) bool {
		if at := until.Add(gatherTime); until.After(now) && (next.IsZero() || at.Before(next)) {
			next = at
		}
		return until.After(now)
	}
	for _, l := range c.lanes {
		if !l.leaving && l.place().by(f.node) && !waits(l.trouble.next) {
			lanes = append(lanes, l)
		}
	}
	for _, p := range c.probes(f.node) {
		if !waits(p.next) {
			probes = append(probes, p)
		}
	}
	if next.IsZero() && len(lanes)+len(probes) > 0 {
		next = now.Add(time.Hour)
	}
	slices.SortFunc(lanes, inTurn)
	return lanes, probes, next
}

// inTurn orders the lanes of a broker: the one that has waited longest for records
// comes first.
func inTurn(a, b *lane) int { return cmp.Or(cmp.Compare(a.served, b.served), before(a, b)) }

func filter(lanes []*lane, ok func(l *lane) bool) []*lane {
	return slices.DeleteFunc(slices.Clone(lanes), func(l *lane) bool { return !ok(l) })
}

// haul returns a fetch for those of the lanes that need records, or nil where none
// does.
func (c *consumer) haul(lanes []*lane, now time.Time) *haul {
	most, spare := c.room.ahead(now), max(0, c.room.spare(now, false))
	h := &haul{asks: map[spot]*ask{}}
	req := kmsg.NewPtrFetchRequest()
	req.MinBytes, req.IsolationLevel, req.SessionEpoch = 1, readCommitted, -1
	h.req = fetchRequest{FetchRequest: req}
	wait, fresh := fetchWait, false
	var chosen []*lane
	for _, l := range lanes {
		l.low = most / 2
		if l.idle() {
			l.sated = false // There is nothing any more beside which its next record has to fit.
		}
		switch {
		case l.step != reading || l.stands(now, standTime):
		case l.want != nil && !l.want.here:
			wait = fetchSoon
		case l.want.forBatch():
			// Its batch has all the room that is kept for it, and nobody waits for it.
			h.add(l, most, 1)
			req.MaxBytes, req.MaxWaitMillis = 1, 0
			return h.named()
		case l.sated || l.queued >= l.low && !l.idle():
			wait = fetchSoon
		default:
			chosen = append(chosen, l)
			fresh, l.asked = fresh || !l.asked, true
		}
	}
	if fresh {
		wait = 0 // Whether the Node may read a partition is known at once.
	}
	all := int64(0)
	for _, l := range chosen {
		size := min(most-l.queued, max(0, c.room.share-l.held)+spare)
		if l.weight > 1 {
			size = int64(float64(size) / l.weight)
		}
		size = min(max(size, scanBytes), math.MaxInt32)
		h.add(l, most, int32(size))
		all += size
	}
	if len(chosen) == 0 {
		return nil
	}
	req.MaxBytes, req.MaxWaitMillis = int32(min(all, math.MaxInt32)), int32(wait/time.Millisecond)
	return h.named()
}

// add has the fetch ask for the records of l, for about so many bytes of them.
func (h *haul) add(l *lane, most int64, size int32) {
	a := &ask{l: l, want: l.want, era: l.era, next: l.next, most: most}
	if h.first == nil {
		h.first = a
	}
	h.asks[l.spot] = a
	part := kmsg.NewFetchRequestTopicPartition()
	part.Partition, part.CurrentLeaderEpoch, part.FetchOffset, part.PartitionMaxBytes = l.part, l.place().epoch, l.next, size
	i := slices.IndexFunc(h.req.Topics, func(t kmsg.FetchRequestTopic) bool { return t.Topic == l.topic })
	if i < 0 {
		t := kmsg.NewFetchRequestTopic()
		t.Topic, t.TopicID = l.topic, l.feed.id
		i, h.req.Topics = len(h.req.Topics), append(h.req.Topics, t)
	}
	h.req.Topics[i].Partitions = append(h.req.Topics[i].Partitions, part)
}

// named has the answer find the partitions by the IDs of their topics, or has the
// request name the topics where one has no ID.
func (h *haul) named() *haul {
	var none [16]byte
	for _, t := range h.req.Topics {
		if t.TopicID == none {
			h.req.byName = true
			return h
		}
		for _, p := range t.Partitions {
			h.asks[spot{topic: string(t.TopicID[:]), part: p.Partition}] = h.asks[spot{topic: t.Topic, part: p.Partition}]
		}
	}
	return h
}

// haulIn sends the fetch h and takes its answer.
func (c *consumer) haulIn(ctx context.Context, f *fetcher, h *haul) {
	wait := time.Duration(h.req.MaxWaitMillis) * time.Millisecond
	h.sent = c.clk.Now()
	err := c.request(ctx, f, &f.heard, wait, func(ctx context.Context, quiet func(io.Reader) io.Reader) error {
		take := func(version int16, from *io.LimitedReader) error {
			from.R = quiet(from.R)
			in := newIncoming(version, from, f.buf)
			c.take(ctx, h, in)
			return in.err
		}
		c.with(func() { f.take = take })
		defer c.with(func() { f.take = nil })
		_, err := c.net.send(ctx, f.node, h.req)
		switch {
		case h.enough:
			return nil
		case err == nil && h.code != 0:
			return messaging.Refused(messaging.ReasonBusy, brokerError(h.code, nil))
		}
		return err
	})
	c.hauled(f, h, err)
}

// hauled ends the fetch h, which got no answer, or an error for all of it, where err is
// not nil.
func (c *consumer) hauled(f *fetcher, h *haul, err error) {
	c.mu.Lock()
	defer c.unlock()
	now := c.clk.Now()
	if h.enough {
		f.heard = time.Time{} // The client has ended the connection.
	}
	if a := h.first; err == nil && !h.enough && h.wait == 0 && !a.told && c.wants(a) {
		// A broker may leave out those for which the answer has no room, but not this one,
		// unless it holds the Node back, as by a quota. Then its answer has none at all.
		c.trouble(a.l, messaging.Refused(messaging.ReasonBusy, errNotListed))
	}
	for _, a := range h.asks {
		switch {
		case a.want == nil || a.l.want != a.want || !a.want.here:
		case err != nil:
			c.room.again(a.l)
		default:
			c.room.forgo(a.l)
		}
	}
	c.room.advance(now)
	if h.wait > 0 {
		f.rest = now.Add(h.wait)
	}
	if err == nil && !h.brought {
		// A broker without records answers only once the time of the fetch is over.
		f.rest = later(f.rest, h.sent.Add(time.Duration(h.req.MaxWaitMillis)*time.Millisecond))
	}
}

// request has do send one request to the broker of f and wait for its answer, which
// may take the time wait longer than usual. heard is when the broker answered over
// the same connection last. quiet has the time count anew with each part of the
// answer that the client reads, and stop while it reads none.
func (c *consumer) request(ctx context.Context, f *fetcher, heard *time.Time, wait time.Duration, do func(ctx context.Context, quiet func(io.Reader) io.Reader) error) error {
	most := answerTimeout
	c.with(func() {
		if c.clk.Since(*heard) > idleTimeout {
			most = c.net.patience() // There may be no connection.
		}
	})
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := c.clk.AfterFunc(most+wait, func() { cancel(errSlow) })
	defer t.Stop()
	err := late(ctx, do(ctx, func(r io.Reader) io.Reader {
		t.Stop()
		return timed{r: r, t: t}
	}))
	c.mu.Lock()
	defer c.unlock()
	if ctx.Err() != nil && !errors.Is(err, errSlow) {
		return err // The client closes.
	}
	now := c.clk.Now()
	if err != nil {
		*heard = time.Time{}
		c.failed(f, c.failure(ctx, err), now)
		return err
	}
	*heard = now
	if f.trouble.why != nil {
		f.trouble, c.changed = trouble{}, true
	}
	return nil
}

// failed says that the broker of f does not answer now. Another one may lead its
// partitions soon.
func (c *consumer) failed(f *fetcher, why *messaging.Error, now time.Time) {
	f.trouble.meet(why, now, c.rand.Uint64())
	c.changed = true
	c.lookAgain(now)
}

// checking has the leader say how far its log goes that the lanes have read.
func (c *consumer) checking(f *fetcher, lanes []*lane) func(context.Context) {
	req := kmsg.NewPtrOffsetForLeaderEpochRequest()
	req.ReplicaID = noNode
	asked := map[spot]query{}
	for _, l := range lanes {
		part := kmsg.NewOffsetForLeaderEpochRequestTopicPartition()
		part.Partition, part.CurrentLeaderEpoch, part.LeaderEpoch = l.part, l.place().epoch, l.seen
		asked[l.spot] = query{l: l, era: l.era, epoch: l.place().epoch}
		i := slices.IndexFunc(req.Topics, func(t kmsg.OffsetForLeaderEpochRequestTopic) bool { return t.Topic == l.topic })
		if i < 0 {
			t := kmsg.NewOffsetForLeaderEpochRequestTopic()
			t.Topic = l.topic
			i, req.Topics = len(req.Topics), append(req.Topics, t)
		}
		req.Topics[i].Partitions = append(req.Topics[i].Partitions, part)
	}
	return func(ctx context.Context) {
		var resp kmsg.Response
		err := c.request(ctx, f, &f.spoke, 0, func(ctx context.Context, _ func(io.Reader) io.Reader) (err error) {
			resp, err = c.net.send(ctx, f.node, req)
			if tooOld(err) {
				// A broker before 2.1 does not tell a client. It answers, and the
				// lanes go on as they are.
				resp, err = nil, nil
			}
			return err
		})
		if err != nil {
			return
		}
		c.mu.Lock()
		defer c.unlock()
		m, known := resp.(*kmsg.OffsetForLeaderEpochResponse)
		if !known {
			for _, q := range asked {
				if q.valid() {
					q.l.checked = q.epoch
				}
			}
			return
		}
		for _, t := range m.Topics {
			for _, p := range t.Partitions {
				q, ok := asked[spot{topic: t.Topic, part: p.Partition}]
				if !ok || !q.valid() {
					continue
				}
				delete(asked, q.l.spot)
				if p.ErrorCode != 0 {
					c.refused(q.l, p.ErrorCode)
					continue
				}
				c.checked(q.l, q.epoch, p.LeaderEpoch, p.EndOffset)
			}
		}
		c.unsaid(asked)
	}
}

// query is what the consumer asked the leader of a partition.
type query struct {
	l     *lane
	era   int
	epoch int32
}

func (q query) valid() bool { return !q.l.gone && !q.l.leaving && q.l.era == q.era }

// unsaid says that the answer of a broker left these partitions out.
func (c *consumer) unsaid(asked map[spot]query) {
	for _, q := range asked {
		if q.valid() {
			c.trouble(q.l, messaging.Refused(messaging.ReasonBusy, errNotListed))
		}
	}
}

// checked takes the offset at which the log of the new leader ends the epoch of the
// last record that came.
func (c *consumer) checked(l *lane, leader, epoch int32, end int64) {
	if end >= 0 && end < l.next {
		// Work has not seen what waits in the queue.
		c.room.shed(l, l.queued)
		was := l.next
		l.rewind(end)
		if epoch >= 0 {
			l.seen = epoch
		}
		if was > end {
			c.shifted(l, was, end).Warn("a broker lost records of a partition that the group has read; it goes on where the log ends now, and records may come twice")
		}
		if l.unsaved() {
			poke(c.files)
		}
	}
	l.checked = leader
	l.calm()
	c.changed = true
}

// asking has the leader say where the records of the lanes are, and where the
// partitions of the probes end.
func (c *consumer) asking(f *fetcher, lanes []*lane, probes []*probe) func(context.Context) {
	req := kmsg.NewPtrListOffsetsRequest()
	req.ReplicaID, req.IsolationLevel = noNode, readCommitted
	add := func(at spot, epoch int32, when int64) {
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
	asked := map[spot]query{}
	for _, l := range lanes {
		asked[l.spot] = query{l: l, era: l.era}
		add(l.spot, l.place().epoch, l.quest.times[len(l.quest.told)])
	}
	ends := map[spot]*probe{}
	for _, p := range probes {
		if _, ok := asked[p.spot]; !ok {
			ends[p.spot] = p
			add(p.spot, -1, timeOfEnd)
		}
	}
	return func(ctx context.Context) {
		var resp kmsg.Response
		err := c.request(ctx, f, &f.spoke, 0, func(ctx context.Context, _ func(io.Reader) io.Reader) (err error) {
			resp, err = c.net.send(ctx, f.node, req)
			return err
		})
		c.mu.Lock()
		defer c.unlock()
		defer poke(c.files) // It waits for the probes.
		for _, p := range probes {
			p.next = c.clk.Now().Add(askAgain().Pause(1, c.rand.Uint64()))
		}
		m, ok := resp.(*kmsg.ListOffsetsResponse)
		if err != nil || !ok {
			return
		}
		for _, t := range m.Topics {
			for _, p := range t.Partitions {
				at := spot{topic: t.Topic, part: p.Partition}
				if x := ends[at]; x != nil && p.ErrorCode == 0 && p.Offset >= 0 {
					x.end, x.epoch, x.told = p.Offset, p.LeaderEpoch, true
				}
				q, ok := asked[at]
				if !ok || !q.valid() {
					continue
				}
				delete(asked, at)
				switch p.ErrorCode {
				case 0:
					c.told(q.l, p.Offset, p.LeaderEpoch)
				case kerr.UnsupportedForMessageFormat.Code:
					// Records from before Kafka 0.10.1 have no time.
					c.told(q.l, -1, -1)
				default:
					c.refused(q.l, p.ErrorCode)
				}
			}
		}
		c.unsaid(asked)
	}
}

// told takes the answer to the next question of a lane that seeks its position.
func (c *consumer) told(l *lane, offset int64, epoch int32) {
	q := &l.quest
	q.told = append(q.told, offset)
	if offset >= 0 {
		q.epoch = epoch
	}
	if q.seek != seekNear {
		l.calm() // Else near says whether the partition goes on.
	}
	if len(q.told) < len(q.times) {
		return
	}
	c.changed = true
	switch q.seek {
	case seekFirst:
		l.step = reading
		l.begin(max(0, q.told[0]), q.epoch)
	case seekEnd:
		l.step = settling
		l.begin(max(0, q.told[0]), q.epoch)
	case seekSince:
		l.step = settling
		end, since := q.told[0], q.told[1]
		if since >= 0 {
			end = min(end, since)
		}
		l.begin(max(0, end), q.epoch)
	case seekNear:
		l.step = reading
		c.near(l, q.told)
	}
	c.start(l)
	if l.unsaved() {
		poke(c.files)
	}
}

// near goes on at the offset that is nearest to a position that the log does not
// have: at the first one where the log begins behind it, and else, where the log
// ends before it, at the first record since a minute before the last one that came,
// or at the end, or again at the first one where none has come yet.
func (c *consumer) near(l *lane, told []int64) {
	first, end := told[0], told[1]
	was := l.next
	to := max(first, 0)
	switch {
	case was < first:
		l.skip(to)
		c.shifted(l, was, to).Warn("the log of a partition has no record at the position of the group any more; the group goes on at the first one that there is, and did not get those before it")
		return
	case was <= end:
		// The leader had not caught up, as after an election.
		c.trouble(l, messaging.Refused(messaging.ReasonBusy, errBehind))
		return
	case l.stamp >= 0:
		if to = end; len(told) > 2 && told[2] >= 0 {
			to = min(end, told[2])
		}
	}
	c.room.shed(l, l.queued)
	l.rewind(to)
	l.seen = -1
	c.shifted(l, was, to).Warn("the log of a partition ends before the position of the group, since a broker lost records; the group goes on before that, and records may come twice")
}

// shifted is the log for a line about a partition whose position has moved from one offset
// to another.
func (c *consumer) shifted(l *lane, from, to int64) *slog.Logger {
	return c.log.With(
		slog.String(catalog.KeyTopic, l.topic), slog.Int64(catalog.KeyPartition, int64(l.part)),
		slog.Int64(catalog.KeyOffset, from), slog.Int64(catalog.KeyNextOffset, to),
	)
}

// refused takes the error code that the leader of a partition has for it.
func (c *consumer) refused(l *lane, code int16) {
	said := brokerError(code, nil)
	if code == kerr.OffsetOutOfRange.Code && l.step == reading {
		since := int64(-1)
		if l.stamp >= 0 {
			since = l.stamp - rewindTime.Milliseconds()
		}
		l.step, l.quest = seeking, newQuest(seekNear, since)
		return
	}
	switch code {
	case kerr.TopicAuthorizationFailed.Code, kerr.ClusterAuthorizationFailed.Code:
		c.trouble(l, messaging.Refused(messaging.ReasonNotReadable, said))
	case kerr.CorruptMessage.Code:
		c.trouble(l, messaging.Refused(messaging.ReasonDamaged, fmt.Errorf("offset %d: %w", l.next, said)))
	case kerr.UnsupportedCompressionType.Code, kerr.UnsupportedForMessageFormat.Code, kerr.UnsupportedVersion.Code:
		c.trouble(l, messaging.Refused(messaging.ReasonUnsupported, said))
	case kerr.UnknownTopicOrPartition.Code, kerr.UnknownTopicID.Code, kerr.InconsistentTopicID.Code,
		kerr.LeaderNotAvailable.Code, kerr.NotLeaderForPartition.Code, kerr.ReplicaNotAvailable.Code,
		kerr.BrokerNotAvailable.Code, kerr.ListenerNotFound.Code, kerr.FencedLeaderEpoch.Code,
		kerr.UnknownLeaderEpoch.Code, kerr.KafkaStorageError.Code:
		if at := l.feed.at(l.part); at != nil {
			at.stale = true
		}
		c.trouble(l, messaging.Refused(messaging.ReasonBusy, said))
		c.lookAgain(c.clk.Now())
	default:
		c.trouble(l, messaging.Refused(messaging.ReasonBusy, said))
	}
}

// trouble says that the leader of l does not help it now.
func (c *consumer) trouble(l *lane, why *messaging.Error) { c.meet(&l.trouble, why) }
