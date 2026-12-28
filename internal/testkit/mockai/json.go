// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// object is a JSON object whose members keep the order they are written in,
// as a provider's do: a reader that scans the bytes of an answer meets them
// in that order.
type object []member

// member is one member of an object. A member whose value is omitted is left
// out.
type member struct {
	name  string
	value any
}

// omitted is the value of a member that an object leaves out.
type omitted struct{}

// where returns v if ok, else a value that leaves the member out.
func where(ok bool, v any) any {
	if !ok {
		return omitted{}
	}
	return v
}

// orNull returns v if ok, else null.
func orNull(ok bool, v any) any {
	if !ok {
		return nil
	}
	return v
}

// MarshalJSON implements json.Marshaler.
func (o object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for _, m := range o {
		if _, out := m.value.(omitted); out {
			continue
		}
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		name, err := marshal(m.name)
		if err != nil {
			return nil, err
		}
		value, err := marshal(m.value)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", m.name, err)
		}
		b.Write(name)
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// marshal encodes v and leaves <, > and & as they are, as providers do.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// errNotObject is a tool call whose arguments a dialect cannot send.
var errNotObject = errors.New("the arguments of the tool call are not a JSON object, which the dialect sends them as")

// arguments returns the arguments of a tool call, given in pieces, as the
// JSON object that gemini, bedrock and ollama send.
func arguments(pieces []string) (json.RawMessage, error) {
	text := strings.Join(pieces, "")
	if strings.TrimSpace(text) == "" {
		text = "{}"
	}
	var o map[string]any
	if err := json.Unmarshal([]byte(text), &o); err != nil || o == nil {
		return nil, errNotObject
	}
	return json.RawMessage(text), nil
}

// get returns the member called name of the JSON object v as a T, and
// whether v is an object that holds such a member.
func get[T any](v any, name string) (T, bool) {
	o, _ := v.(map[string]any)
	t, ok := o[name].(T)
	return t, ok
}
