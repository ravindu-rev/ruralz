// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"net/textproto"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/gateway/listener"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// fieldLineOverhead is what RFC 9113 section 6.5.2 adds to a field line's
// name and value in the field-list size.
const fieldLineOverhead = 32

// harden applies request hardening before routing
// (docs/architecture/03-data-plane.md "Listeners and protocols";
// docs/architecture/07-multi-protocol.md "HTTP intermediary behavior";
// docs/architecture/08-security-and-identity.md "Request hardening") and
// returns the code of its refusal, "" when the request passes, in this
// order: CONNECT (404 RZ-RT-001, which the path alone cannot tell apart),
// the header block over limits.maxRequestHeaderBytes or MaxFieldLines (431
// RZ-RT-002), conflicting framing, an absolute-form target with another
// scheme than the listener's, an HTTP/2 Host naming another host than
// :authority (400 RZ-RT-017), then the path's own refusal (RZ-RT-017, or
// RZ-RT-001 for OPTIONS *).
func (st *state) harden() string {
	r := st.r
	if m := st.msg; m != nil && m.cut {
		// It has more than a Node reads of the header section of any request.
		return codeHeaderTooLarge
	}
	if r.Method == http.MethodConnect {
		return codeNoRoute
	}
	if size, lines := fieldListSize(r, st.scheme); size+st.pageSize > headerLimit(st.snap) || lines+st.pageLines > MaxFieldLines {
		return codeHeaderTooLarge
	}
	if conflictingFraming(r) {
		return codeRejected
	}
	if s := r.URL.Scheme; s != "" && !strings.EqualFold(s, st.scheme) {
		return codeRejected
	}
	if r.ProtoMajor >= 2 {
		for _, h := range r.Header["Host"] {
			if !httpfield.SameAuthority(h, r.Host, st.scheme) {
				return codeRejected
			}
		}
	}
	return st.pathCode
}

// headerLimit returns the largest header block that a request may have with
// snap: limits.maxRequestHeaderBytes, which the process ceiling bounds.
func headerLimit(snap *snapshot.Snapshot) int64 {
	if n := snap.Gateway.Limits.MaxRequestHeaderBytes; n > 0 && n < listener.MaxHeaderBytes {
		return n
	}
	return listener.MaxHeaderBytes
}

// fieldListSize returns the size request hardening counts for r, the same
// for every protocol: RFC 9113's field-list size, each field line's name
// and value plus 32 bytes, with :method, :scheme, :authority and :path
// counted as four field lines, also for HTTP/1.1, so one number bounds the
// request target with the fields; and the field lines net/http parsed,
// pseudo-header fields excluded and a joined Cookie as one.
func fieldListSize(r *http.Request, scheme string) (size int64, lines int) {
	target := len(routematch.RequestPath(r.URL))
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		target += 1 + len(r.URL.RawQuery)
	}
	size = targetSize(r.Method, scheme, r.Host, target)
	for k, vs := range r.Header {
		s, n := fieldSize(k, vs)
		size, lines = size+s, lines+n
	}
	return size, lines
}

// targetSize returns what the request target adds to the size, whose path
// and query have target bytes.
func targetSize(method, scheme, authority string, target int) int64 {
	return lineSize(":method", len(method)) + lineSize(":scheme", len(scheme)) +
		lineSize(":authority", len(authority)) + lineSize(":path", target)
}

// fieldSize returns what the field name with these lines adds to the size and to the
// number of lines.
func fieldSize(name string, values []string) (size int64, lines int) {
	for _, v := range values {
		size += lineSize(name, len(v))
	}
	return size, len(values)
}

// lineSize returns what one field line with a value of this many bytes adds to the size.
func lineSize(name string, value int) int64 {
	return int64(len(name)+value) + fieldLineOverhead
}

// conflictingFraming reports framing that request hardening refuses and
// net/http let through: a Transfer-Encoding with any coding other than
// exactly chunked, or one beside a Content-Length; or Content-Length field
// lines that disagree with the length net/http framed the request by.
func conflictingFraming(r *http.Request) bool {
	te := r.TransferEncoding
	if len(te) == 0 {
		return len(r.Header["Transfer-Encoding"]) > 0 || contentLengthConflicts(r)
	}
	if len(te) > 1 || !strings.EqualFold(te[0], "chunked") {
		return true
	}
	_, cl := r.Header["Content-Length"]
	return cl
}

// contentLengthConflicts reports Content-Length field lines that disagree
// with r.ContentLength, the length net/http framed the request by: a value
// that is not a decimal number, values that differ, or a non-zero value on
// a request without content (RFC 9110 section 8.6; RFC 9113 section
// 8.1.1). Equal repeated lines count as one. net/http refuses such lines
// on HTTP/1.1, while its HTTP/2 server resets the stream of differing
// values and of a length without content, but reads a value that is not a
// decimal number as 0 and lets it through
// (docs/architecture/07-multi-protocol.md "HTTP intermediary behavior").
func contentLengthConflicts(r *http.Request) bool {
	for _, v := range r.Header["Content-Length"] {
		v = textproto.TrimString(v)
		if v == "" || strings.Trim(v, "0123456789") != "" {
			return true
		}
		if n, err := strconv.ParseInt(v, 10, 64); err != nil || n != r.ContentLength {
			return true
		}
	}
	return false
}
