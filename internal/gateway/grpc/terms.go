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
		return t, t.query(r.URL.RawQuery)
	}
	if v := r.Header[protocol.VersionHeader]; connect && len(v) > 0 && (len(v) > 1 || v[0] != protocol.Version) {
		return t, errVersion()
	}
	return t, t.compressed(r.Header[sent])
}

// errVersion is the fault of a Connect call in a version of the protocol that the
// Node does not know.
func errVersion() error { return malformed("the version of the Connect protocol is unknown") }

// query reads the parameters of a Connect GET with the query raw, the first of each
// name.
func (t *terms) query(raw string) error {
	if v, ok := param(raw, protocol.VersionParam); ok && v != protocol.ParamVersion {
		return errVersion()
	}
	if _, ok := param(raw, protocol.CodecParam); !ok {
		return malformed("the query has no parameter " + protocol.CodecParam)
	}
	message, ok := param(raw, paramMessage)
	if !ok {
		return malformed("the query has no parameter " + paramMessage)
	}
	if v, _ := param(raw, paramBase64); v == "1" {
		b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(message, "="))
		if err != nil {
			return malformed("the message in the query is no base64")
		}
		t.message = b
	} else {
		t.message = []byte(message)
	}
	if v, ok := param(raw, paramCompression); ok {
		return t.compressed([]string{v})
	}
	return nil
}

// param returns the first value that the query raw has for name, and whether it has
// one. It reads the query as net/url does, for which a pair with a semicolon or a
// malformed escape is none, and keeps nothing of the other pairs, of which there may
// be many.
func param(raw, name string) (string, bool) {
	for pair := range strings.SplitSeq(raw, "&") {
		key, value, _ := strings.Cut(pair, "=")
		if pair == "" || strings.Contains(pair, ";") {
			continue
		}
		if key != name {
			if k, err := url.QueryUnescape(key); err != nil || k != name {
				continue
			}
		}
		if v, err := url.QueryUnescape(value); err == nil {
			return v, true
		}
	}
	return "", false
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

// zips reports whether the client gets the messages of the answer compressed that are
// long enough, by the rule of connect-go, which says so in the header section: they are
// compressed as the messages of the client are, or as the list of what it takes says.
func (t *terms) zips() bool {
	if t.gzip {
		return true
	}
	for name := range strings.FieldsFuncSeq(t.accepts, func(c rune) bool { return c == ',' || c == ' ' }) {
		if name == gzipCoding {
			return true
		}
	}
	return false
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
