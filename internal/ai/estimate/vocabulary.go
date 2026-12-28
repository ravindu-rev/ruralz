// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"fmt"
	"math"

	"github.com/tiktoken-go/tokenizer/codec"
)

// vocabularySize is how many tokens o200k_base has beside its special ones,
// which text never stands for.
const vocabularySize = 199_998

// vocabulary is the o200k_base encoding. It never changes once loaded.
//
// The tokens come from the tokenizer library, and Ruralz splits and merges
// text itself. The library takes a whole string, so it can count neither a
// stream nor part of a body, and it allocates for each token.
type vocabulary struct {
	// ranks holds the rank of every token: of two merges that byte pair
	// encoding could do next, it does the one whose token ranks lower.
	ranks map[string]uint32
}

// loadVocabulary reads the tokens out of the library.
func loadVocabulary() (*vocabulary, error) {
	lib := codec.NewO200kBase()
	var text []byte
	ends := make([]int, vocabularySize)
	for id := range uint(vocabularySize) {
		token, err := lib.Decode([]uint{id})
		if err != nil {
			return nil, fmt.Errorf("o200k_base has no token %d: %w", id, err)
		}
		text = append(text, token...)
		ends[id] = len(text)
	}
	v := &vocabulary{ranks: make(map[string]uint32, vocabularySize)}
	all, start, rank := string(text), 0, uint32(0)
	for _, end := range ends {
		v.ranks[all[start:end]] = rank
		start = end
		rank++
	}
	for b := range 256 {
		if _, ok := v.ranks[string([]byte{byte(b)})]; !ok {
			return nil, fmt.Errorf("o200k_base has no token for the byte %#02x", b)
		}
	}
	return v, nil
}

// part is a run of bytes of a piece that byte pair encoding has merged so
// far. It ends where the next part starts.
type part struct {
	start uint32
	// rank is that of the token which this part and the next make together,
	// or unmergeable.
	rank uint32
}

const unmergeable = math.MaxUint32

// partBytes is the size of a part, and fewParts how many of them the first scratch
// has room for, which most pieces need no more than.
const (
	partBytes = 8
	fewParts  = 32
)

// count returns how many tokens piece encodes to. It merges in scratch, or in a larger
// one where that has no room for the piece, and returns it for the next call.
func (v *vocabulary) count(piece []byte, scratch []part) (int, []part) {
	if _, ok := v.ranks[string(piece)]; ok {
		return 1, scratch
	}
	rank := func(start, end uint32) uint32 {
		if r, ok := v.ranks[string(piece[start:end])]; ok {
			return r
		}
		return unmergeable
	}
	n := uint32(len(piece)) //nolint:gosec // G115: at most maxPiece.
	parts := scratch[:0]
	if room := len(piece) + 1; room > cap(parts) {
		if room = max(room, 2*cap(parts), fewParts); room > maxPiece/2 {
			room = maxPiece + 1
		}
		parts = make([]part, 0, room)
	}
	for i := range n - 1 {
		parts = append(parts, part{i, rank(i, i+2)})
	}
	// The last part has no next one. The entry after it says where it ends.
	parts = append(parts, part{n - 1, unmergeable}, part{n, unmergeable})
	for {
		at, lowest := 0, uint32(unmergeable)
		for i := range parts {
			if parts[i].rank < lowest {
				at, lowest = i, parts[i].rank
			}
		}
		if lowest == unmergeable {
			return len(parts) - 1, parts
		}
		// Merge the parts at and at+1, which changes what the merged part
		// makes with each of its neighbors.
		parts = append(parts[:at+1], parts[at+2:]...)
		if at+2 < len(parts) {
			parts[at].rank = rank(parts[at].start, parts[at+2].start)
		} else {
			parts[at].rank = unmergeable
		}
		if at > 0 {
			parts[at-1].rank = rank(parts[at-1].start, parts[at+1].start)
		}
	}
}
