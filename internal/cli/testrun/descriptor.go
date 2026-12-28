// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	protomessage "github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// maxMessage is the size of the largest message there is. The messages that a
// case sends are its author's, and those that come back are bounded where they
// are read.
const maxMessage = math.MaxInt32

// descriptorSet is a protobuf FileDescriptorSet, read by the rules and within
// the limits by which ruralzd reads the one that an Upstream pins: the methods
// of its services and the types of their messages.
type descriptorSet struct {
	*descriptor.Set
	codec *protomessage.Codec
}

// parseDescriptors reads b, a binary FileDescriptorSet. The text of its error
// is a sentence, and how to repair the set where there is a way.
func parseDescriptors(ctx context.Context, b []byte) (*descriptorSet, error) {
	set, err := descriptor.Parse(ctx, b, descriptor.DefaultLimits())
	if e, ok := errors.AsType[*descriptor.Error](err); ok {
		if e.Hint == "" {
			return nil, errors.New(e.Msg)
		}
		return nil, errors.New(e.Msg + ": " + e.Hint)
	}
	if err != nil {
		return nil, err
	}
	return &descriptorSet{Set: set, codec: protomessage.NewCodec(set)}, nil
}

// method returns the method of path, /<package>.<Service>/<Method>, and false
// for one that no service of the set has.
func (s *descriptorSet) method(path string) (*method, bool) {
	m := s.MethodAt(path)
	return &method{Method: m, set: s}, m != nil
}

// pinnedSet is the descriptor set that an Upstream of the Bundle pins, or why
// the case runner cannot read it.
type pinnedSet struct {
	upstream string
	set      *descriptorSet
	err      error
}

// lookup returns the method of the case: from the descriptor set that it
// names, else from the first one of pinned that has it.
func (p *prepared) lookup(ctx context.Context, pinned []pinnedSet) (*method, error) {
	if f := p.req.descriptors; f != nil {
		b, err := f.read()
		if err != nil {
			return nil, err
		}
		set, err := parseDescriptors(ctx, b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.text, err)
		}
		m, ok := set.method(p.req.path)
		if !ok {
			return nil, fmt.Errorf("%s has no method %s", f.text, p.req.path)
		}
		return m, nil
	}
	var unread strings.Builder
	for _, s := range pinned {
		if s.err != nil {
			_, _ = fmt.Fprintf(&unread, "; that of Upstream %s: %v", s.upstream, s.err)
			continue
		}
		if m, ok := s.set.method(p.req.path); ok {
			return m, nil
		}
	}
	return nil, fmt.Errorf("no set that an Upstream of the Bundle pins has the method %s%s", p.req.path, unread.String())
}

// method is a gRPC method, with the set that describes it.
type method struct {
	*descriptor.Method
	set *descriptorSet
}

// encode returns the wire form of v, a message that the method takes, in the
// JSON form of Protocol Buffers. The text of its error, as that of expect and
// of receive, completes a sentence that starts with the message.
func (m *method) encode(v any) ([]byte, error) {
	return encodeAs(m.set.codec, m.Input(), v)
}

// expect returns v, a message in the same JSON form that says some fields of
// one that the method returns, as receive returns a message that came back.
func (m *method) expect(v any) (any, error) {
	b, err := encodeAs(m.set.codec.Partial(), m.Output(), v)
	if err != nil {
		return nil, err
	}
	return m.receive(b, v)
}

// receive returns b, a message that the method returned, cut down to the
// fields that want names (descriptorSet.form).
func (m *method) receive(b []byte, want any) (any, error) {
	text, err := m.set.codec.Explaining().AppendJSON(nil, m.Output(), b, maxMessage)
	if err != nil {
		return nil, fmt.Errorf("is no %s: %w", m.Output().Name(), err)
	}
	v, _ := oneJSON(text)
	return m.set.form(m.Output(), want, v), nil
}

// encodeAs returns the wire form of v, a message of type md in its JSON form.
func encodeAs(codec *protomessage.Codec, md *descriptor.Message, v any) ([]byte, error) {
	text, err := encodeJSON(v)
	if err != nil {
		return nil, fmt.Errorf("is no JSON: %w", err)
	}
	b, err := codec.AppendWire(nil, md, text, maxMessage, protomessage.Refuse)
	if err != nil {
		return nil, fmt.Errorf("is no %s: %s", md.Name(), misfit(text, err))
	}
	return b, nil
}

// misfit says why text, a message in its JSON form, is none of its type. The
// case file holds the message in another form, so that a byte of text means
// nothing to its author: the name or the scalar there stands for it.
func misfit(text []byte, err error) string {
	e, ok := errors.AsType[*protomessage.Error](err)
	if !ok || e.Offset < 0 {
		return err.Error()
	}
	var at string
	rest := text[e.Offset:]
	dec := json.NewDecoder(bytes.NewReader(rest))
	if t, err := dec.Token(); err == nil {
		if _, nested := t.(json.Delim); !nested {
			at = string(rest[:dec.InputOffset()])
		}
	}
	if e.Unknown {
		if e.Field == "" {
			return "unknown field " + at
		}
		return "unknown field " + at + " in " + descriptor.Quote(e.Field)
	}
	reason := *e
	reason.Offset = -1
	if at == "" {
		return reason.Error()
	}
	return reason.Error() + ": " + at
}

// form returns v, the JSON form of a message of type md, cut down to what
// want, another message in that form, names in it; a want that is no object
// names nothing, and v comes whole. The forms of an expected message and of one
// that came back, both cut down by the expected one, are alike whatever
// spelling the case file has: a field has its JSON name, every integer is a
// number, an enum value has its name, a field that the message leaves out has
// its default value, and one that is unset is null.
func (s *descriptorSet) form(md *descriptor.Message, want, v any) any {
	switch md.WellKnown() {
	case descriptor.NotWellKnown, descriptor.HTTPBody:
		held, ok := v.(map[string]any)
		if !ok {
			return formless(v)
		}
		return s.members(md, want, held)
	case descriptor.Any:
		held, ok := v.(map[string]any)
		if !ok {
			return formless(v)
		}
		return s.inAny(want, held)
	case descriptor.Wrapper:
		return s.value(md.ByNumber(1), want, v)
	default:
		return v
	}
}

// members returns the fields of held, the JSON form of a message of type md,
// that want names, or all of them when want names none.
func (s *descriptorSet) members(md *descriptor.Message, want any, held map[string]any) map[string]any {
	names, named := want.(map[string]any)
	out := make(map[string]any, len(names))
	if !named {
		for name, v := range held {
			if f := md.ByJSON([]byte(name)); f != nil {
				out[name] = s.member(f, nil, v)
			}
		}
		return out
	}
	for name, w := range names {
		f := md.ByJSON([]byte(name))
		if f == nil {
			// The message in an Any is of another type than the expected one.
			continue
		}
		v, set := held[f.JSONName()]
		switch {
		case set:
			out[f.JSONName()] = s.member(f, w, v)
		case w == nil || f.Presence():
			out[f.JSONName()] = nil
		default:
			out[f.JSONName()] = s.member(f, w, s.unset(md, f))
		}
	}
	return out
}

// unset returns the JSON form of field f of a message of type md that leaves
// it out.
func (s *descriptorSet) unset(md *descriptor.Message, f *descriptor.Field) any {
	text, _ := s.codec.AppendFieldJSON(nil, md, f, nil, maxMessage)
	v, _ := oneJSON(text)
	return v
}

// member returns v, the JSON form of all that the field f holds, cut down to
// want.
func (s *descriptorSet) member(f *descriptor.Field, want, v any) any {
	switch {
	case f.Map():
		held, ok := v.(map[string]any)
		if !ok {
			return formless(v)
		}
		names, named := want.(map[string]any)
		out := make(map[string]any, len(names))
		for key, v := range held {
			if w, stated := names[key]; stated || !named {
				out[key] = s.value(f.MapValue(), w, v)
			}
		}
		return out
	case f.Repeated():
		held, ok := v.([]any)
		if !ok {
			return formless(v)
		}
		elems, named := want.([]any)
		out := make([]any, len(held))
		if named && len(elems) != len(held) {
			// Their number alone is compared.
			return out
		}
		for i, v := range held {
			var w any
			if named {
				w = elems[i]
			}
			out[i] = s.value(f, w, v)
		}
		return out
	default:
		return s.value(f, want, v)
	}
}

// value returns v, the JSON form of one value of the field f, cut down to want
// when it is a message.
func (s *descriptorSet) value(f *descriptor.Field, want, v any) any {
	text, _ := v.(string)
	switch f.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return s.form(f.Message(), want, v)
	case protoreflect.BytesKind:
		return decodeOctets(text)
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind, protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return json.Number(text)
	default:
		return v
	}
}

// The members of the JSON form of a google.protobuf.Any.
const (
	typeMember  = "@type"
	valueMember = "value"
)

// inAny returns held, the JSON form of a google.protobuf.Any, cut down to
// want: its @type and the fields of the message in it, or the member value,
// which holds a type with a JSON form of its own, and the bytes of one that the
// set does not declare.
func (s *descriptorSet) inAny(want any, held map[string]any) map[string]any {
	names, named := want.(map[string]any)
	url, typed := held[typeMember].(string)
	md := s.Message(url[strings.LastIndexByte(url, '/')+1:])
	var out map[string]any
	if md != nil && (md.WellKnown() == descriptor.NotWellKnown || md.WellKnown() == descriptor.HTTPBody) {
		out = s.members(md, want, held)
	} else {
		out = map[string]any{}
		w, stated := names[valueMember]
		if v, set := held[valueMember]; set && (stated || !named) {
			if md == nil {
				text, _ := v.(string)
				out[valueMember] = decodeOctets(text)
			} else {
				out[valueMember] = s.form(md, w, v)
			}
		}
	}
	if _, stated := names[typeMember]; stated || !named && typed {
		out[typeMember] = url
	}
	return out
}

// noForm is why a message, a list or a map that came back has no JSON form, in
// the place of it.
type noForm string

// formless returns v, which the library has written in the place of a value
// without a JSON form.
func formless(v any) noForm {
	why, _ := v.(string)
	return noForm(why)
}

// decodeOctets returns the bytes whose base64 text a JSON form holds.
func decodeOctets(text string) octets {
	b, _ := base64.StdEncoding.DecodeString(text)
	return octets(b)
}
