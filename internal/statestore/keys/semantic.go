// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// Semantic Cache key suffixes and entry fields
// (docs/architecture/11-scalability-and-distributed-state.md "Semantic
// Cache layout").
const (
	// SuffixOrder ends the sorted set of a partition's entries, each named
	// <hex id>:<bytes>:<time> after the entry, what it counts for and when its
	// completion ended, by the time they expire.
	SuffixOrder = ":o"
	// SuffixLedger ends the hash of what a principal holds: its entries
	// (LedgerEntries), its bytes (LedgerBytes) and, per partition, both as
	// <entries>:<bytes>.
	SuffixLedger = ":l"
	// SuffixPartitions ends the sorted set of a principal's partitions by
	// the time their keys expire.
	SuffixPartitions = ":p"
	// LedgerEntries and LedgerBytes are the ledger's own two fields.
	LedgerEntries = "n"
	LedgerBytes   = "b"
	// SemanticIndexes is the sorted set of the valkey-search indexes by the
	// time their last entry expires. It has no expiry of its own.
	SemanticIndexes = PrefixSemantic + "indexes"
	// SemanticProbe names no key and no index: a Node searches it to learn
	// whether a server takes the command of a lookup, and names it with a hash
	// tag behind it in a command whose slot alone counts.
	SemanticProbe = PrefixSemantic + "probe"
)

// Fields of a valkey-search entry: the hash an index covers.
const (
	// FieldVector holds the vector as little-endian 32-bit floats.
	FieldVector = "v"
	// FieldPartition holds the tag of the entry's principal and partition
	// (AppendSemanticTag), which a search filters by.
	FieldPartition = "p"
	// FieldStored holds when the completion ended, in server milliseconds.
	FieldStored = "t"
	// FieldSize holds what the entry counts for in the principal's cap.
	FieldSize = "s"
	// FieldPayload holds the opaque, MAC-tagged entry.
	FieldPayload = "e"
)

// Lengths of the Semantic Cache's keys and names, for stack buffers.
const (
	// IndexIDLen is the length of an index's name in keys: 32 lowercase hex
	// characters.
	IndexIDLen = 2 * len(statestore.SemanticIndexID{})
	// SemanticIndexLen is the length of a valkey-search index's name.
	SemanticIndexLen = len(PrefixSemantic) + IndexIDLen
	// SemanticPartitionLen is the length of a partition's key.
	SemanticPartitionLen = SemanticIndexLen + 1 + 1 + HexLen + 1 + 1 + HexLen
	// SemanticOrderLen is the length of a partition's order key.
	SemanticOrderLen = SemanticPartitionLen + len(SuffixOrder)
	// EntryIDLen is the length of an entry's name: 32 lowercase hex
	// characters.
	EntryIDLen = 2 * len(EntryID{})
	// SemanticEntryLen is the length of a valkey-search entry's key.
	SemanticEntryLen = SemanticPartitionLen + 1 + EntryIDLen
	// SemanticPrincipalLen is the length of the keys of one principal: its
	// ledger and its partitions.
	SemanticPrincipalLen = len(PrefixSemantic) + 1 + HexLen + 1 + len(SuffixLedger)
	// SemanticFieldLen is the length of a partition's field in the ledger.
	SemanticFieldLen = IndexIDLen + 1 + HexLen
	// SemanticTagLen is the length of a valkey-search entry's partition tag.
	SemanticTagLen = 2 * HexLen
)

// EntryID names one entry of a partition by its vector.
type EntryID [16]byte

// EntryIDOf returns the name of the entry whose vector, scaled to length 1
// and written as little-endian 32-bit floats, is unit: the start of its
// SHA-256. A store with an equal vector therefore replaces the entry. The
// entry's MAC covers the name and not the vector that the State Store
// compares, which a Node checks for itself.
func EntryIDOf(unit []byte) EntryID {
	sum := sha256.Sum256(unit)
	return EntryID(sum[:len(EntryID{})])
}

// AppendEntryID appends id as 32 lowercase hex characters.
func AppendEntryID(dst []byte, id EntryID) []byte { return hex.AppendEncode(dst, id[:]) }

// AppendIndexID appends the name of an index in keys and in the registry
// (SemanticIndexes): 32 lowercase hex characters.
func AppendIndexID(dst []byte, ix statestore.SemanticIndexID) []byte {
	return hex.AppendEncode(dst, ix[:])
}

// AppendSemanticIndex appends the name of a valkey-search index, rz:sc:<ix>,
// which followed by a colon is the prefix of the hashes it covers.
func AppendSemanticIndex(dst []byte, ix statestore.SemanticIndexID) []byte {
	return AppendIndexID(append(dst, PrefixSemantic...), ix)
}

// AppendSemanticPartition appends the key of a partition,
// rz:sc:<ix>:{<hex principal>}:<hex partition>: the Vector Set that holds
// its entries on Redis, and the start of their hashes' keys on
// valkey-search. Every key of one principal shares its hash tag.
func AppendSemanticPartition(dst []byte, ix statestore.SemanticIndexID, principal, partition statestore.Digest) []byte {
	dst = AppendSemanticIndex(dst, ix)
	dst = append(dst, ':')
	dst = appendTag(dst, principal)
	dst = append(dst, ':')
	return AppendHex(dst, partition)
}

// AppendSemanticOrder appends the key of a partition's order.
func AppendSemanticOrder(dst []byte, ix statestore.SemanticIndexID, principal, partition statestore.Digest) []byte {
	return append(AppendSemanticPartition(dst, ix, principal, partition), SuffixOrder...)
}

// AppendSemanticEntry appends the key of a valkey-search entry, the
// partition's key, a colon and the entry's name.
func AppendSemanticEntry(dst []byte, ix statestore.SemanticIndexID, principal, partition statestore.Digest, id EntryID) []byte {
	dst = append(AppendSemanticPartition(dst, ix, principal, partition), ':')
	return AppendEntryID(dst, id)
}

// AppendSemanticLedger appends the key of a principal's ledger,
// rz:sc:{<hex principal>}:l.
func AppendSemanticLedger(dst []byte, principal statestore.Digest) []byte {
	return append(appendTag(append(dst, PrefixSemantic...), principal), SuffixLedger...)
}

// AppendSemanticPartitions appends the key of a principal's partitions by
// expiry, rz:sc:{<hex principal>}:p.
func AppendSemanticPartitions(dst []byte, principal statestore.Digest) []byte {
	return append(appendTag(append(dst, PrefixSemantic...), principal), SuffixPartitions...)
}

// AppendSemanticField appends the name of a partition in its principal's
// ledger and partitions, <ix>:<hex partition>.
func AppendSemanticField(dst []byte, ix statestore.SemanticIndexID, partition statestore.Digest) []byte {
	return AppendHex(append(AppendIndexID(dst, ix), ':'), partition)
}

// AppendSemanticTag appends the tag that filters a search to one partition
// of one principal: the hex of both digests, which no query syntax can
// break.
func AppendSemanticTag(dst []byte, principal, partition statestore.Digest) []byte {
	return AppendHex(AppendHex(dst, principal), partition)
}
