// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package checks

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// shopGraph is a supergraph with one subgraph.
const shopGraph = `schema
  @link(url: "https://specs.apollo.dev/link/v1.0")
  @link(url: "https://specs.apollo.dev/join/v0.3", for: EXECUTION)
{
  query: Query
}

enum join__Graph {
  SHOP @join__graph(name: "shop", url: "http://shop.example/graphql")
}

type Query @join__type(graph: SHOP) {
  shop: String
}
`

// TestPinnedGraphQL covers the hooks of the two fields that pin GraphQL. The
// value of a supergraph is the graphql.Federation that stage H holds
// graphql.subgraphs against and stage K plans documents with, and that of
// trusted documents the *graphql.Trusted whose documents stage K checks; each
// stage takes a value of another type for content that is not at hand. Content
// with findings has no value, and each finding has the code of its field and
// says its place in the content.
func TestPinnedGraphQL(t *testing.T) {
	const hint = "write a JSON object from the lower-case hexadecimal SHA-256 of each document to the document"
	for _, tt := range []struct {
		name  string
		field hub.PinnedField
		data  string
		want  []hub.PinnedFinding
	}{
		{name: "a supergraph", field: hub.PinnedSupergraph, data: shopGraph},
		{
			name: "the schema of a service", field: hub.PinnedSupergraph, data: "type Query { shop: String }",
			want: []hub.PinnedFinding{{
				Code:    "RZ-CFG-062",
				Message: "the document is no supergraph: it has no schema definition that links the join specification at 1:1",
				Hint:    "compose the subgraphs outside Ruralz and pin the supergraph SDL that the composition writes",
			}},
		},
		{
			name: "trusted documents", field: hub.PinnedTrustedDocuments,
			data: `{"96b7aa2709236287ebc62615f62cc1c8bc6f7a5c76efe325d2c935a604f35f2a":"{ shop }"}`,
		},
		{
			name: "two documents under names that are no hash", field: hub.PinnedTrustedDocuments, data: "{\"a\":\"{ shop }\",\n\"b\":\"{ shop }\"}",
			want: []hub.PinnedFinding{
				{Code: "RZ-CFG-005", Message: "a member of the map is not named by a lower-case hexadecimal SHA-256 at 1:2", Hint: hint},
				{Code: "RZ-CFG-005", Message: "a member of the map is not named by a lower-case hexadecimal SHA-256 at 2:1", Hint: hint},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hook := Pinned()[tt.field]
			if hook == nil {
				t.Fatalf("%s has no hook", tt.field)
			}
			value, fs, err := hook(t.Context(), []byte(tt.data))
			if err != nil || !slices.Equal(fs, tt.want) {
				t.Fatalf("the hook of %s gives the findings %+v, %v, want %+v", tt.field, fs, err, tt.want)
			}
			switch v := value.(type) {
			case nil:
				if tt.want == nil {
					t.Error("content without a finding has no value")
				}
			case graphql.Federation:
				if tt.want != nil || tt.field != hub.PinnedSupergraph {
					t.Errorf("the value is a supergraph, %T", v)
				}
			case *graphql.Trusted:
				if tt.want != nil || tt.field != hub.PinnedTrustedDocuments || v.Len() != 1 {
					t.Errorf("the value is a map of %d documents", v.Len())
				}
			default:
				t.Errorf("the value is a %T, which no stage takes", v)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, _, err := hook(ctx, []byte(tt.data)); !errors.Is(err, context.Canceled) {
				t.Errorf("the hook of a run that ended returns %v", err)
			}
		})
	}
}

// shopSource declares a service with a unary method alone and one that streams.
const shopSource = `
	syntax = "proto3";
	package shop.v1;
	message Order { string id = 1; }
	service Orders { rpc Get(Order) returns (Order); }
	service Updates {
		rpc Get(Order) returns (Order);
		rpc Watch(Order) returns (stream Order);
	}`

// TestPinnedDescriptors: the hook of grpc.descriptors reads a set once for the
// rest of the release, and says in one RZ-CFG-061 what is wrong with one that
// cannot be read. The end of its context is no finding.
func TestPinnedDescriptors(t *testing.T) {
	hook := Pinned()[hub.PinnedDescriptors]
	imported := descriptortest.Files(t, descriptortest.Source{Name: "a.proto", Text: `syntax = "proto3"; message A {}`},
		descriptortest.Source{Name: "b.proto", Text: `syntax = "proto3"; import "a.proto"; message B { A a = 1; }`})
	imported.File = imported.GetFile()[1:]
	good := descriptortest.Compile(t, descriptortest.Text(shopSource))
	for _, tt := range []struct {
		name, data, message, hint string
	}{
		{name: "a set", data: string(good)},
		{name: "a set without an import", data: string(descriptortest.Encode(t, imported)), message: `file "b.proto" imports "a.proto", which the FileDescriptorSet does not hold`, hint: "--include_imports"},
		{name: "no set", data: "syntax = \"proto3\";", message: "FileDescriptorSet"},
		{name: "nothing", message: "FileDescriptorSet"},
		{name: "a set that breaks off", data: string(good[:len(good)-1]), message: "FileDescriptorSet"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			value, findings, err := hook(t.Context(), []byte(tt.data))
			if err != nil {
				t.Fatal(err)
			}
			if tt.message == "" {
				if len(findings) != 0 || value == nil {
					t.Errorf("hook = %v, %v, want a set and no finding", value, findings)
				}
				return
			}
			if value != nil || len(findings) != 1 {
				t.Fatalf("hook = %v, %v, want one finding and no value", value, findings)
			}
			if f := findings[0]; f.Code != "RZ-CFG-061" || !strings.Contains(f.Message, tt.message) || !strings.Contains(f.Hint, tt.hint) {
				t.Errorf("finding %+v, want RZ-CFG-061 with %q and the hint %q", f, tt.message, tt.hint)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if value, findings, err := hook(ctx, good); !errors.Is(err, context.Canceled) || value != nil || findings != nil {
		t.Errorf("hook of an ended context = %v, %v, %v, want its error", value, findings, err)
	}
}

// TestGRPCMethods: the oracle of stage I reads the set that the hook made, the
// same one for every resource that pins the content, and says that it knows
// nothing where the set is not at hand.
func TestGRPCMethods(t *testing.T) {
	data := descriptortest.Compile(t, descriptortest.Text(shopSource))
	value, _, err := Pinned()[hub.PinnedDescriptors](t.Context(), data)
	if err != nil {
		t.Fatal(err)
	}
	file := &v1alpha1.PinnedContent{File: "shop.binpb", Digest: "sha256:aa"}
	moved := &v1alpha1.PinnedContent{File: "old/shop.binpb", Digest: "sha256:aa"}
	image := &v1alpha1.PinnedContent{Image: "registry.example/shop:1@sha256:bb"}
	b := new(hub.Bundle).WithPinned(map[hub.PinnedKey]any{{Field: hub.PinnedDescriptors, Name: hub.PinnedName(file)}: value})

	one, ok := Descriptors(b, file)
	two, same := Descriptors(b, moved)
	if !ok || !same || one != two {
		t.Errorf("Descriptors = %p, %v and %p, %v, want one set for one content", one, ok, two, same)
	}
	for _, c := range []*v1alpha1.PinnedContent{nil, image} {
		if set, ok := Descriptors(b, c); ok || set != nil {
			t.Errorf("Descriptors(%+v) = %v, %v, want none", c, set, ok)
		}
	}

	for _, tt := range []struct {
		name            string
		content         *v1alpha1.PinnedContent
		service, method string
		unary, known    bool
	}{
		{"a unary method", file, "shop.v1.Orders", "Get", true, true},
		{"a service of unary methods", file, "shop.v1.Orders", "", true, true},
		{"a method that streams", file, "shop.v1.Updates", "Watch", false, true},
		{"a service with one that streams", file, "shop.v1.Updates", "", false, true},
		{"a unary method beside one that streams", file, "shop.v1.Updates", "Get", true, true},
		{"a method the set lacks", file, "shop.v1.Orders", "List", false, true},
		{"a service the set lacks", file, "shop.v1.Carts", "", false, true},
		{"an image that is not at hand", image, "shop.v1.Orders", "Get", false, false},
	} {
		if unary, known := GRPCMethods().Unary(b, tt.content, tt.service, tt.method); unary != tt.unary || known != tt.known {
			t.Errorf("%s: Unary = %v, %v, want %v, %v", tt.name, unary, known, tt.unary, tt.known)
		}
	}
}
