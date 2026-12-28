// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// split returns the parts of the message that data encodes, and checks that nothing is
// reserved but what they say.
func split(tb testing.TB, c *message.Codec, s *message.Shape, data []byte, limit int) (*message.Parts, error) {
	tb.Helper()
	l := new(allocs.Ledger)
	parts, err := c.Split(l, s, data, limit)
	held := int64(0)
	if parts != nil {
		held = parts.Held + parts.Beside
		parts.Held, parts.Beside = 0, 0
	}
	stays(tb, "Split", l, held)
	return parts, err
}

// boundValues returns the values for the path, as split does the parts.
func boundValues(tb testing.TB, c *message.Codec, s *message.Shape, data []byte, longest, limit int) ([]message.PathValue, error) {
	tb.Helper()
	l := new(allocs.Ledger)
	values, held, err := c.PathValues(l, s, data, longest, limit)
	stays(tb, "PathValues", l, held)
	return values, err
}

// rawBody returns the content of a google.api.HttpBody, as split does the parts.
func rawBody(tb testing.TB, c *message.Codec, m *descriptor.Message, f *descriptor.Field, data []byte, limit int) (string, []byte, error) {
	tb.Helper()
	l := new(allocs.Ledger)
	contentType, body, err := c.RawBody(l, m, f, data, limit)
	stays(tb, "RawBody", l, sizeOf(contentType))
	return contentType, body, err
}

// newBuilder returns a Builder that the end of the test drops, which has to leave
// nothing reserved.
func newBuilder(tb testing.TB, c *message.Codec, s *message.Shape, limit int) *message.Builder {
	tb.Helper()
	l := new(allocs.Ledger)
	b := c.NewBuilder(l, s, limit)
	tb.Cleanup(func() {
		b.Drop()
		stays(tb, "a Builder", l, 0)
	})
	return b
}

// stays checks that want bytes stay reserved after what.
func stays(tb testing.TB, what string, l *allocs.Ledger, want int64) {
	tb.Helper()
	if l.Reserved != want {
		tb.Errorf("%s leaves %d bytes reserved, want %d", what, l.Reserved, want)
	}
}

// sizeOf returns the size of the memory that holds s.
func sizeOf(s string) int64 { return jsonval.StringSize(int64(len(s))) }
