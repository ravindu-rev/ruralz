// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/rueidis"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/breaker"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// The vector client: a second State client to the same deployment that
// holds the connections of the Semantic Cache alone, so that a slow search
// or store never delays a limit script
// (docs/architecture/11-scalability-and-distributed-state.md "State client
// and RZ-STS error codes"). It is a Driver of its own, with its own
// breakers, dial pacing and slot map, that its parent opens at the first
// SetSemantic and closes with the last snapshot that uses a Semantic Cache.
// Per shard it has one pipelined connection, for stores and for its own
// commands, and lanes, the dedicated connections that carry one lookup each
// at a time.

const (
	// vectorRingScale sizes the ring of each of its connections, 2^6
	// commands: a lane carries two, the pipelined one a batch of stores.
	vectorRingScale = 6
	// vectorBuffer is the size of each read and write buffer: a vector and
	// a completion fit.
	vectorBuffer = 64 << 10
	// vectorPing is how often an idle connection proves its server alive.
	vectorPing = 10 * time.Second
	// recheckEvery is how often a server without vector search is asked
	// again, and an index the server refused is tried again.
	recheckEvery = 10 * time.Second
)

// lane is one dedicated connection. It carries one lookup at a time.
type lane struct {
	c rueidis.DedicatedClient
	// run is the run_id of the server it reaches.
	run string
	// gone yields once the connection has ended.
	gone <-chan error
}

// ended reports whether the lane's connection has ended.
func (l *lane) ended() bool {
	select {
	case <-l.gone: //nolint:errcheck // that it ended counts, not why.
		return true
	default:
		return false
	}
}

// serverClock is one reading of a server's clock: its time in Unix
// milliseconds, and when the Node had it.
type serverClock struct {
	ms int64
	at time.Time
}

// now returns the server's time, late by what the reading took to arrive and
// so never ahead of the server.
func (c *serverClock) now(clk clock.Clock) int64 { return c.ms + clk.Since(c.at).Milliseconds() }

// indexState is where one index is on one shard. The zero value is an index
// that is not there yet, or no longer.
type indexState struct {
	// ready is an index that lookups may use.
	ready bool
	// refused is one the server does not create, tried again at retry.
	refused bool
	retry   time.Time
}

// vectors is what a vector client knows of one shard.
type vectors struct {
	// free holds the open lanes that carry no lookup.
	free chan *lane
	// running counts the lookups that have a place, at most cap(free).
	running atomic.Int32
	clock   atomic.Pointer[serverClock]
	// passes counts what asked for an upkeep pass since the one that runs
	// began, what started that one included; 0 while none runs.
	passes atomic.Int32

	mu sync.Mutex
	// run is the run_id of the server the newest connection reached, engine
	// what that server offers, and asked when it said so.
	run    string
	engine engine
	asked  time.Time
	// indexes are the states of the valkey-search indexes in use.
	indexes map[statestore.SemanticIndexID]indexState
	// lanes counts the open lanes, free or not.
	lanes int
}

// newVectors returns the state of a shard with room for n lanes.
func newVectors(n int) *vectors {
	return &vectors{free: make(chan *lane, n), indexes: map[statestore.SemanticIndexID]indexState{}}
}

// enter takes a place for one lookup; false when every place is taken.
func (v *vectors) enter() bool {
	if int(v.running.Add(1)) > cap(v.free) {
		v.running.Add(-1)
		return false
	}
	return true
}

// leave gives a place back.
func (v *vectors) leave() { v.running.Add(-1) }

// kind returns what the shard's server offers.
func (v *vectors) kind() engine {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.engine
}

// view returns what the shard's server offers and the state of index ix. A
// Vector Set needs no index.
func (v *vectors) view(ix statestore.SemanticIndexID) (engine, indexState) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.engine == engineVectorSets {
		return v.engine, indexState{ready: true}
	}
	return v.engine, v.indexes[ix]
}

// open returns how many lanes are open.
func (v *vectors) open() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.lanes
}

// serves reports whether ln reaches the shard's server and that server
// answers lookups.
func (v *vectors) serves(ln *lane) bool {
	if ln.ended() {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return ln.run == v.run && v.engine > engineNone
}

// forget makes the shard's engine unknown, so that the next upkeep pass asks
// its server again.
func (v *vectors) forget() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.engine = engineUnknown
}

// lose records that the shard's server does not hold index ix.
func (v *vectors) lose(ix statestore.SemanticIndexID) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.indexes, ix)
}

// signal wakes every goroutine that waits for a change.
type signal struct {
	mu sync.Mutex
	ch chan struct{}
}

// wait returns a channel that closes at the next raise.
func (s *signal) wait() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch == nil {
		s.ch = make(chan struct{})
	}
	return s.ch
}

func (s *signal) raise() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch != nil {
		close(s.ch)
		s.ch = nil
	}
}

// semanticUses are the indexes the live snapshots need, by their names in
// keys.
type semanticUses map[statestore.SemanticIndexID]statestore.SemanticUse

// sorted returns the names of the indexes in one order for every Node.
func (u semanticUses) sorted() []statestore.SemanticIndexID {
	return slices.SortedFunc(maps.Keys(u), func(a, b statestore.SemanticIndexID) int {
		return strings.Compare(string(a[:]), string(b[:]))
	})
}

// needed returns the indexes in use.
func (d *Driver) needed() semanticUses {
	if u := d.uses.Load(); u != nil {
		return *u
	}
	return nil
}

var _ statestore.SemanticHolder = (*Driver)(nil)

// SetSemantic hands the driver the indexes the live snapshots need. The
// first opens the vector client, and an empty list closes it.
func (d *Driver) SetSemantic(uses []statestore.SemanticUse) {
	table := semanticUses{}
	for _, u := range uses {
		if !u.Index.Valid() {
			continue // its lookups are refused before they need an index
		}
		id := u.Index.ID()
		u.TTL = max(u.TTL, table[id].TTL)
		table[id] = u
	}
	d.semanticMu.Lock()
	defer d.semanticMu.Unlock()
	v := d.semantic.Load()
	switch {
	case d.closed.Load(), v == nil && len(table) == 0:
	case v == nil:
		d.semantic.Store(d.openVectors(&table))
	case len(table) > 0:
		v.uses.Store(&table)
		v.beatNow.Store(true)
		v.changes.raise()
		v.kick()
	default:
		if !d.goStart() {
			return // Close closes the vector client
		}
		d.semantic.Store(nil)
		go func() {
			defer d.goEnd()
			_ = v.Close(context.Background())
		}()
	}
}

// openVectors starts the vector client of d. It shares what d was opened
// with, the in-flight ceiling included.
func (d *Driver) openVectors(uses *semanticUses) *Driver {
	v := &Driver{
		parent: d, cfg: d.cfg, topo: d.topo, ep: d.ep, clk: d.clk, log: d.log, metrics: d.metrics, mac: d.mac, lim: d.lim,
		opts: d.opts, gate: d.gate, sha: d.sha, probe: d.probe, tlsc: d.tlsc, zone: d.zone, nodes: d.nodes,
	}
	v.lim.PipelinedPerShard = 1
	v.zones.Store(d.zones.Load())
	v.uses.Store(uses)
	v.start(context.Background())
	return v
}

// lanes returns how many lanes a shard has: the dedicated connections of
// the shard but the one that is pipelined.
func (d *Driver) lanes() int { return max(d.lim.DedicatedPerShard-1, 1) }

// vectorOptions adapts the rueidis options of a State client to a vector
// client.
func (d *Driver) vectorOptions(opt *rueidis.ClientOption) {
	opt.BlockingPoolSize = d.lanes()
	opt.RingScaleEachConn = vectorRingScale
	opt.ReadBufferEachConn, opt.WriteBufferEachConn = vectorBuffer, vectorBuffer
	opt.Dialer.KeepAlive = vectorPing
	if opt.ConnWriteTimeout <= 0 || opt.ConnWriteTimeout > d.lim.SemanticTimeout {
		opt.ConnWriteTimeout = d.lim.SemanticTimeout
	}
}

// kick runs the next maintenance pass at once.
func (d *Driver) kick() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// search folds what the shards that serve calls offer: No when any offers no
// vector search, else Unknown while any has not told.
func (d *Driver) search() statestore.Tristate {
	var verdict evictionVerdict
	var buf [16]*shard
	for _, sh := range d.active(buf[:0]) {
		switch sh.vec.kind() {
		case engineNone:
			verdict.add(statestore.No)
		case engineUnknown:
			verdict.add(statestore.Unknown)
		case engineVectorSets, engineSearch:
			verdict.add(statestore.Yes)
		}
	}
	return verdict.result()
}

// offers reports whether every shard's server is of engine e.
func (d *Driver) offers(e engine) bool {
	var buf [16]*shard
	for _, sh := range d.active(buf[:0]) {
		if sh.vec.kind() != e {
			return false
		}
	}
	return true
}

// tend starts an upkeep pass of sh (tendShard) on a goroutine of its own, so
// that a server that does not answer holds up neither the maintenance pass
// nor another shard. One runs at a time; what asks meanwhile runs another
// after it.
func (d *Driver) tend(ctx context.Context, c rueidis.Client, sh *shard) {
	v := sh.vec
	if v.passes.Add(1) > 1 || !d.goStart() {
		return
	}
	go func() {
		defer d.goEnd()
		for {
			asked := v.passes.Load()
			d.tendShard(ctx, c, sh)
			if v.passes.CompareAndSwap(asked, 0) {
				return
			}
		}
	}()
}

// tendShard learns what sh's server is when no connection told, or when the
// last one to a server without vector search ended: another may have taken
// its place, and neither a lane nor a store would dial. It drops the lanes
// that ended or that reach another server, opens the missing ones, and keeps
// the server's indexes. The first lane comes before the indexes and the
// others after them, once the connection of the stores is open, so that the
// first lookup of a new Revision, and the first store after a connection
// loss, wait as little as they can.
func (d *Driver) tendShard(ctx context.Context, c rueidis.Client, sh *shard) {
	node := d.nodeClient(c, sh.addr)
	if node == nil {
		return
	}
	v := sh.vec
	v.mu.Lock()
	e, asked := v.engine, v.asked
	v.mu.Unlock()
	if e == engineUnknown || e == engineNone && (d.conns.countOf(sh) == 0 || d.clk.Since(asked) >= recheckEvery) {
		id, err := identify(d.clientAsker(ctx, node))
		if err != nil {
			return
		}
		d.identified(ctx, sh, id)
	}
	d.sweep(sh)
	if v.kind() <= engineNone {
		return
	}
	d.openLanes(ctx, node, sh, 1)
	d.tendIndexes(ctx, c, node, sh)
	if d.openStores(ctx, node, sh) {
		d.openLanes(ctx, node, sh, d.lanes())
	}
}

// openStores opens the pipelined connection of sh, which the stores use, in
// each pass that finds a connection of the shard missing, and reports whether
// it is open. rueidis would dial it for the next store, which the dial pacer
// would refuse once the lanes that come back took the dials of the second. So
// a pass that met it as it ended leaves the other lanes to the next one.
func (d *Driver) openStores(ctx context.Context, node rueidis.Client, sh *shard) bool {
	return d.conns.countOf(sh) > d.lanes() || d.openPipelined(ctx, node)
}

// sweep closes the free lanes of sh that no lookup may use.
func (d *Driver) sweep(sh *shard) {
	v := sh.vec
	for range len(v.free) {
		select {
		case ln := <-v.free:
			if v.serves(ln) {
				v.free <- ln
			} else {
				d.closeLane(sh, ln)
			}
		default:
			return
		}
	}
}

// openLanes opens lanes of sh until n are open, or until one fails: the dial
// pacer lets a few through each second, and the next pass goes on.
func (d *Driver) openLanes(ctx context.Context, node rueidis.Client, sh *shard, n int) {
	for !d.closed.Load() {
		if sh.vec.open() >= n || !d.openLane(ctx, node, sh) {
			return
		}
	}
}

// openLane opens one lane of sh. It asks the server for its run_id, as the
// connection may have reached another one than the shard's others.
func (d *Driver) openLane(ctx context.Context, node rueidis.Client, sh *shard) bool {
	c, _ := node.Dedicate()
	text, err := d.clientAsker(ctx, c)("INFO", "server")
	ln := &lane{c: c, run: parseServer(text).run}
	v := sh.vec
	v.mu.Lock()
	ok := err == nil && ln.run == v.run
	if ok {
		v.lanes++
	}
	v.mu.Unlock()
	if !ok {
		c.Close()
		return false
	}
	// Any hook makes rueidis tell when the connection ends; no lane
	// subscribes to anything.
	ln.gone = c.SetPubSubHooks(rueidis.PubSubHooks{OnMessage: func(rueidis.PubSubMessage) {}})
	v.free <- ln
	return true
}

// closeLane closes a lane of sh that no lookup uses, which counts as open
// until then, and asks for an upkeep pass, which opens another. Before it
// closes a live connection rueidis waits for a PING, up to a second, so that
// happens on a goroutine of its own.
func (d *Driver) closeLane(sh *shard, ln *lane) {
	closeNow := func() {
		ln.c.Close()
		v := sh.vec
		v.mu.Lock()
		v.lanes--
		v.mu.Unlock()
		d.kick()
	}
	if ln.ended() || !d.goStart() {
		closeNow()
		return
	}
	go func() {
		defer d.goEnd()
		closeNow()
	}()
}

// putLane gives back a lane of sh after a lookup, or closes it when ok is
// false: a reply that nobody reads may still come on it.
func (d *Driver) putLane(sh *shard, ln *lane, ok bool) {
	if ok && sh.vec.serves(ln) {
		sh.vec.free <- ln
		return
	}
	d.closeLane(sh, ln)
}

// reach waits, until timer fires, for what a lookup in slot needs: the shard
// that owns it, what the shard's server is, index ix on it, and a free lane.
// It takes one of the shard's places, which the caller gives back after the
// lane (leave). Its failures are RZ-STS-005 without vector search, RZ-STS-003
// once the shard's breaker is open, RZ-STS-004 when every place is taken,
// RZ-STS-001 when the wait was in vain, which counts against the shard, and
// RZ-STS-002 for a closed driver and for an index that nothing asked for or
// that the server refuses.
func (d *Driver) reach(ctx context.Context, timer clock.Timer, slot uint16, ix statestore.SemanticIndexID) (*shard, *lane, engine, *statestore.Error) {
	var sh *shard
	fail := func(err *statestore.Error) (*shard, *lane, engine, *statestore.Error) {
		if sh != nil {
			sh.vec.leave()
		}
		return nil, nil, engineUnknown, err
	}
	for {
		changed := d.changes.wait()
		owner := d.shardOfSlot(slot)
		if sh != nil && sh != owner {
			sh.vec.leave()
			sh = nil
		}
		if owner.brk.State() == breaker.Open {
			return fail(statestore.ErrBreakerOpen)
		}
		if _, ok := d.needed()[ix]; !ok {
			return fail(statestore.ErrFailed)
		}
		if sh == nil {
			if !owner.vec.enter() {
				return fail(statestore.ErrNotAttempted)
			}
			sh = owner
		}
		var free <-chan *lane
		e, state := sh.vec.view(ix)
		switch {
		case e == engineNone:
			return fail(statestore.ErrUnsupported)
		case state.refused:
			return fail(statestore.ErrFailed)
		case state.ready:
			free = sh.vec.free
		}
		select {
		case ln := <-free:
			if sh.vec.serves(ln) {
				return sh, ln, e, nil
			}
			d.closeLane(sh, ln)
		case <-changed:
		case <-timer.C():
			var t breaker.Ticket
			if sh.brk.Allow(&t) {
				sh.brk.Done(&t, false)
			}
			return fail(statestore.ErrTimeout)
		case <-ctx.Done():
			return fail(statestore.ErrTimeout)
		case <-d.closing:
			return fail(statestore.ErrFailed)
		}
	}
}

// look runs one Semantic Cache lookup as a round trip of its own on a lane:
// one VSIM or FT.SEARCH and a TIME behind it, by which the entry's age is
// judged. The caller waits for a lane and for the reply together at most the
// call's timeout, and the lane at most Limits.SemanticTimeout for a reply
// its caller no longer waits for.
func (d *Driver) look(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) {
	stripe, l := stripeOf(rb), c.Semantic
	skip := func(err *statestore.Error) {
		c.Err = err
		d.count(stripe, emit.StateOpSemanticGet, err.Result())
	}
	var slot uint16
	if l != nil {
		slot = keys.DigestSlot(l.Key.Principal)
	}
	if d.shardOfSlot(slot).vec.kind() == engineNone {
		skip(statestore.ErrUnsupported)
		return
	}
	t, ok := d.callTimeout(ctx, rb, c.Timeout)
	switch {
	case !ok:
		skip(statestore.ErrNotAttempted)
		return
	case d.closed.Load(), !l.Valid():
		skip(statestore.ErrFailed)
		return
	}
	start := d.clk.Now()
	begin(rb, start)
	tr := d.getTrip()
	tr.index = l.Key.Index.ID()
	tr.timer.Reset(t)
	sh, ln, e, err := d.reach(ctx, tr.timer, slot, tr.index)
	tr.drainTimer()
	waited := min(d.clk.Since(start), t)
	if err != nil {
		d.putTrip(tr)
		c.Elapsed, l.Capped = waited, err == statestore.ErrNotAttempted
		spend(rb, waited)
		skip(err)
		return
	}
	left := t - waited
	shs := [1]*shard{sh}
	tr.setShards(shs[:])
	if err = d.admit(tr); err == nil && left <= 0 {
		// The lane came with the timeout.
		d.gate.Release()
		tr.settle(false)
		err = statestore.ErrTimeout
	}
	var unit []byte
	if err == nil {
		tr.lane, unit = ln, unitVector(l.Vector)
		d.encodeLookup(tr, e, l, unit, left)
	}
	zone := d.tripZone(tr)
	if err == nil && !d.launch(ctx, tr) {
		err = statestore.ErrFailed
	}
	if err != nil {
		d.putTrip(tr)
		d.putLane(sh, ln, true)
		sh.vec.leave()
		c.Elapsed = waited
		spend(rb, waited)
		skip(err)
		return
	}
	res := statestore.ResultOK
	out, elapsed := tr.wait(ctx, left)
	c.Elapsed = waited + elapsed
	spend(rb, c.Elapsed)
	if out != replied {
		c.Err, res = statestore.ErrTimeout, statestore.ResultTimeout
	} else {
		if c.Err = d.parseNearest(ctx, tr, e, l, unit); c.Err != nil {
			res = statestore.ResultError
		}
		c.Done = c.Err == nil
		tr.settle(true)
		d.putTrip(tr)
	}
	d.count(stripe, emit.StateOpSemanticGet, res)
	d.observe(stripe, emit.StateOpSemanticGet, zone, c.Elapsed)
	d.countOps(stripe, emit.StateOpSemanticGet, 1)
}

// ask sends the commands of a lookup on its lane and waits for the replies
// at most Limits.SemanticTimeout, then gives the lane back.
func (tr *trip) ask(ctx context.Context) {
	d, sh, ln := tr.d, tr.tickets[0].sh, tr.lane
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := d.clk.AfterFunc(d.lim.SemanticTimeout, cancel)
	defer timer.Stop()
	answered := tr.send(ctx, ln.c)
	d.putLane(sh, ln, answered)
	sh.vec.leave()
}
