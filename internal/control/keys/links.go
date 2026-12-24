// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"encoding/json"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// RootLinksOf reads the root links that extended the trust root's chain
// from a view, oldest first, as Nodes receive them; none before the first
// root rotation or before a root is pinned.
func RootLinksOf(v controlstore.View) ([]signed.Envelope, error) {
	r, ok := v.Record(bucketTrust, keyRootChain)
	if !ok {
		return nil, nil
	}
	var rec chainRecord
	if err := json.Unmarshal(r.Value, &rec); err != nil {
		return nil, fmt.Errorf("keys: the root chain record: %w", err)
	}
	return rec.Links, nil
}

// RootChainIndex returns the modify index of the trust root's chain and its
// links, zero before a root is pinned, so a reader knows when both changed
// without decoding them.
func RootChainIndex(v controlstore.View) uint64 {
	r, ok := v.Record(bucketTrust, keyRootChain)
	if !ok {
		return 0
	}
	return r.ModifyIndex
}
