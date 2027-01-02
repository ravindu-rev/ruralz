// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// FeedName names a Feed in logs, shutdown errors and as the holder of its
// degraded state.
const FeedName = "revocation feed"

// Feed timings (docs/architecture/08-security-and-identity.md
// "Revocation").
const (
	// MaxMarkAge is the age from which on a high-water mark no longer
	// shows that no revocation is withheld: 30 s (target).
	MaxMarkAge = 30 * time.Second
	// tickInterval is how often a Feed judges its mark's age and, while
	// another process holds the data directory, reads what that process
	// wrote.
	tickInterval = time.Second
	// sweepInterval is how often a Feed drops the entries that expired and
	// checks whether its file has outgrown them.
	sweepInterval = time.Minute
)

// The errors of Apply. A Node answers an update that fails with no Ack.
var (
	// ErrUnbound reports an update for a Feed that does not know its
	// Node's Cluster yet.
	ErrUnbound = errors.New("revocation: the node belongs to no cluster yet")
	// ErrMark reports a high-water mark that does not verify, is another
	// Cluster's or belongs to an earlier storeEpoch than the one in force.
	// The whole update is refused.
	ErrMark = errors.New("revocation: invalid high-water mark")
	// ErrEntry reports an entry that does not verify, is out of order or is
	// not of its mark's Cluster and storeEpoch.
	ErrEntry = errors.New("revocation: invalid entry")
	// ErrGap reports entries that do not follow the ones the Node holds.
	ErrGap = errors.New("revocation: a sequence is missing")
)

// errUntrusted reports content signed by a key that is not one of the
// anchor set, as stored entries of a key retired since are.
var errUntrusted = errors.New("revocation: signed by a key the node does not trust")

// keySet is the online keys of the anchor set, by key ID.
type keySet = map[string]*ecdsa.PublicKey

// Log messages (static, sloglint).
const (
	msgGapRaised    = "revocations may be withheld from the node: a sequence is missing or the high-water mark is too old"
	msgGapCleared   = "revocations are current again"
	msgUnknownItem  = "revocation entry of a form this version does not know; it is kept and enforced after an upgrade"
	msgFeedRestart  = "the revocation feed began a new store epoch; the entries held stay enforced until it is complete"
	msgFeedRead     = "revocation entries read back"
	msgFeedDamaged  = "stored revocation entries do not verify and are ignored"
	msgFeedUnread   = "stored revocation entries cannot be used; ruralz control sends them again"
	msgWriteFailed  = "revocation entries are enforced but cannot be stored; a restart while detached would lose them"
	msgWriteResumed = "revocation entries are stored again"
)

// Options configures Open.
type Options struct {
	// Dir is the Node's data directory, which holds the feed across
	// restarts.
	Dir *nodedir.Dir
	// Lock returns the data directory's lock while this process holds it,
	// nil otherwise. Only the holder writes; any other process of a
	// handover reads what the holder writes.
	Lock func() *nodedir.Lock
	// Cluster is the Node's Cluster as its EnrollResponse named it; empty
	// before its first Enrollment, until Bind.
	Cluster string
	// Keys are the online keys of the anchor set the Node holds, by key
	// ID; stored entries verify against them.
	Keys map[string]*ecdsa.PublicKey
	// Clock times expiry and the mark's age; nil means clock.Real().
	Clock clock.Clock
	// Logger receives state changes and storage failures; nil discards
	// them.
	Logger *slog.Logger
	// Status receives revocation_sequence_gap and revocation_write_failed;
	// nil reports none.
	Status emit.NodeStatus
}

// Feed is the revocation list of a Control-mode Node: the signed feed of
// its Cluster, verified, enforced and stored. It is a List, so the auth
// Filters ask it directly. The Node's Control Stream session hands it
// every RevocationUpdate through Apply and reports Sequence and
// RevokedKeysServed; Run keeps its state current.
type Feed struct {
	*List
	dir    *nodedir.Dir
	lock   func() *nodedir.Lock
	clk    clock.Clock
	log    *slog.Logger
	status emit.NodeStatus

	// sequence is what Sequence returns, and mark the mark in force.
	sequence atomic.Uint64
	mark     atomic.Pointer[heldMark]
	// since is when the Feed began to wait for its first mark, in Unix
	// nanoseconds; zero while the Node belongs to no Cluster.
	since atomic.Int64

	// mu guards what follows, and serializes updates.
	mu      sync.Mutex
	cluster string
	keys    keySet
	// signers are what the records were signed under, which hold an index.
	signers []signer
	// issuers holds one copy of each issuer the records share.
	issuers map[string]string
	// records are what the Feed holds, by sequence.
	records []record
	// held is the last sequence up to which records leave none out,
	// whatever they were signed under, and current the last one up to which
	// they are also of the mark's storeEpoch: the ones that the mark counts,
	// whether or not the Node still trusts the key of each.
	held, current uint64
	// carried are the entries of the Cluster the Node belonged to before,
	// enforced until the new Cluster's feed is complete.
	carried []entry
	// gap is set by an update that left a sequence out, and behindSince is
	// when the mark first named a sequence the Feed did not reach.
	gap         bool
	behindSince time.Time
	raised      bool
	sweepAt     time.Time
	unknown     bool // an unknown item was logged
	file        store
}

// heldMark is a verified high-water mark.
type heldMark struct {
	signed.HighWaterMark
	// received is when the Node got the mark, or read it back.
	received time.Time
	// line is the mark's line in the file.
	line []byte
}

// signer is the key and the storeEpoch an entry was signed under. A Feed
// proves a sequence only by an entry of the mark's epoch whose key the
// Node still trusts.
type signer struct {
	key   string
	epoch int64
}

// record is one signed entry the Feed holds, or a run of sequences it
// needs no entry for.
type record struct {
	seq uint64
	// through is the last sequence the record stands for, seq itself but
	// for a run.
	through uint64
	// removes is the sequence of the entry a removed item ends.
	removes uint64
	entry   entry
	// off and size place the entry's line in the file. With size zero the
	// file has no line of it: off is then the negative id of the pending
	// line, or zero when there is none.
	off  int64
	size int
	// signer is an index into Feed.signers.
	signer int
	// run marks sequences for which nothing is left to enforce: the leader
	// collected them, or their entries expired or were removed here. That
	// is final, so an older copy of such an entry never comes back.
	run bool
}

// unstored reports a run that no line of the file stands for, now or
// later: its entries expired, and their lines leave with the next rewrite.
func (r record) unstored() bool { return r.run && r.size == 0 && r.off == 0 }

// Open returns the Feed of the data directory o.Dir, with the entries and
// mark stored there verified again and enforced, so that a Node that
// restarts while detached keeps refusing what was revoked. What does not
// verify is ignored: Sequence then asks Ruralz Control for it. The caller
// runs Run and passes the Feed wherever an identity.Revoker goes.
func Open(ctx context.Context, o Options) *Feed {
	f := &Feed{
		dir: o.Dir, lock: o.Lock, clk: o.Clock, log: o.Logger, status: o.Status,
		cluster: o.Cluster, keys: maps.Clone(o.Keys), issuers: map[string]string{},
	}
	if f.clk == nil {
		f.clk = clock.Real()
	}
	if f.log == nil {
		f.log = slog.New(slog.DiscardHandler)
	}
	f.List = newList(f.clk)
	now := f.clk.Now()
	f.sweepAt = now.Add(sweepInterval)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cluster != "" {
		f.since.Store(now.UnixNano())
		f.holdLocked(ctx)
	}
	if f.file.size > 0 {
		f.log.InfoContext(ctx, msgFeedRead, catalog.KeyComponent, FeedName, catalog.KeyCount, f.Len(), catalog.KeySequence, f.sequence.Load())
	}
	return f
}

// Name returns FeedName.
func (f *Feed) Name() string { return FeedName }

// Run judges the state every second until ctx is done, then returns nil. A
// second counts from the time it last judged by, so what passes while it
// works brings another look at once.
func (f *Feed) Run(ctx context.Context) error {
	t := f.clk.NewTimer(tickInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C():
		}
		t.ResetAt(f.tick(ctx).Add(tickInterval))
	}
}

// tick follows the file while another process writes it, retries a failed
// write, sweeps once a minute and judges the degraded state. It returns the
// time it judged by.
func (f *Feed) tick(ctx context.Context) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.clk.Now()
	if f.cluster == "" {
		return now
	}
	f.holdLocked(ctx)
	if !now.Before(f.sweepAt) {
		f.sweepAt = now.Add(sweepInterval)
		f.sweepLocked(now)
	}
	f.storeLocked(ctx, now)
	f.judgeLocked(ctx, now)
	return now
}

// Bind follows the Node's identity: cluster is the Cluster its Enrollment
// named, and keys are the online keys of the anchor set it holds. A Cluster
// the Feed did not know reads back what the data directory holds of its
// feed. The entries of another Cluster the Node belonged to stay enforced
// until the new Cluster's feed is complete, and are not stored any more.
func (f *Feed) Bind(ctx context.Context, cluster string, keys map[string]*ecdsa.PublicKey) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cluster == f.cluster {
		f.trustLocked(ctx, keys)
		return
	}
	f.keys = maps.Clone(keys)
	now := f.clk.Now()
	f.carried = f.liveLocked(now)
	f.cluster = cluster
	f.records, f.held, f.current = nil, 0, 0
	f.sequence.Store(0)
	f.mark.Store(nil)
	f.since.Store(now.UnixNano())
	f.gap, f.behindSince = false, time.Time{}
	f.file = store{failing: f.file.failing}
	f.holdLocked(ctx)
	f.replace(f.liveLocked(now))
}

// trustLocked makes keys the ones that entries and marks verify with. When
// the file has lines of a key the Feed did not trust as it read them, the
// file is read again: the process that holds the data directory may accept
// an anchor set, and store entries of its new key, before the process that
// succeeds it knows that set. Callers hold mu.
func (f *Feed) trustLocked(ctx context.Context, keys keySet) {
	if maps.EqualFunc(f.keys, keys, func(a, b *ecdsa.PublicKey) bool { return a.Equal(b) }) {
		return
	}
	f.keys = maps.Clone(keys)
	if f.file.untrusted {
		f.forgetLocked()
		f.followLocked(ctx)
	}
	f.coverLocked()
}

// Sequence returns the last sequence of the Cluster's feed up to which the
// Node holds an entry for every sequence, each signed by a key it trusts
// in the mark's storeEpoch: the revocationSeq of its Hello and Heartbeats.
// It falls when the anchor set drops a key that signed entries the Node
// holds, when a new storeEpoch begins the feed anew, and when stored
// entries are missing after a restart. Ruralz Control then sends the
// entries after it again, while the Node keeps enforcing the ones it has.
func (f *Feed) Sequence() uint64 { return f.sequence.Load() }

// MarkAge returns how long ago the leader signed the newest high-water
// mark the Node holds, or how long ago the Node got it when its clock is
// behind the leader's. Before the first mark it is how long the Feed has
// waited for one, and zero while the Node belongs to no Cluster.
func (f *Feed) MarkAge() time.Duration { return f.markAge(f.clk.Now()) }

// markAge is MarkAge at now.
func (f *Feed) markAge(now time.Time) time.Duration {
	if m := f.mark.Load(); m != nil {
		return max(0, now.Sub(m.IssueTime.Time), now.Sub(m.received))
	}
	since := f.since.Load()
	if since == 0 {
		return 0
	}
	return max(0, now.Sub(time.Unix(0, since)))
}

// Apply verifies one RevocationUpdate with keys, the online keys of the
// anchor set the Node holds, and enforces its entries before it returns.
// Entries may arrive in several updates that carry the same mark, and an
// update may repeat entries the Node holds: the newer copy of a sequence
// replaces the older. A mark older than the one in force changes nothing,
// so a replayed one goes on aging into revocation_sequence_gap.
//
// An error means the update was not taken whole, and the Node must not
// acknowledge it. ErrMark refuses all of it. With ErrEntry or ErrGap every
// entry that verified is enforced all the same, and Sequence stays before
// the first one missing, from where Ruralz Control resumes; a mark without
// entries that names a sequence the Node cannot prove is ErrGap too.
// Entries that cannot be stored are no error: they are enforced, and the
// degraded state revocation_write_failed tells.
func (f *Feed) Apply(entries []signed.Envelope, mark signed.Envelope, keys map[string]*ecdsa.PublicKey) error {
	f.mu.Lock()
	cluster := f.cluster
	f.mu.Unlock()
	if cluster == "" {
		return ErrUnbound
	}
	// Signatures are checked before the lock is taken: a full list is
	// 100,000 of them.
	m, err := openMark(cluster, keys, mark)
	if err != nil {
		return err
	}
	opened := openEntries(cluster, m.StoreEpoch, keys, entries)

	ctx := context.Background() // For the log records alone.
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cluster != cluster {
		return ErrUnbound
	}
	f.trustLocked(ctx, keys)
	f.holdLocked(ctx)
	now := f.clk.Now()
	adopted, err := f.adoptLocked(ctx, m, mark, now)
	if err != nil {
		return err
	}
	if adopted {
		f.file.queue(0, f.mark.Load().line)
	}
	in, err := f.acceptLocked(ctx, opened, entries)
	f.mergeLocked(in)
	f.settleLocked()
	// A mark that comes without entries names a sequence that nothing is
	// on its way for, so there is nothing to wait for either. Acknowledging
	// it would claim entries the Node does not hold.
	if seq := f.mark.Load().Sequence; err == nil && len(entries) == 0 && f.current < seq {
		err = fmt.Errorf("%w: the mark is at %d, the entries end at %d", ErrGap, seq, f.current)
	}
	f.gap = err != nil
	f.file.retryAt = now
	f.storeLocked(ctx, now)
	f.judgeLocked(ctx, now)
	return err
}

// openMark verifies a mark of cluster.
func openMark(cluster string, keys keySet, env signed.Envelope) (signed.HighWaterMark, error) {
	var m signed.HighWaterMark
	if err := signed.Open(env, keys, &m); err != nil {
		return m, fmt.Errorf("%w: %w", ErrMark, err)
	}
	if err := m.Validate(); err != nil {
		return m, fmt.Errorf("%w: %w", ErrMark, err)
	}
	if m.Cluster != cluster {
		return m, fmt.Errorf("%w: it is cluster %q's, not %q's", ErrMark, m.Cluster, cluster)
	}
	return m, nil
}

// openedEntry is one entry after verification.
type openedEntry struct {
	seq    uint64
	signer signer
	item   Item
	// known is false for an item this version cannot enforce.
	known bool
	err   error
}

// openEntries verifies entries of cluster in the storeEpoch epoch and
// returns them in order.
func openEntries(cluster string, epoch signed.Time, keys keySet, envs []signed.Envelope) []openedEntry {
	out := make([]openedEntry, len(envs))
	inParallel(len(envs), func(i int) { out[i] = openEntry(cluster, epoch, keys, envs[i]) })
	return out
}

// inParallel calls do with every number below n, on as many processors as
// there are when that is worth it. A panic of do goes on in inParallel
// (docs/architecture/03-data-plane.md "Goroutines").
func inParallel(n int, do func(i int)) {
	const batch = 64
	workers := min(runtime.GOMAXPROCS(0), (n+batch-1)/batch)
	if workers <= 1 {
		for i := range n {
			do(i)
		}
		return
	}
	var next atomic.Int64
	var calls goroutine.Group
	for range workers {
		calls.Go(func() {
			for {
				end := int(next.Add(batch))
				if end-batch >= n {
					return
				}
				for i := end - batch; i < min(end, n); i++ {
					do(i)
				}
			}
		})
	}
	calls.Wait()
}

// openEntry verifies one entry of cluster, in the storeEpoch epoch unless
// that is zero, and reads its item.
func openEntry(cluster string, epoch signed.Time, keys keySet, env signed.Envelope) openedEntry {
	if _, ok := keys[env.KeyID]; !ok {
		return openedEntry{err: fmt.Errorf("%w: %w: %s", ErrEntry, errUntrusted, env.KeyID)}
	}
	var e signed.RevocationEntry
	if err := signed.Open(env, keys, &e); err != nil {
		return openedEntry{err: fmt.Errorf("%w: %w", ErrEntry, err)}
	}
	if err := e.Validate(); err != nil {
		return openedEntry{err: fmt.Errorf("%w: %w", ErrEntry, err)}
	}
	if e.Cluster != cluster {
		return openedEntry{err: fmt.Errorf("%w: sequence %d is cluster %q's, not %q's", ErrEntry, e.Sequence, e.Cluster, cluster)}
	}
	if !epoch.IsZero() && !e.StoreEpoch.Equal(epoch.Time) {
		return openedEntry{err: fmt.Errorf("%w: sequence %d is of another store epoch than its mark", ErrEntry, e.Sequence)}
	}
	o := openedEntry{seq: e.Sequence, signer: signer{key: env.KeyID, epoch: e.StoreEpoch.UnixNano()}}
	o.item, o.known = ReadItem(e.Item)
	if o.known && o.item.Type == TypeCollected && o.item.Through < e.Sequence {
		o.err = fmt.Errorf("%w: sequence %d is collected through %d", ErrEntry, e.Sequence, o.item.Through)
	}
	return o
}

// adoptLocked puts a verified mark in force and reports whether it did:
// within a storeEpoch neither the issue time nor the sequence ever falls,
// so a mark that lowers one of them is old or a deposed leader's, and
// changes nothing. A mark of a new epoch begins the feed anew, since
// nothing says that its entries are the ones held. Callers hold mu.
func (f *Feed) adoptLocked(ctx context.Context, m signed.HighWaterMark, env signed.Envelope, now time.Time) (bool, error) {
	if old := f.mark.Load(); old != nil {
		switch c := m.StoreEpoch.Compare(old.StoreEpoch.Time); {
		case c < 0:
			return false, fmt.Errorf("%w: it is of an earlier store epoch", ErrMark)
		case c > 0:
			f.log.InfoContext(ctx, msgFeedRestart, catalog.KeyComponent, FeedName)
		case !m.IssueTime.After(old.IssueTime.Time) || m.Sequence < old.Sequence:
			return false, nil
		}
	}
	f.mark.Store(&heldMark{HighWaterMark: m, received: now, line: markLine(env)})
	return true, nil
}

// acceptLocked returns the records of the entries that verified, which it
// queues for the file, and the first error: an entry that did not verify,
// or a sequence left out. Callers hold mu.
func (f *Feed) acceptLocked(ctx context.Context, opened []openedEntry, envs []signed.Envelope) ([]record, error) {
	var first error
	in := make([]record, 0, len(opened))
	next, last := f.held+1, uint64(0)
	for i, o := range opened {
		err := o.err
		if err == nil && o.seq <= last {
			err = fmt.Errorf("%w: sequence %d after %d", ErrEntry, o.seq, last)
		}
		if err != nil {
			first = cmp.Or(first, err)
			continue
		}
		if o.seq > next {
			first = cmp.Or(first, fmt.Errorf("%w: sequence %d after %d", ErrGap, o.seq, next-1))
		}
		r := f.recordLocked(ctx, o)
		r.off = -f.file.queue(r.seq, entryLine(envs[i]))
		last, next = r.through, max(next, r.through+1)
		in = append(in, r)
	}
	return in, first
}

// recordLocked returns the record of a verified entry. Callers hold mu.
func (f *Feed) recordLocked(ctx context.Context, o openedEntry) record {
	r := record{seq: o.seq, through: o.seq, signer: slices.Index(f.signers, o.signer)}
	if r.signer < 0 {
		r.signer = len(f.signers)
		f.signers = append(f.signers, o.signer)
	}
	switch {
	case !o.known:
		if !f.unknown {
			f.unknown = true
			f.log.ErrorContext(ctx, msgUnknownItem, catalog.KeyComponent, FeedName, catalog.KeyResourceKind, string(o.item.Type))
		}
	case o.item.Type == TypeCollected:
		r.through, r.run = o.item.Through, true
	case o.item.Type == TypeRemoved:
		r.removes = o.item.Sequence
	default:
		r.entry = entryOf(o.item)
		if s, ok := f.issuers[r.entry.issuer]; ok {
			r.entry.issuer = s
		} else {
			f.issuers[r.entry.issuer] = r.entry.issuer
		}
	}
	return r
}

// trustedLocked returns, by signer, whether its entries prove a sequence:
// the Node trusts the key, and the epoch is the mark's. Callers hold mu.
func (f *Feed) trustedLocked() []bool {
	out := make([]bool, len(f.signers))
	m := f.mark.Load()
	if m == nil {
		return out
	}
	epoch := m.StoreEpoch.UnixNano()
	for i, s := range f.signers {
		_, out[i] = f.keys[s.key]
		out[i] = out[i] && s.epoch == epoch
	}
	return out
}

// mergeLocked puts records, in order of sequence and each once, among the
// ones held and enforces the result. Callers hold mu.
func (f *Feed) mergeLocked(in []record) {
	defer f.coverLocked()
	if len(in) == 0 {
		return
	}
	if n := len(f.records); n > 0 && in[0].seq <= f.records[n-1].through {
		f.records = merge(f.records, in, f.trustedLocked())
		f.endLocked(f.records)
		f.replace(f.liveLocked(f.clk.Now()))
		return
	}
	// New entries behind all others only add to the list, unless one ends
	// an entry the list holds.
	f.records = append(f.records, in...)
	var fresh []entry
	for _, r := range in {
		if r.entry.kind != kindNone {
			fresh = append(fresh, r.entry)
		}
	}
	if f.endLocked(in) || !f.add(fresh) {
		f.replace(f.liveLocked(f.clk.Now()))
	}
}

// merge returns the records of held and in, both in order of sequence,
// without the ones another stands in for. Runs may overlap, since the
// leader joins them as they grow.
func merge(held, in []record, trusted []bool) []record {
	out := make([]record, 0, len(held)+len(in))
	var collected uint64 // the last sequence a trusted run in out covers
	take := func(r record) {
		run := r.run && trusted[r.signer]
		if r.seq <= collected && (!run || r.through <= collected) {
			return
		}
		if n := len(out); n > 0 && out[n-1].seq == r.seq {
			return // The one that stays came first.
		}
		if run {
			collected = r.through
		}
		out = append(out, r)
	}
	i := 0
	for _, r := range in {
		for i < len(held) && (held[i].seq < r.seq || held[i].seq == r.seq && stays(held[i], r, trusted)) {
			take(held[i])
			i++
		}
		take(r)
	}
	for _, r := range held[i:] {
		take(r)
	}
	return out
}

// stays reports whether of two records of one sequence the older one
// stays. One the Node trusts beats one it does not, and a run beats an
// entry: the leader never takes a collection back, so an older copy of the
// entry, replayed or from a replica that lags, does not revive it. Of two
// alike the newer one counts, but the longer of two runs.
func stays(older, newer record, trusted []bool) bool {
	rank := func(r record) int {
		switch {
		case !trusted[r.signer]:
			return 0
		case !r.run:
			return 1
		default:
			return 2
		}
	}
	a, b := rank(older), rank(newer)
	if a != b {
		return a > b
	}
	return a == 2 && older.through > newer.through
}

// endLocked ends the entries that the removed items among rs name, and
// reports whether one was in force. Callers hold mu.
func (f *Feed) endLocked(rs []record) bool {
	ended := false
	for _, r := range rs {
		if r.removes == 0 {
			continue
		}
		// The line stays in the file, as does the removed item's, so the
		// entry is read back and ended again.
		if at := f.findLocked(r.removes); at != nil && at.entry.kind != kindNone {
			at.entry, at.run = entry{}, true
			ended = true
		}
	}
	return ended
}

// findLocked returns the record of an entry by its sequence, nil without
// one. Callers hold mu.
func (f *Feed) findLocked(seq uint64) *record {
	i, ok := slices.BinarySearchFunc(f.records, seq, func(r record, seq uint64) int {
		switch {
		case r.seq < seq:
			return -1
		case r.seq > seq:
			return 1
		default:
			return 0
		}
	})
	if !ok {
		return nil
	}
	return &f.records[i]
}

// coverLocked works out held, current and Sequence from the records.
// Callers hold mu.
func (f *Feed) coverLocked() {
	trusted := f.trustedLocked()
	var epoch int64
	if m := f.mark.Load(); m != nil {
		epoch = m.StoreEpoch.UnixNano()
	}
	var proven uint64
	f.held, f.current = 0, 0
	inEpoch, proving := true, true
	for _, r := range f.records {
		if r.seq > f.held+1 {
			break
		}
		f.held = max(f.held, r.through)
		if inEpoch = inEpoch && f.signers[r.signer].epoch == epoch; inEpoch {
			f.current = f.held
		}
		if proving = proving && trusted[r.signer]; proving {
			proven = f.held
		}
	}
	f.sequence.Store(proven)
}

// settleLocked ends what a complete feed supersedes, once every sequence
// up to the mark is proven: the carried entries of another Cluster, and
// the entries of an earlier storeEpoch behind the feed's end. Callers hold
// mu.
func (f *Feed) settleLocked() {
	m := f.mark.Load()
	if m == nil || f.sequence.Load() < m.Sequence {
		return
	}
	trusted := f.trustedLocked()
	n := len(f.records)
	f.records = slices.DeleteFunc(f.records, func(r record) bool { return !trusted[r.signer] })
	if len(f.records) != n {
		// Their lines would come back at the next start.
		f.file.rewrite = true
		f.coverLocked()
	} else if len(f.carried) == 0 {
		return
	}
	f.carried = nil
	f.replace(f.liveLocked(f.clk.Now()))
}

// liveLocked returns the entries that still refuse something at now.
// Callers hold mu.
func (f *Feed) liveLocked(now time.Time) []entry {
	at := now.UnixNano()
	out := make([]entry, 0, len(f.records)+len(f.carried))
	for _, r := range f.records {
		if r.entry.kind != kindNone && !r.entry.expired(at) {
			out = append(out, r.entry)
		}
	}
	for _, e := range f.carried {
		if !e.expired(at) {
			out = append(out, e)
		}
	}
	return out
}

// sweepLocked drops the entries that expired, from the list and from
// memory, where neighboring sequences without an entry become one run.
// Lookups end an entry by the Node's clock; dropping it takes the leader's
// clock too, as the mark signs it, so a Node whose clock ran ahead for a
// while enforces the entry again. Callers hold mu.
func (f *Feed) sweepLocked(now time.Time) {
	m := f.mark.Load()
	if m == nil {
		return
	}
	at := min(now.UnixNano(), m.IssueTime.UnixNano())
	ended := false
	out := f.records[:0]
	for _, r := range f.records {
		if r.entry.kind != kindNone && r.entry.expired(at) {
			r.entry, r.run, r.off, r.size = entry{}, true, 0, 0
			ended = true
		}
		if n := len(out); n > 0 && r.unstored() && out[n-1].unstored() && out[n-1].signer == r.signer && r.seq <= out[n-1].through+1 {
			out[n-1].through = max(out[n-1].through, r.through)
			continue
		}
		out = append(out, r)
	}
	clear(f.records[len(out):])
	if f.records = out; cap(out) > 2*len(out)+recentEntries {
		f.records = slices.Clone(out)
	}
	n := len(f.carried)
	f.carried = slices.DeleteFunc(f.carried, func(e entry) bool { return e.expired(at) })
	if ended || len(f.carried) != n {
		f.issuers = map[string]string{}
		f.replace(f.liveLocked(now))
	}
	if f.file.outgrown(f.records, len(m.line)) {
		f.file.rewrite = true
	}
}

// judgeLocked raises revocation_sequence_gap while the Node cannot show
// that it holds every revocation: its mark is older than MaxMarkAge, an
// update left a sequence out, or it has been behind its mark for
// MaxMarkAge. Callers hold mu.
func (f *Feed) judgeLocked(ctx context.Context, now time.Time) {
	m := f.mark.Load()
	switch {
	case m == nil || f.sequence.Load() >= m.Sequence:
		f.behindSince = time.Time{}
	case f.behindSince.IsZero():
		f.behindSince = now
	}
	on := f.gap || f.markAge(now) > MaxMarkAge || !f.behindSince.IsZero() && now.Sub(f.behindSince) > MaxMarkAge
	if on == f.raised {
		return
	}
	f.raised = on
	if f.status != nil {
		f.status.SetDegraded(catalog.ReasonRevocationSequenceGap, FeedName, on)
	}
	if on {
		f.log.WarnContext(ctx, msgGapRaised, catalog.KeyComponent, FeedName)
		return
	}
	f.log.InfoContext(ctx, msgGapCleared, catalog.KeyComponent, FeedName)
}
