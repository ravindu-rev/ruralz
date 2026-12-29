// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transform

import (
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// The body rules of a response another Policy rewrites the way the
// transform Policies do, as auth.jwt-sign writes its tokens into the
// buffered Upstream response (docs/architecture/08-security-and-identity.md
// "JWT signing"; docs/architecture/03-data-plane.md "Transform Policies",
// "Absent, partial and empty bodies", "Validators").

// rewriteFold is the canonical keys MarkRewritten writes, which it folds
// first.
func rewriteFold() []string { return []string{keyContentType, keyETag, keyAcceptRanges} }

// HasContent reports whether the response message m of x can have content: not
// one to a HEAD request or with status 1xx, 204 or 304, on which no body
// operation runs.
func HasContent(x filter.Exchange, m filter.Message) bool { return hasContent(x, m) }

// Partial reports whether the response message m, which can have content, holds
// part of a body, a 206: a part is never rewritten, so a Policy that rewrites
// the body cannot decide on one.
func Partial(m filter.Message) bool { return partial(m) }

// JSONContent reports whether the body under the header h is JSON: its
// Content-Type is one well-formed media type, application/json or a +json type,
// and it has no content coding. It is the rule by which CEL reads a body as JSON
// and a body operation edits it.
func JSONContent(h http.Header) bool { return jsonContent(h) }

// MarkRewritten applies to h, the header of a response whose body a Policy
// rewrote, what the transform Policies apply: each strong ETag turns weak,
// prefixed W/, and Accept-Ranges is removed, as the bytes no longer equal
// the Upstream's; with created, a body written where there was none takes
// Content-Type application/json. The lines h holds for these fields under
// keys that differ only in case are folded into the canonical key first.
// Content-Length, Content-Encoding and the body digests are
// filter.Message.SetBody's.
func MarkRewritten(h http.Header, created bool) {
	fold := rewriteFold()
	var lens uint64
	for _, k := range fold {
		lens |= lenBit(len(k))
	}
	if hasVariant(h, fold, lens) {
		foldVariants(h, fold)
	}
	if created {
		h[keyContentType] = []string{DefaultContentType}
	}
	httpfield.WeakenETag(h)
	delete(h, keyAcceptRanges)
}
