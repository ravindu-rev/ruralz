// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestoretest_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
)

// refDriver is a second, deliberately plain implementation of the script
// semantics on Redis-like strings and hashes keyed by the real key
// layout, built independently of the memory driver. The conformance suite
// passing on both shows it encodes the semantics rather than one
// implementation's choices; its raw keys give the suite's Inspect and
// Tamper cases a second backend. A peer (newRefPeer) shares the keys, the
// lock and the clock with its own MAC key, as another Node of the Cell.
type refDriver struct {
	mu     *sync.Mutex
	clk    *clocktest.Fake
	mac    *keys.MAC
	model  *statestoretest.Model
	str    map[string]refValue
	hash   map[string]*refHash
	closed bool

	semantic *statestoretest.SemanticModel
	uses     map[statestore.SemanticIndex]bool
	// told is when the last shard has told that it offers vector search, a
	// while after the driver answers for the first; zero without an index.
	told time.Time
	// off is what the Node clock is ahead of the store's.
	off time.Duration
}

type refValue struct {
	v   string
	exp int64 // Unix ms; gone when now > exp
}

type refHash struct {
	f   map[string][]byte
	ord []string // variant hex digests in store order
	exp int64
}

func newRefDriver(clk *clocktest.Fake, o statestoretest.OpenOptions) (*refDriver, error) {
	mac, err := keys.NewMAC(o.MACKey)
	if err != nil {
		return nil, err
	}
	return &refDriver{
		mu: &sync.Mutex{}, clk: clk, mac: mac, model: statestoretest.NewModel(), str: map[string]refValue{}, hash: map[string]*refHash{},
		semantic: statestoretest.NewSemanticModel(o.Limits),
	}, nil
}

// newRefPeer returns a driver on r's keys with its own MAC key.
func newRefPeer(r *refDriver, macKey []byte) (*refDriver, error) {
	mac, err := keys.NewMAC(macKey)
	if err != nil {
		return nil, err
	}
	return &refDriver{mu: r.mu, clk: r.clk, mac: mac, model: r.model, str: r.str, hash: r.hash, semantic: r.semantic}, nil
}

// SetSemantic takes the indexes in use, which each driver has its own of.
func (r *refDriver) SetSemantic(uses []statestore.SemanticUse) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uses = map[statestore.SemanticIndex]bool{}
	for _, u := range uses {
		r.uses[u.Index] = true
	}
	if r.told.IsZero() {
		r.told = r.clk.Now().Add(20 * time.Millisecond)
	}
}

// semanticGet answers one Semantic Cache lookup by the model.
func (r *refDriver) semanticGet(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) {
	c.Done, c.Err, c.Trip, c.Batch = false, nil, statestore.TripSingle, -1
	now := r.clk.Now()
	switch l := c.Semantic; {
	case !r.budget(ctx, rb, c.Timeout):
		c.Err = statestore.ErrNotAttempted
	case r.closed, l == nil, !r.uses[l.Key.Index], !r.semantic.Lookup(r.mac, now, now.Add(r.off), l):
		c.Err = statestore.ErrFailed
	default:
		c.Done = true
	}
}

func (r *refDriver) nowMs() int64 { return r.clk.Now().UnixMilli() }

func (r *refDriver) get(k string) (string, bool) {
	v, ok := r.str[k]
	if !ok || r.nowMs() > v.exp {
		delete(r.str, k)
		return "", false
	}
	return v.v, true
}

func (r *refDriver) getHash(k string) *refHash {
	h, ok := r.hash[k]
	if !ok || r.nowMs() > h.exp {
		delete(r.hash, k)
		return nil
	}
	return h
}

func (r *refDriver) budget(ctx context.Context, rb *statestore.RequestBudget, t time.Duration) bool {
	if ctx.Err() != nil || rb == nil {
		return t > 0 && ctx.Err() == nil
	}
	now := r.clk.Now()
	_, ok := rb.CallTimeout(ctx, now, t)
	if ok {
		// The answer takes no time.
		rb.Begin(now)
		rb.Spend(0)
	}
	return ok
}

func (r *refDriver) Consume(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(calls) == 0 {
		return 0
	}
	slot, n := keys.SlotOf(calls[0]), 1
	for slot >= 0 && n < len(calls) && keys.SlotOf(calls[n]) == slot {
		n++
	}
	group := calls[:n]
	t := group[0].Timeout
	for _, c := range group {
		if c.Kind == statestore.OpBudget {
			c.Budget.Reset()
		}
		c.Done, c.Err, c.Trip, c.Batch = false, nil, statestore.TripSingle, -1
		if n > 1 {
			c.Trip, c.Batch = statestore.TripScriptMulti, 0
		}
		t = min(t, c.Timeout)
	}
	fail := func(e *statestore.Error) int {
		for _, c := range group {
			if c.Kind == statestore.OpBudget {
				c.Budget.Reset()
			}
			c.Done, c.Err = false, e
		}
		return n
	}
	switch {
	case slot < 0 || r.closed:
		return fail(statestore.ErrFailed)
	case !r.budget(ctx, rb, t):
		return fail(statestore.ErrNotAttempted)
	}
	now := r.clk.Now()
	node := now.Add(r.off)
	script := r.model.Budgets(node, now)
	denied := false
	for _, c := range group {
		var allowed bool
		switch c.Kind {
		case statestore.OpBudget:
			if ok, _ := script.Decide(&c.Budget); !ok {
				return fail(statestore.ErrFailed)
			}
			allowed = c.Budget.Allowed
		case statestore.OpPluginIncr:
			if !r.pluginIncr(&c.Plugin) {
				return fail(statestore.ErrFailed)
			}
			allowed = true
		case statestore.OpGCRA:
			g := &c.GCRA
			if !r.model.GCRA(now, g) {
				return fail(statestore.ErrFailed)
			}
			allowed = g.Allowed
			if allowed {
				for _, l := range g.Limits {
					tat, _ := r.model.TAT(g.Policy, l, g.Digest)
					_, tau, _ := statestoretest.GCRAParams(l)
					px := max(1, int64(math.Ceil((tat-statestoretest.GCRAMicros(g.ServerNow)+tau)/1000)))
					k := string(keys.AppendRateLimit(nil, g.Policy, l, g.Digest))
					r.str[k] = refValue{strconv.FormatFloat(tat, 'g', 17, 64), r.nowMs() + px}
				}
			}
		default:
			q := &c.Quota
			if ok, _ := r.model.Quota(node, now, q); !ok {
				return fail(statestore.ErrFailed)
			}
			allowed = q.Allowed
			if allowed {
				k := string(keys.AppendQuotaCounter(nil, q.Name, q.Window, q.Month, q.WindowStart, q.Digest))
				exp := q.WindowEnd.Add(q.WindowEnd.Sub(q.WindowStart)).UnixMilli()
				if _, held := r.get(k); held {
					exp = r.str[k].exp
				}
				r.str[k] = refValue{strconv.FormatInt(q.Used, 10), exp}
			}
		}
		c.Done = true
		if !allowed {
			denied = true
			break
		}
	}
	if !denied {
		script.Reserve()
		for _, c := range group {
			if c.Kind == statestore.OpBudget {
				r.reserve(&c.Budget)
			}
		}
	}
	return n
}

// reserve writes the keys of one reserved budget: its amounts on the
// counters of its windows, and a record of one line per counter, the
// amount and the counter's key.
func (r *refDriver) reserve(b *statestore.Budget) {
	var record strings.Builder
	var last int64
	for _, l := range b.Limits {
		k := string(keys.AppendBudgetCounter(nil, l.BudgetCounter, l.WindowStart, b.Digest))
		exp := l.WindowEnd.Add(l.WindowEnd.Sub(l.WindowStart)).UnixMilli()
		r.add(k, l.Amount, exp)
		fmt.Fprintf(&record, "%d %s\n", l.Amount, k)
		last = max(last, exp)
	}
	exp := min(last, r.nowMs()+statestore.ReservationTTL.Milliseconds())
	r.str[string(keys.AppendReservation(nil, b.ID, b.Digest))] = refValue{record.String(), exp}
}

// add adds n to counter k, within 0 and the most a budget counter holds;
// a counter it creates expires at exp.
func (r *refDriver) add(k string, n, exp int64) {
	v, held := r.get(k)
	if held {
		exp = r.str[k].exp
	}
	count, _ := strconv.ParseInt(v, 10, 64)
	r.str[k] = refValue{strconv.FormatInt(min(max(count+n, 0), statestore.MaxBudgetCount), 10), exp}
}

// settle settles a reservation by its record.
func (r *refDriver) settle(st *statestore.Settlement) (applied, ok bool) {
	applied, ok = r.model.Settle(r.clk.Now(), st)
	if !applied {
		return applied, ok
	}
	k := string(keys.AppendReservation(nil, st.ID, st.Digest))
	record, _ := r.get(k)
	delete(r.str, k)
	for i, line := range strings.Split(strings.TrimSuffix(record, "\n"), "\n") {
		amount, counter, _ := strings.Cut(line, " ")
		if _, live := r.get(counter); live {
			held, _ := strconv.ParseInt(amount, 10, 64)
			r.add(counter, st.Charges[i].Amount-held, 0)
		}
	}
	return true, true
}

func (r *refDriver) Read(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var others []*statestore.Call
	first := -1
	for i, c := range calls {
		if c.Kind == statestore.OpSemanticGet {
			r.semanticGet(ctx, rb, c)
			continue
		}
		if len(others) == 0 {
			first = i
		}
		others = append(others, c)
	}
	if len(others) == 0 {
		return
	}
	t := others[0].Timeout
	for _, c := range others {
		c.Done, c.Err, c.Trip, c.Batch = false, nil, statestore.TripPipeline, -1
		if len(others) > 1 {
			c.Batch = first
		}
		t = min(t, c.Timeout)
	}
	ok := r.budget(ctx, rb, t)
	for _, c := range others {
		if !ok {
			c.Err = statestore.ErrNotAttempted
			continue
		}
		if c.Kind == statestore.OpPluginGet {
			v, held := r.get(c.Plugin.Key)
			c.Plugin.Found, c.Plugin.Value = held, nil
			if held {
				c.Plugin.Value = []byte(v)
			}
			c.Done = true
			continue
		}
		l := &c.Lookup
		if !l.SkipToken {
			gen, held := r.get(string(keys.AppendCacheGeneration(nil, l.Key.URI)))
			l.Token, l.HasToken = keys.ParseToken(gen)
			l.HasToken = l.HasToken && held
		}
		l.Partition, l.Names, l.Found, l.Entry, l.Resident = false, "", false, nil, 0
		pk := keys.AppendCachePartition(nil, l.Key)
		if h := r.getHash(string(pk)); h != nil {
			l.Partition, l.Names = true, string(h.f[keys.FieldNames])
			field := keys.AppendField(nil, keys.FieldEntry, l.Variant)
			if stored, ok := h.f[string(field)]; ok {
				at, _ := strconv.ParseInt(string(h.f[string(keys.AppendField(nil, keys.FieldTime, l.Variant))]), 10, 64)
				if l.Entry, l.Found = r.unseal(pk, field, stored, at); l.Found {
					l.Resident = time.Duration(max(r.nowMs()-at, 0)) * time.Millisecond
				}
			}
		}
		c.Done = true
	}
}

func (r *refDriver) Write(ctx context.Context, batch []*statestore.Write) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range batch {
		w.Err, w.Applied = nil, false
		if w.Timeout <= 0 || ctx.Err() != nil {
			w.Err = statestore.ErrNotAttempted
			continue
		}
		switch {
		case w.Kind == statestore.OpSemanticSet:
			now := r.clk.Now()
			if st := w.Semantic; r.closed || st == nil || !r.uses[st.Key.Index] || !r.semantic.Store(r.mac, now, now.Add(r.off), st) {
				w.Err = statestore.ErrFailed
				continue
			}
			w.Applied = w.Semantic.Outcome == statestore.SemanticStored
		case w.Kind == statestore.OpRefund:
			units, valid := statestore.Cost(w.Refund.Units)
			if !valid {
				w.Err = statestore.ErrFailed
				continue
			}
			k := string(keys.AppendQuotaCounter(nil, w.Refund.Name, w.Refund.Window, w.Refund.Month, w.Refund.WindowStart, w.Refund.Digest))
			if v, ok := r.get(k); ok && v != "0" {
				n, _ := strconv.ParseInt(v, 10, 64)
				r.str[k] = refValue{strconv.FormatInt(n-min(units, n), 10), r.str[k].exp}
				r.model.Refund(w.Refund)
				w.Applied = true
			}
		case w.Kind == statestore.OpSettle:
			applied, ok := r.settle(w.Settle)
			if !ok {
				w.Err = statestore.ErrFailed
				continue
			}
			w.Applied = applied
		case w.Kind == statestore.OpPluginIncr:
			if !r.pluginIncr(&w.Plugin) {
				w.Err = statestore.ErrFailed
				continue
			}
			w.Applied = true
		case w.Kind == statestore.OpCacheInvalidate:
			r.str[string(keys.AppendCacheGeneration(nil, w.Invalidate))] = refValue{string(keys.AppendToken(nil, w.Bump)), r.nowMs() + genTTLMs}
			w.Applied = true
		case (w.Lease == nil || w.Lease.Mode == statestore.LeaseRefresh) && !r.inTime():
			w.Err = statestore.ErrFailed
		case w.Lease != nil:
			w.Applied = r.lease(w.Lease)
		default:
			w.Applied = r.store(w.Cache)
		}
	}
}

// nodeMs is the Node's time in Unix milliseconds.
func (r *refDriver) nodeMs() int64 { return r.clk.Now().Add(r.off).UnixMilli() }

// inTime reports a Node clock that a MAC key allows: at most a minute off the
// store's.
func (r *refDriver) inTime() bool {
	return !r.mac.Enabled() || max(r.nodeMs()-r.nowMs(), r.nowMs()-r.nodeMs()) <= 60_000
}

// seal returns the stored form of an entry whose response arrived delay
// milliseconds ago. A MAC key puts the byte 2 and the Node's time of that
// before the entry.
func (r *refDriver) seal(pk, field, entry []byte, delay int64) []byte {
	if r.mac.Enabled() {
		sealed, _ := binary.Append([]byte{2}, binary.BigEndian, r.nodeMs()-delay)
		entry = append(sealed, entry...)
	}
	return r.mac.Seal(nil, pk, field, entry)
}

// unseal returns the entry that stored holds beside the time at, unless a MAC
// key tells that it is not that of this place or of about that time.
func (r *refDriver) unseal(pk, field, stored []byte, at int64) ([]byte, bool) {
	b, ok := r.mac.Open(pk, field, stored)
	if !ok || !r.mac.Enabled() {
		return b, ok
	}
	if len(b) < 9 || b[0] != 2 || !r.inTime() {
		return nil, false
	}
	// Times that no float64 holds exactly are far off in any case.
	sealed := float64(binary.BigEndian.Uint64(b[1:9]))
	early, late := min(sealed, float64(at)), max(sealed, float64(at))
	if late-early > 60_000 || late-float64(r.nowMs()) > 60_000 {
		return nil, false
	}
	return b[9:], true
}

// genTTLMs is the 26 h generation key TTL.
const genTTLMs = 26 * 3600 * 1000

// generation is the generation step: create the key holding tok unless
// one exists, or check that it holds tok, renewing its TTL when renew.
func (r *refDriver) generation(uri statestore.Digest, tok statestore.Token, create, renew bool) bool {
	k := string(keys.AppendCacheGeneration(nil, uri))
	v, held := r.get(k)
	text := string(keys.AppendToken(nil, tok))
	switch {
	case create && held, !create && (!held || v != text):
		return false
	case create || renew:
		r.str[k] = refValue{text, r.nowMs() + genTTLMs}
	}
	return true
}

func (r *refDriver) store(c *statestore.CacheStore) bool {
	delay := r.delayMs(c.Received)
	if !r.generation(c.Key.URI, c.Generation, c.Create, true) {
		return false
	}
	pk := keys.AppendCachePartition(nil, c.Key)
	lk := string(keys.AppendCacheLease(nil, c.Key))
	if _, held := r.get(lk); held {
		return false
	}
	r.str[lk] = refValue{strconv.FormatUint(c.Token, 10), r.nowMs() + 1000}
	h := r.getHash(string(pk))
	if h != nil && string(h.f[keys.FieldNames]) != c.Names {
		h = nil
	}
	ttl := min(max((c.TTL+time.Millisecond-1).Milliseconds(), 1), 25*3600*1000)
	if h == nil {
		h = &refHash{f: map[string][]byte{keys.FieldNames: []byte(c.Names)}}
	} else {
		ttl = min(max(h.exp-r.nowMs(), ttl), 25*3600*1000)
	}
	r.hash[string(pk)] = h
	vh := string(keys.AppendHex(nil, c.Variant))
	h.ord = append(slices.DeleteFunc(h.ord, func(s string) bool { return s == vh }), vh)
	h.f["t:"+vh] = []byte(strconv.FormatInt(r.nowMs()-delay, 10))
	field := keys.AppendField(nil, keys.FieldEntry, c.Variant)
	h.f[string(field)] = r.seal(pk, field, c.Entry, delay)
	for len(h.ord) > 8 {
		for _, p := range []string{"t:", "e:"} {
			delete(h.f, p+h.ord[0])
		}
		h.ord = h.ord[1:]
	}
	h.exp = r.nowMs() + ttl
	return true
}

func (r *refDriver) lease(l *statestore.CacheLease) bool {
	pk := keys.AppendCachePartition(nil, l.Key)
	lk := string(keys.AppendCacheLease(nil, l.Key))
	tok, held := r.get(lk)
	if l.Mode == statestore.LeaseTake {
		if held {
			return false
		}
		r.str[lk] = refValue{strconv.FormatUint(l.Token, 10), r.nowMs() + 5000}
		return true
	}
	if !r.generation(l.Key.URI, l.Generation, false, l.Mode == statestore.LeaseRefresh) {
		return false
	}
	if !held || tok != strconv.FormatUint(l.Token, 10) {
		return false
	}
	h := r.getHash(string(pk))
	vh := string(keys.AppendHex(nil, l.Variant))
	if l.Mode == statestore.LeaseEndStale {
		if h != nil {
			h.ord = slices.DeleteFunc(h.ord, func(s string) bool { return s == vh })
			for _, p := range []string{"t:", "e:"} {
				delete(h.f, p+vh)
			}
		}
		return true
	}
	if h == nil || h.f["e:"+vh] == nil {
		return false
	}
	field, delay := keys.AppendField(nil, keys.FieldEntry, l.Variant), r.delayMs(l.Received)
	h.f[string(field)] = r.seal(pk, field, l.Entry, delay)
	h.f["t:"+vh] = []byte(strconv.FormatInt(r.nowMs()-delay, 10))
	return true
}

// delayMs is a write's receipt delay in whole milliseconds.
func (r *refDriver) delayMs(received time.Time) int64 {
	return int64(statestore.ReceiptDelay(received, r.clk.Now().Add(r.off)) / time.Millisecond)
}

func (r *refDriver) AdmitStoreBytes(statestore.CacheKey, int) bool { return true }
func (r *refDriver) Supports(c statestore.Capability) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	has := statestore.CapScripts
	if !r.told.IsZero() && !r.clk.Now().Before(r.told) {
		has |= statestore.CapVectorSets
	}
	return has&c == c
}
func (r *refDriver) RoundTrips() bool { return true }
func (r *refDriver) Status() statestore.Status {
	return statestore.Status{EvictionPolicy: statestore.Yes, CacheEvictionPolicy: statestore.Yes}
}

func (r *refDriver) Close(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

// inspect answers the suite's Inspect from the raw keys.
func (r *refDriver) inspect(k statestoretest.Key) (statestoretest.Stored, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var key string
	switch k.Kind {
	case statestoretest.KeyRateLimit:
		key = string(keys.AppendRateLimit(nil, k.Policy, k.Limit, k.Digest))
	case statestoretest.KeyQuota:
		key = string(keys.AppendQuotaCounter(nil, k.Name, k.Window, k.Month, k.WindowStart, k.Digest))
	case statestoretest.KeyBudget:
		key = string(keys.AppendBudgetCounter(nil, k.Counter, k.WindowStart, k.Digest))
	case statestoretest.KeyReservation:
		key = string(keys.AppendReservation(nil, k.ID, k.Digest))
	case statestoretest.KeyCacheGeneration:
		key = string(keys.AppendCacheGeneration(nil, k.Cache.URI))
	case statestoretest.KeyCacheLease:
		key = string(keys.AppendCacheLease(nil, k.Cache))
	default:
		h := r.getHash(string(keys.AppendCachePartition(nil, k.Cache)))
		if h == nil {
			return statestoretest.Stored{}, false
		}
		return statestoretest.Stored{Value: string(h.f[keys.FieldNames]), TTL: time.Duration(h.exp-r.nowMs()) * time.Millisecond}, true
	}
	v, ok := r.get(key)
	return statestoretest.Stored{Value: v, TTL: time.Duration(r.str[key].exp-r.nowMs()) * time.Millisecond}, ok
}

func TestConformanceReferenceDriver(t *testing.T) {
	var mu sync.Mutex
	reg := map[statestore.Driver]*refDriver{}
	get := func(d statestore.Driver) *refDriver {
		mu.Lock()
		defer mu.Unlock()
		return reg[d]
	}
	statestoretest.RunConformance(t, statestoretest.Harness{
		Exact: true, Parallel: true, DigestSlot: keys.DigestSlot, VectorSearch: true,
		ReadSemantic: func(t *testing.T, d statestore.Driver, k statestore.SemanticKey, v []float32) statestoretest.SemanticRecord {
			r := get(d)
			r.mu.Lock()
			defer r.mu.Unlock()
			e, ok := r.semantic.Record(k, v)
			if !ok {
				t.Fatal("no Semantic Cache entry to read")
			}
			return e
		},
		WriteSemantic: func(_ *testing.T, d statestore.Driver, e statestoretest.SemanticRecord) {
			r := get(d)
			r.mu.Lock()
			defer r.mu.Unlock()
			r.semantic.Put(e)
		},
		Open: func(t *testing.T, o statestoretest.OpenOptions) statestore.Driver {
			r, err := newRefDriver(clocktest.New(start()), o)
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			reg[r] = r
			mu.Unlock()
			return r
		},
		OpenPeer: func(t *testing.T, d statestore.Driver, o statestoretest.OpenOptions) statestore.Driver {
			r, err := newRefPeer(get(d), o.MACKey)
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			reg[r] = r
			mu.Unlock()
			return r
		},
		Advance: func(_ *testing.T, d statestore.Driver, by time.Duration) { get(d).clk.Advance(by) },
		SkewNode: func(_ *testing.T, d statestore.Driver, off time.Duration) {
			r := get(d)
			r.mu.Lock()
			defer r.mu.Unlock()
			r.off = off
		},
		Now: func(d statestore.Driver) time.Time { return get(d).clk.Now() },
		Inspect: func(_ *testing.T, d statestore.Driver, k statestoretest.Key) (statestoretest.Stored, bool) {
			return get(d).inspect(k)
		},
		Tamper: func(t *testing.T, d statestore.Driver, k statestore.CacheKey, v statestore.Digest, edit func([]byte) []byte) {
			r := get(d)
			r.mu.Lock()
			defer r.mu.Unlock()
			h := r.getHash(string(keys.AppendCachePartition(nil, k)))
			field := string(keys.AppendField(nil, keys.FieldEntry, v))
			if h == nil || h.f[field] == nil {
				t.Fatal("no entry to tamper with")
			}
			h.f[field] = edit(h.f[field])
		},
		Retime: func(t *testing.T, d statestore.Driver, k statestore.CacheKey, v statestore.Digest, at int64) {
			r := get(d)
			r.mu.Lock()
			defer r.mu.Unlock()
			h := r.getHash(string(keys.AppendCachePartition(nil, k)))
			field := string(keys.AppendField(nil, keys.FieldTime, v))
			if h == nil || h.f[field] == nil {
				t.Fatal("no entry to give another time")
			}
			h.f[field] = []byte(strconv.FormatInt(at, 10))
		},
	})
}

// pluginIncr applies a Plugin increment as the library's p kind does;
// false for an overflow or a TTL below 1 ms.
func (r *refDriver) pluginIncr(ps *statestore.PluginState) bool {
	if ps.TTL < time.Millisecond {
		return false
	}
	var n int64
	exp := int64(math.MaxInt64)
	if v, held := r.get(ps.Key); held {
		n, _ = strconv.ParseInt(v, 10, 64)
		exp = r.str[ps.Key].exp
	}
	if (ps.Delta > 0 && n > math.MaxInt64-ps.Delta) || (ps.Delta < 0 && n < math.MinInt64-ps.Delta) {
		return false
	}
	n += ps.Delta
	if exp == math.MaxInt64 {
		exp = r.nowMs() + ps.TTL.Milliseconds()
	}
	r.str[ps.Key] = refValue{strconv.FormatInt(n, 10), exp}
	ps.N = n
	return true
}
