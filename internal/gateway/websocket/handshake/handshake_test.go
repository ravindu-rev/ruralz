// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handshake

import (
	"errors"
	"net/http"
	"slices"
	"testing"
)

func TestKey(t *testing.T) {
	a, b := NewKey(), NewKey()
	if !ValidKey(a) || !ValidKey(b) || a == b {
		t.Errorf("NewKey() = %q, then %q, want two valid keys", a, b)
	}
	for _, tt := range []struct {
		name, key string
		want      bool
	}{
		{"the key of RFC 6455", "dGhlIHNhbXBsZSBub25jZQ==", true},
		{"none", "", false},
		{"no base64", "not base64 at all!!!!!==", false},
		{"15 bytes", "dGhlIHNhbXBsZSBub25j", false},
		{"17 bytes", "dGhlIHNhbXBsZSBub25jZWU=", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := ValidKey(tt.key); got != tt.want {
				t.Errorf("ValidKey(%q) = %v, want %v", tt.key, got, tt.want)
			}
		})
	}
}

// TestAccept checks the example of RFC 6455 section 1.3.
func TestAccept(t *testing.T) {
	if got, want := Accept("dGhlIHNhbXBsZSBub25jZQ=="), "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="; got != want {
		t.Errorf("Accept() = %q, want %q", got, want)
	}
}

func TestTokens(t *testing.T) {
	h := http.Header{FieldProtocol: {"chat.v1, chat.v2", "", " ,chat.v3 "}}
	if got, want := slices.Collect(Tokens(h, FieldProtocol)), []string{"chat.v1", "chat.v2", "chat.v3"}; !slices.Equal(got, want) {
		t.Errorf("Tokens() = %q, want %q", got, want)
	}
	for v := range Tokens(h, FieldProtocol) {
		if v != "chat.v1" {
			t.Errorf("Tokens() goes on with %q after its reader stopped", v)
		}
		break
	}
	if !Has(h, FieldProtocol, "CHAT.V3") || Has(h, FieldProtocol, "chat.v4") || Has(h, FieldUpgrade, Token) {
		t.Errorf("Has() finds other tokens than those of %v", h)
	}
}

// TestRequestWrite checks that the fields of the attempt's own handshake
// replace those of the client's, whose extensions end at the Node.
func TestRequestWrite(t *testing.T) {
	client := func() http.Header {
		return http.Header{
			FieldKey: {"client", "twice"}, FieldVersion: {"8"}, FieldProtocol: {"chat.v1", "chat.v2"},
			FieldExtensions: {"permessage-deflate; client_max_window_bits", "x-other"}, "Cookie": {"a=b"},
		}
	}
	h := client()
	Request{Key: "own"}.Write(h)
	want := http.Header{
		FieldConnection: {"Upgrade"}, FieldUpgrade: {"websocket"}, FieldKey: {"own"}, FieldVersion: {"13"},
		FieldProtocol: {"chat.v1", "chat.v2"}, "Cookie": {"a=b"},
	}
	if !equal(h, want) {
		t.Errorf("Write() leaves %v, want %v", h, want)
	}
	h = client()
	Request{Key: "own", Deflate: true}.Write(h)
	want[FieldExtensions] = []string{"permessage-deflate; client_no_context_takeover; server_no_context_takeover; client_max_window_bits"}
	if !equal(h, want) {
		t.Errorf("Write() with compression leaves %v, want %v", h, want)
	}
}

func equal(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

// TestRequestCheck holds an Endpoint's 101 to RFC 6455 section 4.1 and to the
// extension the attempt offered.
func TestRequestCheck(t *testing.T) {
	const key = "dGhlIHNhbXBsZSBub25jZQ=="
	const fresh = "permessage-deflate; server_no_context_takeover"
	tests := []struct {
		name string
		// set replaces fields of a valid answer; nil takes the field out.
		set     map[string][]string
		deflate bool
		window  int
		err     error
	}{
		{name: "valid"},
		{name: "valid in other cases", set: map[string][]string{FieldUpgrade: {"WebSocket"}, FieldConnection: {"keep-alive, upgrade"}}},
		{name: "no Upgrade", set: map[string][]string{FieldUpgrade: nil}, err: errNotSwitched},
		{name: "another protocol", set: map[string][]string{FieldUpgrade: {"h2c"}}, err: errNotSwitched},
		{name: "no Connection", set: map[string][]string{FieldConnection: nil}, err: errNotSwitched},
		{name: "no Accept", set: map[string][]string{FieldAccept: nil}, err: errAccept},
		{name: "the Accept of another key", set: map[string][]string{FieldAccept: {Accept("other")}}, err: errAccept},
		{name: "two Accepts", set: map[string][]string{FieldAccept: {Accept(key), Accept(key)}}, err: errAccept},
		{name: "an offered subprotocol", set: map[string][]string{FieldProtocol: {"chat.v2"}}},
		{name: "an empty subprotocol", set: map[string][]string{FieldProtocol: {""}}},
		{name: "a subprotocol nobody offered", set: map[string][]string{FieldProtocol: {"chat.v3"}}, err: errProtocol},
		{name: "two subprotocols", set: map[string][]string{FieldProtocol: {"chat.v1", "chat.v2"}}, err: errProtocol},
		{name: "a list of subprotocols", set: map[string][]string{FieldProtocol: {"chat.v1, chat.v2"}}, err: errProtocol},
		{name: "compression nobody offered", set: map[string][]string{FieldExtensions: {fresh}}, err: errUnasked},
		{name: "compression not taken", deflate: true},
		{name: "compression", set: map[string][]string{FieldExtensions: {fresh}}, deflate: true, window: 15},
		{name: "compression with every parameter", set: map[string][]string{FieldExtensions: {
			fresh + "; client_no_context_takeover; server_max_window_bits=10; client_max_window_bits=9",
		}}, deflate: true, window: 9},
		{name: "a quoted window", set: map[string][]string{FieldExtensions: {fresh + `; client_max_window_bits="12"`}}, deflate: true, window: 12},
		{name: "a context kept between messages", set: map[string][]string{FieldExtensions: {"permessage-deflate"}}, deflate: true, err: errTakeover},
		{name: "a window without a value", set: map[string][]string{FieldExtensions: {fresh + "; client_max_window_bits"}}, deflate: true, err: errValue},
		{name: "a window too large", set: map[string][]string{FieldExtensions: {fresh + "; client_max_window_bits=16"}}, deflate: true, err: errValue},
		{name: "a parameter twice", set: map[string][]string{FieldExtensions: {fresh + "; server_no_context_takeover"}}, deflate: true, err: errRepeated},
		{name: "an unknown parameter", set: map[string][]string{FieldExtensions: {fresh + "; x"}}, deflate: true, err: errUnknown},
		{name: "another extension", set: map[string][]string{FieldExtensions: {"x-other"}}, deflate: true, err: errUnasked},
		{name: "compression twice", set: map[string][]string{FieldExtensions: {fresh, fresh}}, deflate: true, err: errUnasked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sent := http.Header{FieldProtocol: {"chat.v1, chat.v2"}}
			answer := http.Header{FieldConnection: {"Upgrade"}, FieldUpgrade: {"websocket"}, FieldAccept: {Accept(key)}}
			for k, v := range tt.set {
				if v == nil {
					delete(answer, k)
				} else {
					answer[k] = v
				}
			}
			window, err := Request{Key: key, Deflate: tt.deflate}.Check(sent, answer)
			if window != tt.window || !errors.Is(err, tt.err) {
				t.Errorf("Check() = %d, %v, want %d, %v", window, err, tt.window, tt.err)
			}
		})
	}
}

// TestRequestOfASharedConnection checks the handshake of a connection that has one
// subprotocol: it offers that alone, whatever is there, and an Endpoint that does not
// select it has not opened the connection.
func TestRequestOfASharedConnection(t *testing.T) {
	r := Request{Key: "dGhlIHNhbXBsZSBub25jZQ==", Protocol: Multiplexed}
	sent := http.Header{FieldProtocol: {"chat.v1", "chat.v2"}}
	r.Write(sent)
	if want := []string{"ruralz.mux.v1"}; !slices.Equal(sent[FieldProtocol], want) {
		t.Fatalf("Write() offers %q, want %q", sent[FieldProtocol], want)
	}
	for _, tt := range []struct {
		name   string
		answer []string
		err    error
	}{
		{name: "selected", answer: []string{"ruralz.mux.v1"}},
		{name: "not selected", err: errUnspoken},
		{name: "an empty selection", answer: []string{""}, err: errUnspoken},
		{name: "another one", answer: []string{"chat.v1"}, err: errProtocol},
		{name: "beside another one", answer: []string{"ruralz.mux.v1, chat.v1"}, err: errProtocol},
		{name: "twice", answer: []string{"ruralz.mux.v1", "ruralz.mux.v1"}, err: errProtocol},
	} {
		t.Run(tt.name, func(t *testing.T) {
			answer := http.Header{FieldConnection: {"Upgrade"}, FieldUpgrade: {"websocket"}, FieldAccept: {Accept(r.Key)}}
			if tt.answer != nil {
				answer[FieldProtocol] = tt.answer
			}
			if _, err := r.Check(sent, answer); !errors.Is(err, tt.err) {
				t.Errorf("Check() = %v, want %v", err, tt.err)
			}
		})
	}
}

// TestAnswer checks what the Node answers the offers of a client with.
func TestAnswer(t *testing.T) {
	const plain = "permessage-deflate; server_no_context_takeover; client_no_context_takeover"
	tests := []struct {
		name   string
		offers []string
		want   string
		window int
	}{
		{"none", nil, "", 0},
		{"another extension", []string{"x-webkit-deflate-frame, bbf-usp-protocol"}, "", 0},
		{"a browser's", []string{"permessage-deflate; client_max_window_bits"}, plain, 15},
		{"behind another extension", []string{"x-other", "permessage-deflate"}, plain, 15},
		{"every parameter", []string{"Permessage-Deflate; server_no_context_takeover; client_no_context_takeover; client_max_window_bits=10; server_max_window_bits=9"}, plain + "; server_max_window_bits=9", 9},
		{"a quoted window", []string{`permessage-deflate; server_max_window_bits="8"`}, plain + "; server_max_window_bits=8", 8},
		{"the first one the Node can serve", []string{"permessage-deflate; server_max_window_bits=7, permessage-deflate; server_max_window_bits=11, permessage-deflate"}, plain + "; server_max_window_bits=11", 11},
		{"a window without a value", []string{"permessage-deflate; server_max_window_bits"}, "", 0},
		{"a window with a leading zero", []string{"permessage-deflate; server_max_window_bits=09"}, "", 0},
		{"a window that is no number", []string{"permessage-deflate; client_max_window_bits=1x"}, "", 0},
		{"an empty window", []string{"permessage-deflate; client_max_window_bits="}, "", 0},
		{"a switch with a value", []string{"permessage-deflate; server_no_context_takeover=1"}, "", 0},
		{"a parameter twice", []string{"permessage-deflate; client_max_window_bits; client_max_window_bits"}, "", 0},
		{"an unknown parameter", []string{"permessage-deflate; mem_level=8"}, "", 0},
		{"an empty parameter", []string{"permessage-deflate;"}, "", 0},
		{"a quoted comma", []string{`x-other; v="a, permessage-deflate; \", b", permessage-deflate`}, plain, 15},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, window := Answer(http.Header{FieldExtensions: tt.offers})
			if got != tt.want || window != tt.window {
				t.Errorf("Answer(%q) = %q, %d, want %q, %d", tt.offers, got, window, tt.want, tt.window)
			}
		})
	}
}

// TestOfferIsAnswered checks that the Node takes its own offer, so two Nodes
// in a row compress.
func TestOfferIsAnswered(t *testing.T) {
	got, window := Answer(http.Header{FieldExtensions: {Offer}})
	if window != MaxWindow {
		t.Fatalf("Answer(Offer) = %q, %d", got, window)
	}
	if w, err := agreed(http.Header{FieldExtensions: {got}}, true); w != MaxWindow || err != nil {
		t.Errorf("agreed(%q) = %d, %v, want %d", got, w, err, MaxWindow)
	}
}
