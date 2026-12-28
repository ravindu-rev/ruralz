// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package jsonval is Ruralz's strict JSON library: an RFC 8259 scanner, a
// mutable value tree, an index of positions, a deterministic encoder, the RFC
// 8785 number form and the JSON media-type test.
//
// Every strict JSON reader in Ruralz goes through this package: the
// configuration JSON front end, canonical decode, transforms,
// validation.json-schema instance decode, JWT claims and the composition
// merge. The standard library's encoding/json/jsontext has no options for a
// nesting limit or a cost budget, so it serves only as a test oracle, here
// and in internal/config/canonical
// (docs/engineering/02-repository-layout-and-conventions.md "Banned
// imports").
//
// # Scanner
//
// [Scanner] tokenizes one JSON text held in memory. It accepts exactly one
// top-level value surrounded by optional whitespace, requires valid UTF-8,
// rejects unpaired surrogate escapes, limits nesting depth and, unless told
// otherwise, rejects duplicate object member names. Tokens carry byte offsets;
// [Locator] turns offsets into 1-based lines and code-point columns. After
// warm-up, scanning allocates nothing per token.
//
// # Tree
//
// [Decode] and [Decoder] build a tree of *[Object] (members in input order)
// or map[string]any, []any, string, json.Number (the literal text of the
// input number), bool and nil. Every value is charged against a cost budget
// (see [CostValue]) before it is built, so a caller limits how large a body
// may become (docs/architecture/02-configuration-model.md "Body buffering and
// limits").
//
// # Memory
//
// The cost is a measure for limits: values may take up to 4.2 times as much
// memory as they cost, and 67 times the bytes of their text, as maps of one
// member do that lie one in the other. A caller that has to answer for the
// memory passes a [Budget] to [Decoder.DecodeWithin], which reserves from it
// whatever it builds before it builds it, at the size that the allocator gives
// it ([AllocSize], [StringSize], [ArraySize], [ObjectSize], [MapSize]), and says
// how much the values hold in the end. A decode holds more than that while it
// runs: the elements of the open arrays, and the members of the open objects,
// wait beside what is built already, so an array of numbers takes half as much
// again at its end. The check of a [Scanner] for repeated names takes its memory
// from [ScanOptions].Budget in the same way.
//
// A writer of a body does the same with a [Buffer]: a text whose array is reserved
// before it is made, together with the smaller one that it is moved from, and that
// ends at the length it may have. An [Encoder] finds out how long its text gets
// before it writes any of it.
//
// # Index
//
// [Index] records where every value of a text sits and builds none of them.
// It serves the readers that have to change a few bytes of a body and leave
// every other as it is, and those that look at a few values of a large one
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough"). It takes the
// memory that Index.Cost says and no more, and an [Unescaper] reads a string
// of any length without a copy of it, so such a reader knows what a body takes
// before it reads one. An [ObjectChecker] does what [Validate] does for the
// JSON text of an object, within a bound of memory that is as well known.
//
// # Encoding
//
// [Append] writes a tree without insignificant whitespace, with object
// members in ascending byte order of their names, minimal string escaping (no
// HTML escaping) and numbers verbatim. [AppendCanonical] writes the RFC 8785
// form: members in UTF-16 code unit order and every number as an ECMAScript
// double ([AppendFloat], [AppendCanonicalNumber]).
//
// The transform form keeps member order instead: an [Encoder] with
// [OrderInsertion] writes the members of an *[Object] in their order (input
// order, then insertion order) and those of a map[string]any, which has
// none, in ascending byte order, and a [Compactor] rewrites a JSON text
// compactly with its members in input order, its strings minimally escaped
// ([AppendString], [AppendStringBytes]) and its numbers verbatim, without
// building a tree (docs/architecture/03-data-plane.md "Transform Policies":
// body operations keep each object's member order and each number's text,
// a new member going to the end of its object).
//
// # Concurrency
//
// Package functions are safe for concurrent use. A [Scanner], [Decoder],
// [Index], [Encoder], [Compactor], [Buffer] or [Locator] is owned by one goroutine
// at a time. A tree may be read by any number of goroutines while none changes
// it, since reading an *[Object] never writes (a decoded body is shared by
// every reader); changing a tree needs exclusive access.
package jsonval
