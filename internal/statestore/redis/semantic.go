// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/redis/rueidis"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/breaker"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// The commands of the Semantic Cache
// (docs/architecture/11-scalability-and-distributed-state.md "Semantic
// Cache layout").

const (
	// searchEffort is the EF of a VSIM: how many near elements the walk of
	// the graph keeps before it takes the nearest.
	searchEffort = "100"
	// filterEffort is its FILTER-EF: how many elements the walk looks at
	// before it gives up when the filter refuses them. The main thread waits
	// for a walk before it writes to the same Vector Set, so both stay low.
	filterEffort = "200"
	// scoreSlack is more than the engines' own rounding moves a score, so
	// that no hit is left out for it.
	scoreSlack = 1e-5
	// maxSearchMs is the longest TIMEOUT that valkey-search takes.
	maxSearchMs = 60_000
	// maxTime bounds the times a server gives, in Unix milliseconds, to the
	// year 2248, so that the time between two of them is a time.Duration.
	maxTime = 1 << 43
	// entryFormat opens the stored form of an entry. An entry of another
	// format is a miss.
	entryFormat = 1
)

// unitVector returns v scaled to length 1 as little-endian 32-bit floats,
// the form both engines take. The arithmetic is the same on every
// architecture, so equal vectors give equal bytes on every Node.
func unitVector(v []float32) []byte {
	sum := 0.0
	for _, f := range v {
		// The conversion keeps the product from fusing into the sum.
		sum += float64(float64(f) * float64(f))
	}
	scale := 1 / math.Sqrt(sum)
	out := make([]byte, 0, 4*len(v))
	for _, f := range v {
		x := float32(float64(f) * scale)
		if x == 0 {
			x = 0 // no negative zero, whose bits differ
		}
		out = binary.LittleEndian.AppendUint32(out, math.Float32bits(x))
	}
	return out
}

// usageCounts returns the counts of u in the order of the stored form.
func usageCounts(u *ai.Usage) [8]*int64 {
	return [8]*int64{&u.Input, &u.CacheRead, &u.CacheWrite, &u.ExtendedCacheWrite, &u.Output, &u.Reasoning, &u.WebSearches, &u.WebFetches}
}

// entryForm returns the stored form of e: the format, the witness, the usage
// counts and the cost as varints, the currency behind its length, and the
// completion.
func entryForm(witness []byte, e *statestore.SemanticEntry) []byte {
	dst := append([]byte{entryFormat}, witness...)
	for _, n := range usageCounts(&e.Usage) {
		dst = binary.AppendUvarint(dst, uint64(*n)) //nolint:gosec // G115: SemanticStore.Valid refused a negative count
	}
	dst = binary.AppendUvarint(dst, uint64(e.Cost)) //nolint:gosec // G115: SemanticStore.Valid refused a negative cost
	dst = append(dst, byte(len(e.Currency)))        //nolint:gosec // G115: SemanticStore.Valid refused more than 3 letters
	dst = append(dst, e.Currency...)
	return append(dst, e.Completion...)
}

// readEntry reads the stored form b, whose witness is size bytes long, into
// e, whose Completion keeps its storage; false for another format or a form
// entryForm does not write.
func readEntry(b []byte, size int, e *statestore.SemanticEntry) (witness []byte, ok bool) {
	if len(b) < 1+size || b[0] != entryFormat {
		return nil, false
	}
	witness, b = b[1:1+size], b[1+size:]
	return witness, readBody(b, e)
}

// readBody reads what stands behind the witness.
func readBody(b []byte, e *statestore.SemanticEntry) bool {
	number := func() (int64, bool) {
		n, size := binary.Uvarint(b)
		if size <= 0 || n > math.MaxInt64 {
			return 0, false
		}
		b = b[size:]
		return int64(n), true
	}
	var ok bool
	for _, n := range usageCounts(&e.Usage) {
		if *n, ok = number(); !ok {
			return false
		}
	}
	if e.Cost, ok = number(); !ok || len(b) == 0 {
		return false
	}
	size := int(b[0])
	if b = b[1:]; size > len(b) || size > len("USD") || len(b)-size > statestore.MaxSemanticCompletion {
		return false
	}
	e.Currency = string(b[:size])
	e.Completion = append(e.Completion[:0], b[size:]...)
	return true
}

// place is where one entry is on one engine: the State Store key that holds
// it, and the field its MAC names, which is the element's name in a Vector
// Set and the payload's field in a hash.
func place(e engine, k *statestore.SemanticKey, id keys.EntryID) (key, field []byte) {
	ix := k.Index.ID()
	if e == engineSearch {
		return keys.AppendSemanticEntry(nil, ix, k.Principal, k.Partition, id), []byte(keys.FieldPayload)
	}
	return keys.AppendSemanticPartition(nil, ix, k.Principal, k.Partition), keys.AppendEntryID(nil, id)
}

// encodeStore writes the EVALSHA of one store for ticket k: the partition's
// Vector Set or the entry's hash, the partition's order and the principal's
// two keys, whose hash tag puts them on one shard.
func (d *Driver) encodeStore(tr *trip, k int, s *statestore.SemanticStore) {
	e, ix := tr.tickets[k].sh.vec.kind(), s.Key.Index.ID()
	unit := unitVector(s.Vector)
	id := keys.EntryIDOf(unit)
	key, field := place(e, &s.Key, id)
	now := d.clk.Now()
	delay := statestore.ReceiptDelay(s.Received, now).Milliseconds()
	entry := entryForm(d.witness(e, unit, now.UnixMilli()-delay), &s.Entry)
	payload := d.mac.Seal(make([]byte, 0, d.mac.SealedLen(len(entry))), key, field, entry)
	op := opSearchHash
	if e != engineSearch {
		op = opVectorSet
		payload = base64.StdEncoding.AppendEncode(nil, payload)
	}
	tr.cmd(k, "EVALSHA", d.sha, "4")
	tr.key(string(key))
	tr.key(string(keys.AppendSemanticOrder(nil, ix, s.Key.Principal, s.Key.Partition)))
	tr.key(string(keys.AppendSemanticLedger(nil, s.Key.Principal)))
	tr.key(string(keys.AppendSemanticPartitions(nil, s.Key.Principal)))
	tr.arg(op)
	tr.arg(string(keys.AppendSemanticField(nil, ix, s.Key.Partition)))
	tr.arg(string(keys.AppendEntryID(nil, id)))
	tr.arg(strconv.FormatInt(ceilMs(s.TTL), 10))
	tr.arg(strconv.FormatInt(delay, 10))
	tr.arg(strconv.Itoa(s.Size() + d.sealedSize(e, s.Key.Index.Dimensions)))
	tr.arg(strconv.FormatInt(d.lim.SemanticPartitionEntries, 10))
	tr.arg(strconv.FormatInt(d.lim.SemanticPrincipalEntries, 10))
	tr.arg(strconv.FormatInt(d.lim.SemanticPrincipalBytes, 10))
	tr.arg(strconv.Itoa(d.lim.SemanticTrim))
	tr.arg(string(unit))
	tr.arg(string(payload))
	if e == engineSearch {
		tr.arg(string(keys.AppendSemanticTag(nil, s.Key.Principal, s.Key.Partition)))
	}
}

// storable reports whether sh holds the index of s. A store waits for
// nothing: the lookup before it already waited for the index. Where the
// clocks of the Node and of the server disagree every Node would refuse the
// entry, which would only take the place of a good one.
func (d *Driver) storable(ctx context.Context, sh *shard, s *statestore.SemanticStore) bool {
	ix := s.Key.Index.ID()
	_, used := d.needed()[ix]
	_, state := sh.vec.view(ix)
	if !used || !state.ready {
		return false
	}
	if c := sh.vec.clock.Load(); c != nil && !d.agrees(c.now(d.clk)) {
		d.warnRefused(ctx, clockWarning)
		return false
	}
	return true
}

// warnRefused logs, rate-limited, why an entry was not served or stored.
func (d *Driver) warnRefused(ctx context.Context, warning string) {
	if d.macLog.allow(d.clk.Now()) {
		d.log.WarnContext(ctx, warning) //nolint:sloglint // one of three constant warnings, which tests match verbatim
	}
}

// encodeLookup writes the search of a lookup for the vector unit on engine e
// and a TIME behind it. The server leaves out what had expired by the latest
// reading of its clock, and at most left passes before it gives a search up.
// With a MAC key valkey-search returns the vector of the hit, too.
func (d *Driver) encodeLookup(tr *trip, e engine, l *statestore.SemanticLookup, unit []byte, left time.Duration) {
	since := int64(0)
	if c := tr.tickets[0].sh.vec.clock.Load(); c != nil {
		since = max(c.now(d.clk)-l.MaxAge.Milliseconds(), 0)
	}
	ix := l.Key.Index.ID()
	if e == engineVectorSets {
		tr.cmd(0, "VSIM")
		tr.key(string(keys.AppendSemanticPartition(nil, ix, l.Key.Principal, l.Key.Partition)))
		for _, a := range [...]string{
			"FP32", string(unit), "WITHSCORES", "WITHATTRIBS", "COUNT", "1", "EF", searchEffort,
			"FILTER", ".t >= " + strconv.FormatInt(since, 10), "FILTER-EF", filterEffort,
		} {
			tr.arg(a)
		}
		if l.MinSimilarity > 0 {
			// The server's score is (1 + cosine) / 2, and EPSILON how far
			// below 1 it may be: without a hit no entry crosses the network.
			tr.arg("EPSILON")
			tr.arg(strconv.FormatFloat((1-l.MinSimilarity)/2+scoreSlack, 'f', -1, 64))
		}
	} else {
		tag := string(keys.AppendSemanticTag(nil, l.Key.Principal, l.Key.Partition))
		tr.cmd(0, "FT.SEARCH")
		for _, a := range [...]string{
			string(keys.AppendSemanticIndex(nil, ix)),
			"@" + keys.FieldPartition + ":{" + tag + "} @" + keys.FieldStored + ":[" + strconv.FormatInt(since, 10) + " +inf]" +
				"=>[KNN 1 @" + keys.FieldVector + " $q AS d]",
			"PARAMS", "2", "q", string(unit), "LIMIT", "0", "1", "DIALECT", "2",
			"TIMEOUT", strconv.FormatInt(min(max(left.Milliseconds(), 1), maxSearchMs), 10), "RETURN",
		} {
			tr.arg(a)
		}
		returned := []string{"3", "d", keys.FieldStored, keys.FieldPayload}
		if d.mac.Enabled() {
			returned = []string{"4", "d", keys.FieldStored, keys.FieldPayload, keys.FieldVector}
		}
		for _, a := range returned {
			tr.arg(a)
		}
		if d.topo == statestore.TopologyCluster {
			// The lane reaches the shard that holds the whole partition: the
			// others need not search theirs.
			tr.arg("LOCALONLY")
		}
	}
	tr.cmd(0, "TIME")
}

// nearest is the entry a search found.
type nearest struct {
	id keys.EntryID
	// cos is the cosine of its vector and the lookup's.
	cos float64
	// at is when it was stored, in server milliseconds.
	at int64
	// payload is its stored form.
	payload []byte
	// vector is the one that valkey-search holds for it, for a Node with a
	// MAC key.
	vector []byte
}

// parseNearest reads the replies of a lookup for the vector unit into l. An
// entry that is too far, too old by the server's TIME, or that this Node did
// not write as it stands is a miss. With a MAC key the server's score only
// spares the Node an entry that is too far: l learns the Node's own alone.
func (d *Driver) parseNearest(ctx context.Context, tr *trip, e engine, l *statestore.SemanticLookup, unit []byte) *statestore.Error {
	m, _, err := tr.result(0)
	if err != nil {
		return tr.failure(ctx, 0, err)
	}
	now, err := serverMs(tr, 1)
	if err == nil && (now < 0 || now > maxTime) {
		err = errBadTime
	}
	if err != nil {
		return tr.failure(ctx, 1, err)
	}
	tr.shardOf(0).vec.clock.Store(&serverClock{ms: now, at: d.clk.Now()})
	read := readVectorSet
	if e == engineSearch {
		read = readSearch
	}
	n, found, ok := read(m, &l.Key)
	if !ok {
		tr.fail(0)
		return statestore.ErrFailed
	}
	age := time.Duration(now-n.at) * time.Millisecond
	if !found || !l.Meets(statestore.SemanticSimilarity(n.cos+scoreSlack), age) {
		return nil
	}
	if !d.agrees(now) {
		d.warnRefused(ctx, clockWarning)
		return nil
	}
	mark, genuine := d.open(e, l, unit, now, &n)
	if !genuine {
		l.Reset()
		d.warnRefused(ctx, d.mac.Refusal(mark))
		return nil
	}
	if !l.Hit(statestore.SemanticSimilarity(n.cos), age) {
		l.Reset()
	}
	return nil
}

// open reads the stored form of n into l.Entry and, with a MAC key, puts the
// Node's cosine into n.cos. It is false, with the mark that form has, for an
// entry that this Node did not write as it stands: another tag, or one that
// does not cover the entry's time or its vector.
func (d *Driver) open(e engine, l *statestore.SemanticLookup, unit []byte, server int64, n *nearest) (mark byte, genuine bool) {
	if len(n.payload) == 0 {
		return keys.MarkUntagged, false
	}
	mark = n.payload[0]
	key, field := place(e, &l.Key, n.id)
	entry, ok := d.mac.OpenPayload(key, field, mark, n.payload[1:])
	if !ok {
		return mark, false
	}
	witness, ok := readEntry(entry, d.witnessLen(e, l.Key.Index.Dimensions), &l.Entry)
	return mark, ok && (!d.mac.Enabled() || attest(e, witness, unit, server, n))
}

// entryTime reads the time beside an entry; false for text no store writes.
func entryTime(s string) (int64, bool) {
	at, err := strconv.ParseInt(s, 10, 64)
	return at, err == nil && at >= 0 && at <= maxTime
}

// readVectorSet reads a VSIM reply: a map of at most one element's name to
// its score and attributes, or an empty array for a set that does not exist.
// ok is false for another reply; an element this driver did not write is
// found without a payload.
func readVectorSet(m rueidis.RedisMessage, _ *statestore.SemanticKey) (n nearest, found, ok bool) {
	if m.IsArray() {
		vs, err := m.ToArray()
		return n, false, err == nil && len(vs) == 0
	}
	kv, err := m.ToMap()
	if err != nil || len(kv) > 1 {
		return n, false, false
	}
	for name, v := range kv {
		pair, err := v.ToArray()
		if err != nil || len(pair) != 2 {
			return n, false, false
		}
		score, err := pair[0].AsFloat64()
		if err != nil {
			return n, false, false
		}
		n.cos, found = 2*score-1, true
		attributes, _ := pair[1].ToString()
		at, payload, ok := readAttributes(attributes)
		if id, named := entryID(name); ok && named {
			n.id, n.at, n.payload = id, at, payload
		}
	}
	return n, found, true
}

// readAttributes reads the attributes that the store script writes,
// {"t":<time>,"s":<size>,"v":"<base64>"}; false for any other text.
func readAttributes(s string) (at int64, payload []byte, ok bool) {
	s, ok = strings.CutPrefix(s, `{"t":`)
	t, s, okT := strings.Cut(s, `,"s":`)
	_, s, okS := strings.Cut(s, `,"v":"`)
	s, okV := strings.CutSuffix(s, `"}`)
	if !ok || !okT || !okS || !okV {
		return 0, nil, false
	}
	at, ok = entryTime(t)
	if !ok {
		return 0, nil, false
	}
	payload, err := base64.StdEncoding.DecodeString(s)
	return at, payload, err == nil
}

// entryID reads an entry's name, 32 lowercase hex characters.
func entryID(s string) (id keys.EntryID, ok bool) {
	d, ok := keys.ParseToken(s)
	return keys.EntryID(d), ok
}

// readSearch reads an FT.SEARCH reply: the number of hits, then for the hit
// its key and its fields. ok is false for another reply; a hash outside k's
// partition, one that expired while the search ran, or one with a time that
// no store writes is no hit.
func readSearch(m rueidis.RedisMessage, k *statestore.SemanticKey) (n nearest, found, ok bool) {
	vs, err := m.ToArray()
	if err != nil || len(vs) == 0 {
		return n, false, false
	}
	if count, err := vs[0].AsInt64(); err != nil || count < 0 {
		return n, false, false
	}
	if len(vs) < 3 {
		return n, false, true
	}
	name, err := vs[1].ToString()
	if err != nil {
		return n, false, false
	}
	fields, err := vs[2].AsStrMap()
	if err != nil {
		return n, false, false
	}
	prefix := string(keys.AppendSemanticPartition(nil, k.Index.ID(), k.Principal, k.Partition)) + ":"
	name, ours := strings.CutPrefix(name, prefix)
	id, named := entryID(name)
	payload, held := fields[keys.FieldPayload]
	if !ours || !named || !held {
		return n, false, true
	}
	distance, err := strconv.ParseFloat(fields["d"], 64)
	if err != nil {
		return n, false, false
	}
	at, timed := entryTime(fields[keys.FieldStored])
	return nearest{id: id, cos: 1 - distance, at: at, payload: []byte(payload), vector: []byte(fields[keys.FieldVector])}, timed, true
}

// writeSemantic hands Semantic Cache stores to the vector client. Without
// one no index is in use, and they fail.
func (d *Driver) writeSemantic(ctx context.Context, stores []*statestore.Write) {
	if v := d.semantic.Load(); v != nil {
		v.write(ctx, stores)
		return
	}
	for _, w := range stores {
		w.Err, w.Applied = nil, false
		if w.Semantic != nil {
			w.Semantic.Outcome = 0
		}
		if ctx.Err() != nil || w.Timeout <= 0 {
			d.skipWrite(w, statestore.ErrNotAttempted)
		} else {
			d.skipWrite(w, statestore.ErrFailed)
		}
	}
}

var _ statestore.SemanticChecker = (*Driver)(nil)

// CheckSemantic returns the failure that the lookup c would have at once, and
// counts it (statestore.SemanticChecker).
func (d *Driver) CheckSemantic(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) *statestore.Error {
	var err *statestore.Error
	v := d.semantic.Load()
	switch _, timely := d.callTimeout(ctx, rb, c.Timeout); {
	case v != nil && c.Semantic != nil:
		err = v.check(&c.Semantic.Key, timely)
	case !timely:
		err = statestore.ErrNotAttempted
	default:
		err = statestore.ErrFailed
	}
	if err != nil {
		d.count(stripeOf(rb), emit.StateOpSemanticGet, err.Result())
	}
	return err
}

// check returns the failure that look and reach end a lookup of k with before
// they wait for anything, whatever vector it has. timely says that the request
// has time left for it.
func (d *Driver) check(k *statestore.SemanticKey, timely bool) *statestore.Error {
	sh, ix := d.shardOfSlot(keys.DigestSlot(k.Principal)), k.Index.ID()
	e, state := sh.vec.view(ix)
	_, used := d.needed()[ix]
	switch {
	case e == engineNone:
		return statestore.ErrUnsupported
	case !timely:
		return statestore.ErrNotAttempted
	case d.closed.Load():
		return statestore.ErrFailed
	case sh.brk.State() == breaker.Open:
		return statestore.ErrBreakerOpen
	case !used, state.refused:
		return statestore.ErrFailed
	default:
		return nil
	}
}

// readSemantic runs one Semantic Cache lookup. Without a vector client no
// index is in use, and it is answered like the stores.
func (d *Driver) readSemantic(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) {
	c.Done, c.Err, c.Elapsed, c.Batch, c.Trip = false, nil, 0, -1, statestore.TripSingle
	if c.Semantic != nil {
		c.Semantic.Reset()
	}
	if v := d.semantic.Load(); v != nil {
		v.look(ctx, rb, c)
		return
	}
	if _, ok := d.callTimeout(ctx, rb, c.Timeout); !ok {
		c.Err = statestore.ErrNotAttempted
	} else {
		c.Err = statestore.ErrFailed
	}
	d.count(stripeOf(rb), emit.StateOpSemanticGet, c.Err.Result())
}
