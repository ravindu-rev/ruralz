// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package render

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// liveObject is an Upstream as the Kubernetes API server sends it to a
// conversion webhook, whose metadata, status and earlier apiVersions are not
// the converter's.
const liveObject = `{"apiVersion":"ruralz.io/v1alpha1","kind":"Upstream","metadata":{"name":"orders","namespace":"shop",` +
	`"uid":"0c5f7d1e-9a43-4a0f-8d33-5b8f3a1c2e77","resourceVersion":"184467440737095","generation":3,"creationTimestamp":null,` +
	`"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{\"apiVersion\":\"ruralz.io/v1alpha1\"}\n"},"finalizers":[],` +
	`"managedFields":[{"manager":"kubectl","apiVersion":"ruralz.io/v1alpha1","fieldsType":"FieldsV1","fieldsV1":{"f:spec":{"f:endpoints":{}}}}]},` +
	`"spec":{"protocol":"http","timeout":"$${NOT}${TIMEOUT:-2s}","endpoints":[{"weight":1,"address":"${HOST}:80"}],"extra":[1.50,-3,1e3,true,{}]},` +
	`"status":{"conditions":[{"type":"Accepted","status":"True","observedGeneration":3}]}}`

// TestConvertObject converts an object of the API server to another served
// version and back: nothing but its apiVersion changes, down to the order of
// its members and the text of its numbers.
func TestConvertObject(t *testing.T) {
	for _, tt := range []struct{ name, object, from, to string }{
		{"to ruralz.io/v1beta1", liveObject, "ruralz.io/v1alpha1", "ruralz.io/v1beta1"},
		{"to its own version", liveObject, "ruralz.io/v1alpha1", "ruralz.io/v1alpha1"},
		{"a resource of a Bundle", strings.Replace(liveObject, "ruralz.io/", "ruralz/", 1), v1alpha1.APIVersion, v1beta1.APIVersion},
		{"a deep one", `{"apiVersion":"ruralz.io/v1alpha1","kind":"Route","spec":` + strings.Repeat(`{"a":`, 500) + "1" + strings.Repeat("}", 501), "ruralz.io/v1alpha1", "ruralz.io/v1beta1"},
	} {
		there, ds, err := ConvertObject(t.Context(), []byte(tt.object), tt.to, versions.All())
		if err != nil || len(ds) > 0 {
			t.Fatalf("%s: ConvertObject = %s, %v", tt.name, diagText(t, ds), err)
		}
		if want := strings.Replace(tt.object, tt.from, tt.to, 1); string(there) != want {
			t.Errorf("%s: ConvertObject =\n%s\nwant\n%s", tt.name, there, want)
		}
		back, ds, err := ConvertObject(t.Context(), there, tt.from, versions.All())
		if err != nil || len(ds) > 0 || string(back) != tt.object {
			t.Errorf("%s: and back =\n%s\n%s%v, want\n%s", tt.name, back, diagText(t, ds), err, tt.object)
		}
	}
}

// storedOddity is what the API server may hold and no Bundle: numbers past 64
// bits, a minus zero, null, a control character, a field nobody defines and
// the annotation that a later release's converter left.
const storedOddity = `{"metadata":{"name":"p","annotations":{"ruralz.io/conversion-data":"{}"}},"kind":"Policy",` +
	`"spec":{"type":"plugin","config":{"a":100000000000000000000,"b":-0,"c":null,"d":"\u0000","e":-9223372036854775809}},"apiVersion":"ruralz.io/v1beta1","unknown":{}}`

// TestConvertObjectKeepsStoredObjects converts objects no Bundle may hold: a
// webhook that refused them would keep the API server from reading them.
// Between versions with the same fields nothing changes but the apiVersion, to
// the byte; a converter that rewrites the object keeps every value too.
func TestConvertObjectKeepsStoredObjects(t *testing.T) {
	const alpha = "ruralz.io/v1alpha1"
	rewriting, err := convert.NewRegistry(convert.Lifecycle{}, convert.V1alpha1(), knowing{})
	if err != nil {
		t.Fatal(err)
	}
	spaced := "\n{ \"apiVersion\" :\t\"ruralz.io/v1beta1\", \"kind\": \"Route\", \"spec\": { } }\n"
	for _, tt := range []struct {
		name, object string
		conv         *convert.Registry
		want         string
	}{
		{"versions with the same fields", storedOddity, versions.All(), strings.Replace(storedOddity, "ruralz.io/v1beta1", alpha, 1)},
		{"white space", spaced, versions.All(), strings.Replace(spaced, "ruralz.io/v1beta1", alpha, 1)},
		{"a converter", storedOddity, rewriting, strings.NewReplacer(
			"ruralz.io/v1beta1", alpha, `,"annotations":{"ruralz.io/conversion-data":"{}"}`, "", `"unknown"`, `"known"`,
			"100000000000000000000", "100000000000000000000.0", `"b":-0`, `"b":-0.0`, "775809", "775809.0",
		).Replace(storedOddity)},
	} {
		got, ds, err := ConvertObject(t.Context(), []byte(tt.object), alpha, tt.conv)
		if err != nil || len(ds) > 0 || string(got) != tt.want {
			t.Errorf("%s: ConvertObject =\n%s\n%s%v, want\n%s", tt.name, got, diagText(t, ds), err, tt.want)
		}
	}
}

// knowing is a ruralz/v1beta1 converter whose field unknown is known in the
// hub.
type knowing struct{}

func (knowing) APIVersion() string { return v1beta1.APIVersion }

func (knowing) ToHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	for i := range doc.Members {
		if doc.Members[i].Key == "unknown" {
			doc.Members[i].Key = "known"
		}
	}
	return doc, nil
}

func (knowing) FromHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) { return doc, nil }

// refusing is a ruralz/v1beta1 converter that warns of every object, and
// refuses one that names an Upstream "bad".
type refusing struct{}

func (refusing) APIVersion() string { return v1beta1.APIVersion }

func (refusing) ToHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) { return doc, nil }

func (refusing) FromHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	path := diag.Path{diag.Field("spec"), diag.Field("upstream")}
	ds := diag.List{{Code: convert.CodeDeprecated, Severity: diag.SeverityWarning, Path: path, Message: "spec.upstream has another name"}}
	if n, ok := doc.At(path); ok && n.Text == "bad" {
		ds = append(ds, diag.Diagnostic{Code: "RZ-CFG-005", Severity: diag.SeverityError, Path: path, Message: "bad has no form in this version"})
	}
	return doc, ds
}

// TestConvertObjectFindings covers what stops a conversion: a diagnostic that
// names the resource and the field, and no position; a warning stops
// nothing.
func TestConvertObjectFindings(t *testing.T) {
	const beta = "ruralz.io/v1beta1"
	route := func(rest string) string {
		return `{"apiVersion":"ruralz.io/v1alpha1","kind":"Route","metadata":{"name":"r"},"spec":{` + rest + `}}`
	}
	strict, err := convert.NewRegistry(convert.Lifecycle{}, convert.V1alpha1(), refusing{})
	if err != nil {
		t.Fatal(err)
	}
	older := convert.DefaultFor(milestone.Serving{Release: 2})
	const served = " is not served by this release (served apiVersions: ruralz/v1alpha1, ruralz/v1beta1)"
	for _, tt := range []struct {
		name, object, target string
		conv                 *convert.Registry
		want                 []string
	}{
		{"no JSON", `{"apiVersion": }`, beta, versions.All(), []string{"- error RZ-CFG-001: invalid JSON: invalid character at start of value"}},
		{"no object", `[]`, beta, versions.All(), []string{"- error RZ-CFG-005: a resource must be a mapping"}},
		{"a cut object", `{"apiVersion":"ruralz.io/v1alpha1","kind":"Route"`, beta, versions.All(), []string{"- error RZ-CFG-001: invalid JSON: unexpected end of input"}},
		{"two apiVersions", `{"apiVersion":"ruralz.io/v1alpha1","kind":"Route","apiVersion":"ruralz.io/v1beta1"}`, beta, versions.All(), []string{
			`- error RZ-CFG-002: duplicate key "apiVersion"`,
		}},
		{"an apiVersion that is no string", `{"apiVersion":1,"kind":"Route"}`, beta, versions.All(), []string{`- error RZ-CFG-007 apiVersion: apiVersion ""` + served}},
		{"an empty kind", `{"apiVersion":"ruralz.io/v1alpha1","kind":""}`, beta, versions.All(), []string{"- error RZ-CFG-007 kind: kind is required"}},
		{"no kind", `{"apiVersion":"ruralz.io/v1alpha1"}`, beta, versions.All(), []string{"- error RZ-CFG-007 kind: kind is required"}},
		{"no apiVersion", `{"kind":"Route","metadata":{"name":"r"}}`, beta, versions.All(), []string{`- error RZ-CFG-007 Route/r apiVersion: apiVersion ""` + served}},
		{"an unserved apiVersion", strings.Replace(route(""), "v1alpha1", "v9", 1), beta, versions.All(), []string{`- error RZ-CFG-007 Route/r apiVersion: apiVersion "ruralz/v9"` + served}},
		{"an unserved target", route(""), "ruralz.io/v9", versions.All(), []string{`- error RZ-CFG-007 Route/r apiVersion: target apiVersion "ruralz/v9"` + served}},
		{"a target of another group", route(""), "apps/v1", versions.All(), []string{`- error RZ-CFG-007 Route/r apiVersion: target apiVersion "apps/v1"` + served}},
		{"a target the release does not serve", route(""), beta, older, []string{
			`- error RZ-CFG-007 Route/r apiVersion: target apiVersion "ruralz/v1beta1" is not served by this release (served apiVersions: ruralz/v1alpha1)`,
		}},
		{"an error of the converter", route(`"upstream":"bad"`), beta, strict, []string{
			"- warning RZ-CFG-025 Route/r spec.upstream: spec.upstream has another name",
			"- error RZ-CFG-005 Route/r spec.upstream: bad has no form in this version",
		}},
		{"a warning of the converter", route(`"upstream":"good"`), beta, strict, []string{"- warning RZ-CFG-025 Route/r spec.upstream: spec.upstream has another name"}},
	} {
		out, ds, err := ConvertObject(t.Context(), []byte(tt.object), tt.target, tt.conv)
		var got []string
		for _, d := range ds {
			got = append(got, string(d.AppendText(nil)))
		}
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: ConvertObject = %q, %v, want %q", tt.name, got, err, tt.want)
		}
		if (out == nil) != ds.HasErrors() {
			t.Errorf("%s: the object %s beside %q", tt.name, out, got)
		}
	}
	if _, _, err := ConvertObject(t.Context(), []byte(liveObject), beta, nil); !errors.Is(err, ErrOptions) {
		t.Errorf("ConvertObject without converters: %v, want ErrOptions", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := ConvertObject(ctx, []byte(liveObject), beta, versions.All()); !errors.Is(err, context.Canceled) {
		t.Errorf("ConvertObject on a canceled context: %v", err)
	}
}
