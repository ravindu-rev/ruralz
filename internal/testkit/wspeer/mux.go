// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package wspeer

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// Multiplexed is the subprotocol of a connection that the sessions of many clients
// share (docs/architecture/07-multi-protocol.md "Multiplexing").
const Multiplexed = "ruralz.mux.v1"

// The types of an Envelope.
const (
	OpenEnvelope    = "open"
	MessageEnvelope = "message"
	CloseEnvelope   = "close"
)

// Envelope is an envelope of Multiplexed as it was read, with the zero value for a
// member that it does not have.
type Envelope struct {
	Type        string         `json:"type"`
	Session     string         `json:"session"`
	Route       string         `json:"route"`
	Consumer    *string        `json:"consumer"`
	Claims      map[string]any `json:"claims"`
	Path        string         `json:"path"`
	Subprotocol *string        `json:"subprotocol"`
	Data        string         `json:"data"`
	Binary      bool           `json:"binary"`
	Code        int            `json:"code"`
	Reason      string         `json:"reason"`
}

// Mux is an Upstream that speaks Multiplexed on the connection of its Peer: the server
// of every session that the Node opens on it, which the test plays. It reads an envelope
// with encoding/json and writes one out member by member, so that no mistake of the
// Node's own codec hides in the test.
type Mux struct{ *Peer }

// Envelope reads the next message, which has to be one envelope in text, without a
// member that no envelope has. One that opens a session has all of its members.
func (m Mux) Envelope() Envelope {
	m.tb.Helper()
	op, b, _ := m.Message()
	var e Envelope
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	err := d.Decode(&e)
	if err == nil {
		if _, more := d.Token(); !errors.Is(more, io.EOF) {
			err = errors.New("something follows the envelope")
		}
	}
	if err == nil && e.Type == OpenEnvelope {
		err = whole(b)
	}
	if op != Text || err != nil {
		m.tb.Fatalf("%s got a message with the opcode %#x that is no envelope: %.200q, %v", m, op, b, err)
	}
	return e
}

// whole returns an error for b, an open envelope, that lacks a member: the Node says null
// where a client has nothing, and leaves nothing out.
func whole(b []byte) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(b, &members); err != nil {
		return fmt.Errorf("the members of an open envelope: %w", err)
	}
	for _, name := range []string{"session", "route", "consumer", "claims", "path", "subprotocol"} {
		if members[name] == nil {
			return errors.New("an open envelope without " + name)
		}
	}
	return nil
}

// WantOpen reads the envelope that opens a session and returns it.
func (m Mux) WantOpen() Envelope {
	m.tb.Helper()
	e := m.Envelope()
	if e.Type != OpenEnvelope || e.Session == "" {
		m.tb.Fatalf("%s got %+v, want the open envelope of a session", m, e)
	}
	return e
}

// WantSubprotocol checks that e, an open envelope, names the subprotocol want of its
// client, or has null for "".
func (m Mux) WantSubprotocol(e Envelope, want string) {
	m.tb.Helper()
	switch got := e.Subprotocol; {
	case got == nil && want != "":
		m.tb.Errorf("%s learns of a client without a subprotocol, want %q", m, want)
	case got != nil && (want == "" || *got != want):
		m.tb.Errorf("%s learns of a client with the subprotocol %q, want %q", m, *got, want)
	}
}

// WantText reads the envelope with the text message data of session.
func (m Mux) WantText(session, data string) {
	m.tb.Helper()
	m.wantMessage(session, data, false)
}

// WantBytes reads the envelope with the binary message data of session.
func (m Mux) WantBytes(session string, data []byte) {
	m.tb.Helper()
	m.wantMessage(session, base64.StdEncoding.EncodeToString(data), true)
}

// wantMessage reads the envelope of a message of session.
func (m Mux) wantMessage(session, data string, binary bool) {
	m.tb.Helper()
	if e := m.Envelope(); e.Type != MessageEnvelope || e.Session != session || e.Data != data || e.Binary != binary {
		m.tb.Errorf("%s got %s %.100q (binary %t, code %d) of %s, want the message %.100q (binary %t) of %s",
			m, e.Type, e.Data, e.Binary, e.Code, e.Session, data, binary, session)
	}
}

// WantClosed reads the envelope that ends session with code and reason.
func (m Mux) WantClosed(session string, code int, reason string) {
	m.tb.Helper()
	if e := m.Envelope(); e.Type != CloseEnvelope || e.Session != session || e.Code != code || e.Reason != reason {
		m.tb.Errorf("%s got %s with %d %q of %s, want the end of %s with %d %q", m, e.Type, e.Code, e.Reason, e.Session, session, code, reason)
	}
}

// Post sends s in one frame of text, whatever it is.
func (m Mux) Post(s string) {
	m.tb.Helper()
	m.Send(Fin|Text, s)
}

// Say sends the text message data to session.
func (m Mux) Say(session, data string) {
	m.tb.Helper()
	m.Post(`{"type":"message","session":` + m.quote(session) + `,"data":` + m.quote(data) + `}`)
}

// SayBytes sends the binary message data to session.
func (m Mux) SayBytes(session string, data []byte) {
	m.tb.Helper()
	m.Post(`{"type":"message","session":` + m.quote(session) + `,"data":"` + base64.StdEncoding.EncodeToString(data) + `","binary":true}`)
}

// HangUp ends session with code and reason.
func (m Mux) HangUp(session string, code int, reason string) {
	m.tb.Helper()
	m.Post(`{"type":"close","session":` + m.quote(session) + `,"code":` + strconv.Itoa(code) + `,"reason":` + m.quote(reason) + `}`)
}

// quote returns s as a JSON string.
func (m Mux) quote(s string) string {
	m.tb.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		m.tb.Fatal(err)
	}
	return string(b)
}
