// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package lkg

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// pinned returns an artifact reference pinned by a digest of c.
func pinned(name, c string) string {
	return "registry.example/acme/" + name + "@sha256:" + strings.Repeat(c, 64)
}

// TestArtifacts covers the artifacts of canonical content: every Plugin's
// image, attached or not, and the bundle of an authz.opa and an
// authz.cedar Policy, each once; an inline module, a bundle member of
// another Policy type and content that does not decode name none.
func TestArtifacts(t *testing.T) {
	doc := func(resources ...string) string {
		return `{"format":"ruralz.canonical.v1","resources":[` + strings.Join(resources, ",") + `]}`
	}
	plugin := func(name, image string) string {
		return `{"kind":"Plugin","metadata":{"name":"` + name + `"},"spec":{"image":"` + image + `","limits":{"memoryBytes":16777216}}}`
	}
	policy := func(typ, config string) string {
		return `{"kind":"Policy","metadata":{"name":"p"},"spec":{"type":"` + typ + `","config":` + config + `}}`
	}
	geo, opa, cedar := pinned("geo", "a"), pinned("opa", "b"), pinned("cedar", "c")
	for _, tt := range []struct {
		name, content string
		want          []string
	}{
		{name: "none", content: doc(`{"kind":"Gateway","spec":{"admin":{"port":9901}}}`)},
		{
			name: "every kind",
			content: doc(plugin("geo", geo), policy("authz.opa", `{"bundle":"`+opa+`","query":"data.x"}`),
				policy("authz.cedar", `{"bundle":"`+cedar+`"}`)),
			want: []string{cedar, geo, opa},
		},
		{name: "one artifact named twice", content: doc(plugin("geo", geo), plugin("geo-2", geo)), want: []string{geo}},
		{name: "an inline module", content: doc(policy("authz.opa", `{"module":"package x"}`))},
		{name: "a bundle of another Policy type", content: doc(policy("headers", `{"bundle":"`+opa+`"}`))},
		{name: "a Policy without config", content: doc(`{"kind":"Policy","spec":{"type":"authz.opa"}}`)},
		{name: "members of other types", content: doc(plugin("geo", geo), policy("authz.opa", `[]`), `{"kind":"Plugin","spec":7}`), want: []string{geo}},
		{name: "not JSON", content: `{"resources":[`},
		{name: "empty", content: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Artifacts([]byte(tt.content)); !slices.Equal(got, tt.want) {
				t.Errorf("Artifacts = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestStoreArtifacts: the artifacts of both Revisions on disk count, a
// Revision both pointers name once, and a pointer or content that is
// missing or damaged adds none.
func TestStoreArtifacts(t *testing.T) {
	r := newRig(t)
	content := func(image string) string {
		return `{"format":"ruralz.canonical.v1","resources":[{"kind":"Plugin","spec":{"image":"` + image + `"}}]}`
	}
	good, canary := pinned("good", "a"), pinned("canary", "b")
	if got := r.s.Artifacts(); len(got) != 0 {
		t.Errorf("Artifacts of an empty directory = %v", got)
	}
	first := rev(content(good))
	if err := r.s.WriteDelivered(r.lock, first, record("k").WithPromotion(promotion("k")), true); err != nil {
		t.Fatal(err)
	}
	if got := r.s.Artifacts(); !slices.Equal(got, []string{good}) {
		t.Errorf("Artifacts = %v, want the one Revision's", got)
	}
	if err := r.s.WriteDelivered(r.lock, rev(content(canary)), record("k"), false); err != nil {
		t.Fatal(err)
	}
	if got := r.s.Artifacts(); !slices.Equal(got, []string{canary, good}) {
		t.Errorf("Artifacts = %v, want the candidate's and Last-Known-Good's", got)
	}
	if err := os.Remove(r.s.Path(ContentName(first.Digest))); err != nil {
		t.Fatal(err)
	}
	if got := r.s.Artifacts(); !slices.Equal(got, []string{canary}) {
		t.Errorf("Artifacts without Last-Known-Good's content = %v, want the candidate's", got)
	}
}
