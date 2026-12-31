// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package wspeer

import (
	"reflect"
	"runtime"
	"testing"
)

// TestMuxReads checks what an Upstream reads of the examples of
// docs/architecture/07-multi-protocol.md "Envelope format".
func TestMuxReads(t *testing.T) {
	conn, other := ends(t)
	node, m := NewClient(t, conn), Mux{NewServer(t, other)}
	say := func(s string) { node.Send(Fin|Text, s) }

	const session = "01K5ZQ8M2V3T9B7C4D6E8F0G1H"
	say(`{"type": "open", "session": "01K5ZQ8M2V3T9B7C4D6E8F0G1H", "route": "chat-ws", "consumer": "partner-app", "claims": {"sub": "user-42"}, "path": "/v1/chat/ws?room=7", "subprotocol": "chat.v2"}`)
	partner, chat := "partner-app", "chat.v2"
	want := Envelope{
		Type: OpenEnvelope, Session: session, Route: "chat-ws", Consumer: &partner, Claims: map[string]any{"sub": "user-42"}, Path: "/v1/chat/ws?room=7", Subprotocol: &chat,
	}
	if e := m.WantOpen(); !reflect.DeepEqual(e, want) {
		t.Errorf("the open envelope is read as %+v, want %+v", e, want)
	}
	say(`{"type":"open","session":"a","route":"r","consumer":null,"claims":{},"path":"/","subprotocol":null}`)
	if e, want := m.WantOpen(), (Envelope{Type: OpenEnvelope, Session: "a", Route: "r", Claims: map[string]any{}, Path: "/"}); !reflect.DeepEqual(e, want) {
		t.Errorf("the open envelope of a client that has nothing is read as %+v, want %+v", e, want)
	}
	say(`{"type": "message", "session": "01K5ZQ8M2V3T9B7C4D6E8F0G1H", "data": "hello"}`)
	m.WantText(session, "hello")
	say(`{"type": "message", "session": "01K5ZQ8M2V3T9B7C4D6E8F0G1H", "data": "AAEC/w==", "binary": true}`)
	m.WantBytes(session, []byte{0, 1, 2, 0xff})
	say(`{"type": "close", "session": "01K5ZQ8M2V3T9B7C4D6E8F0G1H", "code": 1000, "reason": ""}`)
	m.WantClosed(session, 1000, "")
}

// TestMuxWrites checks the envelopes that an Upstream sends.
func TestMuxWrites(t *testing.T) {
	conn, other := ends(t)
	node, m := NewClient(t, conn), Mux{NewServer(t, other)}
	m.Say("a", "one\n\"two\"")
	node.Want(Fin|Text, `{"type":"message","session":"a","data":"one\n\"two\""}`)
	m.SayBytes("a", []byte{0, 1, 2, 0xff})
	node.Want(Fin|Text, `{"type":"message","session":"a","data":"AAEC/w==","binary":true}`)
	m.HangUp("a", 4001, "done")
	node.Want(Fin|Text, `{"type":"close","session":"a","code":4001,"reason":"done"}`)
	m.Post("whatever")
	node.Want(Fin|Text, "whatever")
}

// verdict is a test that a Mux may fail without failing the one that looks on.
type verdict struct {
	testing.TB
	failed bool
}

// Errorf implements testing.TB.
func (v *verdict) Errorf(string, ...any) { v.failed = true }

// Fatalf implements testing.TB.
func (v *verdict) Fatalf(string, ...any) {
	v.failed = true
	runtime.Goexit()
}

// TestMuxRefuses checks that an Upstream fails its test on a message that is no
// envelope, or another one than it waits for.
func TestMuxRefuses(t *testing.T) {
	const message = `{"type":"message","session":"a","data":"b"}`
	const opens = `{"type":"open","session":"a","route":"r","consumer":null,"claims":{},"path":"/","subprotocol":`
	envelope := func(m Mux) { m.Envelope() }
	open := func(m Mux) { m.WantOpen() }
	text := func(m Mux) { m.WantText("a", "b") }
	speaks := func(subprotocol string) func(Mux) {
		return func(m Mux) { m.WantSubprotocol(m.WantOpen(), subprotocol) }
	}
	for _, tt := range []struct {
		name    string
		first   byte
		payload string
		read    func(m Mux)
		fails   bool
	}{
		{"an envelope", Fin | Text, message, envelope, false},
		{"an envelope in bytes", Fin | Binary, message, envelope, true},
		{"no JSON", Fin | Text, "hello", envelope, true},
		{"a member that no envelope has", Fin | Text, `{"type":"message","session":"a","data":"b","extra":1}`, envelope, true},
		{"two envelopes", Fin | Text, message + message, envelope, true},
		{"a message for the open envelope", Fin | Text, message, open, true},
		{"an open envelope", Fin | Text, opens + `null}`, open, false},
		{"an open envelope without a session", Fin | Text, `{"type":"open","session":"","route":"r","consumer":null,"claims":{},"path":"/","subprotocol":null}`, open, true},
		{"an open envelope that lacks a member", Fin | Text, `{"type":"open","session":"a","route":"r","consumer":null,"claims":{},"path":"/"}`, open, true},
		{"the subprotocol", Fin | Text, opens + `"chat"}`, speaks("chat"), false},
		{"another subprotocol", Fin | Text, opens + `"talk"}`, speaks("chat"), true},
		{"no subprotocol", Fin | Text, opens + `null}`, speaks(""), false},
		{"null for the subprotocol", Fin | Text, opens + `null}`, speaks("chat"), true},
		{"a subprotocol for null", Fin | Text, opens + `"chat"}`, speaks(""), true},
		{"an empty subprotocol for null", Fin | Text, opens + `""}`, speaks(""), true},
		{"the message", Fin | Text, message, text, false},
		{"another message", Fin | Text, `{"type":"message","session":"a","data":"c"}`, text, true},
		{"the message of another session", Fin | Text, `{"type":"message","session":"b","data":"b"}`, text, true},
		{"the message in bytes", Fin | Text, `{"type":"message","session":"a","data":"b","binary":true}`, text, true},
		{"an end for the message", Fin | Text, `{"type":"close","session":"a","code":1000,"reason":""}`, text, true},
		{"an end with another code", Fin | Text, `{"type":"close","session":"a","code":1001,"reason":""}`, func(m Mux) { m.WantClosed("a", 1000, "") }, true},
		{"an end with another reason", Fin | Text, `{"type":"close","session":"a","code":1000,"reason":"b"}`, func(m Mux) { m.WantClosed("a", 1000, "") }, true},
	} {
		conn, other := ends(t)
		v := &verdict{TB: t}
		NewClient(t, conn).Send(tt.first, tt.payload)
		done := make(chan struct{})
		go func() {
			defer close(done)
			tt.read(Mux{NewServer(v, other)})
		}()
		if <-done; v.failed != tt.fails {
			t.Errorf("%s: the Upstream fails its test: %t, want %t", tt.name, v.failed, tt.fails)
		}
	}
}
