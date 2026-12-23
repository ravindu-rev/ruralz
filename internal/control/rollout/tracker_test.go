// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
)

// TestAsked: the leader takes an assignment for sent once the Node's stream
// says so, or once the Node refused it, which it may do between two looks.
func TestAsked(t *testing.T) {
	now := start()
	ref := fleet.AssignmentRef{Epoch: 7, Seq: 5, Digest: digest("b")}
	other := fleet.AssignmentRef{Epoch: 7, Seq: 4, Digest: digest("a")}
	tests := []struct {
		name    string
		status  fleet.NodeStatus
		ordered bool
		want    fleet.AssignmentRef
	}{
		{"waiting for admission", fleet.NodeStatus{Delivery: fleet.DeliveryPending, Owed: ref}, false, fleet.AssignmentRef{}},
		{"sent", fleet.NodeStatus{Delivery: fleet.DeliverySent, Owed: ref}, false, ref},
		{"lagging", fleet.NodeStatus{Delivery: fleet.DeliveryLagging, Owed: ref}, false, ref},
		{"refused", fleet.NodeStatus{Delivery: fleet.DeliveryPending, Owed: ref, Nack: &fleet.NodeNack{Assignment: ref}}, false, ref},
		{"the one before refused", fleet.NodeStatus{Delivery: fleet.DeliveryPending, Owed: ref, Nack: &fleet.NodeNack{Assignment: other}}, false, fleet.AssignmentRef{}},
		{"acknowledged", fleet.NodeStatus{Delivery: fleet.DeliverySettled, Owed: ref, Acked: ref}, false, fleet.AssignmentRef{}},
		{"acknowledged and sent again", fleet.NodeStatus{Delivery: fleet.DeliverySent, Owed: ref, Acked: ref}, true, ref},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var n tracked
			n.ask(&tt.status, tt.ordered, now)
			if n.asked != tt.want || n.askedAt.IsZero() != (tt.want == fleet.AssignmentRef{}) {
				t.Errorf("asked %+v at %v, want %+v", n.asked, n.askedAt, tt.want)
			}
		})
	}
}

// TestRedeliveryStartsOver: what a Node reported of its assignment before it
// was ordered again is not held against it, a NACK for as long as an
// assignment and its retries take, as the clock of the replica that noted it
// may be behind the leader's.
func TestRedeliveryStartsOver(t *testing.T) {
	ref := fleet.AssignmentRef{Epoch: 7, Seq: 5, Digest: digest("b")}
	ordered := start()
	report := func(state fleet.DeliveryState, nack time.Duration) fleet.NodeStatus {
		return fleet.NodeStatus{Delivery: state, Owed: ref, Nack: &fleet.NodeNack{Assignment: ref, At: ordered.Add(nack)}}
	}
	tests := []struct {
		name     string
		status   fleet.NodeStatus
		after    time.Duration
		delivery fleet.DeliveryState
		nack     bool
	}{
		{"it refused before", report(fleet.DeliveryPending, -time.Second), lostAfter - time.Second, fleet.DeliveryPending, false},
		{"it refuses again", report(fleet.DeliveryPending, time.Second), 2 * time.Second, fleet.DeliveryPending, true},
		{"it had its time", report(fleet.DeliveryPending, -time.Second), lostAfter, fleet.DeliveryPending, true},
		{"it lagged before", report(fleet.DeliveryLagging, -time.Second), controlstream.AckTimeout - time.Second, fleet.DeliverySent, false},
		{"it lags again", report(fleet.DeliveryLagging, -time.Second), controlstream.AckTimeout, fleet.DeliveryLagging, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := tracked{asked: ref, askedAt: ordered.Add(-time.Hour), returns: 3}
			n.again(&tt.status, ordered, ordered.Add(tt.after))
			if tt.status.Delivery != tt.delivery || (tt.status.Nack != nil) != tt.nack {
				t.Errorf("the report is taken as %s with a NACK: %t, want %s and %t", tt.status.Delivery, tt.status.Nack != nil, tt.delivery, tt.nack)
			}
			if !n.askedAt.Equal(ordered) || n.returns != 0 {
				t.Errorf("the Node's time began at %v with %d returns, want at the order", n.askedAt, n.returns)
			}
		})
	}
}
