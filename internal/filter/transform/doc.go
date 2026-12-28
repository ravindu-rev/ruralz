// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package transform compiles and runs the transform.request and
// transform.response Policies, which rewrite bodies, headers, the query
// string and the request path with CEL and regular expressions
// (docs/architecture/03-data-plane.md "Transform Policies",
// docs/architecture/02-configuration-model.md "Registered from feature
// documents"). The type packages, transform/request and
// transform/response, map their configs onto one Spec and use Build and
// Report; dotpath parses the dot paths and edits JSON documents. Both
// types are transform-class Filters whose failureMode defaults to closed
// and may be open, and they never call the State Store.
//
// # Phases and body need
//
// transform.request runs once in onRequestBody at Gateway and Route
// scope, on the client request, and in onUpstreamRequest at Upstream
// scope, on each attempt's outgoing request, whose body is the same
// buffered input on every attempt until a Filter sets that attempt's body.
// transform.response runs in onResponse at Gateway and Route scope, after
// any composition merge and never on a generated response (the executor
// skips it there), and in onUpstreamResponseBody at Upstream scope, on
// each leg's response.
//
// A config needs the body when it sets body, holds an arrayOps or replace
// entry or a set or remove entry with target body, or has a set
// valueExpression that reads request.body (transform.request) or
// response.body (transform.response); the registry decides the same
// (registry.Registry.TransformBody), so the snapshot compiler gates
// exactly the bodies a Filter reads. Only such a Filter reads the body
// (filter.Message.Body), before it evaluates an expression; any other runs
// while the body streams on.
//
// # Operations
//
// A call first evaluates every CEL field, over the message as it reached
// the Policy, so no entry reads another's output. It then applies body,
// then arrayOps, set, remove and replace, each list in order, and commits
// the result only when every step succeeded, so a failure edits nothing.
//
// body writes its result as the body: a top-level string as its UTF-8
// bytes, bytes as they are, any other value as JSON in the transform body
// form of the CEL module (map keys in ascending byte order, decoded
// numbers verbatim). It sets Content-Type to contentType, default
// application/json. Under a JSON contentType, application/json or a +json
// type, a string or bytes result must be one strict JSON value
// (dotpath.Editor.Valid).
//
// The body operations edit a JSON document in the transform form
// (dotpath): each object keeps its member order and each number its text,
// a new member goes to the end of its object, and the document is written
// compactly without HTML escaping. A set entry with target body writes its
// valueExpression's result as a nested JSON value (expr.Text.PutJSON). move
// takes the value at from, or the array of a * path's matches, out of the
// body and writes it at to, replacing what to held; append adds the value
// or each match at from to the end of the array at to, creating it when
// missing and keeping from; delete removes what from names, array elements
// letting later ones move up. A from that matches nothing moves or
// appends nothing. replace rewrites the strings at path, or the raw body,
// JSON or not, when path is absent, with an RE2 pattern whose replacement
// expands $1 and $name, or with literal text. The body is rewritten only
// when an operation changed it; then the message gets the new bytes
// (filter.Message.SetReservedBody recomputes Content-Length and drops
// Content-Encoding and the body digests).
//
// A body is JSON when the message's Content-Type is one well-formed media
// type that names JSON, it has no content coding, which the Node would have to
// decode (jsonval.IsJSONBody), and the bytes are strict JSON as CEL decodes a
// body: valid UTF-8, no duplicate member names, at most 64 levels deep; after
// body, by contentType and the bytes it wrote. A JSON operation on a body that
// is not JSON but not empty cannot decide (null_body), and neither can a replace
// without path on a body in a content coding, whose pattern would read other
// bytes than the content; header, query and path operations, replace without
// path on any other body and a body that ignores the body still apply. On an
// empty body remove, replace with path, move and delete do nothing, set and
// append start from an empty object, and a body they write takes Content-Type
// application/json.
//
// A transform.request with a JSON operation on the message's own body, not on
// one that body wrote, says that it reads the request's JSON
// (filter.JSONReader), as do its CEL fields that read request.body. Its Route
// then refuses a client's body that claims to be JSON and is not strict JSON
// before any Policy runs (400 RZ-RT-028), so under failureMode open such a
// body never passes the operation by, with a member it was to remove. The
// null_body of a transform.request is thus a body of another media type, a text
// in a content coding, or a body an earlier Policy wrote.
//
// # Absent bodies, partial bodies and validators
//
// On a response that cannot have content, to a HEAD request or with
// status 1xx, 204 or 304, body, the set entries with target body and every
// body operation are skipped; header operations still apply. A 206 holds part
// of a body, which is never rewritten, so a Policy with body or a body operation
// cannot decide on one (null_body): what it takes out of a body may still be in
// the part. The Upstreams of its Route are asked for no part
// (snapshot.Outbound.Readable). A response whose body a transform rewrote turns
// each strong ETag weak, prefixing W/, and loses Accept-Ranges.
//
// # Headers, query and path
//
// A set or remove entry with target header follows the headers Policy:
// names compare without regard to ASCII case and are written in canonical
// form, the lines a header map holds for one field under keys that differ
// only in case are folded into the canonical key before the edits, set
// leaves one field line and remove none, and a computed value is trimmed
// of SP and HTAB and must then hold no control byte but HTAB and at most
// httpfield.MaxComputedValueBytes bytes (invalid_value); an empty value
// sets an empty field. A query entry compares names after decoding, as
// request.query reads them: remove drops every occurrence and set replaces
// every occurrence with one parameter at the first one's place, else
// appends it, written percent-encoded per RFC 3986 (httpfield.Query); a
// computed value over httpfield.MaxQueryValueBytes is invalid_value. The
// message gets every query entry as an edit (filter.Message.EditQuery), one
// that changes nothing too: what the Policy writes is the Policy's, also where
// the client sent the same.
//
// A set entry with target path rewrites the forwarded path
// (filter.Message.SetPath) with its string result, which must start with
// "/", hold no "?" or "#", have no "." or ".." segment, also spelled with
// %2E, pass the hardening of the client path (routematch.NormalizePath)
// and be at most MaxPathBytes long, else invalid_value; the forwarded
// path is the result normalized as the Router normalizes a client path.
//
// # Configuration
//
// Each finding below is RZ-CFG-005, in Build and in Report, the offline
// check every binary runs: more than MaxEntries entries across the four
// lists; a contentType that is not an RFC 9110 media type a field value
// may hold; a header name that is not a field name (httpfield.CheckName)
// or that the Node manages (httpfield.Protect), or, in a Policy that
// rewrites the body, Content-Encoding or a body digest field; a query name
// that is not a field name; a body dot path dotpath.Parse refuses; a move
// or append without from or to, a delete without from or with to, and a
// to holding a * segment; a replace pattern over MaxPatternBytes bytes or,
// unless literal, not valid RE2; a set entry with target path beside a
// name, a second one, and a remove entry with target path; an empty
// valueExpression. Report leaves to the schema the findings it reports
// itself: a target or op outside its enum, and a pattern over
// MaxPatternBytes characters. Build also compiles every CEL field at its
// site through BuildEnv.CEL: RZ-CFG-014 or RZ-CFG-015, as stage J reports
// them.
//
// # Failures
//
// A CEL runtime error (cel_error, or result_type for a result of the wrong
// type or without a JSON form), an invalid result (invalid_value), a path
// error (path_error), a JSON operation on a body that is not JSON, a body
// operation on part of a body, a replace without path on a body in a content
// coding (null_body) or a body over its output cap (output_cap) cannot decide:
// under closed, 503 RZ-RT-011 in a request Phase and 502 RZ-RT-012 in a
// response Phase; under open the Policy is skipped and the message passes
// unchanged. The output cap is limits.maxRequestBodyBytes for
// transform.request and limits.maxResponseBodyBytes for
// transform.response, or a composition step's maxBodyBytes on its leg; it
// bounds every operation's output, as well as the text of a value that a set
// entry writes. A spent buffer budget, when the body is read, decoded for CEL,
// edited or replaced, stays 503 RZ-RT-004 (filter.ErrBudget), and a body over
// its limit filter.ErrTooLarge.
//
// # Memory
//
// Whatever a call builds from a body is reserved from limits.maxBufferedBytes
// before it is built (filter.Exchange.Reserve), at the size that it takes, and
// given back as soon as the next step has taken its place
// (docs/architecture/02-configuration-model.md "Body buffering and limits").
// Beside the body that the message holds, that is the current document and the
// one that an operation writes, what a move or append captures, and the text of
// a value that a set entry writes; a document that gets longer than the one it
// comes from is there twice while it is moved to a larger array. The regexp
// package builds the result of a replace pattern in an array of its own, which
// takes up to 2.25 times as much as the result (growing): how long that gets is
// bounded by the pattern and the length of the text, and where such a bound is
// over 256 KiB and over twice the text, the matches are counted first. In the end
// the rewritten body passes to the message together with its reservation.
//
// Not reserved are the buffers of up to 64 KiB each that wait for the next call,
// what a CEL expression computes, which its cost limit bounds, and the state of a
// regexp matcher.
//
// # Cost
//
// The operations edit over pooled buffers through a dotpath.Editor, and
// the Content-Type lines a Filter writes are built once and shared,
// read-only, between requests. A call of literal operations (remove,
// literal replace and arrayOps entries) allocates only the rewritten body
// the message keeps; a pattern replace allocates as the regexp package
// does once a string matches, a query edit the parameter it writes and the new
// query string, and CEL entries their results. A Filter is immutable and safe for concurrent use.
package transform
