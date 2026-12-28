// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handshake

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// The permessage-deflate extension and its parameters (RFC 7692 section 7).
const (
	extension        = "permessage-deflate"
	serverNoTakeover = "server_no_context_takeover"
	clientNoTakeover = "client_no_context_takeover"
	serverWindow     = "server_max_window_bits"
	clientWindow     = "client_max_window_bits"
)

const (
	// Offer is the extension as an attempt offers it: no side keeps a window
	// between messages, and the Node takes any window the Endpoint asks of
	// it.
	Offer = extension + "; " + clientNoTakeover + "; " + serverNoTakeover + "; " + clientWindow
	// MaxWindow is the largest window of DEFLATE, in bits, which a side uses
	// that the handshake sets no other for.
	MaxWindow = 15
	minWindow = 8
)

// parameter is one parameter of an offer or an answer.
type parameter struct {
	name, value string
	hasValue    bool
}

// split cuts s at every sep outside a quoted string.
func split(s string, sep byte) []string {
	var out []string
	quoted, from := false, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case c == sep && !quoted:
			out, from = append(out, s[from:i]), i+1
		}
	}
	return append(out, s[from:])
}

// extensions calls f with the name and parameters of each extension h lists,
// until f returns false.
func extensions(h http.Header, f func(name string, params []parameter) bool) {
	for _, line := range h[FieldExtensions] {
		for _, ext := range split(line, ',') {
			parts := split(ext, ';')
			name := strings.ToLower(strings.TrimSpace(parts[0]))
			if name == "" && len(parts) == 1 {
				continue
			}
			params := make([]parameter, 0, len(parts)-1)
			for _, p := range parts[1:] {
				n, v, has := strings.Cut(p, "=")
				v = strings.TrimSpace(v)
				if len(v) > 1 && v[0] == '"' && v[len(v)-1] == '"' {
					v = v[1 : len(v)-1]
				}
				params = append(params, parameter{name: strings.ToLower(strings.TrimSpace(n)), value: v, hasValue: has})
			}
			if !f(name, params) {
				return
			}
		}
	}
}

// settings are the parameters of one permessage-deflate offer or answer.
type settings struct {
	// serverFresh and clientFresh say that the side keeps no window between
	// two messages.
	serverFresh, clientFresh bool
	// hasServer and hasClient say that the window of the side is limited, to
	// server and client bits; a limit without a value is 0.
	hasServer, hasClient bool
	server, client       int
}

// Errors of read.
var (
	errRepeated = errors.New("a parameter of permessage-deflate twice")
	errValue    = errors.New("a value permessage-deflate does not define")
	errUnknown  = errors.New("a parameter permessage-deflate does not define")
)

// read reads the parameters of a permessage-deflate offer or answer: each
// once, with a value where the extension defines one.
func read(params []parameter) (settings, error) {
	var s settings
	for _, p := range params {
		var there *bool
		switch p.name {
		case serverNoTakeover:
			there = &s.serverFresh
		case clientNoTakeover:
			there = &s.clientFresh
		case serverWindow:
			there = &s.hasServer
		case clientWindow:
			there = &s.hasClient
		default:
			return s, fmt.Errorf("%w: %q", errUnknown, p.name)
		}
		if *there {
			return s, fmt.Errorf("%w: %s", errRepeated, p.name)
		}
		*there = true
		window := p.name == serverWindow || p.name == clientWindow
		if !p.hasValue {
			if p.name == serverWindow {
				return s, fmt.Errorf("%w: %s without one", errValue, p.name)
			}
			continue
		}
		bits, ok := windowBits(p.value)
		if !window || !ok {
			return s, fmt.Errorf("%w: %s=%q", errValue, p.name, p.value)
		}
		if p.name == serverWindow {
			s.server = bits
		} else {
			s.client = bits
		}
	}
	return s, nil
}

// windowBits reads the value of a window parameter: a decimal number from 8
// to 15 without leading zeros.
func windowBits(v string) (int, bool) {
	n := 0
	for i := range len(v) {
		if v[i] < '0' || v[i] > '9' || len(v) > 2 {
			return 0, false
		}
		n = 10*n + int(v[i]-'0')
	}
	return n, n >= minWindow && n <= MaxWindow && v[0] != '0'
}

// Answer returns the permessage-deflate answer of a server to the offers of
// h, the header section of a client's handshake: the first one it can serve,
// as the client prefers them (RFC 7692 section 5.1), without context takeover
// on either side, and the window bits what the Node sends may use. Without an
// offer it can serve, the answer is "" and messages go uncompressed. Every
// other extension is dropped.
func Answer(h http.Header) (answer string, window int) {
	extensions(h, func(name string, params []parameter) bool {
		if name != extension {
			return true
		}
		s, err := read(params)
		if err != nil {
			return true
		}
		answer, window = extension+"; "+serverNoTakeover+"; "+clientNoTakeover, MaxWindow
		if s.hasServer {
			window = s.server
			answer += fmt.Sprintf("; %s=%d", serverWindow, window)
		}
		return false
	})
	return answer, window
}

// Errors of agreed.
var (
	errUnasked  = errors.New("an extension nobody offered")
	errTakeover = errors.New("permessage-deflate with a context kept between messages")
)

// agreed returns the window bits what a client sends may use after answer,
// the header section of a server's 101, when that takes the client's Offer; 0
// for one that takes no extension. offered says that the client made the
// Offer.
func agreed(answer http.Header, offered bool) (window int, err error) {
	extensions(answer, func(name string, params []parameter) bool {
		if name != extension || !offered || window != 0 {
			err = fmt.Errorf("%w: %q", errUnasked, name)
			return false
		}
		var s settings
		if s, err = read(params); err != nil {
			return false
		}
		switch {
		case !s.serverFresh:
			err = errTakeover
		case !s.hasClient:
			window = MaxWindow
		case s.client == 0:
			err = fmt.Errorf("%w: %s without one", errValue, clientWindow)
		default:
			window = s.client
		}
		return err == nil
	})
	if err != nil {
		return 0, err
	}
	return window, nil
}
