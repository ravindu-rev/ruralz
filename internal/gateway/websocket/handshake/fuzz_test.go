// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handshake

import (
	"fmt"
	"net/http"
	"testing"
)

// FuzzExtensions: whatever a client offers, the answer is permessage-deflate as
// the Node speaks it, or none, and one the Node would take from an Endpoint;
// whatever an Endpoint answers, the Node takes nothing it did not offer; and a
// window is one DEFLATE has.
func FuzzExtensions(f *testing.F) {
	for _, s := range []string{
		"",
		Offer,
		"permessage-deflate",
		"permessage-deflate; client_max_window_bits; server_max_window_bits=10",
		`Permessage-Deflate ; Server_No_Context_Takeover ;client_max_window_bits = "9"`,
		"permessage-deflate; server_max_window_bits=16, permessage-deflate; server_max_window_bits=8",
		"permessage-deflate; server_max_window_bits, permessage-deflate; server_no_context_takeover=1",
		"permessage-deflate; client_no_context_takeover; client_no_context_takeover",
		"permessage-deflate; server_no_context_takeover; client_max_window_bits=08",
		"permessage-deflate; server_no_context_takeover, permessage-deflate; server_no_context_takeover",
		`x-other; a="b, permessage-deflate; c\", permessage-deflate", permessage-deflate;`,
		`x-other; a="unended, permessage-deflate`,
		",, ;, =;=, permessage-deflate; =",
	} {
		f.Add(s, s, true)
		f.Add(Offer, s, false)
	}
	f.Fuzz(func(t *testing.T, offers, answer string, offered bool) {
		said, window := Answer(http.Header{FieldExtensions: {offers}})
		plain := "permessage-deflate; server_no_context_takeover; client_no_context_takeover"
		ok := said == fmt.Sprintf("%s; server_max_window_bits=%d", plain, window)
		switch window {
		case 0:
			ok = said == ""
		case MaxWindow:
			// The client may have asked for it, or for no other.
			ok = ok || said == plain
		}
		if !ok {
			t.Errorf("Answer(%q) = %q with a window of %d", offers, said, window)
		}
		if window != 0 {
			checkWindow(t, window)
			if got, err := agreed(http.Header{FieldExtensions: {said}}, true); err != nil || got != MaxWindow {
				t.Errorf("agreed(%q) = %d, %v for an answer of the Node", said, got, err)
			}
		}

		window, err := agreed(http.Header{FieldExtensions: {answer}}, offered)
		switch {
		case window == 0:
		case err != nil || !offered:
			t.Errorf("agreed(%q, %t) = %d, %v", answer, offered, window, err)
		default:
			checkWindow(t, window)
		}
	})
}

// checkWindow fails for a window DEFLATE does not have.
func checkWindow(t *testing.T, bits int) {
	t.Helper()
	if bits < 8 || bits > 15 {
		t.Errorf("a window of %d bits", bits)
	}
}
