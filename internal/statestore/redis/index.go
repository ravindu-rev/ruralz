// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/redis/rueidis"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The valkey-search indexes of the Semantic Cache
// (docs/architecture/11-scalability-and-distributed-state.md "Semantic
// Cache layout"). Every Node creates every index its snapshots use on every
// primary, so none depends on another; the server makes the first of several
// FT.CREATE win. The registry, a sorted set, holds until when each index may
// hold an entry: each Node renews the time of those it uses every hour, and
// drops those whose time has passed.

const (
	// registryBeat is how often a Node renews the indexes it uses.
	registryBeat = time.Hour
	// registryMargin is how long past the TTL of an entry stored at a
	// renewal an index stays: a Node stores entries until its next renewal,
	// and may miss one.
	registryMargin = 2 * registryBeat
)

// missing returns the indexes of uses to create at now, in one order for
// every Node: those the server is not known to hold, but for the ones it
// refused lately. It forgets the indexes nothing uses.
func (v *vectors) missing(uses semanticUses, now time.Time) []statestore.SemanticIndexID {
	v.mu.Lock()
	defer v.mu.Unlock()
	maps.DeleteFunc(v.indexes, func(ix statestore.SemanticIndexID, _ indexState) bool {
		_, used := uses[ix]
		return !used
	})
	var out []statestore.SemanticIndexID
	for _, ix := range uses.sorted() {
		if s := v.indexes[ix]; !s.ready && (!s.refused || !now.Before(s.retry)) {
			out = append(out, ix)
		}
	}
	return out
}

// settle records the state of index ix on the server whose run_id is run,
// unless the shard has another server by then.
func (v *vectors) settle(run string, ix statestore.SemanticIndexID, s indexState) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.run == run {
		v.indexes[ix] = s
	}
}

// server returns the run_id of the shard's server.
func (v *vectors) server() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.run
}

// tendIndexes creates the indexes in use that sh's server lacks, and on the
// shard of the registry keeps the registry (beat). c is the State client,
// node the client of sh's server.
func (d *Driver) tendIndexes(ctx context.Context, c, node rueidis.Client, sh *shard) {
	if sh.vec.kind() != engineSearch {
		return
	}
	uses := d.needed()
	if missing := sh.vec.missing(uses, d.clk.Now()); len(missing) > 0 {
		d.createIndexes(ctx, c, node, sh, uses, missing)
	}
	if d.shardOfSlot(keys.SlotString(keys.SemanticIndexes)) == sh {
		d.beat(ctx, c, node)
	}
}

// createIndexes creates the missing indexes of uses on sh's server, whose
// client is node, until a failure that the next pass may not meet.
func (d *Driver) createIndexes(ctx context.Context, c, node rueidis.Client, sh *shard, uses semanticUses, missing []statestore.SemanticIndexID) {
	run, had := sh.vec.server(), d.registered(ctx, c, missing)
	for i, ix := range missing {
		err := d.createIndex(ctx, node, ix, uses[ix].Index.Dimensions, had[i])
		var refusal *replyError
		switch {
		case err == nil:
			sh.vec.settle(run, ix, indexState{ready: true})
			d.beatNow.Store(true)
		case !errors.As(err, &refusal), passing(refusal):
			return
		case refusal.word() == "READONLY":
			d.reconnect(ctx, sh)
			return
		default:
			now := d.clk.Now()
			sh.vec.settle(run, ix, indexState{refused: true, retry: now.Add(recheckEvery)})
			if sh.indexLog.allow(now) {
				d.log.WarnContext(ctx, "state store refuses a Semantic Cache index; its calls fail with RZ-STS-002",
					slog.String(catalog.KeyShard, sh.id), slog.String(catalog.KeyErrorType, refusal.word()))
			}
		}
		d.changes.raise()
	}
}

// passing reports an error reply that a server gives while it loads its
// data, fails over or runs a script, and that ends by itself.
func passing(e *replyError) bool {
	switch e.word() {
	case "LOADING", "CLUSTERDOWN", "MASTERDOWN", "TRYAGAIN", "BUSY":
		return true
	default:
		return false
	}
}

// registered reports which of indexes the registry holds, or may hold. An
// index is there once every primary has it, so a server without one that is
// there lost it, or came later. One that the registry says nothing of, as
// while its server loads its data, may be there: a scan that finds nothing
// costs less than entries that no lookup finds again.
func (d *Driver) registered(ctx context.Context, c rueidis.Client, indexes []statestore.SemanticIndexID) []bool {
	had := make([]bool, len(indexes))
	args := []string{"ZMSCORE"}
	for i, ix := range indexes {
		had[i] = true
		args = append(args, string(keys.AppendIndexID(nil, ix)))
	}
	m, err := d.adminOn(ctx, c, keys.SemanticIndexes, args...)
	if err != nil {
		return had
	}
	scores, _ := m.ToArray()
	for i := range min(len(scores), len(had)) {
		had[i] = !scores[i].IsNil()
	}
	return had
}

// errIndexRaced reports an index that others made and dropped while this
// Node tried to create it.
var errIndexRaced = errors.New("redis: the index changed while it was created")

// createIndex makes index ix, for vectors of dims values, on the server of
// node. One that is there already is taken as it is, unless it says that it
// covers other keys or compares in another way: then it is made anew. The
// server reads its keyspace for entries, in the background and for as long
// as that takes, only when some may be there: had is an index that this
// server lost, or may have lost, and one made anew may have had some.
func (d *Driver) createIndex(ctx context.Context, node rueidis.Client, ix statestore.SemanticIndexID, dims int, had bool) error {
	name := string(keys.AppendSemanticIndex(nil, ix))
	for range 2 {
		args := []string{"FT.CREATE", name, "ON", "HASH", "PREFIX", "1", name + ":"}
		if !had {
			args = append(args, "SKIPINITIALSCAN")
		}
		_, err := d.admin(ctx, node, append(args,
			"SCHEMA", keys.FieldVector, "VECTOR", "FLAT", "6", "TYPE", "FLOAT32", "DIM", strconv.Itoa(dims), "DISTANCE_METRIC", "COSINE",
			keys.FieldPartition, "TAG", keys.FieldStored, "NUMERIC")...)
		if !refusedWith(err, indexExistsMsg) {
			return err
		}
		info, err := d.admin(ctx, node, "FT.INFO", name)
		if refusedWith(err, lostIndexMsg) {
			continue // another Node dropped it just now
		}
		if err != nil || !foreignIndex(info, name+":", dims) {
			return err
		}
		if _, err = d.admin(ctx, node, "FT.DROPINDEX", name); err != nil && !refusedWith(err, lostIndexMsg) {
			return err
		}
		had = true
	}
	return errIndexRaced
}

// refusedWith reports whether err is an error reply that is selects.
func refusedWith(err error, is func(msg string) bool) bool {
	var refusal *replyError
	return errors.As(err, &refusal) && is(refusal.msg)
}

// indexExistsMsg reports the error reply of an FT.CREATE that came second.
func indexExistsMsg(msg string) bool {
	return strings.HasPrefix(msg, "Index ") && strings.Contains(msg, "already exists")
}

// lostIndexMsg reports the error reply of a valkey-search command that names
// an index the server does not have.
func lostIndexMsg(msg string) bool {
	return strings.HasPrefix(msg, "Index with name") && strings.Contains(msg, "not found")
}

// foreignIndex reports whether an FT.INFO reply contradicts the index that
// createIndex makes for the hashes under prefix and vectors of dims values.
// What the reply does not say contradicts nothing.
func foreignIndex(info rueidis.RedisMessage, prefix string, dims int) bool {
	top := namedValues(info)
	if prefixes := top.sub("index_definition").texts("prefixes"); len(prefixes) > 0 && (len(prefixes) > 1 || prefixes[0] != prefix) {
		return true
	}
	attributes := top.list("attributes")
	if len(attributes) == 0 {
		return false
	}
	types := map[string]string{keys.FieldVector: "VECTOR", keys.FieldPartition: "TAG", keys.FieldStored: "NUMERIC"}
	for _, m := range attributes {
		a := namedValues(m)
		name := a.text("identifier")
		want, ours := types[name]
		if !ours {
			continue
		}
		delete(types, name)
		if a.differs("type", want) {
			return true
		}
		if name != keys.FieldVector {
			continue
		}
		index := a.sub("index")
		if index.differs("dimensions", strconv.Itoa(dims)) || index.differs("distance_metric", "COSINE") ||
			index.differs("data_type", "FLOAT32") || index.sub("algorithm").differs("name", "FLAT") {
			return true
		}
	}
	return len(types) > 0
}

// values is a reply of names and values.
type values map[string]rueidis.RedisMessage

// namedValues reads m, a map or a flat array of names and values; any other
// reply has none.
func namedValues(m rueidis.RedisMessage) values {
	if m.IsMap() {
		kv, _ := m.ToMap()
		return kv
	}
	vs, _ := m.ToArray()
	out := make(values, len(vs)/2)
	for i := 0; i+1 < len(vs); i += 2 {
		if k, err := vs[i].ToString(); err == nil {
			out[k] = vs[i+1]
		}
	}
	return out
}

// text returns the value of k as text, "" for a missing or a nested one.
func (v values) text(k string) string {
	m := v[k]
	if n, err := m.ToInt64(); err == nil {
		return strconv.FormatInt(n, 10)
	}
	s, _ := m.ToString()
	return s
}

// differs reports whether k has a value that is not want, whatever its case.
func (v values) differs(k, want string) bool {
	s := v.text(k)
	return s != "" && !strings.EqualFold(s, want)
}

// list returns the elements of the value of k.
func (v values) list(k string) []rueidis.RedisMessage {
	m := v[k]
	vs, _ := m.ToArray()
	return vs
}

// texts returns the elements of the value of k as text.
func (v values) texts(k string) []string {
	m := v[k]
	vs, _ := m.AsStrSlice()
	return vs
}

// sub returns the names and values under k.
func (v values) sub(k string) values { return namedValues(v[k]) }

// beat keeps the registry, once an hour, and in the next pass whenever an
// index became ready or others are in use: it renews the time of each index
// in use, and drops the indexes whose time has passed. An index enters the
// registry once every primary has it (registered). node is the client of the
// registry's server.
func (d *Driver) beat(ctx context.Context, c, node rueidis.Client) {
	now := d.clk.Now()
	// The request is taken back before the renewal looks at the indexes, so
	// that one which becomes ready meanwhile, on another primary, is entered
	// by the next pass and not an hour later.
	if !d.beatNow.Swap(false) && now.UnixNano() < d.nextBeat.Load() {
		return
	}
	next := registryBeat
	if d.renew(ctx, c, node) != nil {
		next = recheckEvery
	}
	d.nextBeat.Store(now.Add(next).UnixNano())
}

// renew is one pass of beat.
func (d *Driver) renew(ctx context.Context, c, node rueidis.Client) error {
	m, err := d.admin(ctx, node, "TIME")
	if err != nil {
		return err
	}
	at, err := timeMs(m)
	if err != nil {
		return err
	}
	uses := d.needed()
	var whole, partial []string
	for _, ix := range uses.sorted() {
		until := at + (uses[ix].TTL + registryMargin).Milliseconds()
		entry := []string{strconv.FormatInt(until, 10), string(keys.AppendIndexID(nil, ix))}
		if d.everywhere(ix) {
			whole = append(whole, entry...)
		} else {
			partial = append(partial, entry...)
		}
	}
	if len(whole) > 0 {
		if _, err := d.adminOn(ctx, c, keys.SemanticIndexes, append([]string{"ZADD", "GT"}, whole...)...); err != nil {
			return err
		}
	}
	if len(partial) > 0 {
		if _, err := d.adminOn(ctx, c, keys.SemanticIndexes, append([]string{"ZADD", "XX", "GT"}, partial...)...); err != nil {
			return err
		}
	}
	past := "(" + strconv.FormatInt(at, 10)
	if m, err = d.adminOn(ctx, c, keys.SemanticIndexes, "ZRANGEBYSCORE", "-inf", past); err != nil {
		return err
	}
	unused, err := m.AsStrSlice()
	if err != nil || len(unused) == 0 {
		return err
	}
	for _, id := range unused {
		if ix, ok := entryID(id); ok {
			if err := d.dropIndex(ctx, c, statestore.SemanticIndexID(ix)); err != nil {
				return err
			}
		}
	}
	_, err = d.adminOn(ctx, c, keys.SemanticIndexes, "ZREMRANGEBYSCORE", "-inf", past)
	return err
}

// everywhere reports whether every primary has index ix.
func (d *Driver) everywhere(ix statestore.SemanticIndexID) bool {
	var buf [16]*shard
	for _, sh := range d.active(buf[:0]) {
		if _, state := sh.vec.view(ix); !state.ready {
			return false
		}
	}
	return true
}

// dropIndex drops index ix from every primary. One that does not have it is
// none the worse: another Node, or the servers among themselves, were
// faster.
func (d *Driver) dropIndex(ctx context.Context, c rueidis.Client, ix statestore.SemanticIndexID) error {
	name := string(keys.AppendSemanticIndex(nil, ix))
	var buf [16]*shard
	for _, sh := range d.active(buf[:0]) {
		node := d.nodeClient(c, sh.addr)
		if node == nil {
			return errNoNode
		}
		if _, err := d.admin(ctx, node, "FT.DROPINDEX", name); err != nil && !refusedWith(err, lostIndexMsg) {
			return err
		}
	}
	return nil
}
