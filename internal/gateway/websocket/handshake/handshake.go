// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package handshake holds the header fields of the WebSocket opening
// handshake (RFC 6455 section 4) and of its permessage-deflate extension
// (RFC 7692), for both hops of a session: what the Node answers a client
// with, which internal/gateway/websocket writes, and what an attempt asks an
// Endpoint for and accepts, which internal/gateway/upstream does. It reads
// and writes fields only; the connection belongs to its callers.
package handshake

import (
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // G505: RFC 6455 section 4.2.2 fixes the hash, which proves that a server speaks WebSocket and protects nothing
	"encoding/base64"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strings"
)

// Field names of the handshake, in the canonical form of net/http.
const (
	FieldConnection = "Connection"
	FieldUpgrade    = "Upgrade"
	FieldKey        = "Sec-Websocket-Key"
	FieldVersion    = "Sec-Websocket-Version"
	FieldAccept     = "Sec-Websocket-Accept"
	FieldProtocol   = "Sec-Websocket-Protocol"
	FieldExtensions = "Sec-Websocket-Extensions"
)

// Values of the handshake's fields.
const (
	// Token is the protocol an Upgrade field names.
	Token = "websocket"
	// Upgrade is the option of the Connection field that goes with it.
	Upgrade = "Upgrade"
	// Version is the one version of the protocol there is.
	Version = "13"
	// Multiplexed is the subprotocol of a connection to an Endpoint that the
	// sessions of many clients share
	// (docs/architecture/07-multi-protocol.md "Multiplexing").
	Multiplexed = "ruralz.mux.v1"
	// GraphQL is the subprotocol of a connection whose messages are those of
	// GraphQL operations
	// (docs/architecture/07-multi-protocol.md "Subscriptions").
	GraphQL = "graphql-transport-ws"
	// GraphQLLegacy is that of the protocol before it, which some clients still
	// speak.
	GraphQLLegacy = "graphql-ws"
)

const (
	// guid is what RFC 6455 section 1.3 has a server append to the key.
	guid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	// keyBytes is the length of a key before its base64 encoding.
	keyBytes = 16
)

// Errors of Check.
var (
	errNotSwitched = errors.New("handshake: the 101 does not switch to websocket")
	errAccept      = errors.New("handshake: the 101 does not answer the key of the request")
	errProtocol    = errors.New("handshake: the 101 selects a subprotocol nobody offered")
	errUnspoken    = errors.New("handshake: the 101 does not select the subprotocol of the connection")
)

// NewKey returns the Sec-WebSocket-Key of one handshake: random, and used
// once.
func NewKey() string {
	var b [keyBytes]byte
	// Read never fails: it crashes the process instead.
	_, _ = rand.Read(b[:])
	return base64.StdEncoding.EncodeToString(b[:])
}

// ValidKey reports whether s is a Sec-WebSocket-Key: 16 bytes in base64.
func ValidKey(s string) bool {
	b, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(b) == keyBytes
}

// Accept returns the Sec-WebSocket-Accept that answers key.
func Accept(key string) string {
	h := sha1.Sum([]byte(key + guid)) //nolint:gosec // G401: RFC 6455 section 4.2.2 fixes the hash
	return base64.StdEncoding.EncodeToString(h[:])
}

// Tokens returns the members of the comma-separated list the field name of h
// holds, on any of its lines, without the empty ones. name is in canonical
// form.
func Tokens(h http.Header, name string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, line := range h[name] {
			for v := range members(line) {
				if !yield(v) {
					return
				}
			}
		}
	}
}

// members returns the members of the comma-separated list in line, without the empty ones.
func members(line string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for v := range strings.SplitSeq(line, ",") {
			if v = strings.TrimSpace(v); v != "" && !yield(v) {
				return
			}
		}
	}
}

// Has reports whether the list of the field name of h has token, in any
// case.
func Has(h http.Header, name, token string) bool {
	for v := range Tokens(h, name) {
		if strings.EqualFold(v, token) {
			return true
		}
	}
	return false
}

// Request is what one attempt asks an Endpoint for.
type Request struct {
	// Key is the attempt's own (NewKey).
	Key string
	// Deflate offers permessage-deflate.
	Deflate bool
	// Protocol is the one subprotocol the connection can have, which the
	// Endpoint has to select; "" leaves that to the client and the Endpoint.
	Protocol string
}

// Write puts the fields of r in h, the header section of the attempt's
// request, in the place of any that are there, and takes out every other
// extension: a hop agrees on its extensions for itself. The subprotocols
// stay as h offers them, unless r has one.
func (r Request) Write(h http.Header) {
	h[FieldConnection] = []string{Upgrade}
	h[FieldUpgrade] = []string{Token}
	h[FieldVersion] = []string{Version}
	h[FieldKey] = []string{r.Key}
	delete(h, FieldExtensions)
	if r.Deflate {
		h[FieldExtensions] = []string{Offer}
	}
	if r.Protocol != "" {
		h[FieldProtocol] = []string{r.Protocol}
	}
}

// Check checks answer, the header section of the 101 that answered r, whose
// request had the header section sent, as RFC 6455 section 4.1 has a client
// do. It returns the window bits what the Node sends may use when both sides
// agreed on permessage-deflate, and 0 when messages go uncompressed.
func (r Request) Check(sent, answer http.Header) (window int, err error) {
	if !Has(answer, FieldUpgrade, Token) || !Has(answer, FieldConnection, Upgrade) {
		return 0, errNotSwitched
	}
	if v := answer[FieldAccept]; len(v) != 1 || strings.TrimSpace(v[0]) != Accept(r.Key) {
		return 0, errAccept
	}
	if v := answer[FieldProtocol]; len(v) > 0 {
		// An empty value selects none.
		if p := strings.TrimSpace(v[0]); len(v) != 1 || p != "" && !Has(sent, FieldProtocol, p) {
			return 0, errProtocol
		}
	}
	if r.Protocol != "" && !Has(answer, FieldProtocol, r.Protocol) {
		return 0, errUnspoken
	}
	if window, err = agreed(answer, r.Deflate); err != nil {
		return 0, fmt.Errorf("handshake: the 101's extensions: %w", err)
	}
	return window, nil
}
