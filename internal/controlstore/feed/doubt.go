// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package feed

import (
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// answerCounts is the most that the time between two answers of a replica counts
// (target). So a verdict takes several answers, also of a relay that did not run
// for a while or that waits long for other replicas in between.
const answerCounts = controlstore.SilenceLimit

// errOutlived is what follow returns for a replica that is behind the relay as
// its leader is.
var errOutlived = errors.New("the leader is behind this relay")

// outlived reports whether a relay at the position at outlived the history of
// its state, going by where the leader is, nil where nobody knows: what a relay
// has was committed, and a leader has every entry that was, unless the
// deployment lost it. A leader of an earlier storeEpoch says nothing of that
// kind, since a restore opens a later one: it leads a deployment that is over.
func outlived(at controlstore.Position, leader *controlstore.Position) bool {
	return leader != nil && leader.Epoch == at.Epoch && leader.Before(at)
}

// doubt is what a relay knows for it that its deployment lost the history of its
// state, as when the files of a database went back. An older state gives back
// what was revoked, so the relay takes one only when it is sure: one replica, by
// the server ID of its certificate, has to say for controlstore.RebalanceAfter,
// each time that it is asked, that the leader is behind the relay, and nobody may
// speak against it meanwhile. A replica that gives no answer does neither. It is
// asked as often as the others, so one that is cut off for a moment has its say,
// and one that is gone for good keeps nobody waiting: the leader, which has a
// majority or the database behind it, has all that such a replica can know.
//
// The zero doubt is none. Its methods are not safe for concurrent use.
type doubt struct {
	// runs are the replicas whose last answer said so.
	runs map[controlstore.ServerID]run
}

// run is how often in a row a replica said so, and nothing else in between.
type run struct {
	// address is where it said so last, last when, and held for how long it did by
	// then.
	address string
	last    time.Time
	held    time.Duration
}

// again notes that a replica says, now, that the leader is behind the relay.
func (d *doubt) again(who asked, now time.Time) {
	r, before := d.runs[who.id]
	if before {
		r.held += min(now.Sub(r.last), answerCounts)
	}
	r.address, r.last = who.address, now
	if d.runs == nil {
		d.runs = map[controlstore.ServerID]run{}
	}
	d.runs[who.id] = r
}

// otherwise notes that asking the replica id came to anything else: from then on
// only what it says anew counts.
func (d *doubt) otherwise(id controlstore.ServerID) { delete(d.runs, id) }

// denied notes that somebody has the history of the relay's state.
func (d *doubt) denied() { clear(d.runs) }

// keep forgets the replicas that were at none of the addresses.
func (d *doubt) keep(addresses []string) {
	maps.DeleteFunc(d.runs, func(_ controlstore.ServerID, r run) bool { return !slices.Contains(addresses, r.address) })
}

// lost reports whether the relay is sure.
func (d *doubt) lost() bool {
	for _, r := range d.runs {
		if r.held >= controlstore.RebalanceAfter {
			return true
		}
	}
	return false
}
