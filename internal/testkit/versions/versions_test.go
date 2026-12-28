// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package versions

import (
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// TestIn: every apiVersion of this source becomes the one asked for, in YAML
// and in JSON, and nothing else changes: not the group of the
// CustomResourceDefinitions, nor a version that no build serves.
func TestIn(t *testing.T) {
	const others = "\nruralz.io/v1alpha1 ruralz/v1 ruralz/v1alpha10 ruralz/v1beta1x\n"
	docs := func(yaml, json string) string {
		return "apiVersion: " + yaml + "\nkind: Route\n---\n" + `{"apiVersion": "` + json + `", "kind": "Route"}` + others
	}
	if got, want := In("ruralz/v9", docs(v1alpha1.APIVersion, v1beta1.APIVersion)), docs("ruralz/v9", "ruralz/v9"); got != want {
		t.Errorf("In =\n%s\nwant\n%s", got, want)
	}
}

// TestRegistries: each registry serves every apiVersion that a build of the
// last milestone does, in the same order of age, and only Deprecating's warns
// of one.
func TestRegistries(t *testing.T) {
	last := convert.DefaultFor(milestone.Serving{Release: milestone.Last})
	for name, tt := range map[string]struct {
		r       *convert.Registry
		warning string
	}{
		"All":         {All(), ""},
		"Deprecating": {Deprecating(), "- warning RZ-CFG-025 Route/r apiVersion: apiVersion ruralz/v1alpha1 is deprecated and is removed in 9.9.0 (use ruralz/v1beta1)"},
	} {
		if got, want := tt.r.Served(), last.Served(); !slices.Equal(got, want) || tt.r.Newest() != last.Newest() {
			t.Errorf("%s serves %q, the newest %s, want %q and %s", name, got, tt.r.Newest(), want, last.Newest())
		}
		for _, v := range tt.r.Served() {
			doc := &tree.Node{Kind: tree.KindMap, Members: []tree.Member{{Key: "apiVersion", Value: &tree.Node{Kind: tree.KindString, Text: v}}}}
			got := tt.r.Deprecations(nil, &tree.Resource{APIVersion: v, ID: tree.ID{Kind: "Route", Name: "r"}, Root: doc}, nil)
			if v != convert.HubAPIVersion || tt.warning == "" {
				if len(got) > 0 {
					t.Errorf("%s warns of %s: %v", name, v, got)
				}
				continue
			}
			if len(got) != 1 || string(got[0].AppendText(nil)) != tt.warning {
				t.Errorf("%s says of %s: %v, want %q", name, v, got, tt.warning)
			}
		}
	}
}
