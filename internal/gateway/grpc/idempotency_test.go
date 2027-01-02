// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// TestReversedIdempotency: the descriptor of the method that is called says whether an
// http Upstream may get the request twice at the same time, and not the HTTP method that
// the rule makes of the call. Each Upstream has its own descriptors
// (docs/architecture/07-multi-protocol.md "Reverse transcoding").
func TestReversedIdempotency(t *testing.T) {
	store := func(methods string) *descriptor.Set {
		return descriptortest.Parse(t, descriptortest.Text(`
			syntax = "proto3";
			package shop.v1;
			import "google/api/annotations.proto";
			message Item { string name = 1; }
			service Store {`+methods+`}
		`))
	}
	sets := []*descriptor.Set{
		store(`
			rpc Get(Item) returns (Item) { option idempotency_level = NO_SIDE_EFFECTS; option (google.api.http) = {post: "/get" body: "*"}; }
			rpc Set(Item) returns (Item) { option idempotency_level = IDEMPOTENT; option (google.api.http) = {patch: "/items/{name}"}; }
			rpc Take(Item) returns (Item) { option (google.api.http) = {get: "/take/{name}"}; }
		`),
		store(`
			rpc Get(Item) returns (Item) { option (google.api.http) = {get: "/items/{name}"}; }
			rpc Set(Item) returns (Item) { option idempotency_level = IDEMPOTENCY_UNKNOWN; option (google.api.http) = {put: "/items/{name}"}; }
			rpc Take(Item) returns (Item) { option idempotency_level = IDEMPOTENT; option (google.api.http) = {delete: "/items/{name}"}; }
		`),
	}
	ts := make([]*transcode.Transcoder, len(sets))
	for i, set := range sets {
		var err error
		if ts[i], err = transcode.New(t.Context(), set); err != nil {
			t.Fatal(err)
		}
	}
	rules, err := transcode.NewReverse(reach.New(&routematch.Criteria{GRPC: &routematch.GRPCCriteria{Service: "shop.v1.Store"}}), ts...)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{lib: &Library{}, rules: rules, upstreams: []string{"new", "old"}, limits: snapshot.Limits{MaxRequestBodyBytes: 1 << 20}}
	pen := []byte("\x0a\x03pen")
	for _, tc := range []struct {
		upstream, call, method string
		want                   snapshot.Idempotency
	}{
		{"new", "/shop.v1.Store/Get", http.MethodPost, snapshot.Idempotent},
		{"new", "/shop.v1.Store/Set", http.MethodPatch, snapshot.Idempotent},
		{"new", "/shop.v1.Store/Take", http.MethodGet, snapshot.NotIdempotent},
		{"old", "/shop.v1.Store/Get", http.MethodGet, snapshot.NotIdempotent},
		{"old", "/shop.v1.Store/Set", http.MethodPut, snapshot.NotIdempotent},
		{"old", "/shop.v1.Store/Take", http.MethodDelete, snapshot.Idempotent},
	} {
		o := &snapshot.Outbound{X: &filtertest.Exchange{PathV: tc.call, MethodV: http.MethodPost, Hdr: http.Header{}}, Body: body.NewMade(pen, true)}
		sent, err := (&reversed{s: s}).Request(t.Context(), o, tc.upstream)
		if err != nil {
			t.Fatalf("the request of %s at %s: %v", tc.call, tc.upstream, err)
		}
		if sent.Method != tc.method || sent.Idempotency != tc.want {
			t.Errorf("the request of %s at %s is a %s with the idempotency %d, want a %s with %d", tc.call, tc.upstream, sent.Method, sent.Idempotency, tc.method, tc.want)
		}
	}
}
