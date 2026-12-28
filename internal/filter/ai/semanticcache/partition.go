// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"crypto/sha256"
	"encoding/binary"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// partitionForm names the form in which a digest takes a partition. Another form has
// another name, so its digests are never those of this one.
const partitionForm = "ruralz semantic partition 1"

// partition is what splits the cache besides the principal, the AIModel and the
// embedding, which statestore.SemanticKey has on their own
// (docs/architecture/06-ai-llm-gateway.md "Partitions of the Semantic Cache"). Two
// requests with different ones never get the answers of each other, however alike their
// questions are.
type partition struct {
	// route is the metadata.name of the Route, and surface that of its Upstream.
	route   string
	surface v1alpha1.AISurface
	// output is C, the cap on the output of the request, if there is one.
	output int64
	capped bool
	// key is the digest of what config.key says, if there is one.
	key   statestore.Digest
	keyed bool
	// guards is the digest of the Policies that inspect the calls of the Route
	// (modelcall.Calls.Guards), and rest that of all the request says besides its
	// question (dialect.Question.Rest).
	guards, rest [sha256.Size]byte
}

// digest returns the name of the partition, in which each part is as long as it says or
// always the same length, so no two partitions run together.
func (p *partition) digest() statestore.Digest {
	b := make([]byte, 0, 256)
	for _, s := range [...]string{partitionForm, p.route, string(p.surface)} {
		b = binary.BigEndian.AppendUint64(b, uint64(len(s)))
		b = append(b, s...)
	}
	b = binary.BigEndian.AppendUint64(append(b, bit(p.capped)), uint64(max(p.output, 0)))
	b = append(append(b, bit(p.keyed)), p.key[:]...)
	b = append(append(b, p.guards[:]...), p.rest[:]...)
	return sha256.Sum256(b)
}

// bit returns 1 for true.
func bit(b bool) byte {
	if b {
		return 1
	}
	return 0
}
