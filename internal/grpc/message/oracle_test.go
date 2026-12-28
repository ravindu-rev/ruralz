// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// newFiller returns what fills the messages of s with values at random, which
// seed names.
func newFiller(s *schema, seed uint64) *descriptortest.Filler {
	return descriptortest.NewFiller(s.files.Types, seed,
		"t.Scalars", "t.Tree", "t.Known", "t.two.Old", "r.M0", "r.M1",
		"google.protobuf.Timestamp", "google.protobuf.Struct", "google.protobuf.StringValue", "google.protobuf.Any", "google.protobuf.FieldMask", "google.protobuf.Empty")
}

// marshal returns the wire format of m.
func marshal(tb testing.TB, m proto.Message) []byte {
	tb.Helper()
	data, err := (proto.MarshalOptions{Deterministic: true, AllowPartial: true}).Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return data
}

// tree returns the value of JSON text.
func tree(tb testing.TB, text string) any {
	tb.Helper()
	v, _, err := jsonval.Decode([]byte(text), jsonval.Options{})
	if err != nil {
		tb.Fatalf("%v in %s", err, text)
	}
	return v
}

// everyType are the message types that the tests go over.
func everyType() []string {
	return []string{"t.Scalars", "t.Optionals", "t.Lists", "t.Maps", "t.Tree", "t.Known", "t.Choice", "t.two.Old", "t.two.Needs", "t.edition.Mixed"}
}

// TestAgreesWithTheProtobufLibrary converts messages at random both ways
// beside the protobuf library: both write the same JSON value, and read the
// same message back from the text of either.
func TestAgreesWithTheProtobufLibrary(t *testing.T) {
	s := newSchema(t)
	write := protojson.MarshalOptions{Resolver: s.files, AllowPartial: true}
	read := protojson.UnmarshalOptions{Resolver: s.files}
	for _, name := range everyType() {
		t.Run(name, func(t *testing.T) {
			r := newFiller(s, 1)
			for range 400 {
				m := s.oracle(t, name)
				r.Fill(m, 3)
				data := marshal(t, m)
				want, err := write.Marshal(m)
				if err != nil {
					t.Fatalf("the library cannot write %v: %v", m, err)
				}
				got := s.json(t, name, data)
				if !jsonval.Equal(tree(t, got), tree(t, string(want))) {
					t.Fatalf("AppendJSON(%x)\n got %s\nwant %s", data, got, want)
				}
				for _, text := range []string{got, string(want)} {
					back := s.unmarshal(t, name, s.wire(t, name, text))
					if !proto.Equal(back, m) {
						t.Fatalf("AppendWire(%s)\n got %v\nwant %v", text, back, m)
					}
				}
				other := s.oracle(t, name)
				if err := read.Unmarshal([]byte(got), other); err != nil || !proto.Equal(other, m) {
					t.Fatalf("the library reads %s\n as %v, %v\nwant %v", got, other, err, m)
				}
			}
		})
	}
}
