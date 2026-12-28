// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package reach proves from the match criteria of a Route which gRPC methods
// its requests can reach, before there is a request.
//
// A request of the Route reaches a method in one of two ways. Where the Route
// transcodes from HTTP, [Route.Bindings] compares its criteria with the HTTP
// rules of the methods: a Route that reaches none has no usable descriptors
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and
// reflection"). Where the client makes a gRPC, gRPC-Web or Connect call,
// [Route.Methods] compares them with the calls of the methods.
//
// A [Level] other than [Some] is a proof. For an exact path, a prefix, a template
// and a gRPC service or method there is one whenever it is true: [None] when no
// request fits both, and [All] when every one does. A regular expression proves
// less, as [Route.Binding] says.
//
// [Unary] says which calls a descriptor set proves unary, and [Oracle] answers
// the same question for the validation of a Filter Chain.
//
// The time of every function is linear in the criteria and in the rules or
// methods that it looks at.
package reach
