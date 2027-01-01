// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
)

// TestRead covers where an auth Policy finds its credential
// (docs/architecture/08-security-and-identity.md "Credentials of a page that opens a
// WebSocket"): in its field, or, with nothing there, in the one subprotocol that carries
// one, and what refuses a request with neither, with two, or with one that nobody can
// read.
func TestRead(t *testing.T) {
	const field = "X-Api-Key"
	// The base64url text of "k1", and of bytes that no header field can hold and that the
	// standard alphabet spells with + and /.
	const k1, raw = "azE", "-_8A"
	for _, tt := range []struct {
		name string
		h    http.Header
		page []string
		want Credential
	}{
		{name: "none", want: Credential{Code: CodeMissing}},
		{name: "an empty field", h: http.Header{field: {""}}, want: Credential{Code: CodeMissing}},
		{name: "the field", h: http.Header{field: {"f1"}}, want: Credential{Value: "f1"}},
		{name: "two lines", h: http.Header{field: {"f1"}, "x-api-key": {"f2"}}, want: Credential{Code: CodeInvalid}},
		{name: "two empty lines", h: http.Header{field: {"", ""}}, page: []string{k1}, want: Credential{Code: CodeInvalid}},
		{name: "one of a page", page: []string{k1}, want: Credential{Value: "k1", Page: true}},
		{name: "any bytes of a page", page: []string{raw}, want: Credential{Value: "\xfb\xff\x00", Page: true}},
		{name: "one of a page and an empty field", h: http.Header{field: {""}}, page: []string{k1}, want: Credential{Value: "k1", Page: true}},
		{name: "one of a page and another field", h: http.Header{"Authorization": {"Bearer t"}}, page: []string{k1}, want: Credential{Value: "k1", Page: true}},
		{name: "one of a page beside the field", h: http.Header{field: {"f1"}}, page: []string{k1}, want: Credential{Value: "f1"}},
		{name: "two of a page beside the field", h: http.Header{field: {"f1"}}, page: []string{k1, k1}, want: Credential{Value: "f1"}},
		{name: "two of a page", page: []string{k1, k1}, want: Credential{Code: CodeInvalid}},
		{name: "one of a page without a value", page: []string{""}, want: Credential{Code: CodeInvalid}},
		{name: "one of a page with padding", page: []string{k1 + "="}, want: Credential{Code: CodeInvalid}},
		{name: "one of a page in the standard alphabet", page: []string{"+/8A"}, want: Credential{Code: CodeInvalid}},
		{name: "one of a page with bits left over", page: []string{"azF"}, want: Credential{Code: CodeInvalid}},
		{name: "one of a page that is cut off", page: []string{"azEaz"}, want: Credential{Code: CodeInvalid}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x := &filtertest.Exchange{Hdr: tt.h, ReceivedV: filter.Received{Upgrade: true, PageCredentials: tt.page}}
			if got := Read(x, field); got != tt.want {
				t.Errorf("Read() = %+v, want %+v", got, tt.want)
			}
		})
	}
	x := &filtertest.Exchange{Hdr: http.Header{field: {"f1"}, "Accept": {"*/*"}}}
	if a := testing.AllocsPerRun(100, func() { Read(x, field) }); a != 0 {
		t.Errorf("Read() allocates %v times for a field", a)
	}
}
