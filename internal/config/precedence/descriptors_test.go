// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package precedence

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/reach"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The answers of internal/grpc/reach are those that stage I asks for.
var _ MethodOracle = reach.Oracle[*hub.Bundle, *v1alpha1.PinnedContent](nil)

// TestDescriptorSetsAsOracle reads the methods of a match.grpc Route from the
// descriptor set that its Upstream pins: a Policy that reads a whole body is
// RZ-CFG-064 unless the set proves every matched method unary.
func TestDescriptorSetsAsOracle(t *testing.T) {
	set := descriptortest.Parse(t, descriptortest.Text(`syntax = "proto3"; package shop; message M {}
		service Orders { rpc Get (M) returns (M); rpc Watch (M) returns (stream M); }
		service Carts { rpc Get (M) returns (M); rpc Put (M) returns (M); }`))
	opts := oracles()
	opts.Methods = reach.Oracle[*hub.Bundle, *v1alpha1.PinnedContent](func(_ *hub.Bundle, d *v1alpha1.PinnedContent) (*descriptor.Set, bool) {
		return set, d.Image == ""
	})
	for _, tc := range []struct {
		name string
		grpc v1alpha1.GRPCMatch
		pin  *v1alpha1.PinnedContent
		want bool
	}{
		{"unary method", v1alpha1.GRPCMatch{Service: "shop.Orders", Method: "Get"}, unaryPin(), false},
		{"streaming method", v1alpha1.GRPCMatch{Service: "shop.Orders", Method: "Watch"}, unaryPin(), true},
		{"service with a stream", v1alpha1.GRPCMatch{Service: "shop.Orders"}, unaryPin(), true},
		{"unary service", v1alpha1.GRPCMatch{Service: "shop.Carts"}, unaryPin(), false},
		{"unknown method", v1alpha1.GRPCMatch{Service: "shop.Carts", Method: "Delete"}, unaryPin(), true},
		{"unknown service", v1alpha1.GRPCMatch{Service: "shop.Users"}, unaryPin(), true},
		{"content that is not at hand", v1alpha1.GRPCMatch{Service: "shop.Orders"}, imagePin(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuilder()
			b.policy("check", v1alpha1.PolicyTypeAuthzCEL, authzCfg("request.body.ok"))
			describe(b.speaking(v1alpha1.UpstreamProtocolGRPC, "up"), tc.pin)
			b.route("r", []string{"check"}, nil, []string{"up"}).Spec.Match.GRPC = &tc.grpc
			_, ds, err := mustNew(t, nil, opts).Run(t.Context(), b.bundle(), nil, 1)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, d := range ds {
				got = append(got, fitText(d))
			}
			if (len(got) > 0) != tc.want || tc.want && !strings.HasPrefix(got[0], CodeProtocol) {
				t.Errorf("findings %q, want RZ-CFG-064: %v", got, tc.want)
			}
		})
	}
}
