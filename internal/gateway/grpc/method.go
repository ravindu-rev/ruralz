// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"errors"
	"fmt"
	"math"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// method is what the descriptors of a Route's Upstreams say of one of its
// methods. A call may go to any of them, so it holds only what all of them say.
type method struct {
	// unary tells that the method takes one message and gives one, and upload that
	// it takes a stream of them and gives one.
	unary, upload bool
	// safe tells that a unary method has no side effects, so that a Connect GET
	// may call it.
	safe bool
	// request and reply convert its messages, by the types of the first Upstream.
	request, reply snapshot.Form
}

// methodsOf returns the methods of service that every set declares, by their
// paths, or the one of them that is named name. An Upstream without descriptors,
// whose set is nil, declares none.
func methodsOf(service, name string, sets []*descriptor.Set) map[string]*method {
	out := map[string]*method{}
	services := make([]*descriptor.Service, len(sets))
	for i, set := range sets {
		if set != nil {
			services[i] = set.Service(service)
		}
		if services[i] == nil {
			return out
		}
	}
	if len(services) == 0 {
		return out
	}
	codec := message.NewCodec(sets...)
	for m := range services[0].Methods() {
		if name != "" && m.Name() != name {
			continue
		}
		if d := describe(m, services[1:]); d != nil {
			d.request = &form{codec: codec, typ: m.Input(), coded: transcode.RequestError}
			d.reply = &form{codec: codec, typ: m.Output(), coded: transcode.ReplyError}
			out[m.Path()] = d
		}
	}
	return out
}

// describe returns what m and the methods of its name in others have in common,
// nil when one of them has none.
func describe(m *descriptor.Method, others []*descriptor.Service) *method {
	d := &method{
		unary:  m.Unary(),
		upload: m.Kind() == descriptor.ClientStream,
		safe:   m.Unary() && m.Idempotency() == descriptor.NoSideEffects,
	}
	for _, s := range others {
		o := s.Method(m.Name())
		if o == nil {
			return nil
		}
		d.unary = d.unary && o.Unary()
		d.upload = d.upload && o.Kind() == descriptor.ClientStream
		d.safe = d.safe && o.Unary() && o.Idempotency() == descriptor.NoSideEffects
	}
	return d
}

// form is the snapshot.Form of the messages of one type.
type form struct {
	codec *message.Codec
	typ   *descriptor.Message
	// coded puts the error of a conversion under its RZ code, by whose message it
	// is.
	coded func(error) error
}

var _ snapshot.Form = (*form)(nil)

// AppendText implements snapshot.Form.
func (f *form) AppendText(dst, msg []byte, limit int64) ([]byte, error) {
	out, err := f.codec.AppendJSON(dst, f.typ, msg, bytesOf(limit))
	if err != nil {
		return nil, f.fault(err)
	}
	return out, nil
}

// AppendMessage implements snapshot.Form. A member that the type does not declare
// is refused, since a message could only drop it.
func (f *form) AppendMessage(dst, was, text []byte, limit int64) ([]byte, error) {
	var err error
	if was == nil {
		dst, err = f.codec.AppendWire(dst, f.typ, text, bytesOf(limit), message.Refuse)
	} else {
		dst, err = f.codec.AppendEdited(dst, f.typ, was, text, bytesOf(limit))
	}
	if err != nil {
		return nil, f.fault(err)
	}
	return dst, nil
}

// fault returns err, that of a conversion, as a Form reports it. What a
// message.Error says holds nothing of the message, so the client may read it.
func (f *form) fault(err error) error {
	var of *message.Error
	if !errors.As(err, &of) {
		return err
	}
	coded := f.coded(err)
	if of.Kind == message.TooLarge {
		code, _ := errcode.CodeOf(coded)
		coded = errcode.Wrap(code, fmt.Errorf("%w: %w", filter.ErrTooLarge, err))
	}
	return &fault{coded, of.Error()}
}

// bytesOf returns limit as the libraries take it.
func bytesOf(limit int64) int { return int(min(max(limit, 0), math.MaxInt)) }
