// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
)

const (
	alpha = "ruralz.io/v1alpha1"
	beta  = "ruralz.io/v1beta1"
)

func start() time.Time { return time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC) }

// earlier are the converters of a release that serves ruralz/v1alpha1 alone.
func earlier(t *testing.T) *convert.Registry {
	t.Helper()
	r, err := convert.NewRegistry(convert.Lifecycle{}, convert.V1alpha1())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// small are bounds a test reaches.
func small() limits {
	return limits{body: 4 << 20, objects: 4, text: 8 << 20, conversions: 1, connections: 2, wait: MaxWait}
}

// reviewOf is a ConversionReview as the API server sends it, with the empty
// response beside the request.
func reviewOf(uid, target string, objects ...string) string {
	list := "null"
	if objects != nil {
		list = "[" + strings.Join(objects, ",") + "]"
	}
	return `{"kind":"ConversionReview","apiVersion":"apiextensions.k8s.io/v1","request":{"uid":` + quoted(uid) +
		`,"desiredAPIVersion":` + quoted(target) + `,"objects":` + list + `},"response":{"uid":"","convertedObjects":null,"result":{}}}`
}

func quoted(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// stored is an object of a kind as the API server holds it, with what no
// Bundle may hold: metadata of the server, a status, a null, a field that no
// schema defines, numbers past 64 bits and white space.
func stored(apiVersion, kind, name string) string {
	return `{"apiVersion":"` + apiVersion + `","kind":"` + kind + `","metadata":{"name":"` + name + `","namespace":"shop",` +
		`"uid":"7d6e5c4b","resourceVersion":"812","generation":3,"creationTimestamp":"2026-03-01T10:00:00Z","labels":{"team":"shop"},` +
		`"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{\"apiVersion\":\"ruralz.io/v1alpha1\"}\n"},` +
		`"managedFields":[{"manager":"kubectl","operation":"Apply","apiVersion":"ruralz.io/v1alpha1","time":"2026-03-01T10:00:00Z","fieldsType":"FieldsV1","fieldsV1":{"f:spec":{".":{}}}}]},` +
		`"spec":{"later":[1.50, 100000000000000000000, -0, 1e400],"policies":null,"secret":"s3cr3t","é":"\u00e9<&>"},` +
		`"status":{"conditions":[{"type":"Accepted","status":"True","reason":"Accepted","message":"","lastTransitionTime":"2026-03-01T10:00:05Z","observedGeneration":3}]}}`
}

// answered is an answer of the webhook.
type answered struct {
	status int
	header http.Header
	body   string
	// The answer's members, for one of status 200.
	APIVersion, Kind string
	Response         struct {
		UID              string
		ConvertedObjects []json.RawMessage
		Result           struct{ Status, Message string }
	}
}

// post sends body to h as the API server does.
func post(t *testing.T, h http.Handler, body string) answered {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path+"?timeout=30s", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return send(t, h, req)
}

func send(t *testing.T, h http.Handler, req *http.Request) answered {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out := answered{status: rec.Code, header: rec.Header(), body: rec.Body.String()}
	if rec.Code != http.StatusOK {
		return out
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the answer is no JSON: %v\n%s", err, clip(out.body, 400))
	}
	if got := out.header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type of an answer = %q, want application/json", got)
	}
	if out.APIVersion != reviewVersion || out.Kind != reviewKind {
		t.Errorf("the answer is %s %s, want the ConversionReview of %s", out.APIVersion, out.Kind, reviewVersion)
	}
	return out
}

// converted checks that a succeeded and returns its objects.
func converted(t *testing.T, a answered, uid string, count int) []string {
	t.Helper()
	if a.status != http.StatusOK || a.Response.Result.Status != "Success" || a.Response.UID != uid || a.Response.Result.Message != "" {
		t.Fatalf("answer = %d %s, want a Success for %s", a.status, clip(a.body, 600), uid)
	}
	if a.Response.ConvertedObjects == nil || len(a.Response.ConvertedObjects) != count {
		t.Fatalf("the answer holds %d objects, want %d:\n%s", len(a.Response.ConvertedObjects), count, clip(a.body, 600))
	}
	out := make([]string, count)
	for i, o := range a.Response.ConvertedObjects {
		out[i] = string(o)
	}
	return out
}

// Every kind converts in both directions, and nothing of an object changes
// but its version: not its metadata, its status, a field no schema has, a
// number that no Bundle may hold, nor its white space.
func TestWebhookConvertsEveryKind(t *testing.T) {
	h := NewWebhook(WebhookOptions{Converters: versions.All()})
	kinds := resources()
	if len(kinds) != 10 {
		t.Fatalf("%d kinds, want ten", len(kinds))
	}
	for _, res := range kinds {
		for _, to := range [][2]string{{alpha, beta}, {beta, alpha}} {
			t.Run(res.Kind+" to "+to[1], func(t *testing.T) {
				got := converted(t, post(t, h, reviewOf("u-1", to[1], stored(to[0], res.Kind, "cart"))), "u-1", 1)
				if want := stored(to[1], res.Kind, "cart"); got[0] != want {
					t.Errorf("converted object:\n%s\nwant:\n%s", got[0], want)
				}
			})
		}
	}
}

// One request may hold objects of several kinds and versions, those in the
// wanted version among them, and is answered in its order.
func TestWebhookConvertsLists(t *testing.T) {
	h := NewWebhook(WebhookOptions{Converters: versions.All()})
	// White space and members in another order stay as they are.
	odd := `{ "kind" : "Route", "metadata": {"name":"odd"}, "apiVersion" : "` + beta + `" }`
	got := converted(t, post(t, h, reviewOf(`a "uid" of é`, beta,
		stored(alpha, "Route", "a"), odd, stored(beta, "Policy", "b"), `{"kind":"Cluster","apiVersion":"`+alpha+`","metadata":{"name":"c"}}`)), `a "uid" of é`, 4)
	want := []string{stored(beta, "Route", "a"), odd, stored(beta, "Policy", "b"), `{"kind":"Cluster","apiVersion":"` + beta + `","metadata":{"name":"c"}}`}
	if !slices.Equal(got, want) {
		t.Errorf("converted objects:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for name, body := range map[string]string{
		"null":  reviewOf("u-2", alpha),
		"empty": strings.Replace(reviewOf("u-2", alpha), `"objects":null`, `"objects":[]`, 1),
	} {
		t.Run(name+" list", func(t *testing.T) { converted(t, post(t, h, body), "u-2", 0) })
	}
}

// The request may name what the contract does not, and leave out the response
// that the API server sends along.
func TestWebhookReadsTheContract(t *testing.T) {
	h := NewWebhook(WebhookOptions{Converters: versions.All()})
	body := ` {"request":{"later":{"objects":[{"apiVersion":7}],"uid":"no"},"objects":[` + stored(alpha, "Route", "a") + `],"desiredAPIVersion":"` + beta +
		`","uid":"u-3"},"later":[{"kind":"no"}],"apiVersion":"apiextensions.k8s.io/v1","kind":"ConversionReview"} ` + "\n"
	if got := converted(t, post(t, h, body), "u-3", 1); got[0] != stored(beta, "Route", "a") {
		t.Errorf("converted object:\n%s", got[0])
	}
}

// moved is a converter of a version that has the hub's field spec.host as
// spec.address, keeps what it cannot say in the annotation, refuses an object
// whose spec.refuse is there and makes one that is no JSON of an object whose
// spec.broken is.
type moved struct{}

func (moved) APIVersion() string { return "ruralz/v2" }

func (moved) ToHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	return rename(doc, "address", "host")
}

func (moved) FromHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	return rename(doc, "host", "address")
}

func rename(doc *tree.Node, from, to string) (*tree.Node, diag.List) {
	spec, ok := doc.Get("spec")
	if !ok {
		return doc, nil
	}
	if _, no := spec.Get("refuse"); no {
		return nil, diag.List{
			{Code: "RZ-CFG-005", Severity: diag.SeverityWarning, Message: "a warning"},
			{Code: "RZ-CFG-005", Severity: diag.SeverityError, Path: diag.Path{diag.Field("spec"), diag.Field("refuse")}, Message: "no such field"},
			{Code: "RZ-CFG-005", Severity: diag.SeverityError, Message: "and another"},
		}
	}
	for i, m := range spec.Members {
		switch m.Key {
		case from:
			spec.Members[i].Key = to
		case "broken":
			spec.Members[i].Value = &tree.Node{Kind: tree.KindString, Text: "\xff"}
		}
	}
	return doc, nil
}

// withMoved are the converters of a build that serves a version with other
// fields too.
func withMoved(t *testing.T) *convert.Registry {
	t.Helper()
	r, err := convert.NewRegistry(convert.Lifecycle{}, convert.V1alpha1(), convert.V1beta1(), moved{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A version with other fields goes through its converter: the fields it
// renames change and nothing else does.
func TestWebhookConvertsFields(t *testing.T) {
	h := NewWebhook(WebhookOptions{Converters: withMoved(t)})
	object := func(apiVersion, field string) string {
		return `{"apiVersion":"` + apiVersion + `","kind":"Upstream","metadata":{"name":"a","namespace":"shop","uid":"7d6e"},"spec":{"` + field +
			`":"h.test","other":3},"status":{"conditions":[{"type":"Accepted"}]}}`
	}
	got := converted(t, post(t, h, reviewOf("u-4", "ruralz.io/v2", object(beta, "host"), object("ruralz.io/v2", "address"))), "u-4", 2)
	if want := object("ruralz.io/v2", "address"); got[0] != want || got[1] != want {
		t.Errorf("converted objects:\n%s\nwant twice:\n%s", strings.Join(got, "\n"), want)
	}
	if got := converted(t, post(t, h, reviewOf("u-5", alpha, object("ruralz.io/v2", "address"))), "u-5", 1); got[0] != object(alpha, "host") {
		t.Errorf("converted object:\n%s\nwant:\n%s", got[0], object(alpha, "host"))
	}
}

// What the webhook cannot serve is a failure in the terms of the contract,
// with the request's uid, no object at all and a message that names the
// object it is about.
func TestWebhookFailures(t *testing.T) {
	refusing := `{"apiVersion":"` + alpha + `","kind":"Route","metadata":{"name":"cart","namespace":"shop"},"spec":{"refuse":true}}`
	good := stored(alpha, "Route", "good")
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"a target of another group": {
			reviewOf("u", "apps/v1", good), `the objects are wanted in "apps/v1", which is not of the group ruralz.io`,
		},
		"a target in the Bundle's group": {
			reviewOf("u", "ruralz/v1beta1", good), `the objects are wanted in "ruralz/v1beta1", which is not of the group ruralz.io`,
		},
		"no target": {reviewOf("u", "", good), `the objects are wanted in "", which is not of the group ruralz.io`},
		"a target of a later release": {
			reviewOf("u", "ruralz.io/v3", good), `the objects are wanted in "ruralz.io/v3", which this release of Ruralz Control (0.4.1) does not serve: ` +
				`it serves ruralz.io/v1alpha1 and ruralz.io/v1beta1 and ruralz.io/v2, and a definition gets another version once the upgrade to the release that serves it is finalized`,
		},
		"an object of another group": {
			reviewOf("u", beta, good, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"cart","namespace":"shop"}}`),
			`Deployment shop/cart is in "apps/v1", which is not of the group ruralz.io`,
		},
		"an object of a later release": {
			reviewOf("u", beta, good, stored("ruralz.io/v3", "Route", "cart")), `Route shop/cart is in "ruralz.io/v3", which this release of Ruralz Control (0.4.1) does not serve: `,
		},
		"another kind": {
			reviewOf("u", beta, good, stored(alpha, "Listener", "cart")),
			"Listener shop/cart is of no kind of the group ruralz.io, which has Gateway, Upstream, Plugin, Policy, Consumer, AIProvider, AIModel, Route, Environment, Cluster",
		},
		"no kind": {
			reviewOf("u", beta, good, `{"apiVersion":"`+alpha+`","metadata":{"name":"cart"}}`), "object cart is of no kind of the group ruralz.io, which has ",
		},
		"no kind and no name": {
			reviewOf("u", beta, good, `{"apiVersion":"`+alpha+`"}`), "object number 2 of the request is of no kind of the group ruralz.io, which has ",
		},
		"no apiVersion": {
			reviewOf("u", beta, good, `{"kind":"Route","metadata":{"name":"cart"}}`), `Route cart is in "", which is not of the group ruralz.io`,
		},
		"an object its converter refuses": {
			reviewOf("u", "ruralz.io/v2", good, refusing),
			"Route shop/cart does not convert to ruralz.io/v2: spec.refuse: no such field (RZ-CFG-005); and another (RZ-CFG-005)",
		},
		"too many objects": {reviewOf("u", beta, good, good, good, good, good), "the request holds 5 objects, and the conversion webhook takes 4"},
		"an object that is none": {
			reviewOf("u", beta, good, `["Route"]`), "the ConversionReview is malformed: request.objects[1] is no object",
		},
		"objects that are no list": {
			strings.Replace(reviewOf("u", beta), `"objects":null`, `"objects":{"0":`+good+`}`, 1), "the ConversionReview is malformed: request.objects is no list",
		},
		"a target that is no string": {
			strings.Replace(reviewOf("u", beta, good), `"desiredAPIVersion":"`+beta+`"`, `"desiredAPIVersion":["`+beta+`"]`, 1),
			"the ConversionReview is malformed: request.desiredAPIVersion is no string",
		},
		"two targets": {
			strings.Replace(reviewOf("u", beta, good), `"desiredAPIVersion":"`+beta+`"`, `"desiredAPIVersion":"`+beta+`","desiredAPIVersion":"`+alpha+`"`, 1),
			"the ConversionReview is malformed: request has two members desiredAPIVersion",
		},
		"two apiVersions": {
			reviewOf("u", beta, `{"apiVersion":"`+alpha+`","apiVersion":"`+beta+`","kind":"Route"}`),
			"the ConversionReview is malformed: request.objects[0] has two members apiVersion",
		},
		"a name that is no string": {
			reviewOf("u", beta, `{"apiVersion":"`+alpha+`","kind":"Route","metadata":{"name":{"a":1}}}`),
			"the ConversionReview is malformed: request.objects[0].metadata.name is no string",
		},
		"metadata that is no object": {
			reviewOf("u", beta, `{"apiVersion":"`+alpha+`","kind":"Route","metadata":null}`),
			"the ConversionReview is malformed: request.objects[0].metadata is no object",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newWebhook(WebhookOptions{Converters: withMoved(t), Version: "0.4.1"}, small())
			a := post(t, h, tc.body)
			if a.status != http.StatusOK || a.Response.UID != "u" || a.Response.Result.Status != "Failed" {
				t.Fatalf("answer = %d %s, want a Failed of u", a.status, a.body)
			}
			if a.Response.ConvertedObjects == nil || len(a.Response.ConvertedObjects) != 0 {
				t.Errorf("a failure holds %d objects, want an empty list:\n%s", len(a.Response.ConvertedObjects), a.body)
			}
			got := a.Response.Result.Message
			if got != tc.want && (!strings.HasSuffix(tc.want, " ") || !strings.HasPrefix(got, tc.want)) {
				t.Errorf("message = %q\nwant      %q", got, tc.want)
			}
		})
	}
}

// A replica of the release before the one that serves a version refuses it by
// name, in either direction, and says what the operator has to do.
func TestWebhookOfAnEarlierRelease(t *testing.T) {
	h := NewWebhook(WebhookOptions{Converters: earlier(t), Version: "0.3.0"})
	const why = `"ruralz.io/v1beta1", which this release of Ruralz Control (0.3.0) does not serve: it serves ruralz.io/v1alpha1, ` +
		`and a definition gets another version once the upgrade to the release that serves it is finalized`
	for body, want := range map[string]string{
		reviewOf("u", beta, stored(alpha, "Route", "cart")): "the objects are wanted in " + why,
		reviewOf("u", alpha, stored(beta, "Route", "cart")): "Route shop/cart is in " + why,
	} {
		if a := post(t, h, body); a.Response.Result.Status != "Failed" || a.Response.Result.Message != want {
			t.Errorf("answer = %d %s\nwant %q", a.status, a.body, want)
		}
	}
}

// The names of a request are cut in a message, at a character's end, and so
// is the message.
func TestWebhookCutsNames(t *testing.T) {
	h := NewWebhook(WebhookOptions{Converters: versions.All()})
	long := strings.Repeat("é", 4000)
	a := post(t, h, reviewOf("u", beta, `{"apiVersion":"`+alpha+`","kind":"`+long+`","metadata":{"name":"`+long+`","namespace":"`+long+`"}}`))
	if m := a.Response.Result.Message; a.Response.Result.Status != "Failed" || len(m) > maxMessage || strings.Contains(m, "�") || !strings.Contains(m, "é... é") {
		t.Errorf("a message of %d bytes: %q", len(m), m)
	}
}

// A request the contract has no answer for is an error of HTTP with a text,
// and closes its connection. Nothing is redirected.
func TestWebhookErrorsOfHTTP(t *testing.T) {
	good := reviewOf("u", beta, stored(alpha, "Route", "cart"))
	json := http.Header{"Content-Type": {"application/json; charset=utf-8"}}
	for name, tc := range map[string]struct {
		method, path string
		header       http.Header
		body         string
		status       int
		want         string
	}{
		"another path":      {"POST", "/", json, good, 404, "the conversion webhook serves /convert only"},
		"a longer path":     {"POST", "/convert/", json, good, 404, "the conversion webhook serves /convert only"},
		"an unclean path":   {"POST", "//convert", json, good, 404, "the conversion webhook serves /convert only"},
		"another method":    {"GET", Path, json, "", 405, "the conversion webhook takes a POST only"},
		"no content type":   {"POST", Path, http.Header{}, good, 415, "the conversion webhook takes application/json only"},
		"a form":            {"POST", Path, http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, good, 415, "the conversion webhook takes application/json only"},
		"an encoded body":   {"POST", Path, http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}, good, 415, "the conversion webhook takes no encoded body"},
		"no body":           {"POST", Path, json, "", 400, "the request is not a ConversionReview of apiextensions.k8s.io/v1: "},
		"no JSON":           {"POST", Path, json, "hello", 400, "the request is not a ConversionReview of apiextensions.k8s.io/v1: "},
		"a cut body":        {"POST", Path, json, good[:len(good)-1], 400, "the request is not a ConversionReview of apiextensions.k8s.io/v1: "},
		"more after it":     {"POST", Path, json, good + "{}", 400, "the request is not a ConversionReview of apiextensions.k8s.io/v1: "},
		"a list":            {"POST", Path, json, "[" + good + "]", 400, `the request is not a ConversionReview of apiextensions.k8s.io/v1: it is "" ""`},
		"an older review":   {"POST", Path, json, strings.Replace(good, "apiextensions.k8s.io/v1", "apiextensions.k8s.io/v1beta1", 1), 400, `the request is not a ConversionReview of apiextensions.k8s.io/v1: it is "apiextensions.k8s.io/v1beta1" "ConversionReview"`},
		"another review":    {"POST", Path, json, strings.Replace(good, "ConversionReview", "AdmissionReview", 1), 400, `the request is not a ConversionReview of apiextensions.k8s.io/v1: it is "apiextensions.k8s.io/v1" "AdmissionReview"`},
		"no request":        {"POST", Path, json, `{"apiVersion":"apiextensions.k8s.io/v1","kind":"ConversionReview"}`, 400, "the request is not a ConversionReview of apiextensions.k8s.io/v1: it has no request"},
		"a null request":    {"POST", Path, json, `{"apiVersion":"apiextensions.k8s.io/v1","kind":"ConversionReview","request":null}`, 400, "the request is not a ConversionReview of apiextensions.k8s.io/v1: request is no object"},
		"no uid":            {"POST", Path, json, strings.Replace(good, `"uid":"u",`, "", 1), 400, "the request is not a ConversionReview of apiextensions.k8s.io/v1: request.uid is missing"},
		"an empty uid":      {"POST", Path, json, reviewOf("", beta), 400, "the request is not a ConversionReview of apiextensions.k8s.io/v1: request.uid is no name"},
		"nested too deep":   {"POST", Path, json, reviewOf("u", beta, `{"apiVersion":"`+alpha+`","kind":"Route","spec":`+strings.Repeat("[", 10_001)+strings.Repeat("]", 10_001)+`}`), 400, "the request is not a ConversionReview of apiextensions.k8s.io/v1: "},
		"text that is none": {"POST", Path, json, reviewOf("u", beta, `{"apiVersion":"`+alpha+`","kind":"Route","metadata":{"name":"`+"\xff"+`"}}`), 400, "the request is not a ConversionReview of apiextensions.k8s.io/v1: "},
		"a body too long":   {"POST", Path, json, good + strings.Repeat(" ", 4<<20), 413, "the request is longer than the 4194304 bytes the conversion webhook takes"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newWebhook(WebhookOptions{Converters: versions.All()}, small())
			req := httptest.NewRequestWithContext(t.Context(), tc.method, "https://webhook.test"+tc.path, strings.NewReader(tc.body))
			req.Header = tc.header.Clone()
			a := send(t, h, req)
			if a.status != tc.status || !strings.HasPrefix(a.body, tc.want) || !strings.HasSuffix(a.body, "\n") {
				t.Errorf("answer = %d %q, want %d %q", a.status, a.body, tc.status, tc.want)
			}
			if got := a.header.Get("Content-Type"); got != "text/plain; charset=utf-8" || a.header.Get("Connection") != "close" || a.header.Get("Location") != "" {
				t.Errorf("header = %v, want a text on a connection that closes", a.header)
			}
			if allow := a.header.Get("Allow"); (allow == "POST") != (tc.status == 405) {
				t.Errorf("Allow = %q at status %d", allow, tc.status)
			}
			if h.text.left != h.max.text || len(h.slots) != 0 {
				t.Errorf("%d bytes and %d conversions are still held", h.max.text-h.text.left, len(h.slots))
			}
		})
	}
}

// A body that ends early is an error of HTTP, and one whose sender is gone
// has no answer.
func TestWebhookBodyThatDoesNotArrive(t *testing.T) {
	h := newWebhook(WebhookOptions{Converters: versions.All()}, small())
	broken := io.MultiReader(strings.NewReader(`{"kind"`), errReader{errors.New("the peer left")})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, broken)
	req.Header.Set("Content-Type", "application/json")
	if a := send(t, h, req); a.status != http.StatusBadRequest || a.body != "the request's body was not read: the peer left\n" {
		t.Errorf("answer = %d %q", a.status, a.body)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req = httptest.NewRequestWithContext(ctx, http.MethodPost, Path, io.MultiReader(strings.NewReader(`{"kind"`), errReader{ctx.Err()}))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if h.ServeHTTP(rec, req); rec.Body.Len() > 0 {
		t.Errorf("a request without a sender is answered %q", rec.Body)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// The body and the objects of one request may reach their bounds.
func TestWebhookTakesItsBounds(t *testing.T) {
	h := newWebhook(WebhookOptions{Converters: versions.All()}, small())
	object := func(apiVersion, name string) string {
		return `{"apiVersion":"` + apiVersion + `","kind":"Plugin","metadata":{"name":"` + name + `"},"spec":"`
	}
	var objects, want []string
	for i := range h.max.objects {
		name := fmt.Sprint("p", i)
		objects = append(objects, object(alpha, name)+`"}`)
		want = append(want, object(beta, name)+`"}`)
	}
	// The last object fills the body to the bound.
	pad := strings.Repeat("x", h.max.body-len(reviewOf("u", beta, objects...)))
	last := h.max.objects - 1
	objects[last] = strings.TrimSuffix(objects[last], `"}`) + pad + `"}`
	want[last] = strings.TrimSuffix(want[last], `"}`) + pad + `"}`
	body := reviewOf("u", beta, objects...)
	if len(body) != h.max.body {
		t.Fatalf("the body has %d bytes, want %d", len(body), h.max.body)
	}
	if got := converted(t, post(t, h, body), "u", len(want)); !slices.Equal(got, want) {
		t.Error("the objects of a request at its bounds are not converted")
	}
	if h.text.left != h.max.text {
		t.Errorf("%d bytes are still held", h.max.text-h.text.left)
	}
}

// The text of all requests is bounded: while others hold all of it, a request
// for a list is told to come back, and one for an object is served.
func TestWebhookBoundsText(t *testing.T) {
	h := newWebhook(WebhookOptions{Converters: versions.All()}, small())
	h.max.objects = 1000
	long := make([]string, 200)
	for i := range long {
		long[i] = stored(alpha, "Route", fmt.Sprint("r", i))
	}
	list := reviewOf("u", beta, long...)
	if len(list) <= FirstText {
		t.Fatalf("the list has %d bytes, want more than the %d that are free", len(list), FirstText)
	}
	// Half a body, sent and held.
	reader, writer := io.Pipe()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, reader)
	req.Header.Set("Content-Type", "application/json")
	first := make(chan answered, 1)
	go func() { first <- send(t, h, req) }()
	if _, err := io.WriteString(writer, list[:FirstText+1]); err != nil {
		t.Fatal(err)
	}
	h.text.mu.Lock()
	held := h.max.text - h.text.left
	left := h.text.left
	h.text.left = 0
	h.text.mu.Unlock()
	if held != FirstText {
		t.Errorf("a request that sent %d bytes holds %d of the budget, want %d", FirstText+1, held, FirstText)
	}
	busy := post(t, h, list)
	if busy.status != http.StatusServiceUnavailable || busy.header.Get("Retry-After") != "1" || busy.body != errBusy.Error()+"\n" {
		t.Errorf("answer to a list past the budget = %d %q %v", busy.status, busy.body, busy.header)
	}
	converted(t, post(t, h, reviewOf("u", beta, long[0])), "u", 1)
	h.text.give(left)
	go func() {
		_, _ = io.WriteString(writer, list[FirstText+1:])
		_ = writer.Close()
	}()
	converted(t, <-first, "u", len(long))
	if h.text.left != h.max.text {
		t.Errorf("%d bytes are still held", h.max.text-h.text.left)
	}
}

// The answer takes of the text's budget too.
func TestWebhookBoundsAnswers(t *testing.T) {
	h := newWebhook(WebhookOptions{Converters: versions.All()}, small())
	object := `{"apiVersion":"` + alpha + `","kind":"Plugin","spec":"` + strings.Repeat("x", 2*FirstText) + `"}`
	body := reviewOf("u", beta, object)
	// The body grows to 4 times FirstText, of which the first is free.
	h.text.left = 3 * FirstText
	if a := post(t, h, body); a.status != http.StatusServiceUnavailable {
		t.Errorf("answer without room for it = %d %q, want 503", a.status, clip(a.body, 200))
	}
	h.text.left += 2 * FirstText
	converted(t, post(t, h, body), "u", 1)
	if h.text.left != 5*FirstText {
		t.Errorf("%d bytes are left, want %d", h.text.left, 5*FirstText)
	}
}

// Conversions run a few at a time. A request waits its turn for MaxWait, and
// no longer than its sender does.
func TestWebhookBoundsConversions(t *testing.T) {
	clk := clocktest.New(start())
	h := newWebhook(WebhookOptions{Converters: versions.All(), Clock: clk}, small())
	body := reviewOf("u", beta, stored(alpha, "Route", "cart"))
	h.slots <- struct{}{}
	wait := func(ctx context.Context) chan answered {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, Path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		out := make(chan answered, 1)
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			out <- answered{status: rec.Code, header: rec.Header(), body: rec.Body.String()}
		}()
		if err := clk.BlockUntilDue(t.Context(), clk.Now().Add(MaxWait)); err != nil { //nolint:contextcheck // the wait is the test's, whatever becomes of the request.
			t.Fatal(err)
		}
		return out
	}
	late := wait(t.Context())
	clk.Advance(MaxWait)
	if a := <-late; a.status != http.StatusServiceUnavailable || a.header.Get("Retry-After") != "1" {
		t.Errorf("answer after %s without a turn = %d %q, want 503", MaxWait, a.status, a.body)
	}
	ctx, cancel := context.WithCancel(t.Context())
	gone := wait(ctx)
	cancel()
	if a := <-gone; a.body != "" {
		t.Errorf("a request without a sender is answered %q", a.body)
	}
	served := wait(t.Context())
	<-h.slots
	if a := <-served; a.status != http.StatusOK || !strings.Contains(a.body, `"Success"`) {
		t.Errorf("answer to a request that waited = %d %q", a.status, clip(a.body, 200))
	}
	if len(h.slots) != 0 || clk.Pending() != 0 {
		t.Errorf("%d turns and %d timers are left", len(h.slots), clk.Pending())
	}
}

// Failures are told once at first and then once a minute with their number,
// by the name of the object and never with what it holds.
func TestWebhookLogsFailures(t *testing.T) {
	var logged bytes.Buffer
	clk := clocktest.New(start())
	h := newWebhook(WebhookOptions{Converters: withMoved(t), Clock: clk, Logger: slog.New(slog.NewJSONHandler(&logged, nil))}, small())
	bad := strings.Replace(stored("ruralz.io/v2", "Route", "cart"), `"later":`, `"refuse":"s3cr3t","later":`, 1)
	good := reviewOf("u", beta, stored(alpha, "Route", "cart"))
	records := func() []map[string]any {
		t.Helper()
		var out []map[string]any
		for line := range strings.Lines(logged.String()) {
			var r map[string]any
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatal(err)
			}
			delete(r, "time")
			out = append(out, r)
		}
		if strings.Contains(logged.String(), "s3cr3t") {
			t.Errorf("a record holds what an object does:\n%s", logged.String())
		}
		logged.Reset()
		return out
	}
	converted(t, post(t, h, good), "u", 1)
	if got := records(); len(got) != 0 {
		t.Errorf("a conversion is told: %v", got)
	}
	for range 3 {
		post(t, h, reviewOf("u", beta, bad))
	}
	const message = "requests of the Kubernetes API server were not converted"
	want := map[string]any{"level": "WARN", "msg": message, "count": 1.0, "reason": "not convertible", "reference": "Route shop/cart"}
	if got := records(); len(got) != 1 || fmt.Sprint(got[0]) != fmt.Sprint(want) {
		t.Errorf("records of three failures = %v, want one: %v", got, want)
	}
	clk.Advance(LogInterval - 1)
	post(t, h, reviewOf("u", beta, bad))
	if got := records(); len(got) != 0 {
		t.Errorf("a failure within the minute is told: %v", got)
	}
	clk.Advance(1)
	post(t, h, "no JSON")
	want = map[string]any{"level": "WARN", "msg": message, "count": 4.0, "reason": "malformed"}
	if got := records(); len(got) != 1 || fmt.Sprint(got[0]) != fmt.Sprint(want) {
		t.Errorf("records after a minute = %v, want one: %v", got, want)
	}
}
