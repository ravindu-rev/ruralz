// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// memory stands in for the database: the same tables in memory, on a clock of
// its own that differs from the replicas'. The suite of tables holds it to
// what PostgreSQL does.
type memory struct {
	clk *clocktest.Fake
	// ahead is how far the database's clock is ahead of the replicas'.
	ahead time.Duration

	mu sync.Mutex
	// down is why no transaction goes through, nil while the database serves.
	down error
	memoryState
	// late are the transactions that a test lets run later.
	late []func() error
	// boxes are the open mailboxes, and posted every letter that was written.
	boxes  map[*memoryBox]bool
	posted []letter
	// mute keeps notifications from arriving.
	mute bool
	// calls counts the transactions of each kind, and appended holds the
	// entries of every one that added to the log.
	calls    map[string]int
	appended [][]entry
}

// memoryState is what the tables hold.
type memoryState struct {
	schema  int
	store   string
	lease   memoryLease
	head    position
	entries []entry
	terms   []memoryTerm
	snap    *snapshotRow
	body    []byte
	content map[controlstore.Digest]memoryObject
	mail    []memoryLetter
	lastID  int64
}

// memoryLease is the deployment's row.
type memoryLease struct {
	term           uint64
	renewals       int64
	holder         controlstore.ServerID
	address        string
	process        string
	key            string
	renewed        time.Time
	expires        time.Time
	successor      controlstore.ServerID
	successorUntil time.Time
	// everHeld says that the times mean something.
	everHeld bool
}

// memoryTerm is a term that wrote the entries after start.
type memoryTerm struct {
	number uint64
	id     string
	start  uint64
}

// memoryObject is a stored object; unreferenced is when a sweep first found
// that nothing references it.
type memoryObject struct {
	controlstore.Object
	unreferenced time.Time
}

// memoryLetter is a letter under way.
type memoryLetter struct {
	letter
	id int64
	at time.Time
}

// newMemory returns an empty database whose clock is ahead of clk by an hour.
func newMemory(clk *clocktest.Fake) *memory {
	return &memory{
		clk: clk, ahead: time.Hour, boxes: map[*memoryBox]bool{}, calls: map[string]int{},
		memoryState: memoryState{content: map[controlstore.Digest]memoryObject{}},
	}
}

// now is the database's clock; m.mu is held.
func (m *memory) now() time.Time { return m.clk.Now().Add(m.ahead) }

// turn sets the database's clock forward by d, or back where d is negative.
func (m *memory) turn(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ahead += d
}

// copied returns a copy of what the tables hold.
func (m *memory) copied() memoryState {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.memoryState
	st.entries = slices.Clone(st.entries)
	st.terms = slices.Clone(st.terms)
	st.content = maps.Clone(st.content)
	st.mail = nil // Unlogged tables do not survive a failover.
	return st
}

// setBack has the tables hold what they held once.
func (m *memory) setBack(st memoryState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.memoryState = st
}

// serve ends an outage, and stop begins one.
func (m *memory) serve() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.down = nil
}

func (m *memory) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.down = errors.New("the database is away")
	for b := range m.boxes {
		b.breakLocked()
	}
}

// runLate runs the transactions that were held back, and returns what the
// last one did.
func (m *memory) runLate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var err error
	for _, fn := range m.late {
		err = fn()
	}
	m.late = nil
	return err
}

// count returns how many transactions of a kind there were.
func (m *memory) count(op string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[op]
}

// notifyLocked tells the mailboxes; m.mu is held.
func (m *memory) notifyLocked(to string) {
	if m.mute {
		return
	}
	for b := range m.boxes {
		n := noticeLog
		switch to {
		case "":
		case b.process:
			n = noticeMail
		default:
			n = noticeOther
		}
		select {
		case b.notices <- n:
		default:
		}
	}
}

// fault is what becomes of a transaction.
type fault uint8

const (
	// faultNone lets it run.
	faultNone fault = iota
	// faultRefused fails it before it began.
	faultRefused
	// faultBroken breaks its connection before it commits, and faultLost
	// after: the replica knows neither from the other.
	faultBroken
	faultLost
	// faultHangs gives no answer while the replica waits, and the transaction
	// does not run.
	faultHangs
	// faultLate breaks the connection too, and the transaction runs only when
	// the test says so.
	faultLate
)

// access is one replica's access to the database, which a test can disturb.
type access struct {
	m *memory

	mu sync.Mutex
	// disturb, when set, says what becomes of each transaction. It may wait.
	disturb func(op string) fault
	// cut is why nothing of this replica goes through.
	cut error
	// newest is the newest schema version this replica knows; zero is 1.
	newest int
	closed bool
}

// Compile-time check of the contract.
var _ tables = (*access)(nil)

// faulty sets what becomes of the transactions of this replica.
func (a *access) faulty(fn func(op string) fault) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.disturb = fn
}

// refuse has every transaction of the kind op fail before it begins.
func (a *access) refuse(op string) {
	a.faulty(func(o string) fault {
		if o == op {
			return faultRefused
		}
		return faultNone
	})
}

// once has the next transactions of the kind op meet faults, one each.
func (a *access) once(op string, fs ...fault) {
	var mu sync.Mutex
	a.faulty(func(o string) fault {
		mu.Lock()
		defer mu.Unlock()
		if o != op || len(fs) == 0 {
			return faultNone
		}
		f := fs[0]
		fs = fs[1:]
		return f
	})
}

// cutOff keeps the replica from the database while err is not nil.
func (a *access) cutOff(err error) {
	a.mu.Lock()
	a.cut = err
	a.mu.Unlock()
	if err == nil {
		return
	}
	a.m.mu.Lock()
	defer a.m.mu.Unlock()
	for b := range a.m.boxes {
		if b.a == a {
			b.breakLocked()
		}
	}
}

// fate returns what becomes of a transaction, and why nothing gets through.
func (a *access) fate(op string) (fault, error) {
	a.mu.Lock()
	cut, disturb := a.cut, a.disturb
	a.mu.Unlock()
	if cut != nil || disturb == nil {
		return faultNone, cut
	}
	return disturb(op), nil
}

// do runs one transaction.
func (a *access) do(ctx context.Context, op string, fn func() error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	f, err := a.fate(op)
	if err != nil {
		return err
	}
	switch f {
	case faultRefused:
		return errors.New("the database refused the connection")
	case faultBroken:
		return errOutcomeUnknown
	case faultHangs:
		<-ctx.Done()
		return context.Cause(ctx)
	default:
	}
	a.m.mu.Lock()
	defer a.m.mu.Unlock()
	a.m.calls[op]++
	if a.m.down != nil {
		return a.m.down
	}
	switch f {
	case faultLate:
		a.m.late = append(a.m.late, fn)
		return errOutcomeUnknown
	case faultLost:
		if err := fn(); err != nil {
			return err
		}
		return errOutcomeUnknown
	default:
		return fn()
	}
}

// schemaLocked checks that this replica knows the schema; m.mu is held.
func (a *access) schemaLocked() error {
	if newest := max(a.newest, 1); a.m.schema > newest {
		return &controlstore.HaltError{Reason: controlstore.HaltVersion, Err: fmt.Errorf("schema version %d is above %d", a.m.schema, newest)}
	}
	if a.m.store == "" {
		return errNoDeployment
	}
	return nil
}

func (a *access) setUp(ctx context.Context, newStore string) (string, error) {
	var id string
	err := a.do(ctx, "setUp", func() error {
		if a.m.store == "" && newStore != "" {
			a.m.schema, a.m.store = max(a.newest, 1), newStore
			a.m.head = position{Digest: chainStart(newStore)}
		}
		id = a.m.store
		return a.schemaLocked()
	})
	return id, err
}

func (a *access) vacant(ctx context.Context) error {
	return a.do(ctx, "vacant", func() error {
		if a.m.store != "" {
			return errOtherDeployment
		}
		return nil
	})
}

func (a *access) restore(ctx context.Context, r restoration) error {
	st := memoryState{schema: r.Schema, store: r.Store, head: r.Snapshot.At, snap: &r.Snapshot, content: map[controlstore.Digest]memoryObject{}}
	for o, err := range r.Content {
		if err != nil {
			return err
		}
		st.content[o.Digest()] = memoryObject{Object: o}
	}
	var err error
	if st.body, err = io.ReadAll(r.Body); err != nil {
		return err
	}
	return a.do(ctx, "restore", func() error {
		switch a.m.store {
		case r.Store:
		case "":
			a.m.memoryState = st
		default:
			return errOtherDeployment
		}
		return nil
	})
}

func (a *access) observe(ctx context.Context, after uint64) (observation, error) {
	var o observation
	err := a.do(ctx, "observe", func() error {
		if err := a.schemaLocked(); err != nil {
			return err
		}
		now, l := a.m.now(), a.m.lease
		o = observation{StoreID: a.m.store, Head: a.m.head, Lease: leaseRow{
			Term: l.term, Renewals: l.renewals, Holder: l.holder, Address: l.address, Process: l.process, Key: l.key,
		}}
		if l.everHeld {
			o.Lease.Age, o.Lease.Left = now.Sub(l.renewed), l.expires.Sub(now)
			o.Lease.For = max(l.expires.Sub(l.renewed), l.successorUntil.Sub(l.renewed))
		}
		if l.successor != "" && l.successorUntil.After(now) {
			o.Lease.Successor, o.Lease.SuccessorLeft = l.successor, l.successorUntil.Sub(now)
		}
		if a.m.snap != nil {
			o.Snapshot = a.m.snap.At.Index
		}
		size := 0
		for _, e := range a.m.entries {
			if e.Index <= after {
				continue
			}
			if size += len(e.Data); len(o.Entries) == observedEntries || len(o.Entries) > 0 && size > observedBytes {
				break
			}
			o.Entries = append(o.Entries, e)
		}
		return nil
	})
	return o, err
}

// traceLocked is trace; m.mu is held.
func (a *access) traceLocked(index uint64) trace {
	tr := trace{Head: a.m.head}
	if index == 0 || index > a.m.head.Index {
		return tr
	}
	i, ok := slices.BinarySearchFunc(a.m.entries, index, func(e entry, i uint64) int { return cmp.Compare(e.Index, i) })
	switch {
	case ok:
		tr.Digest, tr.Known = a.m.entries[i].Digest, true
	case a.m.head.Index == index:
		tr.Digest, tr.Known = a.m.head.Digest, true
	case a.m.snap != nil && a.m.snap.At.Index == index:
		tr.Digest, tr.Known = a.m.snap.At.Digest, true
	}
	for _, t := range a.m.terms {
		if t.start < index {
			tr.TermID = t.id
		}
	}
	return tr
}

func (a *access) trace(ctx context.Context, index uint64) (trace, error) {
	var tr trace
	err := a.do(ctx, "trace", func() error {
		if err := a.schemaLocked(); err != nil {
			return err
		}
		tr = a.traceLocked(index)
		return nil
	})
	return tr, err
}

func (a *access) snapshot(ctx context.Context, fn func(snapshotRow, io.Reader) error) (bool, error) {
	var row *snapshotRow
	var body []byte
	if err := a.do(ctx, "snapshot", func() error {
		row, body = a.m.snap, a.m.body
		return a.schemaLocked()
	}); err != nil || row == nil {
		return false, err
	}
	return true, fn(*row, bytes.NewReader(body))
}

func (a *access) take(ctx context.Context, c claim) (uint64, error) {
	var number uint64
	err := a.do(ctx, "take", func() error {
		if err := a.schemaLocked(); err != nil {
			return err
		}
		now, l := a.m.now(), &a.m.lease
		own := l.process != "" && l.process == c.Process
		free := l.process == "" || !l.expires.After(now) || own || c.Own && l.holder == c.ID
		reserved := l.successor != "" && l.successorUntil.After(now) && l.successor != c.ID && !own
		outlived := c.Outlived != 0 && c.Outlived == l.renewals
		if (!free || reserved) && !outlived || a.m.head != c.Applied {
			return nil
		}
		number = max(l.term, c.Above) + 1
		a.m.beginTermLocked(number, c.TermID)
		*l = memoryLease{
			term: number, renewals: l.renewals + 1, holder: c.ID, address: c.Address, process: c.Process, key: c.Key,
			renewed: now, expires: now.Add(c.For), everHeld: true,
		}
		return nil
	})
	return number, err
}

// beginTermLocked notes a term, in place of those that wrote nothing; m.mu is
// held.
func (m *memory) beginTermLocked(number uint64, id string) {
	m.terms = slices.DeleteFunc(m.terms, func(t memoryTerm) bool { return t.start >= m.head.Index || t.number+keptTerms <= number })
	m.terms = append(m.terms, memoryTerm{number: number, id: id, start: m.head.Index})
}

// holdsLocked reports whether l holds the lease with the log at its head; m.mu
// is held.
func (m *memory) holdsLocked(l lease) bool {
	return m.lease.process == l.Process && m.lease.term == l.Term && m.lease.expires.After(m.now()) && m.head == l.Head
}

// extendLocked renews the lease; m.mu is held.
func (m *memory) extendLocked(d time.Duration) {
	m.lease.renewals++
	m.lease.renewed = m.now()
	m.lease.expires = m.now().Add(d)
}

func (a *access) renew(ctx context.Context, l lease) (bool, error) {
	var held bool
	err := a.do(ctx, "renew", func() error {
		if held = a.m.holdsLocked(l); held {
			a.m.extendLocked(l.For)
		}
		return nil
	})
	return held, err
}

func (a *access) append(ctx context.Context, l lease, entries []entry, toSchema int) (bool, error) {
	var held bool
	err := a.do(ctx, "append", func() error {
		if held = a.m.holdsLocked(l); held {
			a.m.extendLocked(l.For)
			a.m.entries = append(a.m.entries, entries...)
			a.m.appended = append(a.m.appended, entries)
			a.m.head = entries[len(entries)-1].at()
			a.m.schema = max(a.m.schema, toSchema)
		}
		return nil
	})
	return held, err
}

func (a *access) settle(ctx context.Context, l lease, termID string) (uint64, position, error) {
	var number uint64
	var head position
	err := a.do(ctx, "settle", func() error {
		if a.m.lease.process != l.Process {
			return nil
		}
		a.m.lease.term++
		number, head = a.m.lease.term, a.m.head
		a.m.beginTermLocked(number, termID)
		a.m.extendLocked(l.For)
		return nil
	})
	return number, head, err
}

func (a *access) release(ctx context.Context, l lease, successor controlstore.ServerID, reserved time.Duration) error {
	return a.do(ctx, "release", func() error {
		if a.m.lease.process != l.Process || a.m.lease.term != l.Term {
			return nil
		}
		now := a.m.now()
		a.m.lease = memoryLease{term: l.Term, renewals: a.m.lease.renewals + 1, renewed: now, expires: now, everHeld: true, successor: successor}
		if successor != "" {
			a.m.lease.successorUntil = now.Add(reserved)
		}
		return nil
	})
}

func (a *access) saveSnapshot(ctx context.Context, s snapshotRow, body io.Reader, k keep) (uint64, error) {
	b, err := io.ReadAll(body)
	if err != nil {
		return 0, err
	}
	var newest uint64
	err = a.do(ctx, "saveSnapshot", func() error {
		if tr := a.traceLocked(s.At.Index); !tr.Known || tr.Digest != s.At.Digest {
			return nil
		}
		if a.m.snap == nil || a.m.snap.At.Index < s.At.Index {
			a.m.snap, a.m.body = &s, b
		}
		newest = a.m.snap.At.Index
		a.m.trimLocked(newest, k)
		return nil
	})
	return newest, err
}

// trimLocked removes the entries up to the snapshot at index that k does not
// keep; m.mu is held.
func (m *memory) trimLocked(index uint64, k keep) {
	entries, size := 0, int64(0)
	from := len(m.entries)
	for i := len(m.entries) - 1; i >= 0; i-- {
		e := m.entries[i]
		if e.Index <= index {
			entries++
			size += int64(len(e.Data))
			if e.Index <= k.After || entries > k.Entries || size > k.Bytes {
				break
			}
		}
		from = i
	}
	m.entries = slices.Clone(m.entries[from:])
}

func (a *access) putContent(ctx context.Context, d controlstore.Digest, o controlstore.Object) error {
	return a.do(ctx, "putContent", func() error {
		if old, ok := a.m.content[d]; ok {
			o = old.Object
		}
		a.m.content[d] = memoryObject{Object: o}
		return nil
	})
}

func (a *access) content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	var o memoryObject
	err := a.do(ctx, "content", func() error {
		var ok bool
		if o, ok = a.m.content[d]; !ok {
			return fmt.Errorf("%w: content %s", controlstore.ErrNotFound, d)
		}
		return nil
	})
	return o.Object, err
}

func (a *access) sweepContent(ctx context.Context, referenced []controlstore.Digest, grace time.Duration) (int, error) {
	n := 0
	err := a.do(ctx, "sweepContent", func() error {
		now := a.m.now()
		for d, o := range a.m.content {
			switch {
			case slices.Contains(referenced, d):
				o.unreferenced = time.Time{}
			case o.unreferenced.IsZero():
				o.unreferenced = now
			case now.Sub(o.unreferenced) >= grace:
				delete(a.m.content, d)
				n++
				continue
			}
			a.m.content[d] = o
		}
		return nil
	})
	return n, err
}

func (a *access) notify(ctx context.Context) error {
	return a.do(ctx, "notify", func() error {
		a.m.notifyLocked("")
		return nil
	})
}

func (a *access) post(ctx context.Context, ls []letter) error {
	return a.do(ctx, "post", func() error {
		told := map[string]bool{}
		for _, l := range ls {
			a.m.lastID++
			a.m.mail = append(a.m.mail, memoryLetter{letter: l, id: a.m.lastID, at: a.m.now()})
			a.m.posted = append(a.m.posted, l)
			if !told[l.To] {
				told[l.To] = true
				a.m.notifyLocked(l.To)
			}
		}
		return nil
	})
}

func (a *access) mailbox(ctx context.Context, process string) (mailbox, error) {
	b := &memoryBox{a: a, process: process, notices: make(chan notice, 1024), broken: make(chan struct{})}
	err := a.do(ctx, "mailbox", func() error {
		a.m.boxes[b] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	return b, nil
}

func (a *access) dropMail(ctx context.Context, process string) error {
	return a.do(ctx, "dropMail", func() error {
		a.m.mail = slices.DeleteFunc(a.m.mail, func(l memoryLetter) bool { return l.To == process })
		return nil
	})
}

func (a *access) dropOldMail(ctx context.Context, age time.Duration) error {
	return a.do(ctx, "dropOldMail", func() error {
		now := a.m.now()
		a.m.mail = slices.DeleteFunc(a.m.mail, func(l memoryLetter) bool { return now.Sub(l.at).Abs() > age })
		return nil
	})
}

func (a *access) close() {
	_, _ = a.fate("close")
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
}

// memoryBox is an open mailbox.
type memoryBox struct {
	a       *access
	process string
	notices chan notice
	// broken is closed once the connection broke, or the mailbox closed.
	broken chan struct{}
	over   bool
}

// breakLocked breaks the mailbox's connection; m.mu is held.
func (b *memoryBox) breakLocked() {
	if !b.over {
		b.over = true
		close(b.broken)
		delete(b.a.m.boxes, b)
	}
}

func (b *memoryBox) take(ctx context.Context) ([]letter, error) {
	var out []letter
	err := b.a.do(ctx, "takeMail", func() error {
		if b.over {
			return errors.New("the connection of the mailbox broke")
		}
		b.a.m.mail = slices.DeleteFunc(b.a.m.mail, func(l memoryLetter) bool {
			if l.To != b.process || len(out) == takenLetters {
				return false
			}
			out = append(out, l.letter)
			return true
		})
		return nil
	})
	return out, err
}

func (b *memoryBox) wait(ctx context.Context, d time.Duration) (notice, error) {
	t := b.a.m.clk.NewTimer(d)
	defer t.Stop()
	select {
	case n := <-b.notices:
		return n, nil
	case <-b.broken:
		return noticeNone, errors.New("the connection of the mailbox broke")
	case <-ctx.Done():
		return noticeNone, context.Cause(ctx)
	case <-t.C():
		return noticeNone, nil
	}
}

func (b *memoryBox) close() {
	b.a.m.mu.Lock()
	defer b.a.m.mu.Unlock()
	b.breakLocked()
}
