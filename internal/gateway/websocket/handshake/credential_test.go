// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handshake

import (
	"net/http"
	"reflect"
	"slices"
	"testing"
)

// TestTakeCredentials covers what docs/architecture/08-security-and-identity.md
// "Credentials of a page that opens a WebSocket" has the Node take out of the list of
// subprotocols: every credential on every line, and nothing else.
func TestTakeCredentials(t *testing.T) {
	for _, tt := range []struct {
		name string
		// lines are those of the field, none without it, and left what is left of them.
		lines, left, want []string
	}{
		{name: "no field"},
		{name: "no credential", lines: []string{"chat.v2 ,,chat.v1", "", "chat.v0"}, left: []string{"chat.v2 ,,chat.v1", "", "chat.v0"}},
		{name: "one alone", lines: []string{"ruralz.credential.azE"}, want: []string{"azE"}},
		{name: "one at the end", lines: []string{"chat.v2, ruralz.credential.azE"}, left: []string{"chat.v2"}, want: []string{"azE"}},
		{name: "one in the middle", lines: []string{"chat.v2,ruralz.credential.azE ,chat.v1"}, left: []string{"chat.v2, chat.v1"}, want: []string{"azE"}},
		{name: "one on a line of its own", lines: []string{"chat.v2 ,chat.v1", "ruralz.credential.azE", "chat.v0"}, left: []string{"chat.v2 ,chat.v1", "chat.v0"}, want: []string{"azE"}},
		{name: "several", lines: []string{"ruralz.credential.azE, ruralz.credential.azI", "chat.v2, ruralz.credential.azE"}, left: []string{"chat.v2"}, want: []string{"azE", "azI", "azE"}},
		{name: "one without a value", lines: []string{"ruralz.credential., chat.v2"}, left: []string{"chat.v2"}, want: []string{""}},
		{name: "one in capitals", lines: []string{"chat.v2, Ruralz.CREDENTIAL.azE"}, left: []string{"chat.v2"}, want: []string{"azE"}},
		{name: "one that is no base64url", lines: []string{"ruralz.credential.a b=, chat.v2"}, left: []string{"chat.v2"}, want: []string{"a b="}},
		{name: "names like it", lines: []string{"ruralz.credential, ruralz.credentials.v1, x.ruralz.credential.v1"}, left: []string{"ruralz.credential, ruralz.credentials.v1, x.ruralz.credential.v1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, want := http.Header{FieldKey: {"k"}}, http.Header{FieldKey: {"k"}}
			if tt.lines != nil {
				h[FieldProtocol] = slices.Clone(tt.lines)
			}
			if tt.left != nil {
				want[FieldProtocol] = tt.left
			}
			if got := TakeCredentials(h); !slices.Equal(got, tt.want) {
				t.Errorf("TakeCredentials() = %q, want %q", got, tt.want)
			}
			if !reflect.DeepEqual(h, want) {
				t.Errorf("the header section has %q left, want %q", h, want)
			}
		})
	}
	// The lines of a request are parts of one array of net/http.
	all := []string{"chat.v2, ruralz.credential.azE", "gzip"}
	TakeCredentials(http.Header{FieldProtocol: all[:1]})
	if !slices.Equal(all, []string{"chat.v2, ruralz.credential.azE", "gzip"}) {
		t.Errorf("TakeCredentials() writes to the lines that it was given: %q", all)
	}
}
