// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
)

// The witness of a Semantic Cache entry
// (docs/architecture/08-security-and-identity.md "Secrets" rule 9). A server
// says which entry is nearest, how near it is, and when it was stored, and
// whoever can write to the State Store can make it say so of any entry. To a
// Node with a MAC key the server therefore only proposes an entry: the Node
// computes the similarity itself, and holds the time against another, both
// from what the entry's tag covers. That is the entry's name, which is that
// of its vector, and the witness, which opens the entry:
//
//   - the time its completion ended, on the clock of the Node that stored it;
//   - on Vector Sets, a sketch of its vector, one byte a value. valkey-search
//     returns the hash's own vector with a hit, whose name shows that it is
//     the entry's. A search of a Vector Set returns none, and the server
//     scales the vectors it is sent once more, so not even a second command
//     would return the bytes that give the name.

const (
	// witnessTime is the length of a witness's time, Unix milliseconds as a
	// big-endian integer.
	witnessTime = 8
	// sketchHead is the length of what a sketch holds before its values: its
	// scale.
	sketchHead = 4
	// sketchPeak is the step of a vector's largest value in its sketch, and
	// sketchZero what is added to each, so that a byte holds it.
	sketchPeak = 127
	sketchZero = 128
)

// valueAt returns value i of a vector of little-endian 32-bit floats.
func valueAt(vector []byte, i int) float64 {
	return float64(math.Float32frombits(binary.LittleEndian.Uint32(vector[4*i:])))
}

// cosineOf returns the cosine of two vectors of length 1.
func cosineOf(a, b []byte) float64 {
	sum := 0.0
	for i := range len(a) / 4 {
		sum += valueAt(a, i) * valueAt(b, i)
	}
	return sum
}

// appendSketch appends the sketch of unit, a vector of length 1: its scale as
// a little-endian 32-bit float, then the step of each value in one byte, from
// -sketchPeak to sketchPeak above sketchZero. A step is the root of what its
// value is of the largest one, so that one large value, as some embedding
// models give every vector, leaves the others their precision. The squares
// of the steps times the scale are the vector but for an error at a right
// angle to it: an equal vector sees nothing of that error, and the nearer
// another one is, the less it sees.
func appendSketch(dst, unit []byte) []byte {
	n, peak := len(unit)/4, 0.0
	for i := range n {
		peak = max(peak, math.Abs(valueAt(unit, i)))
	}
	head, along := len(dst), 0.0
	dst = append(dst, make([]byte, sketchHead)...)
	for i := range n {
		v := valueAt(unit, i)
		b := byte(math.Copysign(math.Round(math.Sqrt(math.Abs(v)/peak)*sketchPeak), v) + sketchZero)
		along += v * unscaled(b)
		dst = append(dst, b)
	}
	binary.LittleEndian.PutUint32(dst[head:], math.Float32bits(float32(1/along)))
	return dst
}

// unscaled returns the value that a sketch's byte stands for before its
// scale: the square of its step, with the step's sign.
func unscaled(b byte) float64 {
	step := float64(b) - sketchZero
	return step * math.Abs(step)
}

// sketchCosine returns the cosine of unit and the vector whose sketch it
// reads, two vectors of length 1.
func sketchCosine(sketch, unit []byte) float64 {
	sum := 0.0
	for i := range len(unit) / 4 {
		sum += valueAt(unit, i) * unscaled(sketch[sketchHead+i])
	}
	return sum * valueAt(sketch, 0)
}

// timely reports whether the time sealed in an entry bears out stored, the
// time beside it by which its age counts. They are the same instant, sealed
// by the clock of the Node that stored the entry and stored by the server's.
// Neither may lie ahead of server, the server's time now. All are Unix
// milliseconds.
func timely(sealed, stored, server int64) bool {
	skew := statestore.SemanticClockSkew.Milliseconds()
	return max(sealed-stored, stored-sealed) <= skew && max(sealed, stored)-server <= skew
}

// clockWarning is what a Node with a MAC key logs, rate-limited, when it
// refuses a hit or a store because its clock and the server's disagree.
const clockWarning = "state store clock is more than 60 s off this Node's; it serves and stores no Semantic Cache entry"

// agrees reports whether the server's clock, at server Unix milliseconds,
// reads what the Node's does, give or take statestore.SemanticClockSkew: the
// server's word on the time is the one thing the tags of entries cannot bear
// out. Without a MAC key nothing depends on it, as every age counts on the
// server's clock alone.
func (d *Driver) agrees(server int64) bool {
	off := time.Duration(server-d.clk.Now().UnixMilli()) * time.Millisecond
	return !d.mac.Enabled() || off.Abs() <= statestore.SemanticClockSkew
}

// witnessLen returns the length of the witness of an entry for a vector of
// dims values on engine e: none without a MAC key.
func (d *Driver) witnessLen(e engine, dims int) int {
	switch {
	case !d.mac.Enabled():
		return 0
	case e == engineSearch:
		return witnessTime
	default:
		return witnessTime + sketchHead + dims
	}
}

// sealedSize returns the bytes that an entry's tag and witness take where
// they are stored, which SemanticStore.Size does not know of.
func (d *Driver) sealedSize(e engine, dims int) int {
	n := d.witnessLen(e, dims)
	if n == 0 {
		return 0
	}
	n += keys.TagSize
	if e != engineSearch {
		n = base64.StdEncoding.EncodedLen(n)
	}
	return n
}

// witness returns the witness of an entry for unit whose completion ended at
// the Node's time at, in Unix milliseconds: nil without a key.
func (d *Driver) witness(e engine, unit []byte, at int64) []byte {
	if !d.mac.Enabled() {
		return nil
	}
	w := binary.BigEndian.AppendUint64(nil, uint64(at)) //nolint:gosec // G115: read back as it was written
	if e == engineSearch {
		return w
	}
	return appendSketch(w, unit)
}

// attest holds the entry n that a server proposed for the vector unit at its
// time server against the witness that n's tag covered. The cosine the Node
// computes takes the place of the server's, which no answer follows. It is
// false for a time that the witness does not bear out, and for a vector that
// is not the entry's.
func attest(e engine, witness, unit []byte, server int64, n *nearest) bool {
	sealed := int64(binary.BigEndian.Uint64(witness)) //nolint:gosec // G115: written from an int64
	if !timely(sealed, n.at, server) {
		return false
	}
	if e != engineSearch {
		n.cos = sketchCosine(witness[witnessTime:], unit)
		return true
	}
	if len(n.vector) != len(unit) || keys.EntryIDOf(n.vector) != n.id {
		return false
	}
	n.cos = cosineOf(unit, n.vector)
	return true
}
