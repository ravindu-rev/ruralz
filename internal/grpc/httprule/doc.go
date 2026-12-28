// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package httprule gives the google.api.http annotations of a descriptor set
// their meaning (docs/architecture/07-multi-protocol.md "HTTP/JSON
// transcoding and reflection"): the path templates, the fields that a path
// and a body hold, and the method that an HTTP request calls.
//
// [Compile] checks the annotation of one method against its message types, and
// [CompileAll] those of a whole set. Both refuse what the specification forbids
// with an [*Error] that names the method. [NewTable] joins the bindings of the
// methods that a Route can reach into a [Table], which
// finds the binding of a request in the time it takes to read the path,
// however many bindings there are.
//
// Paths are the normalized paths of the Router (package routematch), and a
// literal of a template compares as a literal of a Route does: byte by byte
// in the normalized form. A request that the Router tells apart from a path
// is therefore never taken for that path here, where the Policies of the
// path's own Route would no longer run.
package httprule
