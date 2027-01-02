// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/api/openapi"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// document reads the OpenAPI document into JSON values through the
// restricted YAML profile.
func document(t *testing.T) map[string]any {
	t.Helper()
	docs, ds, err := profile.Parse(t.Context(), openapi.Document(), 0, "ruralz-control-v1.yaml", profile.FormatYAML, profile.Options{})
	if err != nil || len(ds) > 0 || len(docs) != 1 {
		t.Fatalf("parse the OpenAPI document: %v %v", err, ds)
	}
	var js bytes.Buffer
	if err := profile.EncodeJSON(&js, docs[0].Root, profile.EncodeOptions{Verbatim: true}); err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(js.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestOpenAPIMatchesTheRoutes holds the hand-authored document to the
// operation registry: every route, method, operation ID, role, scope,
// step-up flag and request body, and nothing more.
func TestOpenAPIMatchesTheRoutes(t *testing.T) {
	doc := document(t)
	if doc["openapi"] != "3.1.0" {
		t.Errorf("openapi = %v", doc["openapi"])
	}
	paths, _ := doc["paths"].(map[string]any)
	documented := map[string]bool{}
	for path, item := range paths {
		methods, _ := item.(map[string]any)
		for method, raw := range methods {
			op, _ := raw.(map[string]any)
			documented[strings.ToUpper(method)+" "+path] = true
			name, _ := op["operationId"].(string)
			i := slices.IndexFunc(Operations(), func(o Operation) bool { return o.Name == name })
			if i < 0 {
				t.Errorf("%s %s documents operation %q, which the registry lacks", method, path, name)
				continue
			}
			want := Operations()[i]
			if want.Path != path || want.Method != strings.ToUpper(method) {
				t.Errorf("%s is %s %s in the registry, %s %s in the document", name, want.Method, want.Path, method, path)
			}
			if role, _ := op["x-ruralz-role"].(string); role != want.Role {
				t.Errorf("%s needs %q in the registry, %q in the document", name, want.Role, role)
			}
			if scoped, _ := op["x-ruralz-scoped"].(bool); scoped != want.Scoped {
				t.Errorf("%s scoped is %v in the registry, %v in the document", name, want.Scoped, scoped)
			}
			if stepUp, _ := op["x-ruralz-step-up"].(bool); stepUp != want.StepUp {
				t.Errorf("%s step-up is %v in the registry, %v in the document", name, want.StepUp, stepUp)
			}
			if _, body := op["requestBody"]; body != (want.MaxBody != 0) {
				t.Errorf("%s reads at most %d bytes of a body in the registry, and has one in the document: %v", name, want.MaxBody, body)
			}
		}
	}
	for _, op := range Operations() {
		if !documented[op.Method+" "+op.Path] {
			t.Errorf("the document lacks %s %s (%s)", op.Method, op.Path, op.Name)
		}
	}
}

// TestRegistryMatchesTheCatalog: the operation registry and the
// operation label values are one list.
func TestRegistryMatchesTheCatalog(t *testing.T) {
	var names []string
	for _, op := range Operations() {
		names = append(names, op.Name)
	}
	want := slices.DeleteFunc(catalog.ControlOperations(), func(n string) bool { return n == "_unmatched" })
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("registry %v, catalog %v", names, want)
	}
}
