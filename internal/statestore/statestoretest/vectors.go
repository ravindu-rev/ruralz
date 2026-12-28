// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestoretest

import (
	"encoding/binary"
	"math"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
)

// Vectors for tests of the Semantic Cache. Each is the same in every run.

// Embedding returns a vector of dims values that is far from that of every
// other name.
func Embedding(name string, dims int) []float32 {
	v := make([]float32, 0, dims)
	for i := 0; len(v) < dims; i++ {
		for _, b := range statestore.DigestOf(name + "/" + strconv.Itoa(i)) {
			if len(v) < dims {
				v = append(v, (float32(b)-127.5)/128)
			}
		}
	}
	return v
}

// Leaning returns a vector whose cosine with v is cos and that differs from
// it in every value, one for each name.
func Leaning(v []float32, cos float64, name string) []float32 {
	u, _ := UnitVector(v)
	w := Embedding(name, len(v))
	along, square := 0.0, 0.0
	for i := range w {
		along += float64(w[i]) * float64(u[i])
	}
	for i := range w {
		off := float64(w[i]) - along*float64(u[i])
		square += off * off
	}
	out := make([]float32, len(v))
	for i := range w {
		off := (float64(w[i]) - along*float64(u[i])) / math.Sqrt(square)
		out[i] = float32(cos*float64(u[i]) + math.Sqrt(1-cos*cos)*off)
	}
	return out
}

// UnitVector returns v scaled to length 1 and the name its direction gives an
// entry.
func UnitVector(v []float32) ([]float32, keys.EntryID) {
	sum := 0.0
	for _, f := range v {
		sum += float64(f) * float64(f)
	}
	u := make([]float32, len(v))
	var b []byte
	for i, f := range v {
		u[i] = float32(float64(f)/math.Sqrt(sum)) + 0 // +0: a negative zero is a zero
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(u[i]))
	}
	return u, keys.EntryIDOf(b)
}

// Cosine returns the cosine of a and b.
func Cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	return dot / math.Sqrt(na*nb)
}
