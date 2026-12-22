// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signed

import "encoding/json"

// UnsignedAnchorSet is an anchor set before the trust root signs it, in
// the JSON ruralz trust sign reads
// (docs/reference/01-cli-and-api-surface.md "Trust root verbs"): GET
// /api/v1/trust answers the one a deployment needs next, and ruralz
// control restore --prepare prints the one that opens a restored
// deployment. Signing gives a missing Version the signing time, and a set
// without StoreEpoch opens a new storeEpoch at its version.
type UnsignedAnchorSet struct {
	Version             *Time           `json:"version,omitempty"`
	StoreEpoch          *Time           `json:"storeEpoch,omitempty"`
	OnlineKeys          []OnlineKey     `json:"onlineKeys"`
	ServerCAFingerprint string          `json:"serverCaFingerprint"`
	PluginTrustPolicy   json.RawMessage `json:"pluginTrustPolicy,omitempty"`
	CompromisedSince    *Time           `json:"compromisedSince,omitempty"`
}

// UnsignedRootLink is a root link before the trust root signs it, in the
// JSON ruralz trust sign reads. Signing gives a missing Version the
// signing time and a missing PreviousKeyID the signing root's ID.
type UnsignedRootLink struct {
	Version       *Time  `json:"version,omitempty"`
	PreviousKeyID string `json:"previousKeyId,omitempty"`
	RootKey       []byte `json:"rootKey"`
}

// UnsignedRetirementRecord is a retirement record before the trust root
// signs it, in the JSON ruralz trust sign reads; ruralz control restore
// --prepare prints the one naming the backed-up deployment. Signing gives
// a missing Version the signing time.
type UnsignedRetirementRecord struct {
	Version             *Time  `json:"version,omitempty"`
	RetiredStoreEpoch   *Time  `json:"retiredStoreEpoch"`
	ServerCAFingerprint string `json:"serverCaFingerprint"`
}
