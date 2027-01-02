// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"encoding/json"
	"math"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
)

// tally is how many messages wait at the durable consumer, as far as the Node knows.
type tally struct {
	// said is when the server gave the numbers last, zero for never, and delivery
	// the number of the last delivery that they count.
	said     time.Time
	delivery uint64
	// ahead are the messages that no Node has got yet, and handed those that one has
	// got and not confirmed.
	ahead, handed int64
}

// hears takes what the server says of the durable consumer at now.
func (y *tally) hears(a *says, now time.Time) {
	*y = tally{said: now, delivery: a.Delivered.Consumer, ahead: counted(a.Pending), handed: counted(a.AckPending)}
}

// came counts a message that the server has given the Node. With it comes how many are
// still ahead, and nothing says what other Nodes have got and confirmed since.
func (y *tally) came(m *nats.MsgMetadata) {
	if m.Sequence.Consumer <= y.delivery {
		return
	}
	y.delivery, y.ahead = m.Sequence.Consumer, counted(m.NumPending)
	if m.NumDelivered < 2 {
		y.handed++ // Else the server counts it since the first time.
	}
}

// confirmed counts a message that the server has heard to be done.
func (y *tally) confirmed() { y.handed = max(0, y.handed-1) }

// counted returns a number of the server as one that others can be added to.
func counted(n uint64) int64 { return int64(min(n, math.MaxInt64/2)) }

// count asks at its turn for the numbers of the durable consumer, where no look at it
// has just brought them.
func (s *session) count() {
	s.turn.Reset(ingress.LagPace)
	if s.phase != taking || s.closing || s.s.Clock.Since(s.tally.said) < ingress.LagPace/2 {
		return
	}
	s.counts = s.token()
	s.publish(s.about(), s.feed.answer(s.counts), nil)
}

// weigh takes the answer to count. One that is of no use says nothing of the source,
// which learns by other means what is wrong, and the numbers get too old meanwhile.
func (s *session) weigh(m *nats.Msg) {
	var a says
	if err := json.Unmarshal(m.Data, &a); err != nil || a.Error != nil || !a.Created.Equal(s.born) {
		return
	}
	s.tally.hears(&a, s.now)
	s.waits()
}

// waits says how many messages wait while the source takes them.
func (s *session) waits() {
	if s.phase == taking && !s.tally.said.IsZero() {
		s.c.Waits(s.tally.ahead+s.tally.handed, s.tally.said)
	}
}

// about is the subject at which the JetStream API tells of the durable consumer.
func (s *session) about() string { return "$JS.API.CONSUMER.INFO." + s.s.Stream + "." + s.s.Group }
