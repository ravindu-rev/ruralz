// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// testKeyID is a well-formed key ID.
var testKeyID = "sha256:" + strings.Repeat("ab", 32)

func TestSignedRoundTrips(t *testing.T) {
	want := signed.Envelope{Payload: []byte(`{"a":1}`), KeyID: testKeyID, Signature: []byte{1, 2}}
	got, err := Envelopes(SignedList([]signed.Envelope{want}))
	if err != nil || len(got) != 1 || !bytes.Equal(got[0].Payload, want.Payload) || got[0].KeyID != want.KeyID || !bytes.Equal(got[0].Signature, want.Signature) {
		t.Errorf("Envelopes = %+v, %v, want %+v", got, err, want)
	}
	if SignedList(nil) != nil {
		t.Error("an empty list is not left unset")
	}
}

func TestEnvelopeRefusesMalformedObjects(t *testing.T) {
	good := func() *controlv1.Signed {
		return &controlv1.Signed{Payload: []byte("{}"), KeyId: testKeyID, Signature: []byte{1}}
	}
	cases := map[string]func(s *controlv1.Signed) *controlv1.Signed{
		"unset":              func(*controlv1.Signed) *controlv1.Signed { return nil },
		"no payload":         func(s *controlv1.Signed) *controlv1.Signed { s.Payload = nil; return s },
		"a payload over 1 M": func(s *controlv1.Signed) *controlv1.Signed { s.Payload = make([]byte, signed.MaxPayload+1); return s },
		"no key ID":          func(s *controlv1.Signed) *controlv1.Signed { s.KeyId = "key"; return s },
		"no signature":       func(s *controlv1.Signed) *controlv1.Signed { s.Signature = nil; return s },
	}
	for name, change := range cases {
		if _, err := Envelopes([]*controlv1.Signed{change(good())}); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: Envelopes = %v, want ErrMalformed", name, err)
		}
	}
}

func TestTimestamps(t *testing.T) {
	n := uint64(time.Date(2026, 12, 1, 0, 0, 0, 123456789, time.UTC).UnixNano())
	if got, err := Nanos(Timestamp(n)); err != nil || got != n {
		t.Errorf("Nanos(Timestamp(%d)) = %d, %v", n, got, err)
	}
	if got, err := Nanos(Timestamp(0)); err != nil || got != 0 || Timestamp(0) != nil {
		t.Errorf("no epoch = %d, %v, want unset and 0", got, err)
	}
	for name, ts := range map[string]*timestamppb.Timestamp{
		"before 1970": {Seconds: -1}, "nanos out of range": {Seconds: 1, Nanos: -1}, "seconds out of range": {Seconds: math.MaxInt64},
	} {
		if got, err := Nanos(ts); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: Nanos = %d, %v, want ErrMalformed", name, got, err)
		}
	}
}

func TestNonces(t *testing.T) {
	a, err := NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != NonceBytes || bytes.Equal(a, b) {
		t.Errorf("nonces %x and %x, want two different ones of %d bytes", a, b, NonceBytes)
	}
}

func TestTruncateDetail(t *testing.T) {
	long := strings.Repeat("é", MaxNackDetail)
	got := TruncateDetail(long)
	if len(got) > MaxNackDetail || len(got) < MaxNackDetail-3 || !utf8.ValidString(got) {
		t.Errorf("TruncateDetail kept %d bytes, valid %t; want up to %d at a character boundary", len(got), utf8.ValidString(got), MaxNackDetail)
	}
	if got := TruncateDetail("short"); got != "short" {
		t.Errorf("TruncateDetail = %q, want it unchanged", got)
	}
}

func TestBackoff(t *testing.T) {
	b := Backoff{Rand: func() float64 { return 0.5 }}
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
	for i, w := range want {
		if got := b.Next(); got != w {
			t.Errorf("wait %d = %s, want %s, half its bound", i, got, w)
		}
	}
	b.Reset()
	if got := b.Next(); got != want[0] {
		t.Errorf("the wait after Reset = %s, want %s", got, want[0])
	}
	var unseeded Backoff
	for range 100 {
		if d := unseeded.Next(); d < 0 || d >= RedialCap {
			t.Fatalf("Next = %s, want within [0, %s)", d, RedialCap)
		}
	}
}
