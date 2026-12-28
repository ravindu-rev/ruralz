// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"maps"
	"net/http"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// TestAnswer: a call that ends before it had anything gets the status in the words of
// its protocol: in the trailers of gRPC, or its header section over HTTP/1.0, which has
// no trailers, in the header section of gRPC-Web, whichever form a client reads, in the
// envelope that ends a stream of Connect, and as the JSON and the HTTP status of an
// error for a unary call of it. The metadata goes with it, and so do the details.
func TestAnswer(t *testing.T) {
	plain := field.Status{Code: transcode.Unavailable, Message: "RZ-RT-005: Node at capacity"}
	detailed := field.Status{Code: transcode.NotFound, Message: "50% \xff", Details: details(t, transcode.NotFound, "50%", &durationpb.Duration{Seconds: 5})}
	type fields = map[string]string
	for _, tc := range []struct {
		name string
		c    Call
		st   field.Status
		want Answer
	}{
		{
			"gRPC",
			Call{Protocol: GRPC, Codec: "json", media: "application/grpc+json"},
			plain,
			Answer{Status: 200, Header: head(fields{"Content-Type": "application/grpc+json", "Trailer": "Grpc-Message, Grpc-Status, Shop"}), Trailer: head(fields{"Grpc-Status": "14", "Grpc-Message": plain.Message, "Shop": "north"})},
		},
		{
			"gRPC over HTTP/1.0",
			Call{Protocol: GRPC, Codec: "proto", media: "application/grpc", noTrailers: true},
			plain,
			Answer{Status: 200, Header: head(fields{"Content-Type": "application/grpc", "Grpc-Status": "14", "Grpc-Message": plain.Message, "Shop": "north"})},
		},
		{
			"gRPC-Web",
			Call{Protocol: Web, Codec: "proto", media: "application/grpc-web"},
			plain,
			Answer{Status: 200, Header: head(fields{"Content-Type": "application/grpc-web", "Grpc-Status": "14", "Grpc-Message": plain.Message, "Shop": "north"})},
		},
		{
			"gRPC-Web in text",
			Call{Protocol: Web, Codec: "json", Text: true, TextAnswer: true, media: "application/grpc-web-text+json"},
			plain,
			Answer{Status: 200, Header: head(fields{"Content-Type": "application/grpc-web-text+json", "Grpc-Status": "14", "Grpc-Message": plain.Message, "Shop": "north"})},
		},
		{
			"Connect with envelopes",
			Call{Protocol: Connect, Codec: "proto", media: "application/connect+proto"},
			plain,
			Answer{Status: 200, Header: head(fields{"Content-Type": "application/connect+proto"}), Body: envelope(`{"error":{"code":"unavailable","message":"RZ-RT-005: Node at capacity"},"metadata":{"Shop":["north"]}}`)},
		},
		{
			"unary Connect",
			Call{Protocol: ConnectUnary, Codec: "proto", media: "application/proto"},
			plain,
			Answer{Status: 503, Header: head(fields{"Content-Type": "application/json", "Shop": "north"}), Body: []byte(`{"code":"unavailable","message":"RZ-RT-005: Node at capacity"}`)},
		},
		{
			"a GET",
			Call{Protocol: ConnectUnary, Codec: "x\r\ny", Get: true, media: "application/x\r\ny"},
			plain,
			Answer{Status: 503, Header: head(fields{"Content-Type": "application/json", "Shop": "north"}), Body: []byte(`{"code":"unavailable","message":"RZ-RT-005: Node at capacity"}`)},
		},
		{
			"details, and text that is no UTF-8",
			Call{Protocol: ConnectUnary, Codec: "proto", media: "application/proto"},
			detailed,
			Answer{Status: 404, Header: head(fields{"Content-Type": "application/json", "Shop": "north"}), Body: []byte(`{"code":"not_found","message":"50% ` + "\uFFFD" + `","details":[{"type":"google.protobuf.Duration","value":"CAU","debug":"5s"}]}`)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := NewErrors().Answer(tc.c, &tc.st, http.Header{"Shop": {"north"}})
			if got.Status != tc.want.Status || string(got.Body) != string(tc.want.Body) {
				t.Errorf("Answer = %d %q, want %d %q", got.Status, got.Body, tc.want.Status, tc.want.Body)
			}
			if !maps.EqualFunc(got.Header, tc.want.Header, slices.Equal) {
				t.Errorf("the header section is %v, want %v", got.Header, tc.want.Header)
			}
			if !maps.EqualFunc(got.Trailer, tc.want.Trailer, slices.Equal) {
				t.Errorf("the trailer section is %v, want %v", got.Trailer, tc.want.Trailer)
			}
		})
	}
}

// head returns the header section of of.
func head(of map[string]string) http.Header {
	h := http.Header{}
	for k, v := range of {
		h.Set(k, v)
	}
	return h
}

// envelope returns text as the envelope that ends a stream of Connect.
func envelope(text string) []byte {
	return append([]byte{2, 0, 0, 0, byte(len(text))}, text...) //nolint:gosec // G115: the texts of the tests are short.
}

// details returns the encoded google.rpc.Status of code and message with list.
func details(t *testing.T, code transcode.Code, message string, list ...proto.Message) []byte {
	t.Helper()
	b := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), uint64(code))
	b = protowire.AppendString(protowire.AppendTag(b, 2, protowire.BytesType), message)
	for _, m := range list {
		v, err := anypb.New(m)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := proto.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		b = protowire.AppendBytes(protowire.AppendTag(b, 3, protowire.BytesType), raw)
	}
	return b
}

// TestErrorKeepsDetails: the details of a status are those of the error that connect-go
// sends, in their order. Details that are no google.rpc.Status leave the code and the
// message.
func TestErrorKeepsDetails(t *testing.T) {
	sent := []*durationpb.Duration{{Seconds: 5, Nanos: 1}, {Seconds: 903}}
	st := field.Status{Code: transcode.FailedPrecondition, Message: "no pens", Details: details(t, transcode.FailedPrecondition, "no pens", sent[0], sent[1])}
	err := Error(&st, http.Header{"Shop": {"north"}})
	if err.Message() != "no pens" || len(err.Details()) != len(sent) || err.Meta().Get("Shop") != "north" {
		t.Fatalf("Error = %v with %d details and the metadata %v, want 2 details and the shop", err, len(err.Details()), err.Meta())
	}
	for i, want := range sent {
		v, e := err.Details()[i].Value()
		if e != nil || !proto.Equal(v, want) {
			t.Errorf("detail %d is %v, %v, want %v", i, v, e, want)
		}
	}
	st.Details = st.Details[:len(st.Details)-1]
	if err := Error(&st, nil); err.Message() != "no pens" || len(err.Details()) != 0 {
		t.Errorf("Error = %v with %d details, want none of a status that ends early", err, len(err.Details()))
	}
}

// TestRefused: the status of a call that the Node or a Policy answers holds the RZ
// code with its title, and the detail behind it, under the gRPC code of the outcome,
// which the RZ code decides where the HTTP status does not
// (docs/architecture/07-multi-protocol.md "Status mapping").
func TestRefused(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		code, detail string
		want         field.Status
	}{
		{"no Route", 404, "RZ-RT-001", "", field.Status{Code: transcode.Unimplemented, Message: "RZ-RT-001: No matching Route"}},
		{"no procedure, with a detail", 404, "RZ-RT-001", "gRPC needs HTTP/2", field.Status{Code: transcode.Unimplemented, Message: "RZ-RT-001: No matching Route: gRPC needs HTTP/2"}},
		{"no credentials", 401, "RZ-AUTH-001", "", field.Status{Code: transcode.Unauthenticated, Message: "RZ-AUTH-001: Unauthorized"}},
		{"a connection without credentials", 421, "RZ-AUTH-008", "", field.Status{Code: transcode.Unauthenticated, Message: "RZ-AUTH-008: Misdirected Request"}},
		{"denied", 403, "RZ-AUTH-010", "", field.Status{Code: transcode.PermissionDenied, Message: "RZ-AUTH-010: Forbidden"}},
		{"too many", 429, "RZ-RL-001", "", field.Status{Code: transcode.ResourceExhausted, Message: "RZ-RL-001: Too Many Requests"}},
		{"a message over the limit", 413, "RZ-RT-003", "", field.Status{Code: transcode.ResourceExhausted, Message: "RZ-RT-003: Request body too large"}},
		{"too many fields", 431, "RZ-RT-002", "", field.Status{Code: transcode.ResourceExhausted, Message: "RZ-RT-002: Request header block too large"}},
		{"a chunk over its cap", 502, "RZ-RT-013", "", field.Status{Code: transcode.ResourceExhausted, Message: "RZ-RT-013: Streamed chunk too large"}},
		{"a reply over its cap", 502, "RZ-UP-010", "", field.Status{Code: transcode.ResourceExhausted, Message: "RZ-UP-010: Bad Gateway"}},
		{"another failure of the leg", 502, "RZ-UP-001", "", field.Status{Code: transcode.Unavailable, Message: "RZ-UP-001: Bad Gateway"}},
		{"overload", 503, "RZ-RT-005", "", field.Status{Code: transcode.Unavailable, Message: "RZ-RT-005: Node at capacity"}},
		{"the deadline", 504, "RZ-UP-003", "", field.Status{Code: transcode.DeadlineExceeded, Message: "RZ-UP-003: Gateway Timeout"}},
		{"a message that does not fit", 400, "RZ-RT-029", "items: no list", field.Status{Code: transcode.InvalidArgument, Message: "RZ-RT-029: Request does not fit the gRPC method: items: no list"}},
		{"a fault", 500, "RZ-RT-025", "", field.Status{Code: transcode.Internal, Message: "RZ-RT-025: Internal fault"}},
		{"a Policy's own answer", 409, "", "", field.Status{Code: transcode.Aborted, Message: "Conflict"}},
		{"a status without a name", 599, "", "", field.Status{Code: transcode.Unknown, Message: "Refused"}},
		{"a redirect", 302, "", "", field.Status{Code: transcode.Unknown, Message: "Found"}},
		{"success, which is no refusal", 204, "", "", field.Status{Code: transcode.Unknown, Message: "No Content"}},
	} {
		got := Refused(tc.status, tc.code, tc.detail)
		if got.Code != tc.want.Code || got.Message != tc.want.Message || got.Details != nil {
			t.Errorf("%s: Refused(%d, %q, %q) = %v %q, want %v %q", tc.name, tc.status, tc.code, tc.detail, got.Code, got.Message, tc.want.Code, tc.want.Message)
		}
	}
}
