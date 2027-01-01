// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// TestDigestReader: the digest of what was read is that of the bytes in one
// piece, however they arrive.
func TestDigestReader(t *testing.T) {
	const data = "content that arrives in pieces"
	r := NewDigestReader(io.MultiReader(strings.NewReader(data[:7]), strings.NewReader(data[7:])))
	got, err := io.ReadAll(r)
	if err != nil || string(got) != data {
		t.Fatalf("read %q, %v", got, err)
	}
	if d := r.Digest(); d != Sum([]byte(data)) {
		t.Errorf("Digest() = %s, want %s", d, Sum([]byte(data)))
	}
}

// TestObjectHeaderValidate: a header announces only what Object.Validate
// would take, so no reader starts on bytes it must refuse.
func TestObjectHeaderValidate(t *testing.T) {
	o := Object{Kind: KindDiff, Format: "test.v1", Data: []byte("diff")}
	if h := o.Header(); h != (ObjectHeader{Kind: KindDiff, Format: "test.v1", Size: 4}) || h.Validate() != nil {
		t.Errorf("Header() = %+v, %v", h, h.Validate())
	}
	for name, h := range map[string]ObjectHeader{
		"a negative size":          {Kind: KindDiff, Format: "test.v1", Size: -1},
		"no kind":                  {Format: "test.v1"},
		"no format":                {Kind: KindDiff},
		"an audit segment too big": {Kind: KindAuditSegment, Format: "test.v1", Size: MaxAuditSegmentBytes + 1},
	} {
		if err := h.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Validate() = %v, want ErrInvalid", name, err)
		}
	}
}
