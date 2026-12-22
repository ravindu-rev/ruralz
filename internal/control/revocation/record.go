// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// Buckets of the Control Store this package writes.
const (
	// bucketFeeds holds the head of each Cluster's feed by the Cluster's
	// name. A head outlives its Cluster, so the sequences of a Cluster made
	// again go on where they ended.
	bucketFeeds = "revocation-feeds"
	// bucketEntries holds the signed entries of every feed, by entryKey.
	bucketEntries = "revocations"
)

// headRecord is the head of a Cluster's feed. Every write of the feed
// replaces it under the condition that it is still the one the write was
// computed from.
type headRecord struct {
	Cluster string `json:"cluster"`
	// Epoch is the storeEpoch the feed is signed in, Unix nanoseconds.
	Epoch uint64 `json:"epoch"`
	// Sequence is the feed's last sequence, and Mark the high-water mark
	// signed with the change that reached it.
	Sequence uint64          `json:"sequence"`
	Mark     signed.Envelope `json:"mark"`
	// Horizon is the sequence below which a Node is sent the whole feed:
	// what came before it cannot be told by the entries after a Node's
	// sequence alone.
	Horizon uint64 `json:"horizon"`
	// Generation names the entry records in force. A feed signed anew is
	// written as the next generation beside them, and one write of the head
	// puts it in their place.
	Generation uint64 `json:"generation"`
	// Rewrites counts the writes of this generation that replaced entry
	// records, by which a copy knows that reading the new ones is not
	// enough.
	Rewrites uint64 `json:"rewrites"`
	// Leftover is set while records of another generation may exist: from
	// the first one of the next generation until the last one of the
	// generation before is deleted.
	Leftover bool `json:"leftover,omitempty"`
}

// entryRecord is one entry of a feed: its signed form, which Nodes get, and
// what only operators see.
type entryRecord struct {
	Entry  signed.Envelope `json:"entry"`
	Reason string          `json:"reason,omitempty"`
	At     time.Time       `json:"at"`
	By     audit.Actor     `json:"by"`
}

// entryKey is the key of an entry record: the Cluster, the generation and
// the sequence in fixed width, so records are in order of sequence. A
// Cluster's name holds no slash.
func entryKey(cluster string, generation, seq uint64) string {
	return fmt.Sprintf("%s%020d", entryPrefix(cluster, generation), seq)
}

// entryPrefix is the prefix of the keys of a generation's records.
func entryPrefix(cluster string, generation uint64) string {
	return cluster + "/" + strconv.FormatUint(generation, 10) + "/"
}

// sequenceOf returns the sequence an entry record's key ends with, zero for
// a key of another form.
func sequenceOf(key string) uint64 {
	seq, err := strconv.ParseUint(key[strings.LastIndexByte(key, '/')+1:], 10, 64)
	if err != nil {
		return 0
	}
	return seq
}

// entryID is the entry's ID in the REST API: its Cluster and sequence.
func entryID(cluster string, seq uint64) string {
	return cluster + "." + strconv.FormatUint(seq, 10)
}

// splitID returns the Cluster and the sequence of an entry ID. A Cluster's
// name may hold dots, so the last one ends it.
func splitID(id string) (cluster string, seq uint64, ok bool) {
	i := strings.LastIndexByte(id, '.')
	if i <= 0 {
		return "", 0, false
	}
	seq, err := strconv.ParseUint(id[i+1:], 10, 64)
	if err != nil || seq == 0 || entryID(id[:i], seq) != id {
		return "", 0, false
	}
	return id[:i], seq, true
}

// ClusterOf returns the Cluster whose feed holds the entry with an ID; false
// for what is no entry's ID.
func ClusterOf(id string) (string, bool) {
	cluster, _, ok := splitID(id)
	return cluster, ok
}

// credential is a credential's identity: the first 16 bytes of the SHA-256
// of revocation.Item.Credential, the zero value for none. It takes the
// place of the strings where a hundred thousand are held or compared.
type credential [16]byte

// credentialOf returns the identity of an item's credential.
func credentialOf(i revocation.Item) credential {
	c := i.Credential()
	if c == "" {
		return credential{}
	}
	sum := sha256.Sum256([]byte(c))
	return credential(sum[:len(credential{})])
}

// subjectOf returns the credential of the subject item that would refuse a
// jwt item's token by its age, zero for an item that names no subject.
func subjectOf(i revocation.Item) credential {
	if i.Type != revocation.TypeJWT || i.Subject == "" {
		return credential{}
	}
	return credentialOf(revocation.Item{Type: revocation.TypeSubject, Issuer: i.Issuer, Subject: i.Subject})
}

// rec is one entry of a feed's copy, without the strings of its item,
// which are read from the record when they are needed.
type rec struct {
	seq uint64
	// through is the last sequence the entry stands for: seq itself but for
	// a collected run.
	through uint64
	// index is the record's modify index: another one means another record.
	index uint64
	typ   revocation.Type
	// at is when the entry was added and expires when it stops refusing by
	// itself, zero for never, in Unix nanoseconds.
	at, expires int64
	// cred is the credential it revokes, and subject that of the subject
	// item that would relieve it.
	cred, subject credential
	// removes is the sequence of the entry a removed item ends.
	removes uint64
	// value is the record, which the Control Store never changes.
	value []byte
}

// live reports whether the entry refuses something at now: it is neither
// housekeeping nor expired. A type this version does not know counts, since
// Nodes may.
func (r *rec) live(now int64) bool {
	return !r.typ.Housekeeping() && (r.expires == 0 || r.expires > now)
}

// outdated reports whether a cut-off of its subject refuses a jwt entry's
// token too. The token was issued before the entry was added, by an issuer
// whose clock may run ahead by as much as auth.jwt allows.
func (r *rec) outdated(cutOff int64) bool {
	return cutOff > r.at+int64(revocation.ClockSkew)
}

// readRecord reads an entry record of the generation the head names.
func readRecord(r controlstore.Record, head *headRecord) (rec, signed.Envelope, error) {
	e, i, known, c, err := openRecord(r.Value)
	if err != nil {
		return rec{}, signed.Envelope{}, fmt.Errorf("record %s: %w", r.Key, err)
	}
	if c.Cluster != head.Cluster || r.Key != entryKey(c.Cluster, head.Generation, c.Sequence) {
		return rec{}, signed.Envelope{}, fmt.Errorf("record %s holds sequence %d of cluster %q", r.Key, c.Sequence, c.Cluster)
	}
	if !c.StoreEpoch.Equal(signed.TimeOf(head.Epoch).Time) {
		return rec{}, signed.Envelope{}, fmt.Errorf("record %s is of another store epoch than its feed", r.Key)
	}
	out := rec{seq: c.Sequence, through: c.Sequence, index: r.ModifyIndex, typ: i.Type, at: e.At.UnixNano(), value: r.Value}
	if !known {
		return out, e.Entry, nil
	}
	out.cred, out.subject = credentialOf(i), subjectOf(i)
	if t := i.Expires(); !t.IsZero() {
		out.expires = t.UnixNano()
	}
	switch i.Type {
	case revocation.TypeCollected:
		if i.Through < c.Sequence {
			return rec{}, signed.Envelope{}, fmt.Errorf("record %s is collected through %d", r.Key, i.Through)
		}
		out.through = i.Through
	case revocation.TypeRemoved:
		out.removes = i.Sequence
	default:
	}
	return out, e.Entry, nil
}

// openRecord decodes an entry record: the record, its item, whether this
// version knows the item, and the signed content. The signature is not
// checked: the Control Store is the leader's own.
func openRecord(value []byte) (e entryRecord, i revocation.Item, known bool, c signed.RevocationEntry, err error) {
	if err := json.Unmarshal(value, &e); err != nil {
		return e, i, false, c, err
	}
	if err := json.Unmarshal(e.Entry.Payload, &c); err != nil {
		return e, i, false, c, err
	}
	if err := c.Validate(); err != nil {
		return e, i, false, c, err
	}
	i, known = revocation.ReadItem(c.Item)
	return e, i, known, c, nil
}
