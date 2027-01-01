// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"iter"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

const (
	// maxSkip is how many bytes that nobody needs the client reads from an answer
	// (target). Where there are more it ends the connection.
	maxSkip = 1 << 20
	// guessSwell is how many bytes one byte of a compressed batch becomes, until the
	// first one of a partition has shown it (target).
	guessSwell = 4
	// maxCuts is how many answers in a row may have only a part of the first batch
	// of their first partition, which a broker sends whole.
	maxCuts = 3
	// leastRecord is what a record takes in a batch beside its key, its value and its
	// headers.
	leastRecord = 7
)

var (
	// errEnough ends a connection on which the client needs nothing any more of what
	// comes.
	errEnough = errors.New("the client needs no more of the answer")
	errHuge   = errors.New("the batch does not fit")
)

// ask is one partition of a fetch.
type ask struct {
	l *lane
	// want is the room that is kept for it; nil for none.
	want *want
	// era and next are those of the lane that the next records have to follow.
	era  int
	next int64
	// undone are the transactions that were rolled back, which take room of l.
	undone undone
	room   int64
	// most is how much the lane may have in its queue.
	most int64
	// told says that the answer has the partition.
	told bool
}

// haul is a fetch and its answer.
type haul struct {
	req  fetchRequest
	asks map[spot]*ask
	// first is the partition of which the broker sends at least one batch whole.
	first *ask
	// enough says that the client has ended the connection before the end of the
	// answer, since it needed no more of it.
	enough bool
	// wait is how long the broker wants the client to wait then, and code the one
	// that holds for the whole answer.
	wait time.Duration
	code int16
	// sent is when the client sent the fetch, and brought says that the answer has
	// records, or an error code of a partition.
	sent    time.Time
	brought bool
}

// timed reads from r and has t run only while it waits for that.
type timed struct {
	r io.Reader
	t clock.Timer
}

func (p timed) Read(b []byte) (int, error) {
	p.t.Reset(answerTimeout)
	defer p.t.Stop()
	return p.r.Read(b)
}

// press unpacks one batch at a time, for all brokers of a consumer.
type press struct {
	// set is that of the consumer, which is told of a panic.
	set *messaging.Connection

	mu sync.Mutex
	u  *unpacker
}

// unpack returns src unpacked, in n bytes at most. A panic of it is an error of the
// batch.
func (p *press) unpack(c codec, src []byte, n int64) (data []byte, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.u == nil {
		p.u = &unpacker{}
	}
	defer goroutine.Catch(func(f goroutine.Fault) {
		// Nobody knows what state it is in.
		p.u, err = nil, p.set.Panicked(f)
	})
	return p.u.unpack(c, make([]byte, 0, n), src)
}

func (p *press) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.u != nil {
		p.u.close()
	}
}

// take reads the answer to h, on a goroutine of the library, as far as there is
// room for its records, and gives those to their partitions.
func (c *consumer) take(ctx context.Context, h *haul, in *incoming) {
	// a is the partition whose records come next, or nil where nobody needs them.
	var a *ask
	done := func() {
		if a != nil {
			c.redo(a)
			a = nil
		}
	}
	// The answer may end anywhere, between a partition and its records too.
	defer done()
	h.wait, h.code = in.each(func(p *portion) []rolled {
		done()
		at := spot{topic: p.topic, part: p.part}
		if in.version >= nameless {
			at.topic = string(p.id[:])
		}
		x := h.asks[at]
		if x == nil {
			return nil
		}
		x.told = true
		h.brought = h.brought || p.code != 0
		if !c.answered(x, p.code, p.end) {
			return nil
		}
		to := c.undo(x, p.rolled)
		if int64(len(to)) == p.rolled {
			a = x
		}
		return to
	}, func(_ *portion, size int64) {
		h.brought = h.brought || size > 0
		if a == nil {
			h.skip(in, size)
			return
		}
		c.entries(ctx, h, in, a, size)
		done()
	})
}

// skip drops n bytes of an answer.
func (h *haul) skip(in *incoming, n int64) {
	if n > maxSkip {
		h.enough = true
		in.fail(errEnough)
		return
	}
	in.skip(n)
}

// entries reads the records that an answer has of one partition.
func (c *consumer) entries(ctx context.Context, h *haul, in *incoming, a *ask, size int64) {
	for rest := size; rest > 0 && in.err == nil; {
		p := in.peek(int(min(rest, headerBytes)))
		if in.err != nil {
			return
		}
		hd, err := headOf(p, rest)
		if err != nil {
			if !errors.Is(err, errCutOff) || rest == size && a == h.first && c.cutOff(a) {
				c.damaged(a, err)
			}
			h.skip(in, rest)
			return
		}
		left := in.left()
		more := c.entry(ctx, in, a, hd)
		rest -= hd.size
		if !more && in.err == nil {
			// The entry may be there still, or a part of it.
			h.skip(in, rest+hd.size-(left-in.left()))
			return
		}
	}
}

// entry reads the next entry, and returns false where the partition needs no more
// of the answer.
func (c *consumer) entry(ctx context.Context, in *incoming, a *ask, hd *head) bool {
	switch {
	case hd.last < a.next:
		in.skip(hd.size)
		return true
	case hd.control && hd.size <= scanBytes:
		sum := hd.begun(in)
		body := make([]byte, hd.size-hd.begin)
		in.read(body)
		if !c.whole(in, a, crc32.Update(sum, hd.table(), body), hd) {
			return false
		}
		a.undone = a.undone.end(hd, body)
		return c.passed(a, hd)
	case hd.control, hd.magic == 2 && hd.count == 0, a.undone.has(hd):
		sum := hd.begun(in)
		return c.whole(in, a, in.sum(sum, hd.table(), hd.size-hd.begin), hd) && c.passed(a, hd)
	}
	p := c.claim(ctx, in, a, hd)
	if p == nil {
		return false
	}
	defer c.give(a.l, p)
	sum := hd.begun(in)
	body := make([]byte, hd.size-hd.begin)
	in.read(body)
	if !c.whole(in, a, crc32.Update(sum, hd.table(), body), hd) {
		return false
	}
	claimed := p.size()
	if hd.codec != uncompressed {
		var err error
		if body, err = c.unpack(a, hd, p, body); err != nil {
			c.damaged(a, fmt.Errorf("offset %d: %w", hd.first, err))
		}
		if body == nil {
			return false
		}
		claimed = max(claimed, allocated(hd.size-hd.begin)+p.size())
	}
	return c.stock(ctx, in, &load{a: a, hd: hd, data: body, p: p, claimed: claimed, from: a.next})
}

// begun takes the head from in and returns its part of the checksum.
func (h *head) begun(in *incoming) uint32 {
	return crc32.Update(0, h.table(), in.take(int(h.begin))[h.from:])
}

// whole reports whether the entry came as the producer sent it.
func (c *consumer) whole(in *incoming, a *ask, sum uint32, hd *head) bool {
	if in.err == nil && sum != hd.sum {
		c.damaged(a, fmt.Errorf("offset %d: %w", hd.first, errChecksum))
	}
	return in.err == nil && sum == hd.sum
}

// claim returns the room for the entry and for what it becomes, as far as it is
// known. It waits for the batches that have that room now, and returns nil where the
// partition has to get in line, or the batch never fits.
func (c *consumer) claim(ctx context.Context, in *incoming, a *ask, hd *head) *parcel {
	p, t := c.turn(a, hd)
	if t == nil {
		return p
	}
	return c.comes(ctx, in, t)
}

// comes waits for t and returns its room, or nil where the client closes before that.
func (c *consumer) comes(ctx context.Context, in *incoming, t *turn) *parcel {
	select {
	case <-t.here:
		return &parcel{near: t.n}
	case <-ctx.Done():
		in.fail(context.Cause(ctx))
		c.mu.Lock()
		defer c.unlock()
		c.room.quit(t)
		return nil
	}
}

func (c *consumer) turn(a *ask, hd *head) (*parcel, *turn) {
	c.mu.Lock()
	defer c.unlock()
	l := a.l
	if !c.wants(a) {
		return nil, nil
	}
	size := hd.size - hd.begin
	n := allocated(size)
	if l.huge == hd.first || n > c.room.limit() {
		c.huge(l, hd)
		return nil, nil
	}
	if most := c.room.limit(); hd.codec != uncompressed {
		n = min(n+allocated(l.swells(size, most)), most)
	}
	p, t := c.room.claim(l, n)
	if p == nil && t == nil {
		c.queueUp(l, n, true)
	}
	return p, t
}

// swells returns how many bytes n compressed ones become, as the last batch did, and not
// more than most.
func (l *lane) swells(n, most int64) int64 {
	swell := l.swell
	if swell == 0 {
		swell = guessSwell
	}
	// More than most may be more than an int64 has.
	if all := swell * float64(n); all < float64(most) {
		return int64(all)
	}
	return most
}

// sizes returns how much room a batch gets for its records, one try after the other, which
// is known to become first bytes, and most at most: as many as that, then twice as many each
// time, and most in the end. Where largest lies between two of them, it comes before the
// larger one. Each is larger than the one before it, and the first one is one byte at least,
// whatever these numbers are.
func sizes(first, largest, most int64) iter.Seq[int64] {
	return func(yield func(n int64) bool) {
		most = max(1, most)
		for n := min(max(1, first), most); yield(n) && n < most; {
			next := most
			if n <= most/2 {
				next = 2 * n
			}
			if n < largest && largest < next {
				next = largest
			}
			n = next
		}
	}
}

// give gives the room of a batch back.
func (c *consumer) give(l *lane, p *parcel) {
	c.mu.Lock()
	defer c.unlock()
	c.room.resize(l, p, 0)
	c.room.advance(c.clk.Now())
}

// unpack returns the records of a batch unpacked, and makes p their room. It returns nil
// where the partition has to get in line for that room, or stops since there is never so
// much, and an error for a damaged batch.
func (c *consumer) unpack(a *ask, hd *head, p *parcel, body []byte) ([]byte, error) {
	src, err := hd.packed(body)
	if err != nil {
		return nil, err
	}
	n, most, err := unpackedSize(hd.codec, src)
	if err != nil {
		return nil, err
	}
	packed := allocated(int64(len(body)))
	// largest is what ever fits beside the batch as it came, which may be nothing.
	largest := within(c.room.limit() - packed)
	if n == 0 {
		c.with(func() { n = min(max(a.l.swells(int64(len(src)), largest), headerBytes), largest) })
	}
	// Each round tries more than the one before it, or none follows: sizes has no other ones,
	// whatever the batch tells of itself and however little room there is. So a batch whose
	// records do not fit ends in grow as one that is too large where the room is the bound,
	// and behind the loop as a damaged one where that is all that its codec could make of it.
	for n := range sizes(n, largest, most) {
		if !c.grow(a, hd, p, packed+allocated(n)) {
			return nil, nil
		}
		data, err := c.press.unpack(hd.codec, src, n)
		switch {
		case err == nil:
			c.with(func() {
				a.l.swell = max(1, float64(len(data))/float64(max(1, len(src))))
				c.room.resize(a.l, p, allocated(n))
			})
			return data, nil
		case !errors.Is(err, errFull):
			return nil, err
		}
	}
	return nil, fmt.Errorf("%w than it says", errFull)
}

// grow makes p the room of n bytes, or has the partition get in line for as much.
func (c *consumer) grow(a *ask, hd *head, p *parcel, n int64) bool {
	c.mu.Lock()
	defer c.unlock()
	switch {
	case !c.wants(a):
	case n > c.room.limit():
		c.huge(a.l, hd)
	case c.room.resize(a.l, p, n):
		return true
	default:
		c.queueUp(a.l, n, true)
	}
	return false
}

// load is a batch whose records go into the queue of their partition.
type load struct {
	a  *ask
	hd *head
	// data has the records, in the room p, and claimed is the most that the batch had of
	// the room.
	data    []byte
	p       *parcel
	claimed int64
	// items are the records that have got room for the queue. They take cost of it and
	// have bytes of the batch, and from is the offset behind them.
	items       []*item
	cost, bytes int64
	from        int64
	// full says that there is no room now for what is left of the batch.
	full bool
}

// stock puts the records of b into the queue of their partition, as far as there is room
// for them. It returns false where the partition needs no more.
func (c *consumer) stock(ctx context.Context, in *incoming, b *load) bool {
	err := b.hd.each(b.data, func(r *raw) bool {
		if r.offset < b.a.next {
			return true
		}
		it := c.admit(ctx, in, b, r)
		if it == nil {
			b.full = true
			return false
		}
		it.from, it.next = b.from, r.offset+1
		b.from = it.next
		b.cost += it.cost
		b.bytes += int64(r.bytes()) + int64(r.more) + leastRecord
		b.items = append(b.items, it)
		return !b.full
	})
	if !b.full {
		b.from = b.hd.last + 1
	}
	return c.arrived(b, err) && !b.full
}

// way is how a record comes out of its batch.
type way uint8

const (
	// stays: it does not, since there is no room for it.
	stays way = iota
	// takes: it takes the bytes of the batch over.
	takes
	// copied: it gets bytes of its own beside the batch.
	copied
	// swapped: it gets bytes of its own in the part for batches, and then the room that
	// the batch had.
	swapped
)

// admit returns r with room for the queue, or nil where there is none.
func (c *consumer) admit(ctx context.Context, in *incoming, b *load, r *raw) *item {
	it, how := c.reserve(b, r)
	switch how {
	case stays, takes:
	case copied:
		it.raw = r.own()
	case swapped:
		var t *turn
		c.with(func() { t = c.room.turn(it.cost) })
		p := c.comes(ctx, in, t)
		if p == nil {
			return nil
		}
		it.raw = r.own()
		c.with(func() { c.room.swap(b.a.l, b.p, p) })
		b.full = true // The batch has no room any more.
	}
	return it
}

// reserve gives r its room. Where there is none beside the batch for a record that Work
// waits for, the batch makes room for it, or the partition gets in line for both. Work
// may have a record for an hour, so it has the bytes of the whole batch only if it is
// half of that, or where nothing else does.
func (c *consumer) reserve(b *load, r *raw) (*item, way) {
	c.mu.Lock()
	defer c.unlock()
	l, m := b.a.l, c.room
	if !c.wants(b.a) {
		return nil, stays
	}
	bare, own, size := r.cost(l.topic), allocated(int64(r.bytes())), b.p.size()
	whole := bare + own
	first := len(b.items) == 0 && l.idle() // Work waits for it.
	if !first && l.queued+b.cost+whole > b.a.most {
		return nil, stays
	}
	it := &item{raw: *r, round: l.round, cost: whole}
	take := func() bool {
		if size == 0 || !m.keep(l, b.p, bare) {
			return false
		}
		it.cost = size + bare
		return true
	}
	if 2*own >= size && take() {
		return it, takes
	}
	if m.fits(l, whole) || m.reclaim(whole, c.clk.Now(), false) && m.fits(l, whole) {
		m.hold(l, whole)
		return it, copied
	}
	if !first {
		return nil, stays
	}
	need, alone, swaps := whole, true, whole <= min(m.part, size)
	switch {
	case !l.want.forBatch() && b.claimed <= m.part:
		alone = false // The part for batches has room for the batch.
	case swaps && b.p.near == 0:
		return it, swapped
	case swaps:
		// Two batches that wait for that part and have some of it could wait for each
		// other. So the batch has to be in the common part, all of it.
		need = b.claimed
	default:
		if need = max(b.claimed, size+whole); need > m.limit() {
			if take() {
				return it, takes
			}
			need = max(b.claimed, size+bare)
		}
	}
	if need > m.limit() {
		c.huge(l, b.hd)
	} else {
		c.queueUp(l, need, alone)
	}
	return nil, stays
}

// arrived puts the records of b that have room into the queue of their partition, or
// drops them where err says that the batch is damaged.
func (c *consumer) arrived(b *load, err error) bool {
	c.mu.Lock()
	defer c.unlock()
	a, l := b.a, b.a.l
	if !c.wants(a) || err != nil {
		c.release(l, b.cost)
		if err != nil && c.wants(a) {
			c.stuck(l, messaging.Refused(messaging.ReasonDamaged, fmt.Errorf("offset %d: %w", b.hd.first, err)))
		}
		return false
	}
	l.queue = append(l.queue, b.items...)
	l.queued += b.cost
	if n := len(b.items); n > 0 {
		l.stamp = b.items[n-1].at
		l.weight = float64(b.cost) / float64(b.bytes) * float64(len(b.data)) / float64(b.hd.size)
	}
	if b.from <= b.hd.last && l.queued < a.most/2 && !l.idle() {
		l.sated = true // It is the next record that does not fit beside them.
	}
	if b.from > a.next {
		c.moved(a, b.hd, b.from)
	}
	return true
}

// passed moves the position past an entry without a record for Work.
func (c *consumer) passed(a *ask, hd *head) bool {
	c.mu.Lock()
	defer c.unlock()
	if !c.wants(a) {
		return false
	}
	c.moved(a, hd, hd.last+1)
	return true
}

// moved says that the partition has gone on to next with a good entry.
func (c *consumer) moved(a *ask, hd *head, next int64) {
	l := a.l
	l.pass(next)
	a.next = next
	l.seen = max(l.seen, hd.epoch)
	l.huge, l.cuts = -1, 0
	c.serves++
	l.served = c.serves
	if l.trouble.why != nil {
		l.calm()
		c.changed = true
	}
	c.start(l)
	if l.unsaved() {
		poke(c.files)
	}
}

// wants reports whether the lane still waits for what follows a.next.
func (c *consumer) wants(a *ask) bool {
	l := a.l
	return !c.closing && !l.leaving && !l.gone && l.step == reading && l.era == a.era && l.next == a.next
}

// answered takes the error code of a partition and where its log ends, and returns
// whether its records are of use.
func (c *consumer) answered(a *ask, code int16, end int64) bool {
	c.mu.Lock()
	defer c.unlock()
	l := a.l
	if !c.wants(a) {
		return false
	}
	if code != 0 {
		c.refused(l, code)
		return false
	}
	l.ends(end, c.clk.Now())
	if l.trouble.why != nil && !l.stuck {
		l.calm()
		c.changed = true
	}
	if !l.flows {
		l.flows, c.changed = true, true
	}
	return true
}

// undo returns the room for n transactions that were rolled back, or none where the
// partition has to get in line for that.
func (c *consumer) undo(a *ask, n int64) undone {
	if n == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.unlock()
	size := allocated(rolledBytes * n)
	switch l := a.l; {
	case size > c.room.limit():
		c.stuck(l, messaging.Refused(messaging.ReasonBatch, fmt.Errorf("offset %d: %d transactions that were rolled back", l.next, n)))
		return nil
	case !c.room.fits(l, size):
		c.queueUp(l, size, false)
		return nil
	default:
		c.room.hold(l, size)
		a.room, a.undone = size, make(undone, n)
		return a.undone
	}
}

// redo gives the room of the transactions back.
func (c *consumer) redo(a *ask) {
	if a.room == 0 {
		return
	}
	c.mu.Lock()
	defer c.unlock()
	c.release(a.l, a.room)
	a.room, a.undone = 0, nil
}

// release gives back what n bytes of records of l took.
func (c *consumer) release(l *lane, n int64) {
	c.room.hold(l, -n)
	if l.gone && l.held == 0 {
		c.room.settle()
	}
	c.room.advance(c.clk.Now())
}

// queueUp has l wait for the room of n bytes. While it has records it does not need
// that yet.
func (c *consumer) queueUp(l *lane, n int64, alone bool) {
	if !l.idle() {
		l.sated = true
		return
	}
	now := c.clk.Now()
	c.room.wait(l, n, alone, now)
	c.room.advance(now)
}

// cutOff counts an answer with only a part of the batch that it begins with, and
// returns true once the broker will not send more.
func (c *consumer) cutOff(a *ask) bool {
	c.mu.Lock()
	defer c.unlock()
	if c.wants(a) {
		a.l.cuts++
	}
	return a.l.cuts >= maxCuts
}

// damaged stops the partition at a batch that the consumer cannot read.
func (c *consumer) damaged(a *ask, why error) {
	c.mu.Lock()
	defer c.unlock()
	if l := a.l; c.wants(a) {
		c.stuck(l, messaging.Refused(messaging.ReasonDamaged, why))
	}
}

// huge stops l at a batch that never fits.
func (c *consumer) huge(l *lane, hd *head) {
	l.huge = hd.first
	c.stuck(l, messaging.Refused(messaging.ReasonBatch, fmt.Errorf("offset %d: %w in %d bytes, as it comes and unpacked", hd.first, errHuge, c.room.limit())))
}

// stuck stops l at its position because of why. It tries again later.
func (c *consumer) stuck(l *lane, why *messaging.Error) {
	c.room.forgo(l)
	c.meet(&l.trouble, why)
	l.stuck = true
}
