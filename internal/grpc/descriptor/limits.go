// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor

// Limits bounds what [Parse] takes. A field of 0 or less takes the value of
// [DefaultLimits].
type Limits struct {
	// Bytes is the largest encoded set.
	Bytes int
	// Files is the most files.
	Files int
	// Imports is the most imports of all files together.
	Imports int
	// Messages is the most message types, map entries included.
	Messages int
	// Fields is the most fields, extensions and oneofs of all messages
	// together.
	Fields int
	// EnumValues is the most enums and enum values of all enums together.
	EnumValues int
	// Methods is the most services and methods of all services together.
	Methods int
	// Rules is the most HTTP bindings of all methods together,
	// additional_bindings included.
	Rules int
	// Nesting is the most levels a message type is declared inside others.
	Nesting int
	// Memory is the most memory in bytes that reading a set allocates, what
	// the [Set] keeps included. A small set has less: 1 MiB and 64 bytes for
	// each of its own.
	Memory int
}

// maxName is the longest full name in bytes, as in "shop.cart.v1.Cart". A
// reference to a type may have a leading dot beside it.
const maxName = 1024

// DefaultLimits returns the limits of pinned descriptors
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and
// reflection").
func DefaultLimits() Limits {
	return Limits{
		Bytes:      64 << 20,
		Files:      16_384,
		Imports:    262_144,
		Messages:   65_536,
		Fields:     262_144,
		EnumValues: 262_144,
		Methods:    16_384,
		Rules:      65_536,
		Nesting:    32,
		Memory:     256 << 20,
	}
}

// or returns l with the default of every field that is not set.
func (l Limits) or(d Limits) Limits {
	set := func(v *int, def int) {
		if *v <= 0 {
			*v = def
		}
	}
	set(&l.Bytes, d.Bytes)
	set(&l.Files, d.Files)
	set(&l.Imports, d.Imports)
	set(&l.Messages, d.Messages)
	set(&l.Fields, d.Fields)
	set(&l.EnumValues, d.EnumValues)
	set(&l.Methods, d.Methods)
	set(&l.Rules, d.Rules)
	set(&l.Nesting, d.Nesting)
	set(&l.Memory, d.Memory)
	return l
}
