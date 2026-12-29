// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/api/schema"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// number returns v as a config holds it, and span d.
func number(v int32) *int32                   { return &v }
func span(d time.Duration) *v1alpha1.Duration { return (*v1alpha1.Duration)(&d) }

// TestCheck: each number of the config may be its least, and one less is
// RZ-CFG-005 at its field, which the Filter's Factory refuses in the same
// words, the first one where there are several. The same goes for keepAlive, which may be 0
// beside that.
func TestCheck(t *testing.T) {
	tests := []struct {
		name string
		cfg  *v1alpha1.ValidationGraphQLConfig
		// want are "<field>: <message>" in order.
		want []string
	}{
		{"nothing set", &v1alpha1.ValidationGraphQLConfig{}, nil},
		{"the least of each", &v1alpha1.ValidationGraphQLConfig{
			MaxDepth: number(1), MaxAliases: number(0), MaxFields: number(1), MaxComplexity: number(1), DefaultListSize: number(1),
			MaxSessionOperations: number(1), SessionOperationsPerSecond: number(1), KeepAlive: span(time.Second),
		}, nil},
		{"no keepAlive", &v1alpha1.ValidationGraphQLConfig{KeepAlive: span(0)}, nil},
		{"a long keepAlive", &v1alpha1.ValidationGraphQLConfig{KeepAlive: span(24 * time.Hour)}, nil},
		{"maxDepth", &v1alpha1.ValidationGraphQLConfig{MaxDepth: number(0)}, []string{"maxDepth: config.maxDepth is 0, and the least it may be is 1"}},
		{"maxAliases", &v1alpha1.ValidationGraphQLConfig{MaxAliases: number(-1)}, []string{"maxAliases: config.maxAliases is -1, and the least it may be is 0"}},
		{"maxFields", &v1alpha1.ValidationGraphQLConfig{MaxFields: number(0)}, []string{"maxFields: config.maxFields is 0, and the least it may be is 1"}},
		{"maxComplexity", &v1alpha1.ValidationGraphQLConfig{MaxComplexity: number(0)}, []string{"maxComplexity: config.maxComplexity is 0, and the least it may be is 1"}},
		{"defaultListSize", &v1alpha1.ValidationGraphQLConfig{DefaultListSize: number(0)}, []string{"defaultListSize: config.defaultListSize is 0, and the least it may be is 1"}},
		{"maxSessionOperations", &v1alpha1.ValidationGraphQLConfig{MaxSessionOperations: number(0)}, []string{"maxSessionOperations: config.maxSessionOperations is 0, and the least it may be is 1"}},
		{"sessionOperationsPerSecond", &v1alpha1.ValidationGraphQLConfig{SessionOperationsPerSecond: number(-7)}, []string{"sessionOperationsPerSecond: config.sessionOperationsPerSecond is -7, and the least it may be is 1"}},
		{"keepAlive", &v1alpha1.ValidationGraphQLConfig{KeepAlive: span(time.Second - 1)}, []string{"keepAlive: config.keepAlive is 999.999999ms, and the least it may be is 1s, or 0 for none"}},
		{"a keepAlive before 0", &v1alpha1.ValidationGraphQLConfig{KeepAlive: span(-time.Minute)}, []string{"keepAlive: config.keepAlive is -1m0s, and the least it may be is 1s, or 0 for none"}},
		{"three of them", &v1alpha1.ValidationGraphQLConfig{KeepAlive: span(1), SessionOperationsPerSecond: number(0), MaxDepth: number(-1), MaxFields: number(5)}, []string{
			"maxDepth: config.maxDepth is -1, and the least it may be is 1",
			"sessionOperationsPerSecond: config.sessionOperationsPerSecond is 0, and the least it may be is 1",
			"keepAlive: config.keepAlive is 1ns, and the least it may be is 1s, or 0 for none",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: "limits"}, Config: tt.cfg}
			var got []string
			Check(r, func(p diag.Path) diag.Location { return diag.Location{File: p.String()} }, func(d diag.Diagnostic) {
				if d.Code != CodeConfig || d.Severity != diag.SeverityError || d.Resource == nil || d.Resource.Name != "limits" {
					t.Errorf("Check reports %+v, want an error with RZ-CFG-005 of the Policy", d)
				}
				field := d.Path[len(d.Path)-1].Name
				if d.File != "spec.config."+field || d.Path.String() != d.File {
					t.Errorf("the finding is at %s and located at %s, want spec.config.%s", d.Path, d.File, field)
				}
				got = append(got, field+": "+d.Message)
			})
			if !slices.Equal(got, tt.want) {
				t.Errorf("Check = %q, want %q", got, tt.want)
			}
			err := Problem(tt.cfg)
			if tt.want == nil {
				if err != nil {
					t.Errorf("Problem = %v, want none", err)
				}
				return
			}
			_, message, _ := strings.Cut(tt.want[0], ": ")
			if code, _ := errcode.CodeOf(err); code != CodeConfig || err.Error() != CodeConfig+": "+message {
				t.Errorf("Problem = %v, want RZ-CFG-005: %s", err, message)
			}
		})
	}
}

// TestCheckIgnoresOtherResources: a resource without a decoded
// validation.graphql config yields nothing, a finding without a locator has no
// location, and nobody to report to is no fault.
func TestCheckIgnoresOtherResources(t *testing.T) {
	add := func(d diag.Diagnostic) { t.Errorf("unexpected finding %v", d) }
	Check(nil, nil, add)
	Check(&hub.Resource{}, nil, add)
	Check(&hub.Resource{Config: &v1alpha1.ValidationJSONSchemaConfig{}}, nil, add)
	Check(&hub.Resource{Config: (*v1alpha1.ValidationGraphQLConfig)(nil)}, nil, add)
	bad := &hub.Resource{Config: &v1alpha1.ValidationGraphQLConfig{MaxDepth: number(0)}}
	Check(bad, nil, nil)
	var got []diag.Diagnostic
	Check(bad, nil, func(d diag.Diagnostic) { got = append(got, d) })
	if len(got) != 1 || got[0].Location != (diag.Location{}) {
		t.Errorf("Check without a locator = %+v, want one finding without a location", got)
	}
	if err := Problem(nil); err != nil {
		t.Errorf("Problem(nil) = %v, want none", err)
	}
}

// TestBoundsAreTheSchemas: the check has every number of the config, with the
// least that the schema gives it, and the limits of a Route without the Policy
// and the bounds of its sessions are the defaults of the schema.
func TestBoundsAreTheSchemas(t *testing.T) {
	var doc struct {
		Defs map[string]struct {
			Properties map[string]struct {
				Type    string `json:"type"`
				Default any    `json:"default"`
				Minimum *int32 `json:"minimum"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(schema.RenderedV1alpha1(), &doc); err != nil {
		t.Fatal(err)
	}
	fields := doc.Defs["ValidationGraphQLConfig"].Properties
	least, defaults := map[string]int32{}, map[string]any{}
	for name, f := range fields {
		if f.Type == "integer" && f.Minimum != nil {
			least[name] = *f.Minimum
		}
		if f.Default != nil {
			defaults[name] = f.Default
		}
	}
	checked := map[string]int32{}
	for _, b := range bounds(&v1alpha1.ValidationGraphQLConfig{}) {
		checked[b.field] = b.least
	}
	if len(checked) == 0 || !maps.Equal(checked, least) {
		t.Errorf("the check has the bounds %v, and the schema %v", checked, least)
	}
	l, s := graphql.DefaultLimits(), graphql.SessionBy()
	for name, want := range map[string]any{
		"maxDepth": l.MaxDepth, "maxAliases": l.MaxAliases, "maxFields": l.MaxFields, "maxComplexity": l.MaxComplexity,
		"defaultListSize": l.DefaultListSize, "introspection": l.Introspection,
		"maxSessionOperations": s.Operations, "sessionOperationsPerSecond": s.PerSecond, "keepAlive": s.KeepAlive.String(),
	} {
		if n, ok := want.(int); ok {
			want = float64(n)
		}
		if !reflect.DeepEqual(defaults[name], want) {
			t.Errorf("the default of %s is %v in the schema, and %v without the Policy", name, defaults[name], want)
		}
	}
}
