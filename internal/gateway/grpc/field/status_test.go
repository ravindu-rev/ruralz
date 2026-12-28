// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package field

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

func TestStatusFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   Status
		want http.Header
	}{
		{"ok", Status{}, http.Header{StatusCode: {"0"}}},
		{
			"message",
			Status{Code: transcode.NotFound, Message: "no cart é 100%\n"},
			http.Header{StatusCode: {"5"}, StatusMessage: {"no cart %C3%A9 100%25%0A"}},
		},
		{
			"details",
			Status{Code: transcode.Aborted, Message: "again", Details: []byte{8, 10, 255}},
			http.Header{StatusCode: {"10"}, StatusMessage: {"again"}, StatusDetails: {"CAr/"}},
		},
		{"beyond the codes", Status{Code: 77}, http.Header{StatusCode: {"77"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{StatusMessage: {"old"}, StatusDetails: {"b2xk"}}
			tc.in.Put(h)
			if !reflect.DeepEqual(h, tc.want) {
				t.Errorf("Put() = %q, want %q", h, tc.want)
			}
			got, ok := StatusOf(h)
			if !ok || !reflect.DeepEqual(got, tc.in) {
				t.Errorf("StatusOf() = %+v, %v, want %+v", got, ok, tc.in)
			}
			Strip(h)
			if len(h) != 0 {
				t.Errorf("Strip left %q", h)
			}
		})
	}
}

// TestStatusOfTranscoder: the status that a response of an HTTP API says goes into the
// fields with its details, and without any that repeat the code and the message.
func TestStatusOfTranscoder(t *testing.T) {
	st := &transcode.Status{Code: transcode.NotFound, Message: "no cart"}
	if got := Of(st); !reflect.DeepEqual(got, &Status{Code: transcode.NotFound, Message: "no cart"}) {
		t.Errorf("Of() = %+v without details", got)
	}
	st.Details = []transcode.Detail{{TypeURL: "a/t.Info", Value: []byte{8, 1}}, {TypeURL: "a/t.More"}}
	got := Of(st)
	if got.Code != st.Code || got.Message != st.Message || !reflect.DeepEqual(got.List(), st.Details) {
		t.Errorf("Of() = %+v with the details %+v, want %+v", got, got.List(), st)
	}
}

func TestStatusOf(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   http.Header
		want Status
		ok   bool
	}{
		{"none", http.Header{StatusMessage: {"text"}}, Status{}, false},
		{"no number", http.Header{StatusCode: {"NOT_FOUND"}}, Status{Code: transcode.Unknown}, true},
		{"negative", http.Header{StatusCode: {"-1"}}, Status{Code: transcode.Unknown}, true},
		{"open escape", http.Header{StatusCode: {"3"}, StatusMessage: {"50% of %zz %4"}}, Status{Code: transcode.InvalidArgument, Message: "50% of %zz %4"}, true},
		{"details that are no base64", http.Header{StatusCode: {"3"}, StatusDetails: {"!"}}, Status{Code: transcode.InvalidArgument}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := StatusOf(tc.in)
			if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("StatusOf(%q) = %+v, %v, want %+v, %v", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestStatusList(t *testing.T) {
	info := []byte{0x0a, 4, 'G', 'O', 'N', 'E'}
	first := append([]byte{0x0a, 3, 't', '/', 'E', 0x12, 6}, info...)
	whole := append(append([]byte{8, 5, 0x12, 2, 'n', 'o', 0x1a, byte(len(first))}, first...), 0x1a, 3, 0x0a, 1, 'u') //nolint:gosec // G115: a detail of a few bytes.
	for _, tc := range []struct {
		name string
		in   []byte
		want []transcode.Detail
	}{
		{"none", nil, nil},
		{"without a detail", []byte{8, 5}, nil},
		{"two", whole, []transcode.Detail{{TypeURL: "t/E", Value: info}, {TypeURL: "u"}}},
		{"an empty one", []byte{0x1a, 0}, []transcode.Detail{{}}},
		{"cut", whole[:len(whole)-1], nil},
		{"a detail that is no message", []byte{0x1a, 1, 0x0a}, nil},
		{"no message", []byte("no such cart"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (&Status{Details: tc.in}).List(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("List() = %q, want %q", got, tc.want)
			}
		})
	}
}

// FuzzStatus proves that a status reads back as it was written, and that no
// field of a peer breaks the reader.
func FuzzStatus(f *testing.F) {
	f.Add(uint32(5), "no cart é", []byte{8, 5}, "%C3%A9%")
	f.Fuzz(func(t *testing.T, code uint32, text string, details []byte, wire string) {
		h := http.Header{}
		in := Status{Code: transcode.Code(code), Message: text}
		if len(details) > 0 {
			in.Details = details
		}
		in.Put(h)
		if got, ok := StatusOf(h); !ok || !reflect.DeepEqual(got, in) {
			t.Fatalf("StatusOf(Put(%+v)) = %+v, %v", in, got, ok)
		}
		if v := h[StatusMessage]; len(v) > 0 && !isPrintable(v[0]) {
			t.Fatalf("escape(%q) = %q", text, v[0])
		}
		if got := unescape(escape(unescape(wire))); got != unescape(wire) {
			t.Fatalf("a message read from %q does not survive: %q", wire, got)
		}
		size := 0
		for _, d := range in.List() {
			size += len(d.TypeURL) + len(d.Value)
		}
		if size > len(details) {
			t.Fatalf("List() of %d bytes has %d bytes", len(details), size)
		}
	})
}
