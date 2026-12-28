// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// randomService returns a service whose messages and rules are at random, which
// seed names.
func randomService(tb testing.TB, seed uint64) *service {
	tb.Helper()
	return serviceOf(tb, descriptortest.Random(rand.New(rand.NewPCG(seed, 1)))) //nolint:gosec // G404: a fixed seed, no secret.
}

// randomCalls makes the messages and the statuses of calls at random.
type randomCalls struct {
	*descriptortest.Filler
	s *service
}

// newRandomCalls returns the calls of s, which seed names.
func newRandomCalls(s *service, seed uint64) *randomCalls {
	return &randomCalls{s: s, Filler: descriptortest.NewFiller(s.types, seed,
		"r.M0", "r.M1", "google.protobuf.Timestamp", "google.protobuf.Struct", "google.protobuf.StringValue",
		"google.protobuf.Any", "google.protobuf.FieldMask", "google.protobuf.Empty")}
}

// message returns a message of the type m.
func (r *randomCalls) message(tb testing.TB, m *descriptor.Message) []byte {
	tb.Helper()
	msg := r.s.oracle(tb, m.Name())
	r.Fill(msg, 2)
	data, err := proto.MarshalOptions{Deterministic: true, AllowPartial: true}.Marshal(msg)
	if err != nil {
		tb.Fatal(err)
	}
	return data
}

// status returns a status with a code from 1 on, and says whether each part of
// it has a form that reads back.
func (r *randomCalls) status(tb testing.TB) (s *transcode.Status, clean bool) {
	tb.Helper()
	texts := []string{"", "no such thing", "é\u2028%\n\"", strings.Repeat("long ", 300), "a\xffb"}
	s = &transcode.Status{Code: transcode.Code(1 + r.Uint32N(18)), Message: texts[r.IntN(len(texts))]}
	clean = s.Code <= transcode.Unauthenticated && !strings.Contains(s.Message, "\xff")
	for range []int{0, 1, 2, 3, 70}[r.IntN(5)] {
		d := transcode.Detail{TypeURL: "type.googleapis.com/r.M0", Value: r.message(tb, r.s.set.Message("r.M0"))}
		switch r.IntN(6) {
		case 0:
			d.TypeURL = "x/nobody.Declares"
		case 1:
			d.Value = d.Value[:r.IntN(len(d.Value)+1)]
			clean = false
		case 2:
			d = transcode.Detail{TypeURL: []string{"", "/", "\xff"}[r.IntN(3)], Value: d.Value}
			clean = false
		}
		s.Details = append(s.Details, d)
	}
	return s, clean && len(s.Details) <= 64 && trailerFields(s) <= maxTrailers
}

// read returns data as the protobuf library reads it, without what no JSON form
// has, or nil when it does not read it. The library panics on some maps that
// every other one reads.
func (s *service) read(tb testing.TB, typ string, data []byte) (m proto.Message) {
	tb.Helper()
	msg := s.oracle(tb, typ)
	defer func() {
		if recover() != nil {
			m = nil
		}
	}()
	if err := (proto.UnmarshalOptions{Resolver: s.types, AllowPartial: true}).Unmarshal(data, msg); err != nil {
		return nil
	}
	descriptortest.Strip(s.types, msg)
	return msg
}

// emptyBody clears the field of m that is the body of b, when it is a
// google.api.HttpBody without content: a request without content does not say
// whether the message has one.
func emptyBody(b *httprule.Binding, m proto.Message) {
	f := b.BodyField()
	if f == nil || f.Repeated() || !f.IsMessage() || f.Message().WellKnown() != descriptor.HTTPBody {
		return
	}
	msg := m.ProtoReflect()
	field := msg.Descriptor().Fields().ByNumber(protoreflect.FieldNumber(f.Number()))
	if msg.Has(field) && proto.Size(msg.Get(field).Message().Interface()) == 0 {
		msg.Clear(field)
	}
}

// checkCall holds the request for a call of m with the message data to what the
// package promises: it is a request that a Node may send, and carries the
// message whole. It returns false for a message that no rule carries.
func (s *service) checkCall(t *testing.T, m *descriptor.Method, data []byte) (carried bool) {
	t.Helper()
	b, req, err := writeRequest(t, s.t, m, data, noLimit)
	if err != nil {
		if code, _ := errcode.CodeOf(err); code != "RZ-RT-029" || b != nil || req != nil {
			t.Fatalf("WriteRequest(%s, %x) = %v, %v, %v", m.Name(), data, b, req, err)
		}
		return false
	}
	if path, err := routematch.NormalizePath(req.Path); err != nil || path != req.Path || routematch.CheckForwardPath(path) != nil || routematch.CheckForwardQuery(req.Query) != nil {
		t.Fatalf("WriteRequest(%s, %x) = %s, whose target no Node sends", m.Name(), data, describe(req))
	}
	if len(req.Path) > httprule.MaxPath || len(req.Query) > message.MaxQuery {
		t.Fatalf("WriteRequest(%s, %x) has a path of %d bytes and a query of %d", m.Name(), data, len(req.Path), len(req.Query))
	}
	if found, _ := s.table.Find(req.Method, req.Path); b.Method() != m || found == nil {
		t.Fatalf("the table does not have the request %s of the rule %v", describe(req), b)
	}
	back, err := readRequest(t, s.t, nil, b, req, noLimit)
	if err != nil {
		if strings.Contains(err.Error(), "is required") {
			// The message lacked the field before.
			return true
		}
		t.Fatalf("the request %s for %x does not read back: %v", describe(req), data, err)
	}
	want, got := s.read(t, m.Input().Name(), data), s.read(t, m.Input().Name(), back)
	if want == nil {
		return true
	}
	emptyBody(b, want)
	if got == nil || !proto.Equal(got, want) {
		t.Fatalf("the request %s\nfor  %v\nreads as %v", describe(req), want, got)
	}
	return true
}

// checkReply holds the response with the reply data to a call by the rule b to
// what the package promises: it is strict JSON or raw content, and reads back as
// the reply, or as the field of it that the rule names.
func (s *service) checkReply(t *testing.T, b *httprule.Binding, data []byte) {
	t.Helper()
	res, err := writeResponse(t, s.t, b, data, noLimit)
	if err != nil {
		if code, _ := errcode.CodeOf(err); code != "RZ-UP-004" || res != nil {
			t.Fatalf("WriteResponse(%x) = %v, %v", data, res, err)
		}
		return
	}
	m, f := b.Method().Output(), b.ResponseField()
	of := m
	if f != nil {
		of = f.Message()
	}
	raw := of != nil && of.WellKnown() == descriptor.HTTPBody && (f == nil || !f.Repeated())
	if !raw {
		if err := jsonval.Validate(res.Body, jsonval.ScanOptions{}); err != nil || !slices.Equal(res.ContentType, []string{"application/json"}) {
			t.Fatalf("WriteResponse(%x) = %q %s, which is no strict JSON: %v", data, res.ContentType, res.Body, err)
		}
	}
	back, status, err := readResponse(t, s.t, nil, b, res, noLimit)
	switch {
	case err != nil && strings.Contains(err.Error(), "is required"):
		return
	case err != nil || status != nil:
		t.Fatalf("the response %q %s of %x does not read back: %+v, %v", res.ContentType, res.Body, data, status, err)
	}
	again, err := writeResponse(t, s.t, b, back, noLimit)
	if err != nil || !slices.Equal(again.ContentType, res.ContentType) || !bytes.Equal(again.Body, res.Body) {
		t.Fatalf("the response %q %s of %x is %v after a round trip, %v", res.ContentType, res.Body, data, again, err)
	}
	if want := s.read(t, m.Name(), data); f == nil && !raw && want != nil && !proto.Equal(s.read(t, m.Name(), back), want) {
		t.Fatalf("the response %s\nof   %v\nreads as %v", res.Body, want, s.read(t, m.Name(), back))
	}
}

// checkStatus holds the response with a status, and the status that is read
// from it, to what the package promises. clean says that it reads back whole.
func (s *service) checkStatus(t *testing.T, b *httprule.Binding, status *transcode.Status, clean bool, limit int) {
	t.Helper()
	res, whole := writeStatus(t, s.t, status, limit)
	if err := jsonval.Validate(res.Body, jsonval.ScanOptions{}); err != nil {
		t.Fatalf("WriteStatus(%+v) = %s, which is no strict JSON: %v", status, res.Body, err)
	}
	if res.Status != status.Code.HTTPStatus() || (len(res.Body) > limit && len(res.Body) > len(`{"code":16}`)) || (!whole && limit == noLimit) {
		t.Fatalf("WriteStatus(%+v) = %d %s, %t with a limit of %d", status, res.Status, res.Body, whole, limit)
	}
	got := s.checkFailure(t, b, res)
	if status.Code <= transcode.Unauthenticated && got.Code != status.Code {
		t.Fatalf("the status of %s has the code %v, want %v", res.Body, got.Code, status.Code)
	}
	if clean && whole && !equalStatus(*got, *status) {
		t.Fatalf("the status %+v is %+v after a round trip by %s", status, got, res.Body)
	}
}

// checkFailure holds the status of a failed response to what the package
// promises: a gRPC response carries it in its trailer fields, and it reads back
// from its own JSON form.
func (s *service) checkFailure(t *testing.T, b *httprule.Binding, res *transcode.Response) *transcode.Status {
	t.Helper()
	_, got, err := readResponse(t, s.t, nil, b, res, noLimit)
	if err != nil || got == nil || got.Code == transcode.OK || got.Code > transcode.Unauthenticated {
		t.Fatalf("ReadResponse(%d %q %s) = %+v, %v", res.Status, res.ContentType, res.Body, got, err)
	}
	if n := trailerFields(got); n > maxTrailers || len(got.Details) > 64 {
		t.Fatalf("the status of %s has %d details and takes %d bytes of trailer fields", res.Body, len(got.Details), n)
	}
	again, whole := writeStatus(t, s.t, got, noLimit)
	if _, back, err := readResponse(t, s.t, nil, b, again, noLimit); !whole || err != nil || back == nil || !equalStatus(*back, *got) {
		t.Fatalf("the status %+v is %+v after a round trip by %s, %v", got, back, again.Body, err)
	}
	return got
}

// TestAnyCallAndBack makes calls at random by rules at random: of each message
// that a rule carries, the request reads back as the message, and so do replies
// and statuses from their responses.
func TestAnyCallAndBack(t *testing.T) {
	carried, total := 0, 0
	for seed := range uint64(200) {
		s := randomService(t, seed)
		r := newRandomCalls(s, seed)
		for _, b := range s.t.Bindings() {
			for range 6 {
				total++
				if s.checkCall(t, b.Method(), r.message(t, b.Method().Input())) {
					carried++
				}
				s.checkReply(t, b, r.message(t, b.Method().Output()))
				status, clean := r.status(t)
				s.checkStatus(t, b, status, clean, []int{noLimit, 2000, 100, 1}[r.IntN(4)])
			}
		}
	}
	if carried < total/3 {
		t.Errorf("a request carries %d of %d messages, which shows little", carried, total)
	}
}

// services keeps the services of a fuzz target.
type services map[uint64]*service

// at returns the service that seed names.
func (all services) at(tb testing.TB, seed uint64) *service {
	tb.Helper()
	s := all[seed]
	if s == nil {
		if len(all) == 64 {
			clear(all)
		}
		s = randomService(tb, seed)
		all[seed] = s
	}
	return s
}

// FuzzRequest holds the way of a request to a message and to JSON to its
// promises: for a service at random, which seed names, and any request line and
// body, with a content type of its own before a line break. A request of a rule
// is a message of its method, which has a JSON form and a request that carries
// it, or it is an error with a code of the client. The body as a message, a
// reply and a status goes the other way.
func FuzzRequest(f *testing.F) {
	for seed := range uint64(40) {
		s := randomService(f, seed)
		r := newRandomCalls(s, seed)
		for _, b := range s.t.Bindings() {
			if _, req, err := writeRequest(f, s.t, b.Method(), r.message(f, b.Method().Input()), noLimit); err == nil {
				target := req.Path
				if req.Query != "" {
					target += "?" + req.Query
				}
				f.Add(seed, req.Method+" "+target, strings.Join(req.ContentType, "")+"\n"+string(req.Body))
			}
		}
	}
	// Messages with fields that the set does not know, and with an element that
	// says nothing: a request carries what they mean, not their bytes.
	f.Add(uint64(0), "0", "%3\xe6U{")
	f.Add(uint64(554), "0", "\n\x00")
	all := services{}
	f.Fuzz(func(t *testing.T, seed uint64, line, body string) {
		s := all.at(t, seed)
		for _, b := range s.t.Bindings() {
			s.checkCall(t, b.Method(), []byte(body))
			s.checkReply(t, b, []byte(body))
		}
		method, target, _ := strings.Cut(line, " ")
		path, query, _ := strings.Cut(target, "?")
		normalized, err := routematch.NormalizePath(path)
		if err != nil {
			return
		}
		req := &transcode.Request{Method: method, Path: normalized, Query: query, ContentType: []string{"application/json"}, Body: []byte(body)}
		if contentType, content, own := strings.Cut(body, "\n"); own {
			req.ContentType, req.Body = []string{contentType}, []byte(content)
		}
		b, answer := s.table.Find(req.Method, req.Path)
		if answer != httprule.Found {
			return
		}
		data, err := readRequest(t, s.t, nil, b, req, noLimit)
		if err != nil {
			if code, _ := errcode.CodeOf(err); code != "RZ-RT-028" && code != "RZ-RT-029" || len(err.Error()) > 1024 {
				t.Fatalf("ReadRequest(%s) = %v", describe(req), err)
			}
			return
		}
		m := b.Method().Input()
		if s.read(t, m.Name(), data) == nil {
			t.Fatalf("ReadRequest(%s) = %x, which is no message", describe(req), data)
		}
		text, err := s.t.Codec().AppendJSON(nil, m, data, noLimit)
		if err != nil {
			// A parameter or a variable for a part of a time, of a list of paths or of an
			// Any takes what the whole has no JSON form for, and a request without
			// content may be a Value without a value. A body alone has a JSON form.
			if b.Body() == httprule.BodyAll && len(b.Template().Variables()) == 0 && len(req.Body) > 0 {
				t.Fatalf("the message %x of %s has no JSON form: %v", data, describe(req), err)
			}
			return
		}
		if back, err := s.t.Codec().AppendWire(nil, m, text, noLimit, message.Refuse); err != nil && !strings.Contains(err.Error(), "@type") || err == nil && !proto.Equal(s.read(t, m.Name(), back), s.read(t, m.Name(), data)) {
			t.Fatalf("the JSON form %s of %x reads back as %x, %v", text, data, back, err)
		}
		s.checkCall(t, b.Method(), data)
	})
}

// FuzzResponse holds the way of a response to a reply or a status to its
// promises: for a service at random, which seed names, and any HTTP status,
// content type and body. A reply is a message of the method, or an error with a
// code of the Upstream, and a status fits the trailer fields of a gRPC response.
func FuzzResponse(f *testing.F) {
	for seed := range uint64(20) {
		s := randomService(f, seed)
		r := newRandomCalls(s, seed)
		for _, b := range s.t.Bindings() {
			if res, err := writeResponse(f, s.t, b, r.message(f, b.Method().Output()), noLimit); err == nil {
				f.Add(seed, res.Status, strings.Join(res.ContentType, ""), res.Body)
			}
			status, _ := r.status(f)
			res, _ := writeStatus(f, s.t, status, noLimit)
			f.Add(seed, res.Status, "application/json", res.Body)
			f.Add(seed, res.Status, "application/json", slices.Concat([]byte(`{"error":{"status":"`+status.Code.String()+`",`), res.Body[1:], []byte("}")))
		}
	}
	all := services{}
	f.Fuzz(func(t *testing.T, seed uint64, status int, contentType string, body []byte) {
		s := all.at(t, seed)
		res := &transcode.Response{Status: status, ContentType: []string{contentType}, Body: body}
		for _, b := range s.t.Bindings() {
			if status < 200 || status > 299 {
				s.checkFailure(t, b, res)
				// It is the same for every rule.
				return
			}
			data, got, err := readResponse(t, s.t, nil, b, res, noLimit)
			if err != nil {
				if code, _ := errcode.CodeOf(err); code != "RZ-UP-004" || len(err.Error()) > 1024 {
					t.Fatalf("ReadResponse(%d %q %s) = %v", status, contentType, body, err)
				}
				continue
			}
			if typ := b.Method().Output().Name(); got != nil || s.read(t, typ, data) == nil {
				t.Fatalf("ReadResponse(%d %q %s) = %x, %+v, which is no message of type %s", status, contentType, body, data, got, typ)
			}
			s.checkReply(t, b, data)
		}
	})
}
