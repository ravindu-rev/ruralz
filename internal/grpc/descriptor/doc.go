// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package descriptor reads the protobuf FileDescriptorSet that an Upstream
// pins in spec.grpc.descriptors
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and
// reflection") into the services, methods and message types that
// transcoding, the JSON form of messages and configuration validation read.
//
// Nobody vouches for the bytes of a set but the digest that pins them, so
// [Parse] never panics and is bounded twice. It counts files, messages,
// fields, enum values, methods, bindings and nesting against its [Limits]
// before it builds what it counted, which gives a clear message, and it
// charges every allocation and every byte read, copied, hashed or compared to
// a budget that grows with the size of the set, which holds whatever the set
// declares: at most 64 bytes of memory and 64 steps for a byte of the set,
// over a base of 1 MiB. Linking counts as reading does, and both look at the
// context as they go. What is wrong with a set is one sentence: an [*Error]
// under RZ-CFG-061.
//
// Parse reads what the wire format and the JSON mapping need: names,
// numbers, types, labels, oneofs, maps, extensions, the edition's features,
// streaming, idempotency_level and the google.api.http annotation. It does
// not read comments, reserved names and numbers, default values or other
// options, so a set that breaks a rule of the language about one of those is
// accepted.
//
// A [Set] never changes once Parse returned it. It is safe for concurrent
// use, holds no reference to the bytes it was read from, and is shared by
// everything that pins the same digest. [Set.Size] says how much memory it
// holds.
package descriptor
