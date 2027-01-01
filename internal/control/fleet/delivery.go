// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// PlanFormat is the content format of a plan object.
const PlanFormat = "ruralz.plan.v1"

// Plan is a Rollout's persisted plan
// (docs/architecture/04-control-plane-and-gitops.md "Rollout plan, batches
// and gates"): its members in the order of their stable hash, the batch
// boundaries in that order and one digest per batch. The first batch of a
// canary Rollout is the canary set.
type Plan struct {
	Rollout string   `json:"rollout"`
	Nodes   []string `json:"nodes"`
	Batches []Batch  `json:"batches"`
}

// Batch is one batch of a plan: the members from the batch before it up to
// End, exclusive, and the Revision they receive.
type Batch struct {
	End    int                 `json:"end"`
	Digest controlstore.Digest `json:"digest"`
}

// Order sorts node.ids by the stable hash of node.id and Rollout ID, so a
// canary set differs from one Rollout to the next and never depends on
// the order Nodes connected in.
func Order(rollout string, nodes []string) []string {
	type member struct {
		sum [sha256.Size]byte
		id  string
	}
	ms := make([]member, len(nodes))
	for i, n := range nodes {
		ms[i] = member{sum: sha256.Sum256([]byte(rollout + "/" + n)), id: n}
	}
	slices.SortFunc(ms, func(a, b member) int {
		return cmp.Or(bytes.Compare(a.sum[:], b.sum[:]), cmp.Compare(a.id, b.id))
	})
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.id
	}
	return out
}

// Object returns the plan's content object.
func (p Plan) Object() (controlstore.Object, error) {
	if err := p.validate(); err != nil {
		return controlstore.Object{}, err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return controlstore.Object{}, fmt.Errorf("fleet: encode the plan of Rollout %s: %w", p.Rollout, err)
	}
	return controlstore.Object{Kind: controlstore.KindPlan, Format: PlanFormat, Data: b}, nil
}

// validate checks that the batches cover the members in order.
func (p Plan) validate() error {
	end := 0
	for i, b := range p.Batches {
		if b.End < end || b.Digest.IsZero() {
			return fmt.Errorf("fleet: batch %d of the plan of Rollout %s ends at %d after %d, or names no Revision", i, p.Rollout, b.End, end)
		}
		end = b.End
	}
	if len(p.Batches) == 0 || end != len(p.Nodes) {
		return fmt.Errorf("fleet: the batches of the plan of Rollout %s cover %d of %d members", p.Rollout, end, len(p.Nodes))
	}
	return nil
}

// ParsePlan decodes a plan's content object.
func ParsePlan(o controlstore.Object) (Plan, error) {
	if !o.Is(controlstore.KindPlan) || o.Kind == controlstore.KindPlan && o.Format != PlanFormat {
		return Plan{}, fmt.Errorf("fleet: content %s is no %s plan", o.Digest(), PlanFormat)
	}
	var p Plan
	if err := json.Unmarshal(o.Data, &p); err != nil {
		return Plan{}, fmt.Errorf("fleet: plan %s: %w", o.Digest(), err)
	}
	return p, p.validate()
}

// PlanIndex finds a member's batch.
type PlanIndex struct{ batch map[string]int }

// Index returns the plan's index.
func (p Plan) Index() *PlanIndex {
	ix := &PlanIndex{batch: make(map[string]int, len(p.Nodes))}
	from := 0
	for i, b := range p.Batches {
		for _, n := range p.Nodes[from:b.End] {
			ix.batch[n] = i
		}
		from = b.End
	}
	return ix
}

// Batch returns the batch of a member; false for a Node that is late to
// the plan.
func (ix *PlanIndex) Batch(node string) (int, bool) {
	b, ok := ix.batch[node]
	return b, ok
}

// Delivery is what a Cluster's Nodes are served: the accepted assignment
// Target, which a plan brings to its members batch by batch while the
// others keep Base. The Rollout engine commits it in the entry that
// accepts the assignments it names, so every replica derives the same
// assignment for a Node from committed state alone, and a reconnecting
// Node never bypasses a canary.
type Delivery struct {
	Cluster     string `json:"cluster"`
	Environment string `json:"environment"`
	// Epoch is the storeEpoch of Target and Base; a delivery of another
	// epoch than the current one serves nothing.
	Epoch uint64 `json:"epoch"`
	// Target and Base are assignmentSeqs; Base is zero while the Cluster
	// has no Revision before Target.
	Target uint64 `json:"target"`
	Base   uint64 `json:"base,omitempty"`
	// Rollout is the Rollout under way, empty once Target reached every
	// Node.
	Rollout string `json:"rollout,omitempty"`
	// Plan is the Rollout's plan object, zero when Target goes to every
	// Node: after a Rollout completed, and for a revert, which delivers
	// the previous Revision at the next assignmentSeq.
	Plan controlstore.Digest `json:"plan"`
	// Batches is how many batches the plan has, and Dispatched how many of
	// them receive Target.
	Batches    int `json:"batches,omitempty"`
	Dispatched int `json:"dispatched,omitempty"`
}

// Served returns the assignmentSeq a Node is served, zero for none: Target
// once its batch was dispatched, and Base before. A Node late to the plan
// joins the final batch. ix is the index of the Delivery's plan, unused
// without one.
func (d Delivery) Served(ix *PlanIndex, node string) uint64 {
	if d.Plan.IsZero() {
		return d.Target
	}
	b, member := ix.Batch(node)
	if !member {
		b = d.Batches - 1
	}
	if b < d.Dispatched {
		return d.Target
	}
	return d.Base
}

// DeliveryOf returns a Cluster's delivery in the current storeEpoch; false
// when it has none, as before its first Rollout and after a new epoch
// opened, until the Rollout engine signed its assignments again.
func DeliveryOf(v controlstore.View, cluster string) (Delivery, uint64, bool, error) {
	d, index, ok, err := Get[Delivery](v, BucketDeliveries, cluster)
	if err != nil || !ok {
		return Delivery{}, index, false, err
	}
	return d, index, d.Epoch != 0 && d.Epoch == v.Epoch(), nil
}

// QuarantineReason says why a Node is quarantined.
type QuarantineReason string

// Quarantine reasons.
const (
	// QuarantineLagging: the Node acknowledged neither an assignment nor
	// its retries.
	QuarantineLagging QuarantineReason = "lagging"
	// QuarantineNack: the Node keeps answering an assignment with a NACK
	// that does not reproduce from the Revision.
	QuarantineNack QuarantineReason = "nack"
	// QuarantineUnreverted: the Node did not return to the previous
	// Revision in time.
	QuarantineUnreverted QuarantineReason = "unreverted"
	// QuarantineLaggard: the Node reports another Revision than the
	// assigned one after a re-delivery.
	QuarantineLaggard QuarantineReason = "laggard"
	// QuarantineTampering: the re-hash of the Node's configuration
	// mismatched again after a Snapshot.
	QuarantineTampering QuarantineReason = "tampering"
	// QuarantineOperator: an operator quarantined the Node.
	QuarantineOperator QuarantineReason = "operator"
)

// Quarantine holds a Node back: it receives no assignment up to Seq of
// Epoch and counts toward no Rollout of one. An assignment after Seq, a
// new epoch or an operator's re-delivery releases it.
type Quarantine struct {
	NodeID  string           `json:"nodeId"`
	Cluster string           `json:"cluster"`
	Epoch   uint64           `json:"epoch"`
	Seq     uint64           `json:"seq"`
	Reason  QuarantineReason `json:"reason"`
	Detail  string           `json:"detail,omitempty"`
	At      time.Time        `json:"at"`
	// By is the operator who quarantined the Node, empty for Ruralz
	// Control.
	By string `json:"by,omitempty"`
}

// Holds reports whether the quarantine keeps the assignment at (epoch,
// seq) from the Node.
func (q Quarantine) Holds(epoch, seq uint64) bool { return q.Epoch == epoch && seq <= q.Seq }

// Redelivery orders a Node's assignment sent again as a Snapshot, by an
// operator or because the Node reports another Revision than the assigned
// one. The Rollout engine deletes it once the Node acknowledged the
// Snapshot, which NodeStatus.RedeliveredAt says; a stream acts once per
// record, by its modify index.
type Redelivery struct {
	NodeID  string    `json:"nodeId"`
	Cluster string    `json:"cluster"`
	At      time.Time `json:"at"`
	By      string    `json:"by,omitempty"`
}

// NodeCount is a Cluster's published Node count, sent in every
// HeartbeatReply; without a record Ruralz Control withholds the count.
type NodeCount struct {
	Cluster string    `json:"cluster"`
	Count   uint32    `json:"count"`
	At      time.Time `json:"at"`
}

// Node is an enrolled Node.
type Node struct {
	ID string `json:"id"`
	// Cluster and Environment are those of its EnrollResponse, against
	// which it verifies every assignment; when its Cluster moves to another
	// Environment the Node re-enrolls.
	Cluster     string `json:"cluster"`
	Environment string `json:"environment"`
	// Admission is what admitted it: an Enrollment token's ID, or a
	// Kubernetes service account.
	Admission  string    `json:"admission"`
	EnrolledAt time.Time `json:"enrolledAt"`
	// Key is the fingerprint of the key it enrolled with, sha256: and 64
	// hexadecimal digits.
	Key string `json:"key,omitempty"`
	// Serials are the serials of its unexpired certificates, lower-case
	// hexadecimal, and NotAfter the newest one's expiry.
	Serials  []string  `json:"serials"`
	NotAfter time.Time `json:"notAfter"`
	// Certificate is the one of its Enrollment with a service account, DER, until
	// its first renewal: the same Node with the same key is given that one again, as
	// after a lost answer. Empty for any other Node, and in a deployment whose
	// version has no relays.
	Certificate []byte `json:"certificate,omitempty"`
	// Asked is when the Node signed the newest RenewRequest that it was
	// certified for with the certificate of the first serial, by the Node's
	// clock: a regional relay can have no earlier one answered. Zero for none,
	// and in a deployment whose version has no relays.
	Asked time.Time `json:"asked,omitzero"`
	// RevokedAt is when ruralz node revoke revoked it, zero for none.
	RevokedAt time.Time `json:"revokedAt,omitzero"`
}
