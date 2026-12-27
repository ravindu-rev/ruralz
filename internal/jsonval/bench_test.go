// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"strings"
	"testing"
)

// BenchmarkDecode decodes a body of each shape into each form of objects, with
// a Decoder that is used again as those of the request path are.
func BenchmarkDecode(b *testing.B) {
	const size = 1 << 20
	for _, form := range []struct {
		name string
		o    Options
	}{{"object", Options{}}, {"map", Options{MapObjects: true}}} {
		for _, s := range shapes(b) {
			text := []byte(s.text(size))
			b.Run(form.name+"/"+strings.ReplaceAll(s.name, " ", "-"), func(b *testing.B) {
				d := NewDecoder(form.o)
				b.SetBytes(int64(len(text)))
				b.ReportAllocs()
				for b.Loop() {
					if _, _, err := d.Decode(text); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkValidate scans a body of each shape without building it.
func BenchmarkValidate(b *testing.B) {
	const size = 1 << 20
	for _, s := range shapes(b) {
		text := []byte(s.text(size))
		b.Run(strings.ReplaceAll(s.name, " ", "-"), func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			b.ReportAllocs()
			for b.Loop() {
				if err := Validate(text, ScanOptions{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
