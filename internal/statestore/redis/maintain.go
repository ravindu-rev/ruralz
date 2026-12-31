// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"context"
	"errors"
	"log/slog"
	"math/bits"
	"net"
	"strconv"
	"time"

	"github.com/redis/rueidis"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/breaker"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// errNotCluster reports a cluster seed that answered as a standalone
// server; rueidis would fall back to a single client, which the topology
// forbids.
var errNotCluster = errors.New("redis: the cluster seed is not a cluster")

// options returns the rueidis options of the State client: the URL's
// addresses, credentials, database, dial and write timeouts, client name
// and master set, with every connection dialed by the driver,
// auto-pipelining always on, client-side caching and retries off, and the
// per-shard connection bounds. A sentinel client asks the sentinels for
// the primary at start, on their +switch-master event and when its
// sentinel connection closes, authenticating to them with the URL's
// credentials, which a sentinel without a password accepts for its
// default user; it has no periodic ask of its own, which would check the
// primary it holds with ROLE under the lock its +switch-master handling
// needs, so the driver asks the sentinels every ShardsRefresh instead and
// closes the client's sentinel connections when they name another primary
// (checkSentinels).
func (d *Driver) options() rueidis.ClientOption {
	opt := d.ep.opt
	opt.InitAddress = append([]string(nil), d.ep.opt.InitAddress...)
	opt.TLSConfig = nil
	if d.ep.tls {
		// rueidis reads the TLS ports of CLUSTER SHARDS when set; the
		// driver's dialer builds each server's own configuration.
		host, _, _ := net.SplitHostPort(opt.InitAddress[0])
		opt.TLSConfig = d.tlsFor(host)
	}
	opt.DialFn = nil
	opt.DialCtxFn = d.dial
	opt.OnInvalidations = nil
	if dropped := d.opts.Dropped; dropped != nil {
		// rueidis invalidates every key a connection tracked, a nil
		// invalidation, once the connection ended and its client stopped
		// routing calls to it; with client-side caching off, no other
		// invalidation arrives.
		opt.OnInvalidations = func(keys []rueidis.RedisMessage) {
			if keys == nil {
				dropped()
			}
		}
	}
	opt.DisableCache = true
	opt.DisableRetry = true
	opt.AlwaysPipelining = true
	opt.AlwaysRESP2 = false
	opt.PipelineMultiplex = multiplexOf(d.lim.PipelinedPerShard)
	if opt.PipelineMultiplex == 0 {
		// rueidis reads 0 on a standalone or sentinel client as
		// log2(GOMAXPROCS) connections, up to 4; a negative value is one,
		// the count warm opens.
		opt.PipelineMultiplex = -1
	}
	opt.RingScaleEachConn = ringScaleOf(d.lim.InFlight, d.lim.PipelinedPerShard)
	// No call of the State client uses a dedicated connection: those are the
	// vector client's.
	opt.BlockingPoolSize = 1
	if d.parent != nil {
		d.vectorOptions(&opt)
	}
	switch d.topo {
	case statestore.TopologyCluster:
		opt.Sentinel = rueidis.SentinelOption{}
		opt.ForceSingleClient = false
		opt.ClusterOption = rueidis.ClusterOption{ShardsRefreshInterval: d.lim.ShardsRefresh, MaxMovedRedirections: MaxRedirects}
	case statestore.TopologySentinel:
		opt.ForceSingleClient = false
		opt.Sentinel = rueidis.SentinelOption{
			Dialer:    opt.Dialer,
			TLSConfig: d.sentinelMark,
			Username:  d.ep.opt.Username,
			Password:  d.ep.opt.Password,
			MasterSet: d.ep.opt.Sentinel.MasterSet,
		}
	default:
		opt.Sentinel = rueidis.SentinelOption{}
		opt.ForceSingleClient = true
	}
	return opt
}

// ringScaleOf returns the rueidis RingScaleEachConn that lets the
// pipelined connections of one shard hold the Node's in-flight ceiling:
// each connection's ring takes 2^scale commands and a put into a full ring
// waits for a slot whatever the call's deadline, so with rueidis's default
// of 2^10 the 2 pipelined connections of a shard held 2,048 of the 8,192
// calls in flight and the rest blocked until they timed out
// (docs/architecture/11-scalability-and-distributed-state.md "Per-Node
// limits"). The scale is log2 of the ceiling over the shard's
// 2^PipelineMultiplex connections, rounded up, and never below rueidis's
// default.
func ringScaleOf(inFlight, pipelined int) int {
	pipes := 1 << multiplexOf(pipelined)
	per := (max(inFlight, 1) + pipes - 1) / pipes
	return max(bits.Len(uint(per-1)), rueidis.DefaultRingScale)
}

// multiplexOf returns the rueidis PipelineMultiplex of n pipelined
// connections per shard: log2(n), rounding n down to a power of two.
func multiplexOf(n int) int {
	if n <= 1 {
		return 0
	}
	return bits.Len(uint(n)) - 1
}

// pipelinedConns returns the pipelined connections the State client keeps
// per shard for n of Limits.PipelinedPerShard: 2^multiplexOf(n).
func pipelinedConns(n int) int { return 1 << multiplexOf(n) }

// maintain runs the maintenance loop until ctx ends: it creates the State
// client, keeps a cluster's slot map, probes half-open breakers, opens each
// shard's pipelined connections, reads INFO memory and retries pending
// script loads.
func (d *Driver) maintain(ctx context.Context) {
	defer close(d.maintDone)
	t := d.clk.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
		case <-d.wake:
		}
		d.tick(ctx)
		t.Reset(d.opts.Tick)
	}
}

// tick runs one maintenance pass: it creates the State client when there
// is none, follows the sentinel client's primary for the zone label,
// starts the periodic sentinel check (checkSentinels), keeps a cluster's
// slot map and makes the client know each of its primaries (introduce),
// probes half-open breakers, opens the pipelined connections of each shard
// that serves for the first time (warm), reads INFO memory and retries
// pending script loads. A vector client leaves the readings to its parent
// and keeps each shard's lanes and indexes (tend).
func (d *Driver) tick(ctx context.Context) {
	c := d.loadClient()
	if c == nil {
		if d.unmapped != nil && d.unmapped.brk.ProbeDue() {
			d.probeUnmapped(ctx)
		} else {
			d.connectClient(ctx)
		}
		if c = d.loadClient(); c == nil {
			return
		}
	}
	d.followPrimary(c)
	d.checkSentinels(ctx, c)
	if d.unmapped != nil {
		now := d.clk.Now()
		m := d.slots.Load()
		switch {
		case d.unmapped.brk.ProbeDue():
			// Probe until the breaker closes, even once the map is full
			// again, so it never keeps a half-open state.
			d.probeUnmapped(ctx)
		case m == nil || now.Sub(m.at) >= d.lim.ShardsRefresh,
			d.refresh.Load() && now.Sub(d.lastRefresh) >= minRefreshGap:
			d.refresh.Store(false)
			d.lastRefresh = now
			if err := d.refreshSlots(ctx, c); err != nil && d.clientLog.allow(now) {
				d.log.WarnContext(ctx, "state store slot map refresh failed", slog.String(catalog.KeyErrorType, errType(err)))
			}
		}
	}
	var known map[string]rueidis.Client
	if d.topo == statestore.TopologyCluster {
		known = c.Nodes()
	}
	var buf [16]*shard
	for _, sh := range d.active(buf[:0]) {
		if sh == d.unmapped {
			continue
		}
		if known != nil && known[sh.addr] == nil && sh.brk.State() != breaker.Open {
			d.introduce(ctx, c, sh)
		}
		if sh.brk.ProbeDue() {
			d.probeShard(ctx, sh)
		}
		if sh.brk.State() == breaker.Open {
			continue
		}
		d.warm(ctx, c, sh)
		if sh.vec != nil {
			d.tend(ctx, c, sh)
		}
		now := d.clk.Now()
		if !sh.mem.due(now) {
			continue
		}
		if sh.pending.Load() {
			d.requestScripts(ctx, sh)
		}
		if sh.vec != nil {
			sh.mem.postpone(now, d.lim.MemoryPollSlow)
			continue
		}
		d.readMemory(ctx, c, sh, now)
	}
}

// connectClient creates the State client once: standalone, rueidis
// returns it even when the first dial fails and redials on demand; a
// cluster client needs a seed to answer CLUSTER SLOTS, and a sentinel
// client a sentinel naming a primary that answers ROLE as master, else the
// next tick tries again, its dials paced. It reports whether a client is
// published.
func (d *Driver) connectClient(ctx context.Context) bool {
	if d.loadClient() != nil {
		return true
	}
	c, err := rueidis.NewClient(d.options())
	if err != nil && d.topo != statestore.TopologyStandalone {
		// Only ForceSingleClient returns a live client beside an error;
		// the sentinel constructor, and a cluster's single-client fallback,
		// return a nil pointer inside the interface, which is not nil.
		c = nil
	}
	if c == nil {
		if d.clientLog.allow(d.clk.Now()) {
			d.log.WarnContext(ctx, "state store client not created; retrying", slog.String(catalog.KeyErrorType, errType(err)))
		}
		return false
	}
	if d.topo == statestore.TopologyCluster && c.Mode() != rueidis.ClientModeCluster {
		c.Close()
		d.unmapped.brk.ConnectFailed()
		if d.clientLog.allow(d.clk.Now()) {
			d.log.WarnContext(ctx, "state store cluster seed answered as a standalone server; retrying",
				slog.String(catalog.KeyErrorType, errType(errNotCluster)))
		}
		return false
	}
	if d.unmapped != nil {
		// Read the slot map before publishing the client, so no call is
		// charged to the unmapped shard once the client exists.
		now := d.clk.Now()
		d.lastRefresh = now
		if err := d.refreshSlots(ctx, c); err != nil && d.clientLog.allow(now) {
			d.log.WarnContext(ctx, "state store slot map refresh failed", slog.String(catalog.KeyErrorType, errType(err)))
		}
	}
	if d.closed.Load() {
		c.Close()
		return false
	}
	d.client.Store(&clientRef{c: c})
	d.readyOnce.Do(func() { close(d.ready) })
	d.changes.raise()
	return true
}

// probeUnmapped is the unmapped shard's probe: creating the cluster
// client, or reading the slot map, succeeds when every slot has an owner.
func (d *Driver) probeUnmapped(ctx context.Context) {
	var t breaker.Ticket
	sh := d.unmapped
	if !sh.brk.Allow(&t) {
		return
	}
	ok := false
	if c := d.loadClient(); c == nil {
		ok = d.connectClient(ctx)
	} else {
		d.refresh.Store(false)
		d.lastRefresh = d.clk.Now()
		ok = d.refreshSlots(ctx, c) == nil
	}
	if m := d.slots.Load(); ok && (m == nil || !m.full) {
		ok = false
	}
	sh.brk.Done(&t, ok)
}

// probeShard sends PING to a half-open shard as its probe, bounded by the
// Gateway's stateStore.timeout; PONG is a success.
func (d *Driver) probeShard(ctx context.Context, sh *shard) {
	if d.closed.Load() {
		return
	}
	tr := d.getTrip()
	if d.unmapped != nil {
		tr.node = sh.addr
	}
	shs := [1]*shard{sh}
	tr.setShards(shs[:])
	if err := d.admit(tr); err != nil {
		d.putTrip(tr)
		return
	}
	tr.cmd(0, "PING")
	if !d.launch(ctx, tr) {
		d.putTrip(tr)
		return
	}
	if out, _ := tr.wait(ctx, d.probe); out != replied {
		return
	}
	if s, err := tr.res[0].ToString(); err != nil || s != "PONG" {
		tr.fail(0)
	}
	tr.settle(true)
	d.putTrip(tr)
}

// maxHellos bounds the HELLOs openPipelined sends.
const maxHellos = 64

// warm opens, once per shard, the pipelined connections of sh, so no call
// waits for a first dial: the client is created off the request path and
// keeps PipelinedPerShard pipelined connections per shard
// (docs/architecture/11-scalability-and-distributed-state.md "State client
// and RZ-STS error codes"), but rueidis dials one only when the first command
// is routed to it, and that command's caller would wait for the dial, the TLS
// handshake, AUTH and SCRIPT LOAD within its stateStoreTimeout and the
// per-request deadline, failing past them. The connections that openPipelined
// left closed dial on demand, as a closed connection redials. A cluster node
// the client does not know yet is warmed by a later pass.
func (d *Driver) warm(ctx context.Context, c rueidis.Client, sh *shard) {
	if sh.warmed.Load() {
		return
	}
	node := d.nodeClient(c, sh.addr)
	if node == nil {
		return
	}
	sh.warmed.Store(true)
	d.openPipelined(ctx, node)
}

// openPipelined opens the pipelined connections to node's server that are not
// open. rueidis routes each command that names a slot to one of them at
// random, so it sends HELLOs that name one, each within the admin timeout,
// until as many connections answered as the client keeps, at most maxHellos of
// them. A HELLO without arguments changes nothing, is open to every ACL user
// and returns the ID of the connection that carried it; replies without one
// count as one connection. How many connections the dialer holds would not
// tell: rueidis dials every seed of a cluster at once, goes on with the first
// that answers, and closes the connection of each other one, which carries no
// command, when its answer comes. The first HELLO without a reply, as each is
// once the driver closed, ends it. It reports whether that many answered.
func (d *Driver) openPipelined(ctx context.Context, node rueidis.Client) bool {
	want := pipelinedConns(d.lim.PipelinedPerShard)
	answered := make(map[int64]struct{}, want)
	for i := 0; i < maxHellos && len(answered) < want; i++ {
		actx, cancel := context.WithTimeout(ctx, d.opts.AdminTimeout)
		r := node.Do(actx, node.B().Arbitrary("HELLO").Build().SetSlot(strconv.Itoa(i)))
		cancel()
		if r.NonRedisError() != nil {
			return false
		}
		m, _ := r.AsMap()
		v := m["id"]
		id, _ := v.AsInt64()
		answered[id] = struct{}{}
	}
	return len(answered) == want
}

// readMemory reads INFO memory from sh. A failed or incomplete reading is
// retried after the fast interval. The first reading without
// maxmemory_policy logs one WARN (eviction policy unknown), and the first
// with maxmemory 0 one WARN (no store that keeps to the memory rules is
// admitted).
func (d *Driver) readMemory(ctx context.Context, c rueidis.Client, sh *shard, now time.Time) {
	node := d.nodeClient(c, sh.addr)
	if node == nil {
		sh.mem.postpone(now, d.lim.MemoryPollFast)
		return
	}
	actx, cancel := context.WithTimeout(ctx, d.opts.AdminTimeout)
	defer cancel()
	s, err := node.Do(actx, node.B().Info().Section("memory").Build()).ToString()
	r := parseInfo(s)
	if err != nil || !r.ok {
		sh.mem.postpone(now, d.lim.MemoryPollFast)
		return
	}
	sh.mem.observe(now, r, d.lim.MemoryPollSlow, d.lim.MemoryPollFast, d.nodeCount())
	if r.policy == "" && d.evictionWarned.CompareAndSwap(false, true) {
		d.log.WarnContext(ctx, "state store reading lacks maxmemory_policy; eviction policy unknown", slog.String(catalog.KeyShard, sh.id))
	}
	if r.max == 0 && d.unlimitedWarned.CompareAndSwap(false, true) {
		d.log.WarnContext(ctx, "state store reports maxmemory 0; cache stores under the memory rules skip", slog.String(catalog.KeyShard, sh.id))
	}
}
