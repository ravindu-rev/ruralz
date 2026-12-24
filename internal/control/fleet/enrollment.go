// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import "time"

// BucketEnrollmentTokens holds an EnrollmentToken by ID. A restore drops
// every one, as a token minted before it pins the retired deployment's
// state.
const BucketEnrollmentTokens = "enrollment-tokens"

// EnrollmentToken is a minted one-time Enrollment token. It is kept, used
// or not, until it expires, so the Cluster's minting quota counts it
// whichever replica leads.
type EnrollmentToken struct {
	ID      string `json:"id"`
	Cluster string `json:"cluster"`
	// Hash is the hexadecimal SHA-256 of the token's text, which is never
	// stored.
	Hash     string    `json:"hash"`
	IssuedAt time.Time `json:"issuedAt"`
	Expires  time.Time `json:"expires"`
	// UsedAt is when a Node redeemed it, NodeID that Node, and Certificate
	// the certificate it was issued, DER: the same Node with the same key
	// is given that one again, as after a lost answer.
	UsedAt      time.Time `json:"usedAt,omitzero"`
	NodeID      string    `json:"nodeId,omitempty"`
	Certificate []byte    `json:"certificate,omitempty"`
}

// Certified returns whether the Node holds a certificate that has not
// expired at now and is not revoked.
func (n Node) Certified(now time.Time) bool { return n.RevokedAt.IsZero() && now.Before(n.NotAfter) }
