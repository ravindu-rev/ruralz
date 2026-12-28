// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
)

const (
	headerContentType = "Content-Type"
	// gzipCoding is the one compression that both sides of a call to the Node may
	// use, and identityCoding the name of none.
	gzipCoding     = "gzip"
	identityCoding = "identity"
)

// Parameters of a Connect GET beside those of package protocol.
const (
	paramMessage     = "message"
	paramBase64      = "base64"
	paramCompression = "compression"
)

// terms is what a call says of itself in its header section, or in the query of a
// Connect GET. Policies change the header section of the request, so the terms are
// read before the first one runs.
type terms struct {
	call protocol.Call
	// timeout is the time that the client gives the call, where timed says that it
	// does.
	timeout time.Duration
	timed   bool
	// gzip tells that the client compresses its messages, or some of them, and
	// accepts lists what it takes compressed.
	gzip    bool
	accepts string
	// message is the message of a GET, as it stands in the query.
	message []byte
}

// termsOf returns the terms of r, which is c. The error is a fault: it says what
// keeps the Node from serving the call, whatever its method is.
func termsOf(c protocol.Call, r *http.Request) (*terms, error) {
	t := &terms{call: c}
	sent, accepted := codings(c.Protocol)
	t.accepts = strings.Join(r.Header[accepted], ",")
	name, read := field.TimeoutName, field.Timeout
	connect := c.Protocol == protocol.Connect || c.Protocol == protocol.ConnectUnary
	if connect {
		name, read = field.ConnectTimeoutName, field.ConnectTimeout
	}
	if v := r.Header[name]; len(v) > 0 {
		d, err := read(v[0])
		if err != nil || len(v) > 1 {
			return t, malformed("the timeout of the call is malformed")
		}
		t.timeout, t.timed = d, true
	}
	if c.Get {
		return t, t.query(r.URL.Query())
	}
	if v := r.Header[protocol.VersionHeader]; connect && len(v) > 0 && (len(v) > 1 || v[0] != protocol.Version) {
		return t, errVersion()
	}
	return t, t.compressed(r.Header[sent])
}

// errVersion is the fault of a Connect call in a version of the protocol that the
// Node does not know.
func errVersion() error { return malformed("the version of the Connect protocol is unknown") }

// query reads the parameters of a Connect GET, the first of each name.
func (t *terms) query(q url.Values) error {
	if q.Has(protocol.VersionParam) && q.Get(protocol.VersionParam) != protocol.ParamVersion {
		return errVersion()
	}
	for _, name := range []string{protocol.CodecParam, paramMessage} {
		if !q.Has(name) {
			return malformed("the query has no parameter " + name)
		}
	}
	t.message = []byte(q.Get(paramMessage))
	if q.Get(paramBase64) == "1" {
		b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(q.Get(paramMessage), "="))
		if err != nil {
			return malformed("the message in the query is no base64")
		}
		t.message = b
	}
	return t.compressed(q[paramCompression])
}

// compressed reads the names of the compression of the client's messages.
func (t *terms) compressed(names []string) error {
	switch {
	case len(names) == 0 || names[0] == "" || strings.EqualFold(names[0], identityCoding):
	case strings.EqualFold(names[0], gzipCoding):
		t.gzip = true
	default:
		return unserved("the compression of the call is not supported, only gzip is")
	}
	return nil
}

// copies returns how many copies of a message connect-go makes to write it: its
// own, and a compressed one for a client that gets those, by its rule: the answer
// is compressed as the messages of the client are, or as the list of what it takes
// says.
func (t *terms) copies() int64 {
	if t.gzip {
		return 2
	}
	for name := range strings.FieldsFuncSeq(t.accepts, func(c rune) bool { return c == ',' || c == ' ' }) {
		if name == gzipCoding {
			return 2
		}
	}
	return 1
}

// codings returns the names of the fields in which a client of p says how it
// compresses its messages and what it takes compressed.
func codings(p protocol.Protocol) (sent, accepted string) {
	switch p {
	case protocol.Connect:
		return "Connect-Content-Encoding", "Connect-Accept-Encoding"
	case protocol.ConnectUnary:
		return "Content-Encoding", "Accept-Encoding"
	default:
		return "Grpc-Encoding", "Grpc-Accept-Encoding"
	}
}
