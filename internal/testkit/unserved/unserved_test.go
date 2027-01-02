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

// TestRegistry: a build of M3 refuses every feature of the table where a
// resource holds it, and a build of M4 none.
func TestRegistry(t *testing.T) {
	set, err := schemaidx.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := set.Index(v1alpha1.APIVersion)
	if !ok {
		t.Fatalf("no schema of %s", v1alpha1.APIVersion)
	}
	check := func(release int, kind v1alpha1.Kind, spec string) []string {
		t.Helper()
		src := "apiVersion: " + v1alpha1.APIVersion + "\nkind: " + string(kind) + "\nmetadata: {name: events}\nspec:\n" + spec
		files := &tree.FileTable{}
		id := files.Add(tree.File{Path: "u.yaml", Role: tree.RoleBase})
		docs, ds, err := profile.Parse(t.Context(), []byte(src), id, "u.yaml", profile.FormatYAML, profile.Options{})
		if err != nil || len(ds) > 0 || len(docs) != 1 {
			t.Fatalf("parse: %v %v", err, ds)
		}
		found, err := Registry(milestone.Serving{Release: release}).CheckFeatures(idx, kind, "events", docs[0].Root, files.Location)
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
		name string
		kind v1alpha1.Kind
		spec string
		// want is what a build of M3 refuses.
		want []string
	}{
		{"a kafka Upstream", v1alpha1.KindUpstream, "  protocol: kafka\n  messaging: {topic: orders}\n", []string{"spec.protocol", "spec.messaging"}},
		{"a nats Upstream", v1alpha1.KindUpstream, "  protocol: nats\n  messaging: {topic: orders}\n", []string{"spec.protocol", "spec.messaging"}},
		{"a mqtt Upstream", v1alpha1.KindUpstream, "  protocol: mqtt\n  messaging: {topic: orders}\n", []string{"spec.protocol", "spec.messaging"}},
		{"an event source", v1alpha1.KindGateway, "  eventSources: [{name: orders}]\n", []string{"spec.eventSources"}},
		{"MQTT listeners", v1alpha1.KindGateway, "  listeners:\n    - {name: a, protocol: mqtt, mqtt: {authentication: jwt}}\n    - {name: b, protocol: mqtts}\n", []string{"spec.listeners[name=a].protocol", "spec.listeners[name=a].mqtt", "spec.listeners[name=b].protocol"}},
		{"a Route for messages", v1alpha1.KindRoute, "  match: {topic: \"{all...}\"}\n  eventSources: [orders]\n", []string{"spec.match.topic", "spec.eventSources"}},
		{"what every build serves", v1alpha1.KindGateway, "  listeners: [{name: web, protocol: http}]\n", nil},
	} {
		if got := check(3, tt.kind, tt.spec); !slices.Equal(got, tt.want) {
			t.Errorf("a build of M3 refuses %q of %s, want %q", got, tt.name, tt.want)
		}
		if got := check(4, tt.kind, tt.spec); len(got) != 0 {
			t.Errorf("a build of M4 refuses %q of %s, want nothing", got, tt.name)
		}
	}
}
