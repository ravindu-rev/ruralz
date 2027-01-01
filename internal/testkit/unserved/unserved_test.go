// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package unserved

import (
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestRegistry: a build of M3 refuses every feature of the table where an
// Upstream holds it, and a build of M4 none.
func TestRegistry(t *testing.T) {
	set, err := schemaidx.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := set.Index(v1alpha1.APIVersion)
	if !ok {
		t.Fatalf("no schema of %s", v1alpha1.APIVersion)
	}
	check := func(release int, protocol string) []string {
		t.Helper()
		src := "apiVersion: " + v1alpha1.APIVersion + "\nkind: Upstream\nmetadata: {name: events}\nspec:\n  protocol: " + protocol + "\n  messaging: {topic: orders}\n"
		files := &tree.FileTable{}
		id := files.Add(tree.File{Path: "u.yaml", Role: tree.RoleBase})
		docs, ds, err := profile.Parse(t.Context(), []byte(src), id, "u.yaml", profile.FormatYAML, profile.Options{})
		if err != nil || len(ds) > 0 || len(docs) != 1 {
			t.Fatalf("parse: %v %v", err, ds)
		}
		found, err := Registry(milestone.Serving{Release: release}).CheckFeatures(idx, v1alpha1.KindUpstream, "events", docs[0].Root, files.Location)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, d := range found {
			out = append(out, d.Path.String())
		}
		return out
	}
	for _, tt := range []struct {
		release  int
		protocol string
		want     []string
	}{
		{3, "kafka", []string{"spec.protocol", "spec.messaging"}},
		{3, "nats", []string{"spec.protocol", "spec.messaging"}},
		{3, "mqtt", []string{"spec.protocol", "spec.messaging"}},
		{4, "kafka", nil},
		{4, "nats", nil},
		{4, "mqtt", nil},
	} {
		if got := check(tt.release, tt.protocol); !slices.Equal(got, tt.want) {
			t.Errorf("a build of M%d refuses %q of a %s Upstream, want %q", tt.release, got, tt.protocol, tt.want)
		}
	}
}
