// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package httpfield holds the RFC 9110 field rules shared by the headers and
// transform Policies, the request handler, the Upstream layer, the Response
// Cache, the Plugin host and every reader of a Content-Type, so that no two of
// them can drift.
//
// # Names and values
//
// [ValidName] and [CheckName] test a field name: an RFC 9110 token
// (1*tchar) of at most [MaxNameBytes] bytes. [ValidValue], [CheckValue] and
// [NormalizeValue] test a field value: no control byte but HTAB (CR, LF and
// NUL included), no leading or trailing SP or HTAB, and at most
// [MaxValueBytes] bytes, literal or computed (a computed value is trimmed
// first). A transform's query parameter edits take the same caps,
// [MaxQueryNameBytes] and [MaxQueryValueBytes]. The byte tables are
// constants; nothing here allocates on success.
//
// # Protected names
//
// [Protect] classifies the names the Node manages itself, which no Policy
// may write: pseudo-header names, host, the hop-by-hop fields,
// content-length, expect and the trace context fields traceparent and
// tracestate. The forwarding fields X-Forwarded-For, X-Forwarded-Proto,
// X-Forwarded-Host and Forwarded are deliberately unprotected.
//
// # Hop-by-hop fields
//
// [IsHopByHop] is the fixed hop-by-hop list (RFC 9110 section 7.6.1):
// Connection, Keep-Alive, Proxy-Connection, TE, Trailer, Transfer-Encoding,
// Upgrade, Proxy-Authenticate and Proxy-Authorization. [ConnectionOptions]
// lists the fields a Connection field names, and [StripHopByHop] removes
// both sets from a message before it is forwarded, dropping Expect and
// keeping "TE: trailers" toward Upstreams. Its cost is linear in the header
// size however long a client's Connection field is, and keys match without
// regard to ASCII case.
//
// A Connection field names the fields present when the strip runs, so a
// client could name a field a Policy sets for the Upstream. The request
// handler therefore calls [StripConnectionOptions] at admission, before the
// request Phases run: it removes Connection and the end-to-end fields it
// names and leaves the fixed fields, TE included, to [StripHopByHop] at leg
// build. An Upstream response is stripped before the response Phases run.
// A Connection option names hop-by-hop fields of the whole message, so
// [StripNamed] applies the options read from a header section to the
// message's trailer section before it is forwarded.
//
// # Content
//
// [DropContent] removes the fields that describe the bytes of a message's content,
// for one that gets another content, and [WeakenETag] keeps the entity-tags of a
// response whose content the Node rewrites, as weak ones.
//
// # Lifetimes
//
// [ParseLifetime] reads a max-age of Surrogate-Control or Edge-Control, which can be a sum
// and have a unit. The merged caching of a composition goes by it, and a hit of the Response
// Cache sends what its age has left of it ([Lifetime.Less]).
//
// # Media types
//
// [MediaType] reads a value that is one well-formed media type (RFC 9110
// section 8.3.1). Content-Type takes exactly one, but a peer can send several
// lines, and any proxy on the way may join them into one line (section 5.3),
// so [NamesMediaType] answers the same for both forms: one well-formed media
// type decides by its type, and anything else, several lines, a list or a
// malformed value, names a type when any part between two commas does, commas
// inside quotes included, since another reader may take any of the parts.
// [NamesOtherCharset] finds the media type of a body that some reader takes for
// text in another charset than UTF-8, and [NamesCoding] the content that is not
// the bytes a message carries.
//
// # Authorities
//
// [SameAuthority] compares the host and port that two fields name, such as those of
// Host and Origin.
//
// # Query editor
//
// [Query] edits a raw query string without reordering or re-encoding the
// pairs it does not touch: keys compare after percent-decoding and "+" to
// space, "&" separates pairs and ";" is data, and the pairs it writes are
// percent-encoded per RFC 3986 ([AppendQueryEscape]: every byte outside
// the unreserved set, a space as %20). url.Values is not used because its
// Encode reorders. A [QueryEdit] is a change of a query string by itself, for a
// writer that says what it writes and leaves the writing to another. A [QueryText]
// reads what a name or a value stands for without a copy of it.
//
// The package imports nothing outside the standard library.
package httpfield
