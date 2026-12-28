// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"context"
	"errors"
	"net"
	"strconv"

	"github.com/redis/rueidis"

	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
)

// errNoSlots reports that no node answered CLUSTER SLOTS with a map.
var errNoSlots = errors.New("redis: no cluster node answered CLUSTER SLOTS")

// refreshSlots reads the cluster's slot map with CLUSTER SLOTS from a
// known primary, else any node the cluster client knows, and publishes
// it: each slot range's primary becomes a shard, slots no range covers
// stay with the unmapped shard. The maintenance goroutine calls it.
func (d *Driver) refreshSlots(ctx context.Context, c rueidis.Client) error {
	nodes := c.Nodes()
	var order []string
	if m := d.slots.Load(); m != nil {
		for _, sh := range m.shards[1:] {
			if _, ok := nodes[sh.addr]; ok {
				order = append(order, sh.addr)
			}
		}
	}
	for addr := range nodes {
		order = append(order, addr)
	}
	err := errNoSlots
	for _, addr := range order {
		node := nodes[addr]
		actx, cancel := context.WithTimeout(ctx, d.opts.AdminTimeout)
		msg, rerr := node.Do(actx, node.B().ClusterSlots().Build()).ToMessage()
		cancel()
		if rerr != nil {
			err = rerr
			continue
		}
		ranges, perr := parseSlots(msg, addr)
		if perr != nil || len(ranges) == 0 {
			err = errors.Join(errNoSlots, perr)
			continue
		}
		d.publishSlots(ranges)
		return nil
	}
	return err
}

// introduce makes c know the server of sh, a primary that the slot map names
// and c does not, such as one that joined the cluster. rueidis learns of a
// server only when a command is redirected there, or with its own next
// reading of the slot map up to 10 s later, and until then no call would find
// a connection to it open and no lookup a lane. So introduce sends a command
// for a slot of sh, at most once per minRefreshGap, to the server that
// rueidis takes for the slot's owner: a MOVED reply names sh's, and a
// connection that fails makes rueidis read the slot map again. The command,
// which every user of the driver may run, is a call of the library without an
// operation, so a server that runs it changes nothing.
func (d *Driver) introduce(ctx context.Context, c rueidis.Client, sh *shard) {
	if !sh.introductions.allowEvery(d.clk.Now(), minRefreshGap) {
		return
	}
	key, ok := d.keyOn(sh)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, d.opts.AdminTimeout)
	defer cancel()
	c.Do(ctx, c.B().Evalsha().Sha1(d.sha).Numkeys(1).Key(key).Build())
}

// slotTags is how many numbers it takes for each slot to be that of one of
// them as a hash tag.
const slotTags = 110_000

// keyOn returns a key that no entry has in a slot of sh. The overflow shard,
// which stands for several servers, has none.
func (d *Driver) keyOn(sh *shard) (string, bool) {
	if sh.host.Load() == nil {
		return "", false
	}
	owners := d.owners()
	for n := range slotTags {
		if tag := strconv.Itoa(n); owners.of(keys.SlotString(tag)) == sh {
			return keys.SemanticProbe + "{" + tag + "}", true
		}
	}
	return "", false
}

// slotRange is one CLUSTER SLOTS entry: slots first to last served by the
// primary at addr.
type slotRange struct {
	first, last int64
	addr        string
}

// parseSlots reads a CLUSTER SLOTS reply from the node at from: each
// entry's start, end and primary endpoint, an empty endpoint meaning
// from's host and "?" an unknown one, which is skipped.
func parseSlots(msg rueidis.RedisMessage, from string) ([]slotRange, error) {
	entries, err := msg.ToArray()
	if err != nil {
		return nil, err
	}
	fromHost, _, _ := net.SplitHostPort(from)
	var out []slotRange
	for i := range entries {
		v, err := entries[i].ToArray()
		if err != nil || len(v) < 3 {
			return nil, errors.New("redis: malformed CLUSTER SLOTS entry")
		}
		first, err1 := v[0].AsInt64()
		last, err2 := v[1].AsInt64()
		primary, err3 := v[2].ToArray()
		if err1 != nil || err2 != nil || err3 != nil || len(primary) < 2 || first < 0 || last >= keys.Slots || first > last {
			return nil, errors.New("redis: malformed CLUSTER SLOTS entry")
		}
		host, err := primary[0].ToString()
		if err != nil {
			return nil, errors.New("redis: malformed CLUSTER SLOTS endpoint")
		}
		port, err := primary[1].AsInt64()
		if err != nil {
			return nil, errors.New("redis: malformed CLUSTER SLOTS port")
		}
		switch host {
		case "?":
			continue
		case "":
			host = fromHost
		}
		out = append(out, slotRange{first: first, last: last, addr: net.JoinHostPort(host, strconv.FormatInt(port, 10))})
	}
	return out, nil
}

// publishSlots installs the slot map of ranges.
func (d *Driver) publishSlots(ranges []slotRange) {
	m := &slotMap{shards: []*shard{d.unmapped}, at: d.clk.Now()}
	index := map[string]uint16{}
	for _, r := range ranges {
		i, ok := index[r.addr]
		if !ok {
			i = uint16(len(m.shards)) //nolint:gosec // G115: at most MaxShards + 1 shards
			index[r.addr] = i
			m.shards = append(m.shards, d.shardAt(r.addr))
		}
		for s := r.first; s <= r.last; s++ {
			m.owner[s] = i
		}
	}
	m.full = true
	for _, o := range m.owner {
		if o == 0 {
			m.full = false
			break
		}
	}
	d.slots.Store(m)
	d.changes.raise()
}
