// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"hash/maphash"
	"math/bits"
	"slices"
)

// NameBytes is what the search for repeated member names holds for each name.
const NameBytes = 8

// linearNames is the member count up to which the names of an object are
// compared with each other as they come. Those of a larger object are compared
// when it ends, in the order of their hashes.
const linearNames = 16

// Scratch bounds: a reused Scanner, Index, Decoder or Encoder keeps at most
// about maxScratch bytes in each scratch structure and drops larger ones, so
// reuse never pins memory sized by a large body.
const (
	// maxScratch is the largest byte buffer kept for reuse.
	maxScratch = 64 << 10
	// maxScratchNames bounds the member names kept.
	maxScratchNames = maxScratch / NameBytes
	// maxScratchLevels bounds the slice of open objects kept, of 8 bytes for
	// each.
	maxScratchLevels = maxScratch / 8
)

// nameKey is a member name in the search for one that another repeats: in its
// lower bits, as many as a nameSplit says, where the name is, and above them a
// hash that nobody can foresee.
type nameKey uint64

// nameSplit is how many bits of a nameKey say where the name is.
type nameSplit uint8

// splitFor returns the nameSplit for places below n.
func splitFor(n int) nameSplit {
	return nameSplit(bits.Len(uint(n))) //nolint:gosec // n is a length, and it has at most 64 bits
}

// key returns the nameKey of a name at the place at.
func (s nameSplit) key(hash uint64, at int) nameKey {
	return nameKey(hash<<s | uint64(at)) //nolint:gosec // a place is not below 0
}

// at returns the place of a name.
func (s nameSplit) at(k nameKey) int {
	return int(k & (1<<s - 1)) //nolint:gosec // the lower bits are the int that key put there
}

// alike reports whether two names have the same hash, as names that read the
// same do.
func (s nameSplit) alike(a, b nameKey) bool { return a>>s == b>>s }

// repeated returns where the first name is that repeats another one, as second,
// and as first where that other one is. same reports whether the names at two
// places read the same. It sorts the keys, so the time it takes does not depend
// on who chose the names.
func repeated(keys []nameKey, split nameSplit, same func(a, b int) bool) (first, second int, ok bool) {
	slices.Sort(keys)
	for i, k := range keys {
		// Names with one hash stand together, in the order of the text.
		for j := i - 1; j >= 0 && split.alike(keys[j], k); j-- {
			if !same(split.at(keys[j]), split.at(k)) {
				continue
			}
			if !ok || split.at(k) < second {
				first, second, ok = split.at(keys[j]), split.at(k), true
			}
			break
		}
	}
	return first, second, ok
}

// nameSet finds a member name that repeats another one of its object, over the
// objects of a text that are open. It holds a nameKey for each of their names
// and no copy of any.
type nameSet struct {
	// keys are the names of the open objects, one object after the other, with
	// room for as many as the budget knows of. They lie in store, which is
	// larger where an earlier text needed more.
	keys, store []nameKey
	// from says for each open object where its names start in keys.
	from   []int
	split  nameSplit
	seeded bool
	seed   maphash.Seed
	// budget is what the room for keys is taken from, unless it is nil.
	budget Budget
	// keep is how many keys reset leaves room for where that is more than
	// maxScratchNames.
	keep int
}

// reset closes every open object, gives the budget back what the set took of it,
// drops storage over the scratch bounds and makes the set ready for a text of
// size bytes, with the memory of the next names taken from b.
func (ns *nameSet) reset(size int, b Budget) {
	if ns.budget != nil {
		ns.budget.Release(keyBytes(cap(ns.keys)))
	}
	if cap(ns.store) > max(maxScratchNames, ns.keep) {
		ns.store = nil
	}
	if cap(ns.from) > maxScratchLevels {
		ns.from = nil
	}
	ns.keys, ns.from, ns.budget = nil, ns.from[:0], b
	if b == nil {
		ns.keys = ns.store[:0]
	}
	ns.split = splitFor(size)
}

// keyBytes returns what the room for n keys takes.
func keyBytes(n int) int64 { return AllocSize(int64(n)*NameBytes, false) }

// open starts an object.
func (ns *nameSet) open() { ns.from = append(ns.from, len(ns.keys)) }

// full reports whether there is no room for another name.
func (ns *nameSet) full() bool { return len(ns.keys) == cap(ns.keys) }

// grow makes room for n names, or returns the error of the budget.
func (ns *nameSet) grow(n int) error {
	had := keyBytes(cap(ns.keys))
	if n <= cap(ns.store) {
		if ns.budget != nil {
			if err := ns.budget.Reserve(keyBytes(n) - had); err != nil {
				return err
			}
		}
		ns.keys = ns.store[:len(ns.keys):n]
		return nil
	}
	if ns.budget != nil {
		// The names are in both places while they move.
		if err := ns.budget.Reserve(keyBytes(n)); err != nil {
			return err
		}
		defer ns.budget.Release(had)
	}
	ns.store = append(make([]nameKey, 0, n), ns.keys...)
	ns.keys = ns.store
	return nil
}

// add records the member name t of the innermost object, for which there is
// room, and returns the offset of the name in there that it repeats, or -1. It
// looks for one only up to linearNames names: close does for a larger object.
func (ns *nameSet) add(text []byte, t Token) int {
	k := ns.split.key(ns.hash(text, t), t.Offset)
	if own := ns.keys[ns.from[len(ns.from)-1]:]; len(own) < linearNames {
		for _, first := range own {
			if ns.split.alike(first, k) && sameName(text, ns.split.at(first), t.Offset) {
				return ns.split.at(first)
			}
		}
	}
	ns.keys = append(ns.keys, k)
	return -1
}

// close ends the innermost object. For one of more than linearNames members it
// returns what repeated does, with offsets in text.
func (ns *nameSet) close(text []byte) (first, second int, ok bool) {
	last := len(ns.from) - 1
	start := ns.from[last]
	own := ns.keys[start:]
	ns.keys, ns.from = ns.keys[:start], ns.from[:last]
	if len(own) <= linearNames {
		return 0, 0, false
	}
	return repeated(own, ns.split, func(a, b int) bool { return sameName(text, a, b) })
}

// hash returns the hash of what the name t reads as.
func (ns *nameSet) hash(text []byte, t Token) uint64 {
	if !ns.seeded {
		ns.seed, ns.seeded = maphash.MakeSeed(), true
	}
	raw := text[t.Offset+1 : t.End-1]
	if !t.Escaped {
		return maphash.Bytes(ns.seed, raw)
	}
	return hashUnescaped(ns.seed, raw)
}

// sameName reports whether the names that start at the offsets a and b of text
// read the same.
func sameName(text []byte, a, b int) bool { return sameText(nameAt(text, a), nameAt(text, b)) }

// nameAt returns what stands between the quotes of the name that starts at the
// offset at of text, which a Scanner accepted.
func nameAt(text []byte, at int) []byte {
	raw := text[at+1:]
	n := 0
	for raw[n] != '"' {
		if raw[n] == '\\' {
			n++
		}
		n++
	}
	return raw[:n]
}
