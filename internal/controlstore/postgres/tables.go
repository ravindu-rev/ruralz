// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"io"
	"iter"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// tables is what a replica does in the database, one transaction a call, so
// the rules of the driver live above it. database is PostgreSQL; the tests
// drive the same rules against tables in memory.
//
// An error says that the transaction changed nothing and may be tried again,
// but for two: a *controlstore.HaltError, after which the replica stops, and
// errOutcomeUnknown.
type tables interface {
	// setUp makes the database ready for a replica and returns the
	// deployment it holds. It creates the schema and its tables where they
	// are missing, and the deployment, under the ID newStore, where there is
	// none; with newStore empty it creates nothing, and a database without a
	// deployment is errNoDeployment.
	setUp(ctx context.Context, newStore string) (storeID string, err error)
	// vacant returns why the database cannot take the deployment of a restore,
	// or nil when it can.
	vacant(ctx context.Context) error
	// restore writes the deployment r into a database without one. One that
	// holds r already stays as it is, and another one is errOtherDeployment.
	restore(ctx context.Context, r restoration) error
	// observe reads the deployment's row and the first entries after the
	// index after, at most one batch of them, all at one moment.
	observe(ctx context.Context, after uint64) (observation, error)
	// trace says what the log holds at an index.
	trace(ctx context.Context, index uint64) (trace, error)
	// snapshot calls fn with the newest snapshot, and reports whether there
	// is one. fn sees all of it or fails, and is called again when reading
	// failed.
	snapshot(ctx context.Context, fn func(snapshotRow, io.Reader) error) (bool, error)

	// take takes the lease for c, if c may have it and the log still ends
	// where c applied it, and returns the new term; 0 when it did not.
	take(ctx context.Context, c claim) (term uint64, err error)
	// renew extends the lease l for another duration, and reports whether l
	// still held it, with the log at its head.
	renew(ctx context.Context, l lease) (bool, error)
	// append writes entries, which follow l's head, extends the lease, and
	// runs the migrations up to the schema version toSchema in the same
	// transaction. It reports whether l still held the lease with the log at
	// its head; otherwise it changed nothing.
	append(ctx context.Context, l lease, entries []entry, toSchema int) (bool, error)
	// settle has the process of l, while the lease is its, take it again
	// under a new term, whose ID is termID, so that nothing still under way
	// in an older one can commit any more. It returns that term and where
	// the log ends then; term 0 when the lease is not its.
	settle(ctx context.Context, l lease, termID string) (term uint64, head position, err error)
	// release gives up the lease l, if it still holds it. For a while only
	// the replica successor may take it, when one is named.
	release(ctx context.Context, l lease, successor controlstore.ServerID, reserved time.Duration) error

	// saveSnapshot stores a snapshot, unless the database has one that is as
	// new, removes the older ones and the entries that k does not keep, and
	// returns the index of the newest one. When the log does not hold the
	// snapshot's position, it changes nothing and returns 0.
	saveSnapshot(ctx context.Context, s snapshotRow, body io.Reader, k keep) (newest uint64, err error)

	// putContent stores an object, unless the database holds it, and counts
	// it as referenced again.
	putContent(ctx context.Context, d controlstore.Digest, o controlstore.Object) error
	// content returns an object; ErrNotFound when the database has none.
	content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
	// sweepContent removes the objects that no sweep found among referenced
	// for grace, this one included, and returns how many.
	sweepContent(ctx context.Context, referenced []controlstore.Digest, grace time.Duration) (int, error)

	// notify wakes the replicas that listen: the log or the lease changed.
	notify(ctx context.Context) error
	// post writes letters in order and wakes their recipients.
	post(ctx context.Context, ls []letter) error
	// mailbox opens the mailbox of a process.
	mailbox(ctx context.Context, process string) (mailbox, error)
	// dropMail removes the letters to a process.
	dropMail(ctx context.Context, process string) error
	// dropOldMail removes the letters older than age, and those from a time
	// further ahead than that: the database's clock was set back since.
	dropOldMail(ctx context.Context, age time.Duration) error

	// close ends every connection.
	close()
}

// Bounds on one batch (targets): of the entries that observe reads, of which
// one has at most controlstore.MaxEntryBytes, and of the letters that a mailbox
// takes.
const (
	observedEntries = 256
	observedBytes   = 4 << 20
	takenLetters    = 64
)

// keptTerms bounds the terms that the database remembers (target). A replica
// that was away while more began, and whose last entry is gone from the log,
// cannot tell any more whether the database went back.
const keptTerms = 10000

// mailbox reads the letters to one process, on a connection of its own that
// hears the notifications.
type mailbox interface {
	// take removes the oldest letters from the mailbox, at most one batch,
	// and returns them in the order their sender wrote them.
	take(ctx context.Context) ([]letter, error)
	// wait waits for a notification, for d at most, and says what it was
	// about.
	wait(ctx context.Context, d time.Duration) (notice, error)
	close()
}

// notice is what a notification is about.
type notice uint8

// Notices.
const (
	// noticeNone: none came in time.
	noticeNone notice = iota
	// noticeLog: the log or the lease changed.
	noticeLog
	// noticeMail: letters to this process.
	noticeMail
	// noticeOther: letters to another one.
	noticeOther
)

// errNoDeployment reports a database without a Control Store.
var errNoDeployment = errors.New("the database holds no Control Store")

// errOutcomeUnknown reports a transaction that was under way when its
// connection broke: it may have committed, and may still do.
var errOutcomeUnknown = errors.New("the connection broke before the database answered, so the transaction may have committed")

// errOtherDeployment reports a database that holds a Control Store where a
// restore needs one without.
var errOtherDeployment = errors.New("the database holds a Control Store already, and a restore needs a database without one: " +
	"to give that one up for good, stop its replicas and run DROP SCHEMA ruralz CASCADE")

// restoration is the deployment that a restore writes.
type restoration struct {
	// Store is its ID.
	Store string
	// Schema is the version of the schema that its Control Store version
	// needs.
	Schema int
	// Snapshot and Body are the restored state. The log begins there.
	Snapshot snapshotRow
	Body     io.Reader
	// Content yields the objects that the state references, or why there are
	// no more of them.
	Content iter.Seq2[controlstore.Object, error]
}

// claim is a replica that wants the lease. It may have it when nobody holds
// it or it expired, unless it is reserved for another replica, and at any time
// when its own process holds it, or when it saw the lease outlive its time.
type claim struct {
	ID      controlstore.ServerID
	Address string
	// Process is the ID of the replica's process, its mailbox, and Key the ID
	// of the key-encryption key under which it wants its letters.
	Process string
	Key     string
	// TermID is the random ID of the term it starts.
	TermID string
	// Applied is how far the replica applied the log: the lease goes only to
	// one that applied all of it.
	Applied position
	// Above is the highest term the replica knows: the new one is above it
	// and above every term in the database.
	Above uint64
	// Own allows a claim to take over its own server ID's lease before it
	// expires: no other process uses the replica's data directory.
	Own bool
	// Outlived is the count of renewals at which the replica saw the lease, or
	// what it was kept for a successor, stand for its whole time by the
	// replica's own clock; zero for none. Unless it was renewed since, the
	// claim gets it whatever the database's clock says.
	Outlived int64
	// For is how long the lease lasts.
	For time.Duration
}

// lease is what a leader proves with each of its transactions.
type lease struct {
	Process string
	Term    uint64
	// Head is the end of the log as the leader knows it.
	Head position
	// For is how long a renewal lasts.
	For time.Duration
}

// leaseRow is the lease as the database has it, in durations by its clock,
// which Store.saw holds against the replica's own.
type leaseRow struct {
	Term uint64
	// Renewals counts how often the lease was taken, renewed and given up.
	Renewals int64
	// Holder, Address, Process and Key are empty while nobody holds the lease.
	Holder  controlstore.ServerID
	Address string
	Process string
	Key     string
	// Age is how long ago the holder renewed it, or gave it up, and For how
	// long it was to last from there, or to be kept for Successor.
	Age time.Duration
	For time.Duration
	// Left is how long it still lasts; negative once it expired.
	Left time.Duration
	// Successor is the only replica that may take it for SuccessorLeft.
	Successor     controlstore.ServerID
	SuccessorLeft time.Duration
}

// observation is one look at the database.
type observation struct {
	StoreID string
	Lease   leaseRow
	// Head is the end of the log.
	Head position
	// Snapshot is the index of the newest snapshot, zero without one.
	Snapshot uint64
	// Entries are the first entries after the index asked for.
	Entries []entry
}

// trace is what the database knows of the log at an index.
type trace struct {
	// Head is the end of the log.
	Head position
	// Digest is the chain's digest there, when Known; the entry may be gone
	// from the log.
	Digest controlstore.Digest
	Known  bool
	// TermID is the ID of the term that wrote the entry there, empty when the
	// database does not know it: no term wrote that far, or too many have led
	// since.
	TermID string
}

// snapshotRow describes a snapshot.
type snapshotRow struct {
	At position
	// Term is the term that wrote the entry at At, and TermID its ID.
	Term   uint64
	TermID string
}

// keep bounds the entries that stay in the log behind a snapshot, for the
// replicas that are a little behind.
type keep struct {
	// After removes every entry up to it, whatever the other bounds.
	After uint64
	// Entries and Bytes bound what stays.
	Entries int
	Bytes   int64
}

// letter is one message from a process to another, as the database holds it.
// Body is sealed, and opens only while every other field is as it was written.
type letter struct {
	// To and From are the IDs of the processes, and Sender is the server ID of
	// the replica that sent it.
	To, From string
	Sender   controlstore.ServerID
	// Key is the ID of the key-encryption key that it was sealed under, and
	// Number counts the letters of the process that sent it.
	Key    string
	Number uint64
	// Type, ID and Seq are those of its envelope.
	Type string
	ID   string
	Seq  uint64
	Body []byte
}
