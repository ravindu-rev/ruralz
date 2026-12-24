// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// entryOverhead is what a signed entry takes in an update beside its
// payload, its key ID and its signature.
const entryOverhead = 32

// itemCollected is the type of an item that stands for a run of sequences
// whose entries the leader collected.
const itemCollected = "collected"

// feed is the window of one unacknowledged RevocationUpdate, beside that of
// the configuration, so a Snapshot never delays a revocation
// (docs/architecture/08-security-and-identity.md "Revocation").
type feed struct {
	// delivered is the last sequence the Node was sent, or says it holds,
	// and verified the last one it acknowledged with a signature that
	// verifies.
	delivered, verified uint64
	// rest is what no update held yet of the feed as it was last read. One
	// reading goes out whole before the next: a Node that may have missed
	// what was collected gets the whole feed, which another reading would
	// begin again.
	rest reading
	// sent is the update awaiting its answer, nil for none.
	sent *revocationMsg
	// mark is the signature of the mark last sent. While current, the
	// session has read the feed as it is since changes changes of it.
	mark    []byte
	current bool
	changes uint64
	// retryAt delays what an incomplete acknowledgment has sent again.
	retryAt time.Time
	// forged is true once a signature that does not verify was reported,
	// and unread is the error of a feed that did not read, once logged.
	forged bool
	unread string
}

// reading is what a Node lacks of the feed as it was read once: the entries
// in order of sequence, and the newest mark.
type reading struct {
	entries []signed.Envelope
	mark    signed.Envelope
}

// revocationMsg is one RevocationUpdate: it takes the Node from the sequence
// after to upTo.
type revocationMsg struct {
	nonce       []byte
	after, upTo uint64
	// marked is the sequence of its mark, which a Node that took all of it
	// signs.
	marked uint64
	at     time.Time
}

// answers reports whether an Ack's nonce is that of the update sent.
func (f *feed) answers(nonce []byte) bool { return f.sent != nil && sameNonce(f.sent.nonce, nonce) }

// from has the feed read again for a Node that holds a sequence, and the
// mark sent again.
func (f *feed) from(sequence uint64) {
	f.sent, f.rest = nil, reading{}
	f.delivered, f.mark, f.current = sequence, nil, false
}

// again gives up the update the Node has not answered, whose entries go out
// once more, as the feed holds them by then.
func (f *feed) again() {
	after := f.delivered
	if f.sent != nil {
		after = f.sent.after
	}
	f.from(after)
}

// reported takes over the sequence a Heartbeat says the Node holds. Between
// updates, a lower one than it was sent means the Node lost entries: they
// go out again.
func (f *feed) reported(sequence uint64) {
	if f.sent != nil || len(f.rest.entries) > 0 || sequence >= f.delivered {
		return
	}
	f.verified = min(f.verified, sequence)
	f.from(sequence)
}

// sendRevocations sends the revocation entries the Node lacks with the
// newest high-water mark, or a mark alone once there is a newer one, every
// 10 s. A new stream always gets the mark, so the Node acknowledges what it
// holds. In the restore hold it gets neither: a feed that lost the entries
// made after the backup would take them from the Node
// (docs/operations/04-high-availability-and-disaster-recovery.md "Holding
// deliveries during recovery").
func (x *session) sendRevocations(ctx context.Context, now time.Time) (bool, error) {
	f := &x.feed
	if x.s.o.Revocations == nil || x.cs.hold {
		return false, nil
	}
	if f.sent != nil {
		if deadline := f.sent.at.Add(controlstream.AckTimeout); now.Before(deadline) {
			x.at(deadline)
			return false, nil
		}
		f.again()
	}
	if now.Before(f.retryAt) {
		x.at(f.retryAt)
		return false, nil
	}
	if x.trustFirst() {
		return false, nil
	}
	m, u, err := x.nextUpdate()
	if err != nil {
		f.rest = reading{}
		if text := err.Error(); text != f.unread {
			f.unread = text
			x.s.log.ErrorContext(ctx, "the revocation feed does not read", slog.String(catalog.KeyCluster, x.peer.Cluster), slog.String(catalog.KeyError, text))
		}
		return false, nil
	}
	if m == nil {
		return false, nil
	}
	if m.nonce, err = controlstream.NewNonce(); err != nil {
		return false, err
	}
	u.Nonce = m.nonce
	if err := x.send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_RevocationUpdate{RevocationUpdate: u}}); err != nil {
		return false, err
	}
	m.at = x.s.clk.Now()
	f.sent, f.delivered = m, m.upTo
	return true, nil
}

// nextUpdate returns the update the Node is due, nil for none: as much as
// fits a message of what is left of the last reading of the feed, or of a
// new one.
func (x *session) nextUpdate() (*revocationMsg, *controlv1.RevocationUpdate, error) {
	f := &x.feed
	r := f.rest
	if len(r.entries) == 0 {
		var due bool
		var err error
		if r, due, err = x.readFeed(); !due || err != nil {
			return nil, nil, err
		}
	}
	m := &revocationMsg{after: f.delivered, upTo: f.delivered}
	n := fitting(r.entries)
	if n > 0 {
		var err error
		if m.upTo, err = through(r.entries[n-1]); err != nil {
			return nil, nil, err
		}
	}
	var mark signed.HighWaterMark
	if err := json.Unmarshal(r.mark.Payload, &mark); err != nil {
		return nil, nil, fmt.Errorf("stream: a high-water mark: %w", err)
	}
	m.marked = mark.Sequence
	f.mark, f.rest = r.mark.Signature, reading{}
	if n < len(r.entries) {
		f.rest = reading{entries: r.entries[n:], mark: r.mark}
	}
	return m, &controlv1.RevocationUpdate{Entries: controlstream.SignedList(r.entries[:n]), HighWaterMark: controlstream.Signed(r.mark)}, nil
}

// readFeed reads what the Node lacks of the feed. due is false when that is
// nothing: the feed is as the Node was sent it, or a key signs it that the
// Node no longer trusts, until the leader has signed it anew.
func (x *session) readFeed() (r reading, due bool, err error) {
	f := &x.feed
	changes := x.s.revoked.Load()
	if f.current && changes == f.changes {
		return reading{}, false, nil
	}
	f.current, f.changes = true, changes
	var ok bool
	if r.entries, r.mark, ok = x.s.o.Revocations.Since(x.peer.Cluster, f.delivered); !ok || !x.verifies(r.mark.KeyID) {
		return reading{}, false, nil
	}
	if n := len(r.entries); n > 0 {
		end, err := through(r.entries[n-1])
		if err != nil {
			return reading{}, false, err
		}
		if end <= f.delivered {
			r.entries = nil // The Node has them all.
		}
	}
	for i, e := range r.entries {
		if (i == 0 || e.KeyID != r.entries[i-1].KeyID) && !x.verifies(e.KeyID) {
			return reading{}, false, nil
		}
	}
	return r, len(r.entries) > 0 || !bytes.Equal(r.mark.Signature, f.mark), nil
}

// fitting returns how many of the entries fit a message, at least one of
// any. The next update carries the rest.
func fitting(entries []signed.Envelope) int {
	size, n := 0, 0
	for n < len(entries) {
		e := entries[n]
		if size += len(e.Payload) + len(e.KeyID) + len(e.Signature) + entryOverhead; n > 0 && size > controlstream.MaxChunkBytes {
			break
		}
		n++
	}
	return n
}

// through returns the last sequence a signed entry stands for: its own, or
// the end of the run that was collected at it.
func through(env signed.Envelope) (uint64, error) {
	var e signed.RevocationEntry
	if err := json.Unmarshal(env.Payload, &e); err != nil {
		return 0, fmt.Errorf("stream: a revocation entry: %w", err)
	}
	var item struct {
		Type    string          `json:"type"`
		Through json.RawMessage `json:"through"`
	}
	if err := json.Unmarshal(e.Item, &item); err != nil {
		return 0, fmt.Errorf("stream: revocation entry %d: %w", e.Sequence, err)
	}
	if item.Type != itemCollected {
		return e.Sequence, nil
	}
	var end uint64
	if err := json.Unmarshal(item.Through, &end); err != nil {
		return 0, fmt.Errorf("stream: the run at revocation entry %d: %w", e.Sequence, err)
	}
	return max(e.Sequence, end), nil
}

// revocationsAcked handles the Ack of the update sent, which counts only
// with the Node's signature over the update's nonce, so no replica or relay
// can forge it. The Node holds no more than it was sent, whatever sequence
// it signs, and is sent again what it says it lacks. A Node ahead of a
// replica that fell behind signs the older mark's sequence and lacks
// nothing.
func (x *session) revocationsAcked(m ackMsg, now time.Time) {
	f := &x.feed
	sequence, err := x.openAck(m)
	if err != nil {
		if !f.forged {
			f.forged = true
			x.record(event{Kind: eventAck, Code: codeSignature, Detail: err.Error()})
		}
		return
	}
	sent := f.sent
	f.sent = nil
	if sequence < min(sent.upTo, sent.marked) {
		f.from(sequence)
		f.retryAt = now.Add(controlstream.MarkInterval)
	}
	if held := min(sequence, sent.upTo); held != f.verified {
		f.verified = held
		x.update(false, func(st *fleet.NodeStatus) { st.RevocationSeq, st.LastSeen = held, now })
	}
}

// openAck verifies the signature of an Ack with the key of the Node's
// certificate, or of one it was issued on this stream, and returns the
// sequence it signs.
func (x *session) openAck(m ackMsg) (uint64, error) {
	if m.signature == nil {
		return 0, errors.New("the Ack of a RevocationUpdate has no signature")
	}
	keys := map[string]*ecdsa.PublicKey{}
	if pub, ok := x.peer.Certificate.PublicKey.(*ecdsa.PublicKey); ok {
		id, err := signed.KeyID(pub)
		if err != nil {
			return 0, err
		}
		keys[id] = pub
	}
	for id, pub := range x.renewals.keys {
		keys[id] = pub
	}
	var a signed.RevocationAck
	if err := signed.Open(*m.signature, keys, &a); err != nil {
		return 0, err
	}
	if !bytes.Equal(a.Nonce, m.nonce) {
		return 0, errors.New("the Ack signs another nonce than its own")
	}
	return a.Sequence, nil
}
