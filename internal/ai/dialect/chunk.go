// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// A stream of InvokeModel is one of Anthropic Messages in an AWS event stream: each of
// its events comes in a message named chunk, whose payload has the JSON text of the event
// in base64
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ResponseStream.html,
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_PayloadPart.html).
const (
	chunkEvent = "chunk"
	chunkBytes = "bytes"
	// chunkPad is padding, which hides how long the text is.
	chunkPad = "p"
)

// What Bedrock adds to an answer of InvokeModel beside the message: what the call cost, in
// the last event of a stream, and what a guardrail of the request did, whose trace quotes
// what it found
// (https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-test.html).
const (
	invokeMetrics    = "amazon-bedrock-invocationMetrics"
	guardrailAction  = "amazon-bedrock-guardrailAction"
	guardrailTrace   = "amazon-bedrock-trace"
	guardrailMembers = guardrailAction + " " + guardrailTrace

	// intervened is the action of a guardrail that has stepped in.
	intervened = "INTERVENED"
)

// openFrame finds the payload of a frame of an answer of the API: for a chunk of
// InvokeModel it is the event in it.
func (a API) openFrame(framing Framing, frame []byte, b *budget) (framed, error) {
	f, err := openFrame(framing, frame, b)
	if err == nil && a == APIInvoke && framing == FramingEvents && !f.failure && f.name == chunkEvent {
		err = f.unwrap(b)
	}
	return f, err
}

// unwrap makes the text in a chunk the payload of f.
func (f *framed) unwrap(b *budget) error {
	envelope, start := f.message.Payload, f.pieces[0].Start
	f.payload = nil
	at, err := chunkText(envelope)
	if err != nil || at.End == 0 {
		return err
	}
	f.chunk, f.pieces[0] = true, Span{start + at.Start, start + at.End}
	text := envelope[at.Start:at.End]
	if bytes.IndexByte(text, '\\') >= 0 {
		// Some writers of JSON put a backslash in front of every slash.
		plain, err := b.room(jsonval.UnescapedLen(text))
		if err != nil {
			return err
		}
		text = jsonval.AppendUnescaped(plain, text)
	}
	payload, err := b.room(base64.RawStdEncoding.DecodedLen(len(text)))
	if err != nil {
		return err
	}
	if payload, err = base64.StdEncoding.AppendDecode(payload, text); err != nil {
		return fmt.Errorf("%w: a chunk: %w", ErrMalformed, err)
	}
	if len(bytes.TrimSpace(payload)) > 0 {
		f.payload = payload
	}
	return nil
}

// chunkText returns the place of the base64 in the payload of a chunk, between its
// quotes. A chunk without one, which the clients skip, has it at 0. The payload may have
// other members of plain words and numbers. Nobody reads those, so one that says more than
// that, or a second text, is an error.
func chunkText(envelope []byte) (Span, error) {
	broken := func(what string) (Span, error) {
		return Span{}, fmt.Errorf("%w: a chunk %s", ErrMalformed, what)
	}
	if len(bytes.TrimSpace(envelope)) == 0 {
		return Span{}, nil
	}
	var s jsonval.Scanner
	s.Reset(envelope, jsonval.ScanOptions{AllowDuplicateNames: true})
	if t, err := s.Next(); err != nil || t.Kind != jsonval.KindObjectStart {
		return broken("is no JSON object")
	}
	at, found, most := Span{}, false, maxWord
	for {
		t, err := s.Next()
		switch {
		case errors.Is(err, io.EOF):
			return at, nil
		case err != nil:
			return Span{}, fmt.Errorf("%w: a chunk: %w", ErrMalformed, err)
		case t.Kind == jsonval.KindName && s.Depth() == 1 && jsonval.TextIs(inside(s.Bytes(t)), chunkBytes):
			if found {
				return broken("has two texts")
			}
			found = true
			if t, err = s.Next(); err != nil {
				return Span{}, fmt.Errorf("%w: a chunk: %w", ErrMalformed, err)
			}
			switch t.Kind {
			case jsonval.KindString:
				at = Span{t.Offset + 1, t.End - 1}
			case jsonval.KindNull:
			default:
				return broken("has a text that is no string")
			}
		case t.Kind == jsonval.KindName:
			if most = maxWord; s.Depth() == 1 && jsonval.TextIs(inside(s.Bytes(t)), chunkPad) {
				most = math.MaxInt
			}
			if !madeOf(inside(s.Bytes(t)), wordBytes, 0, maxWord) {
				return broken("has a member that nobody reads")
			}
		case t.Kind == jsonval.KindString && !madeOf(inside(s.Bytes(t)), wordBytes, 0, most):
			return broken("has a member that nobody reads")
		default:
		}
	}
}

// wrapped returns how long the payload of the chunk in f is around a text of n bytes.
func (f *framed) wrapped(n int) int {
	return len(f.message.Payload) - (f.pieces[0].End - f.pieces[0].Start) + base64.StdEncoding.EncodedLen(n)
}

// wrap returns the payload of the chunk in f around another text, and with every other
// byte as it was. What it takes goes on the budget b.
func (f *framed) wrap(text []byte, b *budget) ([]byte, error) {
	out, err := b.room(f.wrapped(len(text)))
	if err != nil {
		return nil, err
	}
	envelope, start := f.message.Payload, eventstream.PreludeBytes+len(f.message.HeaderBlock)
	out = append(out, envelope[:f.pieces[0].Start-start]...)
	out = base64.StdEncoding.AppendEncode(out, text)
	return append(out, envelope[f.pieces[0].End-start:]...), nil
}

// message returns the message of an event stream of the API that has the event name with
// the JSON text payload. For InvokeModel that text says its name itself, and goes into a
// chunk. What it takes goes on the budget b.
func (a API) message(name string, payload []byte, b *budget) ([]byte, error) {
	if a == APIInvoke {
		const before, behind = `{"` + chunkBytes + `":"`, `"}`
		out, err := b.room(len(before) + base64.StdEncoding.EncodedLen(len(payload)) + len(behind))
		if err != nil {
			return nil, err
		}
		out = base64.StdEncoding.AppendEncode(append(out, before...), payload)
		out = append(out, behind...)
		name, payload = chunkEvent, out
	}
	if err := b.take(taken(int64(len(payload) + lateHeaders))); err != nil {
		return nil, err
	}
	return eventMessage(name, payload)
}

// Longer returns how many bytes longer the frame of the event gets at most where its JSON
// text gets n bytes longer: more than n in a chunk of InvokeModel, which has that text in
// base64.
func (e *Event) Longer(n int) int {
	if e.framed.chunk {
		return base64.StdEncoding.EncodedLen(n)
	}
	return n
}

// invokeAnswer reads an answer of InvokeModel: that of Messages, whole or an event in a
// chunk, with what Bedrock adds to it. A message with another name is for the client to
// know, and text for a detector.
//
// The model does not know that a guardrail has stepped in, so the reason to stop that the
// answer gives beside that says nothing about it.
func (a *answer) invokeAnswer() {
	if !a.whole && !a.e.framed.chunk {
		return
	}
	a.messagesAnswer()
	a.outline(0, invokeMetrics+" "+guardrailMembers, guardrailAction)
	a.provider(a.get(0, invokeMetrics))
	r := a.out
	r.guarded = r.guarded || a.x.Is(a.get(0, guardrailAction), intervened)
	if r.guarded && (a.whole || r.Complete()) && r.Stop != StopError {
		r.Stop, r.Reason = StopGuardrail, intervened
	}
}

// invoke adds a message of a stream of InvokeModel: the event of Messages in a chunk, with
// what a guardrail says beside it. What the call cost is of the stream alone, and may come
// by itself.
func (p *arrival) invoke(name string) {
	if name != chunkEvent {
		p.unknown("a message that the Node does not know")
		return
	}
	added := func(k jsonval.Pos) bool { return p.x.Is(k, guardrailAction) || p.x.Is(k, guardrailTrace) }
	for k := range p.x.Members(0) {
		if !added(k) && !p.x.Is(k, invokeMetrics) {
			p.messages()
			break
		}
	}
	for k, v := range p.x.Members(0) {
		if added(k) {
			p.last(p.doc, k, v)
		}
	}
}
