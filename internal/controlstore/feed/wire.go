// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package feed is the relay feed: how a regional relay gets the state of its
// Clusters from a replica, and keeps it up to date
// (docs/architecture/04-control-plane-and-gitops.md "Relay feed").
//
// A feed is one connection of class ruralz-feed that the relay opens. It carries
// state and no log entries, so it is the same over both Control Store drivers.
// The relay says up to where it has the state; the replica sends what changed
// since then, or the whole state when it cannot tell, and then every change once
// it has applied it. What a relay may see is not decided here: a Sight does.
//
// Two things a relay never takes from the other side as they are. How old its
// state is it measures with its own clock alone, from when it sent what a beat
// answers (pulse.go). And it gives its state up for an older one only when the
// leader of the deployment stays behind it (doubt.go).
//
// Server is the replica's side and Follower the relay's.
package feed

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
)

// The bounds of a message of a replica. An item is at most as large as the
// entry of the log that wrote it, so one always fits.
const (
	// MaxMessage is the most bytes of one message (target).
	MaxMessage = 2 << 20
	// fullMessage is how many bytes of items a message has before the next ones
	// go into another (target), so that a beat never waits for a whole state.
	fullMessage = 64 << 10
)

// beatsPerBound is how many beats a replica sends within its own bound for
// staleness, and how many alives the relay does. Before the next beat is there, a
// relay takes its state for older than it is by up to a round trip, the time
// between two alives and the time between two beats. With eight of them, a round
// trip may take half of the bound, and the distance alone never makes a relay
// stale.
const beatsPerBound = 8

// hello is the first message, which the relay sends. Its form, like that of
// alive, never follows the Control Store version, since a relay without a state
// does not know that.
type hello struct {
	// Clusters are those that the relay wants to serve, none for all that it may.
	Clusters      []string `json:"clusters,omitempty"`
	BinaryVersion string   `json:"binaryVersion"`
	// At is up to where the relay has the state, and Sight the token of what it
	// could see of it. A relay that has no state says where its last one was, so
	// that it gets none before that, and no token; one that never had any says
	// neither.
	At    *controlstore.Position `json:"at,omitempty"`
	Sight string                 `json:"sight,omitempty"`
	// Lost is true once the relay takes an older state than the one at At, since
	// the deployment lost the history of that one.
	Lost bool `json:"lost,omitempty"`
}

// alive is what a relay sends after that, the first one at once and then one
// after the other: it says that the relay lives, and when.
type alive struct {
	// Number tells the alives of one connection apart: 1, 2 and so on.
	Number uint64 `json:"number"`
}

// message is a message of a replica: exactly one of its parts is set.
type message struct {
	// Version is the Control Store version whose format the message has. Only a
	// refusal goes without.
	Version *controlstore.Version `json:"version,omitempty"`
	Beat    *beat                 `json:"beat,omitempty"`
	Batch   *batch                `json:"batch,omitempty"`
	Refusal *refusal              `json:"refusal,omitempty"`
}

// beat says how fresh the state is that the replica sent before.
type beat struct {
	// Age is how long ago the replica heard from a leader, and Bound from
	// which age on it counts as stale.
	Age   time.Duration `json:"age"`
	Bound time.Duration `json:"bound"`
	// Alive is the number of the last alive that the replica had from the relay
	// when it told the age.
	Alive uint64 `json:"alive"`
}

// batch is state: a whole one, or what changed. One that is too large for a
// message goes in several, and counts once the last one is there.
type batch struct {
	// Whole, in the first message of a whole state, is why the relay gets it.
	Whole WholeReason       `json:"whole,omitempty"`
	Items []json.RawMessage `json:"items,omitempty"`
	// At, in the last message alone, is up to where the relay has the state
	// then, and Sight the token of what it could see of it.
	At    *controlstore.Position `json:"at,omitempty"`
	Sight string                 `json:"sight,omitempty"`
}

// WholeReason is why a relay gets the whole state and not what changed.
type WholeReason string

// The reasons for a whole state.
const (
	// WholeStart: the relay has no state.
	WholeStart WholeReason = "start"
	// WholeEpoch: another storeEpoch began.
	WholeEpoch WholeReason = "epoch"
	// WholeSight: the relay may see something else than before, as after its
	// Clusters changed, one of them moved to another Environment or the Control
	// Store version advanced.
	WholeSight WholeReason = "sight"
	// WholeForgotten: the replica does not remember everything that changed
	// since, or has another history.
	WholeForgotten WholeReason = "forgotten"
	// WholeLost: the deployment lost the history of the state that the relay
	// has, and this one is older.
	WholeLost WholeReason = "lost"
)

// WholeReasons returns every WholeReason.
func WholeReasons() []WholeReason {
	return []WholeReason{WholeStart, WholeEpoch, WholeSight, WholeForgotten, WholeLost}
}

// refusal is why a replica gives no feed, or ends one.
type refusal struct {
	Reason refusalReason `json:"reason"`
	Detail string        `json:"detail"`
	// At is how far the replica is, zero when it has no state to say it of.
	At controlstore.Position `json:"at"`
	// Leader, with refusedBehind, is how far the leader is, which the replica
	// asked for it, nil when it gave no answer.
	Leader *controlstore.Position `json:"leader,omitempty"`
}

// refusalReason is a reason of a refusal.
type refusalReason string

// The reasons of a refusal.
const (
	// refusedStale: the replica has no state to give, or is stale itself.
	refusedStale refusalReason = "stale"
	// refusedBehind: the relay has a newer state than the replica.
	refusedBehind refusalReason = "behind"
	// refusedUnknown: the deployment has no such relay on record.
	refusedUnknown refusalReason = "unknown"
	// refusedClusters: the relay has no state, and wants to serve a Cluster that it
	// may not.
	refusedClusters refusalReason = "clusters"
)

// write sends one message.
func (m message) write(w io.Writer) error {
	body, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("controlstore: encode a message of the relay feed: %w", err)
	}
	if len(body) > MaxMessage {
		return fmt.Errorf("%w: a message of %d bytes on the relay feed", controlstore.ErrInvalid, len(body))
	}
	b := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint32(b, uint32(len(body))) //nolint:gosec // G115: at most MaxMessage.
	_, err = w.Write(append(b, body...))
	return err
}

// readMessage reads the next message for a relay of the version binary. It
// returns a *controlstore.HaltError for one that the relay must not go past: of a
// Control Store version that it cannot run, or of a kind or with a field that it
// does not know.
func readMessage(r io.Reader, binaryVersion controlstore.Version) (message, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return message{}, err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n == 0 || n > MaxMessage {
		return message{}, fmt.Errorf("%w: a message of %d bytes on the relay feed", frame.ErrMalformed, n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return message{}, err
	}
	// A newer format may have anything in it, so the version comes first.
	var head struct {
		Version *controlstore.Version `json:"version"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return message{}, unknown(err)
	}
	if head.Version != nil {
		if err := head.Version.CheckBinary(binaryVersion); err != nil {
			return message{}, err
		}
	}
	var m message
	if err := frame.Unmarshal(body, &m); err != nil {
		return message{}, unknown(err)
	}
	if err := m.check(); err != nil {
		return message{}, unknown(err)
	}
	return m, nil
}

// errKind reports a message that is none of the known kinds.
var errKind = errors.New("a message of an unknown kind")

// check holds a message to one known kind.
func (m message) check() error {
	kinds := 0
	for _, set := range []bool{m.Beat != nil, m.Batch != nil, m.Refusal != nil} {
		if set {
			kinds++
		}
	}
	if kinds != 1 || m.Version == nil && m.Refusal == nil {
		return errKind
	}
	return nil
}

// unknown returns the halt of a relay that does not understand its feed: it must
// not skip what it cannot read.
func unknown(err error) error {
	return &controlstore.HaltError{Reason: controlstore.HaltEntry, Err: fmt.Errorf("on the relay feed: %w", err)}
}

// items decodes the items of a batch.
func (b batch) items() ([]controlstore.Item, error) {
	out := make([]controlstore.Item, len(b.Items))
	for i, raw := range b.Items {
		if err := frame.Unmarshal(raw, &out[i]); err != nil {
			return nil, unknown(err)
		}
		if err := out[i].Validate(); err != nil {
			return nil, unknown(err)
		}
	}
	return out, nil
}
