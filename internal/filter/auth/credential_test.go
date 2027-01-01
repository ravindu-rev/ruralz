// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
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
		{name: "one of a page", page: []string{k1}, want: Credential{Value: "k1", Bare: true}},
		{name: "any bytes of a page", page: []string{raw}, want: Credential{Value: "\xfb\xff\x00", Bare: true}},
		{name: "one of a page and an empty field", h: http.Header{field: {""}}, page: []string{k1}, want: Credential{Value: "k1", Bare: true}},
		{name: "one of a page and another field", h: http.Header{"Authorization": {"Bearer t"}}, page: []string{k1}, want: Credential{Value: "k1", Bare: true}},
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

// TestReadOfADevice covers the credential in the CONNECT of a device
// (docs/architecture/08-security-and-identity.md "Credentials of a device"): the password, in any
// bytes and without the name of a scheme, and none where that is empty.
func TestReadOfADevice(t *testing.T) {
	const field = "X-Api-Key"
	for _, tt := range []struct {
		name string
		sent filter.Connect
		want Credential
	}{
		{name: "nothing", want: Credential{Code: CodeMissing}},
		{name: "a user name alone", sent: filter.Connect{UserName: "u"}, want: Credential{Code: CodeMissing}},
		{name: "a password", sent: filter.Connect{Password: "k1"}, want: Credential{Value: "k1", Bare: true}},
		{name: "both", sent: filter.Connect{UserName: "u", Password: "k1"}, want: Credential{Value: "k1", Bare: true}},
		{name: "a password that is no UTF-8", sent: filter.Connect{Password: "\xff\x00"}, want: Credential{Value: "\xff\x00", Bare: true}},
		{name: "what a page would send", sent: filter.Connect{Password: "azE"}, want: Credential{Value: "azE", Bare: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x := &filtertest.Exchange{ReceivedV: filter.Received{Connect: &tt.sent}}
			if tt.want.Code == "" {
				tt.want.Connect = &tt.sent
			}
			if got := Read(x, field); got != tt.want {
				t.Errorf("Read() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestStanding covers what the credential index says of a device whose credential a Filter took
// before (docs/architecture/07-multi-protocol.md "Life of a connection").
func TestStanding(t *testing.T) {
	acme, globex := &expr.Consumer{Name: "acme"}, &expr.Consumer{Name: "globex"}
	for _, tt := range []struct {
		name      string
		c         *expr.Consumer
		ambiguous bool
		was       string
		want      filter.Standing
	}{
		{"the same Consumer", acme, false, NameOf(acme), filter.Kept},
		{"none as before", nil, false, NameOf(nil), filter.Kept},
		{"another Consumer", globex, false, NameOf(acme), filter.Rebound},
		{"none any more", nil, false, NameOf(acme), filter.Rebound},
		{"one for the first time", acme, false, NameOf(nil), filter.Rebound},
		{"two Consumers", nil, true, NameOf(acme), filter.Withdrawn},
		{"two where there was none", nil, true, NameOf(nil), filter.Withdrawn},
	} {
		if got := Standing(tt.c, tt.ambiguous, tt.was); got != tt.want {
			t.Errorf("Standing of %s = %v, want %v", tt.name, got, tt.want)
		}
	}
}
