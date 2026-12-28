// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// decoded is one body version's decoded JSON form: val is the decoded body,
// nil when the body is not JSON (empty, another media type, or not strict
// JSON) or on err; held is what it takes of the holder's account. invalid
// is why a body that claims to be JSON is not strict JSON, an error that
// wraps filter.ErrInvalidJSON.
type decoded struct {
	done    bool
	val     expr.Value
	err     error
	invalid error
	held    int64
}

// cel returns the CEL value of the body: the decoded body, JSON null when
// it is not JSON, or nil, a runtime error on selection, when it failed.
func (v *decoded) cel() expr.Value {
	switch {
	case v.err != nil:
		return nil
	case v.val == nil:
		return nullBody{}
	default:
		return v.val
	}
}

// value returns what filter.Message.Decoded returns of the body.
func (v *decoded) value() (expr.Value, error) {
	if v.err == nil && v.invalid != nil {
		return nil, filter.ErrInvalidJSON
	}
	return v.val, v.err
}

// drop forgets the view and gives acct back what it takes.
func (v *decoded) drop(acct *body.Account) {
	held := v.held
	*v = decoded{}
	acct.Release(held)
}

// sharedDecoded is a decoded view concurrent legs read: built once under
// mu, then read lock-free once ready is set.
type sharedDecoded struct {
	mu    sync.Mutex
	ready atomic.Bool
	v     decoded
	// text is the JSON form v was decoded from, for a body that is a message.
	text shown
}

// nullBody is JSON null, the CEL value of a body that is not JSON
// (docs/architecture/03-data-plane.md "Transform Policies").
type nullBody struct{}

// IsNull reports true.
func (nullBody) IsNull() bool { return true }

// AppendBody appends null.
func (nullBody) AppendBody(dst []byte) ([]byte, error) { return append(dst, "null"...), nil }

// Native returns nil, JSON null.
func (nullBody) Native() (any, error) { return nil, nil }

// view returns the decoded view of b, a body under the header h that arrived
// under rawLimit: of the body itself, or of its text, which goes to text, when it
// is a message with the form f.
func (p *Pool) view(text *shown, f snapshot.Form, acct *body.Account, h http.Header, b []byte, rawLimit int64) decoded {
	if f == nil {
		return p.decode(acct, h, b, rawLimit)
	}
	t, err := text.of(f, acct, b, rawLimit)
	if err != nil {
		return decoded{done: true, err: toPolicy(err)}
	}
	if p.dec == nil {
		return decoded{done: true}
	}
	return p.decodeJSON(acct, t, rawLimit)
}

// decode decodes b, a body under the header h that arrived under rawLimit,
// into memory that it reserves on acct before it takes it. A body that is
// empty, that the Node does not read as JSON (jsonval.IsJSONBody), or that is
// not strict JSON is not JSON (no value, no error). Past
// filter.DecodedLimitFactor times rawLimit it is filter.ErrTooLarge, and where
// the budget has no room for its values filter.ErrBudget.
func (p *Pool) decode(acct *body.Account, h http.Header, b []byte, rawLimit int64) decoded {
	if len(b) == 0 || p.dec == nil {
		return decoded{done: true}
	}
	switch {
	case jsonval.IsJSONBody(h):
	case !jsonval.ClaimsJSON(h["Content-Type"]):
		return decoded{done: true}
	case httpfield.NamesCoding(h["Content-Encoding"]):
		return decoded{done: true, invalid: errCoded}
	default:
		return decoded{done: true, invalid: errMediaTypes}
	}
	return p.decodeJSON(acct, b, rawLimit)
}

// decodeJSON is decode for a b that is JSON.
func (p *Pool) decodeJSON(acct *body.Account, b []byte, rawLimit int64) decoded {
	limit := body.DecodedCap(rawLimit)
	if limit <= 0 {
		// No raw limit admits a non-empty body; a limit of 0 would mean an
		// unlimited decode.
		return decoded{done: true, err: filter.ErrTooLarge}
	}
	v, held, err := p.dec.DecodeJSON(b, limit, acct)
	switch {
	case errors.Is(err, expr.ErrTooLarge):
		return decoded{done: true, err: filter.ErrTooLarge}
	case errors.Is(err, filter.ErrBudget):
		return decoded{done: true, err: err}
	case err != nil:
		return decoded{done: true, invalid: fmt.Errorf("%w: %w", filter.ErrInvalidJSON, err)}
	}
	return decoded{done: true, val: v, held: held}
}

// Bodies that claim to be JSON (jsonval.ClaimsJSON) and that no reader of the
// Node takes for JSON, while the Upstream may.
var (
	// errMediaTypes is one whose Content-Type names JSON but is not one media
	// type: which part of it counts is each reader's choice.
	errMediaTypes = fmt.Errorf("%w: its Content-Type is not one media type", filter.ErrInvalidJSON)
	// errCoded is one in a content coding, which the Node does not decode:
	// bytes that happen to be JSON may stand for other content.
	errCoded = fmt.Errorf("%w: it has a content coding", filter.ErrInvalidJSON)
)

// setBodyFields updates the fields a replaced body of n bytes makes wrong:
// Content-Length is set, and the others that describe the bytes are removed
// (httpfield.DropContent).
func setBodyFields(h http.Header, n int) {
	if h == nil {
		return
	}
	httpfield.DropContent(h)
	h["Content-Length"] = []string{strconv.Itoa(n)}
}

// declaredLength returns the Content-Length of h, -1 when absent or
// invalid.
func declaredLength(h http.Header) int64 {
	lines := h["Content-Length"]
	if len(lines) != 1 {
		return -1
	}
	n, err := strconv.ParseInt(lines[0], 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}
