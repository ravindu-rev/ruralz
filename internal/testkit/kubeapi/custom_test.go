// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kubeapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newCustom starts a server of the ruralz.io kinds whose clock stands at t0
// plus a second for every reading.
func newCustom(t *testing.T) (*Server, *client) {
	t.Helper()
	now := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	s, err := New(Options{Kinds: RuralzKinds(), Now: func() time.Time {
		now = now.Add(time.Second)
		return now
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, newClient(t, s, s.Account("control", All()).Token)
}

const routesOfShop = "/apis/ruralz.io/v1alpha1/namespaces/shop/routes"

// routeText is a Route as its author writes it.
func routeText(name, labels, spec string) string {
	return `{"apiVersion":"ruralz.io/v1alpha1","kind":"Route","metadata":{"name":"` + name + `","labels":{` + labels + `}},"spec":` + spec + `}`
}

func apply(t *testing.T, s *Server, manager, namespace string, objects ...string) {
	t.Helper()
	if err := s.Apply(manager, namespace, objects...); err != nil {
		t.Fatal(err)
	}
}

// at returns the value at a path of field names, as text.
func at(o map[string]any, path ...string) string {
	var v any = o
	for _, name := range path {
		m, _ := v.(map[string]any)
		v = m[name]
	}
	if text, ok := v.(string); ok {
		return text
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func TestApply(t *testing.T) {
	// An object holds what its author wrote and what the server adds, and
	// counts the changes of its spec.
	s, _ := newCustom(t)
	apply(t, s, "kubectl", "shop", routeText("orders", "", `{"n":9007199254740993}`))
	first, ok := s.Custom("routes", "shop", "orders")
	if !ok || at(first, "metadata", "generation") != "1" || at(first, "metadata", "namespace") != "shop" || at(first, "metadata", "creationTimestamp") != "2027-01-04T10:00:01Z" ||
		at(first, "spec") != `{"n":9007199254740993}` || at(first, "metadata", "uid") == "null" {
		t.Fatalf("created %v", first)
	}
	version := func() string {
		o, _ := s.Custom("routes", "shop", "orders")
		return at(o, "metadata", "resourceVersion")
	}
	created := version()
	changed := s.Changed()
	apply(t, s, "kubectl", "shop", routeText("orders", "", `{"n":9007199254740993}`))
	select {
	case <-changed:
		t.Error("an apply that changes nothing is an event")
	default:
	}
	if version() != created {
		t.Error("an apply that changes nothing moved the resourceVersion")
	}
	apply(t, s, "argocd", "shop", routeText("orders", `"team":"a"`, `{"n":9007199254740993}`))
	labeled, _ := s.Custom("routes", "shop", "orders")
	apply(t, s, "kubectl", "shop", routeText("orders", `"team":"a"`, `{"n":2}`))
	last, _ := s.Custom("routes", "shop", "orders")
	if at(labeled, "metadata", "generation") != "1" || at(last, "metadata", "generation") != "2" || at(last, "metadata", "uid") != at(first, "metadata", "uid") ||
		at(last, "metadata", "creationTimestamp") != at(first, "metadata", "creationTimestamp") {
		t.Errorf("the object after a label is %v, after its spec %v", labeled, last)
	}
	var managers []string
	fields, _ := last["metadata"].(map[string]any)["managedFields"].([]any)
	for _, f := range fields {
		m, _ := f.(map[string]any)
		managers = append(managers, fmt.Sprint(m["manager"], " ", m["time"]))
	}
	if got := strings.Join(managers, ", "); got != "argocd 2027-01-04T10:00:03Z, kubectl 2027-01-04T10:00:04Z" {
		t.Errorf("managed by %s", got)
	}

	// A cluster-scoped kind has no namespace, whatever its author asked for.
	apply(t, s, "kubectl", "shop", `{"apiVersion":"ruralz.io/v1alpha1","kind":"Environment","metadata":{"name":"prod"},"spec":{}}`)
	if o, ok := s.Custom("environments", "", "prod"); !ok || at(o, "metadata", "namespace") != "null" {
		t.Errorf("the Environment is %v", o)
	}
	s.Remove("environments", "", "prod")
	s.Remove("environments", "", "prod")
	if _, ok := s.Custom("environments", "", "prod"); ok {
		t.Error("Remove kept the object")
	}
	for name, text := range map[string]string{
		"another kind":    `{"apiVersion":"ruralz.io/v1alpha1","kind":"Pod","metadata":{"name":"x"}}`,
		"another version": `{"apiVersion":"ruralz/v1beta1","kind":"Route","metadata":{"name":"x"}}`,
		"no name":         `{"apiVersion":"ruralz.io/v1alpha1","kind":"Route"}`,
		"no JSON":         `kind: Route`,
		"two objects":     `{} {}`,
	} {
		if err := s.Apply("kubectl", "shop", text); err == nil {
			t.Errorf("Apply took %s", name)
		}
	}
}

func TestCustomLists(t *testing.T) {
	// A list is of one namespace, by name, page by page, with the version to
	// watch from.
	s, c := newCustom(t)
	apply(t, s, "kubectl", "shop", routeText("b", "", `{}`), routeText("a", "", `{}`), routeText("c", "", `{}`))
	apply(t, s, "kubectl", "pay", routeText("d", "", `{}`))
	names := func(out map[string]any) string {
		var all string
		items, _ := out["items"].([]any)
		for _, it := range items {
			o, _ := it.(map[string]any)
			all += at(o, "metadata", "name")
		}
		return all
	}
	code, first := c.do(http.MethodGet, routesOfShop+"?limit=2", nil)
	if code != http.StatusOK || names(first) != "ab" || first["kind"] != "RouteList" || first["apiVersion"] != "ruralz.io/v1alpha1" || at(first, "metadata", "resourceVersion") != "4" {
		t.Errorf("the first page = %d %v", code, first)
	}
	if _, second := c.do(http.MethodGet, routesOfShop+"?limit=2&continue="+at(first, "metadata", "continue"), nil); names(second) != "c" || at(second, "metadata", "continue") != "null" {
		t.Errorf("the second page = %v", second)
	}
	for path, want := range map[string]int{
		"/apis/ruralz.io/v1alpha1/environments":                http.StatusOK,
		"/apis/ruralz.io/v1alpha1/namespaces/shop/routes/a":    http.StatusOK,
		"/apis/ruralz.io/v1alpha1/namespaces/shop/routes/none": http.StatusNotFound,
		"/apis/ruralz.io/v1alpha1/routes":                      http.StatusNotFound,
		"/apis/ruralz.io/v1alpha1/namespaces/shop/clusters":    http.StatusNotFound,
		"/apis/ruralz.io/v1beta1/namespaces/shop/routes":       http.StatusNotFound,
		routesOfShop + "/a/status/more":                        http.StatusNotFound,
		routesOfShop + "/a/status":                             http.StatusMethodNotAllowed,
	} {
		if code, _ := c.do(http.MethodGet, path, nil); code != want {
			t.Errorf("GET %s = %d, want %d", path, code, want)
		}
	}
	_, out := c.do(http.MethodGet, "/apis/ruralz.io/v1alpha1", nil)
	if resources, _ := out["resources"].([]any); len(resources) != len(RuralzKinds()) {
		t.Errorf("discovery serves %v", out)
	}
}

// events is an open watch.
type events struct {
	t    *testing.T
	resp *http.Response
	dec  *json.Decoder
}

// watch opens a watch of the shop's Routes and reports its status.
func (c *client) watch(t *testing.T, from string) (*events, int) {
	t.Helper()
	return c.watchAt(t, routesOfShop, from)
}

// watchAt opens a watch of the collection at a path.
func (c *client) watchAt(t *testing.T, path, from string) (*events, int) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.root+path+"?watch=true&allowWatchBookmarks=true&timeoutSeconds=600&resourceVersion="+from, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.tok)
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = resp.Body.Close()
	})
	return &events{t: t, resp: resp, dec: json.NewDecoder(resp.Body)}, resp.StatusCode
}

// next returns the next event: its type, the object's name and its version.
func (e *events) next() string {
	e.t.Helper()
	var ev struct {
		Type   string
		Object map[string]any
	}
	if err := e.dec.Decode(&ev); err != nil {
		e.t.Fatalf("the watch ended: %v", err)
	}
	if ev.Type == "ERROR" {
		return ev.Type + " " + at(ev.Object, "code")
	}
	return ev.Type + " " + at(ev.Object, "metadata", "name") + " " + at(ev.Object, "metadata", "resourceVersion")
}

// ended reports that the server ended the watch.
func (e *events) ended() bool {
	var ev any
	return errors.Is(e.dec.Decode(&ev), io.EOF)
}

func TestCustomWatches(t *testing.T) {
	// A watch tells every change of its collection after the version it
	// starts from, those from before it opened too.
	s, c := newCustom(t)
	apply(t, s, "kubectl", "shop", routeText("a", "", `{}`))
	apply(t, s, "kubectl", "shop", routeText("b", "", `{}`))
	apply(t, s, "kubectl", "pay", routeText("c", "", `{}`))
	w, code := c.watch(t, "1")
	if got := w.next(); code != http.StatusOK || got != "ADDED b 2" {
		t.Errorf("the watch = %d, %s", code, got)
	}
	if s.Watches() != 1 {
		t.Errorf("%d watches are open", s.Watches())
	}
	apply(t, s, "kubectl", "pay", routeText("c", "", `{"n":1}`))
	apply(t, s, "kubectl", "shop", routeText("a", "", `{"n":1}`))
	s.Remove("routes", "shop", "b")
	for _, want := range []string{"MODIFIED a 5", "DELETED b 6"} {
		if got := w.next(); got != want {
			t.Errorf("event %s, want %s", got, want)
		}
	}
	if _, code := c.watch(t, "now"); code != http.StatusBadRequest {
		t.Errorf("a watch from no version = %d, want 400", code)
	}
	// The history is bounded: a version from before it is gone, whether a
	// watch starts there or has not been told what came after it.
	for n := range maxEvents {
		apply(t, s, "kubectl", "pay", routeText("c", "", `{"m":`+strconv.Itoa(n)+`}`))
	}
	if _, code := c.watch(t, "5"); code != http.StatusGone {
		t.Errorf("a watch from an expired version = %d, want 410", code)
	}
	if _, code := c.watch(t, "6"); code != http.StatusOK {
		t.Errorf("a watch from the oldest version known = %d, want 200", code)
	}
}

// patch applies conditions to the status of the shop's Route a as a manager.
func (c *client) patch(t *testing.T, manager, query, version string, conditions ...map[string]any) (int, map[string]any) {
	t.Helper()
	meta := map[string]any{"name": "a", "namespace": "shop"}
	if version != "" {
		meta["resourceVersion"] = version
	}
	body, err := json.Marshal(map[string]any{"apiVersion": "ruralz.io/v1alpha1", "kind": "Route", "metadata": meta, "status": map[string]any{"conditions": conditions}})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, c.root+routesOfShop+"/a/status?fieldManager="+manager+query, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.tok)
	req.Header.Set("Content-Type", "application/apply-patch+yaml")
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

// condition is a condition as a controller writes it.
func condition(typ, status string) map[string]any {
	return map[string]any{"type": typ, "status": status, "reason": "R", "message": "m", "lastTransitionTime": "2027-01-04T10:00:00Z", "observedGeneration": 1}
}

func TestStatusApply(t *testing.T) {
	// Conditions merge by type: a manager's own are replaced and dropped,
	// those of another stay unless it forces them over, and nothing of it
	// counts as a change of the object's spec.
	s, c := newCustom(t)
	if code, out := c.patch(t, "control", "&force=true", ""); code != http.StatusNotFound {
		t.Errorf("a status of no object = %d %v, want 404", code, out)
	}
	apply(t, s, "kubectl", "shop", routeText("a", "", `{}`))
	conditions := func(o map[string]any) string {
		var out []string
		list, _ := field(o, "status")["conditions"].([]any)
		for _, v := range list {
			m, _ := v.(map[string]any)
			out = append(out, fmt.Sprint(m["type"], "=", m["status"]))
		}
		return strings.Join(out, " ")
	}
	step := func(name string, code int, o map[string]any, want string) string {
		t.Helper()
		if got := conditions(o); code != http.StatusOK || got != want || at(o, "metadata", "generation") != "1" {
			t.Errorf("%s: %d, conditions %q, generation %s, want %q of generation 1", name, code, got, at(o, "metadata", "generation"), want)
		}
		return at(o, "metadata", "resourceVersion")
	}
	code, o := c.patch(t, "other", "", "", condition("Theirs", "True"), condition("Accepted", "Unknown"))
	step("another manager", code, o, "Theirs=True Accepted=Unknown")
	if code, _ := c.patch(t, "control", "", "", condition("Accepted", "True")); code != http.StatusConflict {
		t.Errorf("an apply over another manager's condition = %d, want 409", code)
	}
	code, o = c.patch(t, "control", "&force=true", "", condition("Accepted", "True"), condition("Programmed", "False"))
	version := step("forced", code, o, "Theirs=True Accepted=True Programmed=False")
	code, o = c.patch(t, "control", "&force=true", version, condition("Accepted", "True"), condition("Programmed", "False"))
	if again := step("the same again", code, o, "Theirs=True Accepted=True Programmed=False"); again != version {
		t.Errorf("an apply that changes nothing moved the resourceVersion from %s to %s", version, again)
	}
	code, o = c.patch(t, "control", "&force=true", version, condition("Accepted", "False"))
	step("one dropped", code, o, "Theirs=True Accepted=False")
	if code, _ := c.patch(t, "control", "&force=true", version, condition("Accepted", "True")); code != http.StatusConflict {
		t.Errorf("an apply to a version that changed = %d, want 409", code)
	}
	code, o = c.patch(t, "other", "", "")
	step("another manager lets go of its own", code, o, "Accepted=False")
	apply(t, s, "kubectl", "shop", routeText("a", "", `{"n":1}`))
	if o, _ := s.Custom("routes", "shop", "a"); conditions(o) != "Accepted=False" || at(o, "metadata", "generation") != "2" {
		t.Errorf("an apply of the spec left %v", o)
	}
	for name, tc := range map[string]struct {
		manager string
		c       map[string]any
	}{
		"no manager": {"", condition("Accepted", "True")},
		"no reason":  {"control", map[string]any{"type": "Accepted", "status": "True", "lastTransitionTime": "2027-01-04T10:00:00Z"}},
	} {
		if code, _ := c.patch(t, tc.manager, "&force=true", "", tc.c); code != http.StatusUnprocessableEntity {
			t.Errorf("%s = %d, want 422", name, code)
		}
	}
	if code, _ := c.do(http.MethodPatch, routesOfShop+"/a/status?fieldManager=x", map[string]any{}); code != http.StatusUnsupportedMediaType {
		t.Errorf("a patch of another type = %d, want 415", code)
	}
}

func TestCustomRules(t *testing.T) {
	// A rule names the plural, or the plural with /status.
	s, _ := newCustom(t)
	apply(t, s, "kubectl", "shop", routeText("a", "", `{}`))
	reader := newClient(t, s, s.Account("reader", Rule{Resource: "routes", Verbs: []string{"list", "watch"}}).Token)
	writer := newClient(t, s, s.Account("writer", Rule{Resource: "*/status", Verbs: []string{"patch"}}).Token)
	named := newClient(t, s, s.Account("named", Rule{Resource: "routes", Verbs: []string{"watch", "list"}, Names: []string{"a"}}).Token)
	get := func(c *client) int { code, _ := c.do(http.MethodGet, routesOfShop, nil); return code }
	watch := func(c *client) int { _, code := c.watch(t, "1"); return code }
	patch := func(c *client) int {
		code, _ := c.patch(t, "control", "&force=true", "", condition("Accepted", "True"))
		return code
	}
	for _, tc := range []struct {
		name               string
		c                  *client
		list, watch, patch int
	}{
		{"reader", reader, 200, 200, 403},
		{"writer", writer, 403, 403, 200},
		{"named", named, 403, 403, 403},
	} {
		if l, w, p := get(tc.c), watch(tc.c), patch(tc.c); l != tc.list || w != tc.watch || p != tc.patch {
			t.Errorf("%s: list %d, watch %d, patch %d, want %d, %d, %d", tc.name, l, w, p, tc.list, tc.watch, tc.patch)
		}
	}
	s.Fail(1, "watch", "routes", "", http.StatusInternalServerError)
	if code := watch(reader); code != http.StatusInternalServerError {
		t.Errorf("the injected failure = %d, want 500", code)
	}
	want := Request{Account: "writer", Verb: "patch", Resource: "routes/status", Name: "a", Version: "v1alpha1", Namespace: "shop", Status: http.StatusOK}
	found := false
	for _, r := range s.Requests() {
		r.UserAgent = ""
		found = found || r == want
	}
	if !found {
		t.Errorf("no request %+v among %+v", want, s.Requests())
	}
}
