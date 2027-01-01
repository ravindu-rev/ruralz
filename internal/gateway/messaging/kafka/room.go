// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"slices"
	"time"
)

const (
	// standTime is how long Work has a record before its partition counts as one
	// that stands still (target), and mostPatience the longest time that a batch in
	// line waits for the room of such a record rather than let others take it.
	standTime    = 5 * time.Second
	mostPatience = time.Minute
)

// room is Subscription.MaxFetchBytes, and who has how much of it. It is in three
// parts:
//
//   - An eighth is for the records of the partitions. Each has an equal share of
//     it that nobody else gets, so no partition with small records waits for
//     another one.
//   - An eighth is for the batches on their way, as they came and unpacked. They
//     take what they need of it in turn and have it for as long as it takes to read
//     a batch from the connection and its records from the batch.
//   - The common part is the rest. The partitions read ahead into it, and it has
//     the records that are larger than a share and the batches that are larger than
//     the part for them. Where it has no room for one of those, its partition gets
//     in line, holds nothing meanwhile, and reads the batch once there is room.
//
// So a batch fits if it takes at most the common part, as it came and unpacked. The
// mutex of the consumer guards a room.
type room struct {
	all, part int64
	// lanes are the partitions that hold records or may. Those that the Node has
	// have a share.
	lanes []*lane
	share int64
	// held is what all of them hold, and over what of it lies beyond the shares.
	held, over int64
	// coming is what the batches have of the part for them, and extra what they have
	// of the common one. granted is the room there that is kept for the first lanes
	// of the line.
	coming, extra, granted int64
	// queue are the batches that wait for their part, and line the lanes that wait
	// for the common one, the one that has waited longest first. promised says that
	// the next of them gets all that comes free there.
	queue    []*turn
	line     []*lane
	promised bool
	// able reports whether the consumer could fetch for a lane now, and ready is
	// told that there is room for what it waits for.
	able  func(l *lane) bool
	ready func(l *lane)
}

// turn is the wait of a batch for its room; here is closed once it has that.
type turn struct {
	n    int64
	here chan struct{}
}

// want is room of the common part that a lane needs to go on.
type want struct {
	// n is how much it is: for a batch that the lane has to fetch alone, or else for
	// its next record. since is when the lane began to wait.
	n     int64
	alone bool
	since time.Time
	// here says that the lane is not in line any more, and grant is what is left of
	// the room that is kept for it then.
	here  bool
	grant int64
}

// parcel is the room of a batch on its way, of the part for batches and of the
// common one.
type parcel struct{ near, far int64 }

func (p *parcel) size() int64 { return p.near + p.far }

func newRoom(all int64, able func(l *lane) bool, ready func(l *lane)) *room {
	return &room{all: all, part: all / 8, able: able, ready: ready}
}

// limit is the largest batch that fits.
func (m *room) limit() int64 { return m.all - 2*m.part }

// used is what records and batches take.
func (m *room) used() int64 { return m.held + m.coming + m.extra }

// left is what nobody has, other than the part for the batches.
func (m *room) left() int64 { return m.all - m.part - m.held - m.extra - m.granted }

// free is what nobody has of the common part.
func (m *room) free() int64 { return min(m.left(), m.limit()-m.over-m.extra-m.granted) }

// beyond returns what l holds beyond its share, if it held n.
func (m *room) beyond(l *lane, n int64) int64 {
	if l.gone {
		return n
	}
	return max(0, n-m.share)
}

// add counts l among the lanes, and settle gives them their shares after some came
// or are gone.
func (m *room) add(l *lane) { m.lanes = append(m.lanes, l) }

func (m *room) settle() {
	m.lanes = slices.DeleteFunc(m.lanes, func(l *lane) bool { return l.gone && l.held == 0 })
	var n int64
	for _, l := range m.lanes {
		if !l.gone {
			n++
		}
	}
	m.share = m.part / max(1, n)
	m.over = 0
	for _, l := range m.lanes {
		m.over += m.beyond(l, l.held)
	}
	if m.free() < 0 {
		// The ones that came need their shares.
		for _, l := range m.lanes {
			m.shed(l, m.beyond(l, l.held))
		}
	}
}

// fits reports whether l may hold n more bytes.
func (m *room) fits(l *lane, n int64) bool {
	own := min(l.want.kept(), n)
	if n-own > m.left() {
		return false
	}
	more := m.beyond(l, l.held+n) - m.beyond(l, l.held) - own
	return more <= 0 || !m.promised && more <= m.free()
}

// hold counts n more bytes that l holds, or fewer where n is less than zero.
func (m *room) hold(l *lane, n int64) {
	if n > 0 {
		m.spend(l.want, min(l.want.kept(), n))
	}
	m.over += m.beyond(l, l.held+n) - m.beyond(l, l.held)
	l.held += n
	m.held += n
}

// kept returns what is kept for the lane of w, which may be nil.
func (w *want) kept() int64 {
	if w == nil {
		return 0
	}
	return w.grant
}

// spend takes n bytes from what is kept for w, or gives it some back.
func (m *room) spend(w *want, n int64) {
	if w != nil {
		w.grant -= n
		m.granted -= n
	}
}

// shed drops records from the end of l's queue until it has dropped n bytes or has
// none left. They are read again later.
func (m *room) shed(l *lane, n int64) {
	if n <= 0 || len(l.queue) == 0 {
		return
	}
	i := len(l.queue)
	var dropped int64
	for i > 0 && dropped < n {
		i--
		dropped += l.queue[i].cost
	}
	l.cut(i)
	l.queued -= dropped
	m.hold(l, -dropped)
}

// ahead returns how many bytes of records a partition that goes on may have in its
// queue: half of all, divided among those that go on.
func (m *room) ahead(now time.Time) int64 {
	var n int64
	for _, l := range m.lanes {
		if !l.gone && !l.stands(now, standTime) {
			n++
		}
	}
	return m.all / 2 / max(1, n)
}

// dead returns a function that says how much room of the common part a lane has for
// records that only wait in its queue: all of it for a partition that stands still,
// and else what lies beyond the bytes that ahead allows, or for a batch in line all
// of it too.
func (m *room) dead(now time.Time, inLine bool) func(l *lane) int64 {
	most := m.ahead(now)
	return func(l *lane) int64 {
		keep := most
		if inLine || l.stands(now, standTime) {
			keep = 0
		}
		return min(max(0, l.queued-keep), m.beyond(l, l.held))
	}
}

// spare is what of the common part is free or would be after reclaim.
func (m *room) spare(now time.Time, inLine bool) int64 {
	dead, all := m.dead(now, inLine), m.free()
	for _, l := range m.lanes {
		all += dead(l)
	}
	return all
}

// reclaim drops records that only wait in a queue until n bytes of the common part
// are free, those of partitions that stand still first. It drops nothing and returns
// false where that does not do.
func (m *room) reclaim(n int64, now time.Time, inLine bool) bool {
	if m.spare(now, inLine) < n {
		return false
	}
	dead := m.dead(now, inLine)
	for _, standing := range []bool{true, false} {
		for _, l := range m.lanes {
			if m.free() < n && l.stands(now, standTime) == standing {
				m.shed(l, min(dead(l), n-m.free()))
			}
		}
	}
	return m.free() >= n
}

// claim gives a batch of l n bytes, at once or with its turn. Without either l has to
// get in line.
func (m *room) claim(l *lane, n int64) (*parcel, *turn) {
	switch {
	case l.want.forBatch() && n <= l.want.grant:
		m.spend(l.want, n)
		m.extra += n
		return &parcel{far: n}, nil
	case n <= m.part:
		return nil, m.turn(n)
	case !m.promised && n <= m.free():
		m.extra += n
		return &parcel{far: n}, nil
	}
	return nil, nil
}

// forBatch reports whether w, which may be nil, has room for a batch that the lane
// fetches alone.
func (w *want) forBatch() bool { return w != nil && w.alone && w.here }

// turn has n bytes wait for their turn in the part for batches, which may come at once.
func (m *room) turn(n int64) *turn {
	t := &turn{n: n, here: make(chan struct{})}
	m.queue = append(m.queue, t)
	m.serve()
	return t
}

// quit ends the wait of t, which may be over already.
func (m *room) quit(t *turn) {
	if i := slices.Index(m.queue, t); i >= 0 {
		m.queue = slices.Delete(m.queue, i, i+1)
	} else {
		m.coming -= t.n
	}
	m.serve()
}

// serve gives the batches that wait what has come free of their part.
func (m *room) serve() {
	for len(m.queue) > 0 && m.coming+m.queue[0].n <= m.part {
		t := m.queue[0]
		m.queue = slices.Delete(m.queue, 0, 1)
		m.coming += t.n
		close(t.here)
	}
}

// resize makes p one of n bytes, for a batch of l. It waits for nobody: two batches
// that hold something and wait for more could wait for each other.
func (m *room) resize(l *lane, p *parcel, n int64) bool {
	more := n - p.size()
	switch {
	case more <= 0:
		far := min(p.far, -more)
		p.far -= far
		p.near += more + far
		m.leave(l, -more-far, far)
		m.serve()
	case l.want.forBatch() && more <= l.want.grant:
		m.spend(l.want, more)
		p.far += more
		m.extra += more
	case m.coming+more <= m.part:
		p.near += more
		m.coming += more
	case !m.promised && more <= m.free():
		p.far += more
		m.extra += more
	default:
		return false
	}
	return true
}

// leave takes near and far from what the batches have. What is kept for a batch of l
// stays with l, since its record may need it.
func (m *room) leave(l *lane, near, far int64) {
	m.coming -= near
	m.extra -= far
	if l.want.forBatch() {
		m.spend(l.want, -far)
	}
}

// keep makes the room of p that of a record of l, which takes beside bytes more, and
// returns false where l may not hold as much.
func (m *room) keep(l *lane, p *parcel, beside int64) bool {
	m.leave(l, p.near, p.far)
	if !m.fits(l, p.size()+beside) {
		m.leave(l, -p.near, -p.far)
		return false
	}
	m.hold(l, p.size()+beside)
	*p = parcel{}
	m.serve()
	return true
}

// swap gives the room p of a batch of l back, and has a record from it take as much of
// that as its copy had of the part for batches meanwhile.
func (m *room) swap(l *lane, p, copied *parcel) {
	m.leave(l, p.near, p.far)
	m.coming -= copied.near
	m.hold(l, copied.near)
	*p, *copied = parcel{}, parcel{}
	m.serve()
}

// wait puts l in line for n bytes of the common part: for a batch that it has to
// fetch alone, or else for its next record. One that has waited already, for less
// than it needs, keeps its place.
func (m *room) wait(l *lane, n int64, alone bool, now time.Time) {
	since := now
	if l.want != nil {
		since = l.want.since
	}
	m.forgo(l)
	l.want = &want{n: n, alone: alone, since: since}
	m.enqueue(l)
}

func (m *room) enqueue(l *lane) {
	i, _ := slices.BinarySearchFunc(m.line, l, func(a, b *lane) int {
		if a.want.since.After(b.want.since) {
			return 1
		}
		return -1 // Behind those that came at the same time.
	})
	m.line = slices.Insert(m.line, i, l)
}

// forgo ends the wait of l, and gives up what is kept for it.
func (m *room) forgo(l *lane) {
	if i := slices.Index(m.line, l); i >= 0 {
		m.line = slices.Delete(m.line, i, i+1)
	}
	m.spend(l.want, l.want.kept())
	l.want = nil
}

// again puts l back in line, which could not use what is kept for it.
func (m *room) again(l *lane) {
	m.spend(l.want, l.want.grant)
	l.want.here = false
	m.enqueue(l)
}

// advance keeps room for the lanes in line, the first one first, as far as they can
// use it now. One whose room will come free gets all that does from then on. One
// that has to wait for a record that stays with Work lets the others pass, later the
// longer it has waited.
func (m *room) advance(now time.Time) {
	for _, l := range m.lanes {
		if l.want != nil && l.want.here && !m.able(l) {
			m.again(l)
		}
	}
	m.promised = false
	for i := 0; i < len(m.line); {
		l := m.line[i]
		w := l.want
		switch {
		case !m.able(l):
		case m.free() >= w.n || m.reclaim(w.n, now, true):
			m.line = slices.Delete(m.line, i, i+1)
			w.here, w.grant = true, w.n
			m.granted += w.n
			m.ready(l)
			continue
		case w.n <= m.limit()-m.stays(now, min(max(now.Sub(w.since), standTime), mostPatience)):
			m.promised = true
			return
		}
		i++
	}
}

// stays returns what of the common part has records that Work has had for longer than
// that.
func (m *room) stays(now time.Time, longer time.Duration) int64 {
	var all int64
	for _, l := range m.lanes {
		if l.work != nil && (l.gone || l.stands(now, longer)) {
			all += m.beyond(l, l.work.cost)
		}
	}
	return all
}
