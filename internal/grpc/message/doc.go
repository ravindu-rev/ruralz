// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package message converts protobuf messages between their wire format and
// JSON by the types of a descriptor set
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and
// reflection"). It follows the ProtoJSON mapping
// (https://protobuf.dev/programming-guides/json/) and decides what the
// mapping leaves open:
//
//   - The JSON text is strict: a member that occurs twice, by one spelling or
//     by two, and one that the message does not declare are errors.
//   - A field is written when the message holds it. A field without presence
//     that has its default value is left out, as every protobuf library does.
//   - An enum value is written by its name, a field by its JSON name, a 64-bit
//     integer as a string, and a number that the enum does not declare as a
//     number.
//   - A google.protobuf.Any of a type that no set declares has its value as
//     base64 text, so that every message has a JSON form that reads back.
//   - A message that lacks a required field has a JSON form too, which says
//     what the message holds. Reading JSON without the field is an error, but
//     for the message in a google.protobuf.Any, which is checked by whoever
//     unpacks it.
//
// Every function that reads a message or a text takes a limit in bytes, and no
// value of it means that there is none: 0 and less have no room for a result.
// The limit bounds the result together with what the conversion holds beside
// it, of which the first 64 KiB are free, and one over it is an error of the
// kind [TooLarge]. What it holds is a table with a place for each field of the
// largest type it meets, where the fields of the messages that are open lie,
// and the names of the objects that are open. Of a scalar it holds the last
// record alone, and the functions that read some fields of a message,
// [Codec.WriteFieldJSON], [Codec.PathValues] and [Codec.RawBody], hold nothing
// for the records of the others.
//
// All of that memory comes from the budget that the caller gives, mostly with the
// [jsonval.Buffer] for the result: it is reserved before it is taken, at the size of
// the arrays that hold it, and what stood beside the result goes back at the end. The
// error of a budget that has no more comes back as it is, whatever else went wrong. A
// conversion that is broken off leaves nothing reserved but the part of the result that
// it has written, which belongs to the Buffer. [Codec.AppendJSON] and [Codec.AppendWire]
// have no budget, and serve a program that converts for its own user.
//
// No conversion keeps the message in memory in another form. Each reads its
// input from left to right a fixed number of times for each level of nesting,
// of which there are at most 64, and sorts at most the places of its values. So
// a conversion takes at most 64 bytes for each byte of its input and its
// result, over a base of 16 KiB and the table of the fields, and a time that
// grows with both, whatever the input is. An edit holds two messages and their
// texts, and takes twice as much.
package message
