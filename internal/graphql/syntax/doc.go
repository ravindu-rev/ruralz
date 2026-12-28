// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package syntax reads and writes GraphQL documents: the executable ones
// that clients send and Bundles hold, and the type system ones a supergraph
// is written in (docs/architecture/07-multi-protocol.md "Reading a
// document").
//
// # Strictness
//
// The reader accepts exactly the grammar of the GraphQL specification's
// September 2025 edition, with the bounds and refusals below, so nothing a
// document says stays unread and no two readers see two documents:
//
//   - A control character other than a tab, a line feed and a carriage
//     return is refused everywhere, in comments and strings too, and so is
//     text that is not valid UTF-8.
//   - Two arguments of one field or directive, two fields of one input
//     object, two variables of one operation, two operations or two
//     fragments of one name are refused, as is an anonymous operation beside
//     another one.
//   - Selection sets, list and object values and list types nest at most
//     MaxNesting levels together, whatever the kind.
//   - An executable document holds at most the tokens its caller allows.
//
// An Error says what is wrong in fixed words and where, and never quotes the
// document, so it is safe to send to a client and to log.
//
// # Writing
//
// AppendOperation writes the canonical text of an operation: the operation,
// then the fragments it uses, without comments, commas, descriptions or any
// space the grammar can do without. Two documents with one canonical text
// differ in nothing a GraphQL service reads.
//
// # Memory
//
// A Document refers to the text that it was read from, and takes far more than
// that where the tokens are short. ParseWithin reserves all that it makes from a
// budget first: up to 160 bytes a token for the Document, up to 280 while it is
// read, and the bytes of each string that the text does not have as it is. Heads
// and OperationLen allocate nothing.
//
// # Concurrency
//
// Package functions are safe for concurrent use. A parsed document may be
// read by any number of goroutines while none changes it.
package syntax
