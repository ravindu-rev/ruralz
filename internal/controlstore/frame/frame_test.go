// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package frame

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// header is a test header.
type header struct {
	Kind string `json:"kind"`
	Size int    `json:"size"`
}

// TestHeaders round-trips headers and refuses malformed ones.
func TestHeaders(t *testing.T) {
	var b bytes.Buffer
	want := header{Kind: "object", Size: 7}
	if err := WriteHeader(&b, want); err != nil {
		t.Fatal(err)
	}
	var got header
	if err := ReadHeader(&b, &got); err != nil || got != want {
		t.Errorf("ReadHeader = %+v, %v, want %+v", got, err, want)
	}
	if err := WriteHeader(&b, strings.Repeat("x", MaxHeader)); !errors.Is(err, ErrMalformed) {
		t.Errorf("WriteHeader of an oversized header = %v, want ErrMalformed", err)
	}
	for name, raw := range map[string][]byte{
		"zero length":   {0, 0, 0, 0},
		"too long":      binary.BigEndian.AppendUint32(nil, MaxHeader+1),
		"unknown field": append(binary.BigEndian.AppendUint32(nil, 11), []byte(`{"bogus":1}`)...),
		"truncated":     append(binary.BigEndian.AppendUint32(nil, 50), []byte(`{}`)...),
	} {
		if err := ReadHeader(bytes.NewReader(raw), &got); err == nil {
			t.Errorf("%s: ReadHeader accepted", name)
		}
	}
}
