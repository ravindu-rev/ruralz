// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// into returns what write writes behind dst, and nothing beside an error. It checks
// that nothing stays reserved but the memory of that.
func into(tb testing.TB, what string, dst []byte, write func(to *jsonval.Buffer) error) ([]byte, error) {
	tb.Helper()
	l := new(allocs.Ledger)
	var to jsonval.Buffer
	to.Reset(l, 0)
	to.Append(dst)
	if err := write(&to); err != nil {
		to.Drop()
		stays(tb, what, l, 0)
		return nil, err
	}
	text, held, err := to.Take()
	stays(tb, what, l, held)
	return text, err
}

// readRequest returns the message that t reads of a request, as into does.
func readRequest(tb testing.TB, t *transcode.Transcoder, dst []byte, b *httprule.Binding, req *transcode.Request, limit int) ([]byte, error) {
	tb.Helper()
	return into(tb, "ReadRequest", dst, func(to *jsonval.Buffer) error { return t.ReadRequest(to, b, req, limit) })
}

// readResponse returns the message or the status that t reads of a response, as into
// does.
func readResponse(tb testing.TB, t *transcode.Transcoder, dst []byte, b *httprule.Binding, res *transcode.Response, limit int) (msg []byte, status *transcode.Status, err error) {
	tb.Helper()
	msg, err = into(tb, "ReadResponse", dst, func(to *jsonval.Buffer) (err error) {
		status, err = t.ReadResponse(to, b, res, limit)
		return err
	})
	return msg, status, err
}

// writeRequest returns the request that t writes for a message, and checks that
// nothing stays reserved but what the request says.
func writeRequest(tb testing.TB, t *transcode.Transcoder, m *descriptor.Method, msg []byte, limit int) (*httprule.Binding, *transcode.Request, error) {
	tb.Helper()
	l := new(allocs.Ledger)
	b, req, err := t.WriteRequest(l, m, msg, limit)
	held := int64(0)
	if req != nil {
		held = req.Held + req.Beside
	}
	stays(tb, "WriteRequest", l, held)
	return b, req, err
}

// writeResponse returns the response that t writes for a reply, as writeRequest does
// the request.
func writeResponse(tb testing.TB, t *transcode.Transcoder, b *httprule.Binding, msg []byte, limit int) (*transcode.Response, error) {
	tb.Helper()
	l := new(allocs.Ledger)
	res, err := t.WriteResponse(l, b, msg, limit)
	held := int64(0)
	if res != nil {
		held = res.Held
	}
	stays(tb, "WriteResponse", l, held)
	return res, err
}

// writeStatus returns the response that t writes for a status, as writeRequest does
// the request. No status is without one.
func writeStatus(tb testing.TB, t *transcode.Transcoder, s *transcode.Status, limit int) (res *transcode.Response, whole bool) {
	tb.Helper()
	l := new(allocs.Ledger)
	res, whole, err := t.WriteStatus(l, s, limit)
	if err != nil {
		tb.Errorf("WriteStatus() = %v", err)
		return new(transcode.Response), false
	}
	stays(tb, "WriteStatus", l, res.Held)
	return res, whole
}

// stays checks that want bytes stay reserved after what.
func stays(tb testing.TB, what string, l *allocs.Ledger, want int64) {
	tb.Helper()
	if l.Reserved != want {
		tb.Errorf("%s leaves %d bytes reserved, want %d", what, l.Reserved, want)
	}
}
