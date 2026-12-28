// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// codes returns every code of RFC 6455 section 7.4 and its registry, and the
// edges of the ranges between, with whether a close frame may carry it.
func codes() map[Code]bool {
	return map[Code]bool{
		0: false, 1: false, 999: false,
		1000: true, 1001: true, 1002: true, 1003: true,
		1004: false, 1005: false, 1006: false,
		1007: true, 1008: true, 1009: true, 1010: true, 1011: true, 1012: true, 1013: true, 1014: true,
		1015: false, 1016: false, 1100: false, 2000: false, 2999: false,
		3000: true, 3999: true, 4000: true, 4999: true,
		5000: false, 65535: false,
	}
}

// TestCloseCodesRead checks which codes a peer's close frame may carry: any
// other breaks the protocol.
func TestCloseCodesRead(t *testing.T) {
	for code, ok := range codes() {
		got, bad := readClose(wspeer.ClosePayload(int(code), "bye"))
		want, wantBad := Close{Code: code, Reason: "bye"}, Code(0)
		if !ok {
			want, wantBad = Close{}, CodeProtocol
		}
		if got != want || bad != wantBad {
			t.Errorf("a close with %d = %v and %d, want %v and %d", code, got, bad, want, wantBad)
		}
	}
	for _, tt := range []struct {
		name    string
		payload []byte
		want    Close
		bad     Code
	}{
		{"nothing", nil, Close{Code: CodeNoStatus}, 0},
		{"half a code", []byte{3}, Close{}, CodeProtocol},
		{"a code alone", wspeer.ClosePayload(1000, ""), Close{Code: CodeNormal}, 0},
		{"a reason that is not UTF-8", wspeer.ClosePayload(1000, "\xff"), Close{}, CodeInvalidData},
		{"the longest reason", wspeer.ClosePayload(4000, strings.Repeat("é", 61)+"."), Close{Code: 4000, Reason: strings.Repeat("é", 61) + "."}, 0},
	} {
		if got, bad := readClose(tt.payload); got != tt.want || bad != tt.bad {
			t.Errorf("a close with %s = %v and %d, want %v and %d", tt.name, got, bad, tt.want, tt.bad)
		}
	}
}

// TestCloseCodesWritten checks what the Node puts in a close frame: every code
// a frame may carry as it is, no payload for 1005, and 1011 in the place of any
// other, without the reason that went with it.
func TestCloseCodesWritten(t *testing.T) {
	for code, ok := range codes() {
		want := wspeer.ClosePayload(int(code), "bye")
		switch {
		case code == CodeNoStatus:
			want = nil
		case !ok:
			want = wspeer.ClosePayload(1011, "")
		}
		if got := (Close{Code: code, Reason: "bye"}).payload(); !bytes.Equal(got, want) {
			t.Errorf("the payload of %d = %q, want %q", code, got, want)
		}
	}
}

// TestCloseReasonFits checks a reason that no frame has room for, or that is no
// text: it is cut between two characters, and what is no character is replaced.
func TestCloseReasonFits(t *testing.T) {
	for _, tt := range []struct{ name, reason, want string }{
		{"as long as it may be", strings.Repeat("a", 123), strings.Repeat("a", 123)},
		{"a byte too long", strings.Repeat("a", 124), strings.Repeat("a", 123)},
		{"cut inside a character", strings.Repeat("a", 122) + "éa", strings.Repeat("a", 122)},
		{"cut behind a character", strings.Repeat("a", 121) + "éa", strings.Repeat("a", 121) + "é"},
		{"cut inside the last of four bytes", strings.Repeat("a", 120) + "\U0001f600", strings.Repeat("a", 120)},
		{"no text", "a\xffb", "a\ufffdb"},
	} {
		got := Close{Code: CodeGoingAway, Reason: tt.reason}.payload()
		if !bytes.Equal(got, wspeer.ClosePayload(1001, tt.want)) || len(got) > maxControl {
			t.Errorf("a reason %s = %q, want %q", tt.name, got, tt.want)
		}
		if back, bad := readClose(got); bad != 0 || back.Reason != tt.want {
			t.Errorf("a reason %s comes back as %v and %d", tt.name, back, bad)
		}
	}
}
