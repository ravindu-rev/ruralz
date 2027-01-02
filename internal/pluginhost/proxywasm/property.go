// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import (
	"encoding/binary"
	"strings"
	"time"
)

// SplitPath returns the segments of a property path, which a filter writes with
// a NUL byte between them. One NUL byte behind the last is no segment.
func SplitPath(path string) []string {
	path = strings.TrimSuffix(path, "\x00")
	if path == "" {
		return nil
	}
	return strings.Split(path, "\x00")
}

// Integer returns the value of a property that is a number: 64 bits, little
// endian.
func Integer(n int64) []byte {
	return binary.LittleEndian.AppendUint64(nil, uint64(n)) //nolint:gosec // G115: a number travels as its bits.
}

// Timestamp returns the value of a property that is a time: the nanoseconds since
// the start of 1970.
func Timestamp(t time.Time) []byte { return Integer(t.UnixNano()) }

// Duration returns the value of a property that is a length of time, in
// nanoseconds.
func Duration(d time.Duration) []byte { return Integer(int64(d)) }

// Fields returns the value of a property that is a header map.
func Fields(fields []Field) []byte {
	return AppendFields(make([]byte, 0, SizeOf(fields)), fields)
}
