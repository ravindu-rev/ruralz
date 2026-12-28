// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reach_test

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
)

// TestUnary proves the calls of a gRPC criterion unary by a set, and says when
// the set is not known.
func TestUnary(t *testing.T) {
	set := descriptortest.Parse(t, descriptortest.Text(calls))
	// The content of a Bundle, by its name.
	oracle := reach.Oracle[map[string]*descriptor.Set, string](func(bundle map[string]*descriptor.Set, content string) (*descriptor.Set, bool) {
		set, known := bundle[content]
		return set, known
	})
	bundle := map[string]*descriptor.Set{"calls": set}
	for _, tc := range []struct {
		service, method string
		want            bool
	}{
		{"shop.v1.Cart", "Get", true},
		{"shop.v1.Cart", "Put", true},
		{"shop.v1.Cart", "Watch", false},
		{"shop.v1.Cart", "", false},
		{"shop.v1.Order", "", true},
		{"shop.v1.Order", "Put", false},
		{"shop.v1.None", "", false},
		{"shop.v1", "", false},
		{"", "", false},
	} {
		if got := reach.Unary(set, tc.service, tc.method); got != tc.want {
			t.Errorf("Unary(%q, %q) = %v, want %v", tc.service, tc.method, got, tc.want)
		}
		if unary, known := oracle.Unary(bundle, "calls", tc.service, tc.method); unary != tc.want || !known {
			t.Errorf("the oracle on %q, %q = %v, %v, want %v, true", tc.service, tc.method, unary, known, tc.want)
		}
		if unary, known := oracle.Unary(bundle, "image", tc.service, tc.method); unary || known {
			t.Errorf("the oracle without the content on %q, %q = %v, %v, want false, false", tc.service, tc.method, unary, known)
		}
	}
}

// TestStreamsOfAService sees each type of stream.
func TestStreamsOfAService(t *testing.T) {
	for _, tc := range []struct {
		types string
		want  bool
	}{
		{"(M) returns (M)", true},
		{"(stream M) returns (M)", false},
		{"(M) returns (stream M)", false},
		{"(stream M) returns (stream M)", false},
	} {
		set := descriptortest.Parse(t, descriptortest.Text(`syntax = "proto3"; package p; message M {} service S { rpc Do `+tc.types+`; }`))
		if got := reach.Unary(set, "p.S", ""); got != tc.want {
			t.Errorf("Unary() of a service with %s = %v, want %v", tc.types, got, tc.want)
		}
		if got := first(t, set).Unary(); got != tc.want {
			t.Errorf("Unary() of a method %s = %v, want %v", tc.types, got, tc.want)
		}
	}
}
