// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// routes is the resource most tests follow, and routesPath where the fake
// API server serves its objects of namespace shop.
func routes() Resource {
	return Resource{Group: "ruralz.io", Kind: "Route", Plural: "routes"}
}

const routesPath = "/apis/ruralz.io/v1alpha1/namespaces/shop/routes"

// routeJSON returns a Route at rv with fields over it.
func routeJSON(name, rv string, fields object) string {
	r := object{
		"kind": "Route", "apiVersion": "ruralz.io/v1alpha1",
		"metadata": object{"name": name, "namespace": "shop", "resourceVersion": rv, "generation": 1},
		"spec":     object{"match": object{}},
	}
	maps.Copy(r, fields)
	b, _ := json.Marshal(r)
	return string(b)
}

// routeList returns a list of Routes at rv; next is its continue token.
func routeList(rv, next string, items ...string) string {
	return `{"kind":"RouteList","apiVersion":"ruralz.io/v1alpha1","metadata":{"resourceVersion":"` + rv +
		`","continue":"` + next + `"},"items":[` + strings.Join(items, ",") + `]}`
}

// routeBookmark returns a bookmark event at rv.
func routeBookmark(rv string) string {
	return event("BOOKMARK", `{"kind":"Route","apiVersion":"ruralz.io/v1alpha1","metadata":{"resourceVersion":"`+rv+`"}}`)
}

// objects returns the custom objects of a client that names itself as
// Ruralz Control does and reads them in v1alpha1 alone, with the collections
// at paths served.
func (c *cluster) objects(t *testing.T, paths ...string) *Objects {
	t.Helper()
	for _, p := range paths {
		c.api.collections[p] = true
	}
	opts := c.options()
	opts.UserAgent = "ruralz-control"
	client, err := NewInCluster(opts)
	if err != nil {
		t.Fatal(err)
	}
	o, err := client.Objects("ruralz.io", "v1alpha1")
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// objectRecorder tells what a Follow told, in words, and keeps the objects
// of the last list.
type objectRecorder struct {
	recorder
	mu   sync.Mutex
	last []Object
}

func (r *objectRecorder) Listed(l []Object, more bool) {
	r.mu.Lock()
	r.last = l
	r.mu.Unlock()
	line := "listed"
	for _, o := range l {
		line += " " + o.Name
	}
	if more {
		line += " and more"
	}
	r.ch <- line
}

func (r *objectRecorder) Changed(o Object) { r.ch <- "changed " + o.Name + " " + string(o.Spec) }

// objects returns the objects of the last list.
func (r *objectRecorder) objects() []Object {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// large is a limit no test reaches.
func large() ObjectLimit { return ObjectLimit{Objects: 1000, Bytes: 1 << 30} }

// follow follows res in namespace; the n-th failure in a row waits n
// minutes.
func (o *Objects) follow(t *testing.T, res Resource, namespace string, limit ObjectLimit) *objectRecorder {
	t.Helper()
	r := &objectRecorder{recorder: recorder{t: t, ch: make(chan string, 64)}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		o.Follow(ctx, res, namespace, limit, func(n int) time.Duration { return time.Duration(n) * time.Minute }, r)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return r
}

func TestObjectsKeepWhatACRDSourceUses(t *testing.T) {
	// A Follow lists the latest state, not the watch cache's, and keeps of
	// each object what its author wrote, its versions, the changes to
	// anything but its status, and its conditions.
	c := newCluster(t)
	o := c.objects(t, routesPath)
	since := time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC)
	c.api.watches <- watchScript{}
	c.api.lists <- listScript{body: routeList("41", "", routeJSON("orders", "12", object{
		"metadata": object{
			"name": "orders", "namespace": "shop", "resourceVersion": "12", "generation": 7, "uid": "u-1",
			"creationTimestamp": "2026-11-30T10:00:00Z", "ownerReferences": []object{{"name": "x"}}, "finalizers": []string{"f"},
			"labels": object{"team": "orders"}, "annotations": object{"note": "a <b>"},
			"managedFields": []object{
				{"manager": "kubectl", "operation": "Apply", "time": "2026-12-01T08:00:00Z", "fieldsV1": object{"f:spec": object{}}},
				{"manager": "argocd-controller", "operation": "Update", "time": "2026-12-01T08:10:00Z"},
				{"manager": "ruralz-control", "operation": "Apply", "time": "2026-12-01T08:30:00Z", "subresource": "status"},
				{"manager": "unknown-time", "operation": "Update"},
			},
		},
		"spec": object{"match": object{"path": "/a<b>"}, "n": 1.5, "big": 9007199254740993},
		"status": object{"conditions": []any{
			object{"type": "Accepted", "status": "True", "reason": "Accepted", "message": "ok", "observedGeneration": 6, "lastTransitionTime": "2026-12-01T08:30:00Z"},
			"not a condition",
			object{"type": 5},
		}},
	}), routeJSON("plain", "13", object{"spec": nil}), `{"kind":"Route","apiVersion":"ruralz.io/v1alpha1","metadata":{"name":"specless","resourceVersion":"14"}}`)}
	r := o.follow(t, routes(), "shop", large())
	r.want("listed orders plain specless")
	got := r.objects()
	want := Object{
		Name: "orders", Version: "12", Generation: 7,
		Labels: map[string]string{"team": "orders"}, Annotations: map[string]string{"note": "a <b>"},
		Created: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC),
		Changes: []Change{
			{Manager: "kubectl", Time: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)},
			{Manager: "argocd-controller", Time: time.Date(2026, 12, 1, 8, 10, 0, 0, time.UTC)},
		},
		Conditions: []Condition{{Type: "Accepted", Status: ConditionTrue, Reason: "Accepted", Message: "ok", Generation: 6, Since: since}},
	}
	o1 := got[0]
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(o1.Spec, &spec); err != nil {
		t.Fatalf("spec %q: %v", o1.Spec, err)
	}
	if string(spec["big"]) != "9007199254740993" || string(spec["n"]) != "1.5" || !strings.Contains(string(o1.Spec), "path") {
		t.Errorf("spec = %s, want every number as it was written", o1.Spec)
	}
	o1.Spec = nil
	o1.Created = o1.Created.UTC()
	for i := range o1.Changes {
		o1.Changes[i].Time = o1.Changes[i].Time.UTC()
	}
	for i := range o1.Conditions {
		o1.Conditions[i].Since = o1.Conditions[i].Since.UTC()
	}
	if !reflect.DeepEqual(o1, want) {
		t.Errorf("object = %+v\nwant     %+v", o1, want)
	}
	if string(got[1].Spec) != "null" || got[2].Spec != nil {
		t.Errorf("specs = %q and %q, want null and none", got[1].Spec, got[2].Spec)
	}
	c.waitAsked(t, "list ", "watch 41")
	req := c.api.requests()[0]
	if req.path != routesPath || req.query.Get("limit") != "500" || req.accept != "application/json" || req.agent != "ruralz-control" || req.auth != "Bearer sa-token" {
		t.Errorf("list request %+v", req)
	}
}

func TestObjectsOfAClusterScopedKind(t *testing.T) {
	// A cluster-scoped kind has no namespace in its path.
	const path = "/apis/ruralz.io/v1alpha1/environments"
	c := newCluster(t)
	o := c.objects(t, path)
	c.api.lists <- listScript{status: http.StatusForbidden}
	r := o.follow(t, Resource{Group: "ruralz.io", Kind: "Environment", Plural: "environments"}, "", large())
	r.want("failed", "may not read the Environment objects (it needs list and watch on environments.ruralz.io)")
	if got := c.api.requests()[0].path; got != path {
		t.Errorf("path = %s, want %s", got, path)
	}
}

func TestObjectsFollowTellsEveryChange(t *testing.T) {
	// Changes come from the watch; an expired resourceVersion lists again.
	c := newCluster(t)
	o := c.objects(t, routesPath)
	c.api.lists <- listScript{body: routeList("10", "", routeJSON("orders", "4", nil))}
	c.api.watches <- watchScript{events: []string{
		event("ADDED", routeJSON("carts", "11", nil)),
		event("MODIFIED", routeJSON("orders", "12", object{"spec": object{"match": nil}})),
		routeBookmark("15"),
		event("DELETED", routeJSON("carts", "16", nil)),
		event("ERROR", statusBody(http.StatusGone)),
	}, end: true}
	c.api.lists <- listScript{body: routeList("90", "", routeJSON("orders", "80", nil))}
	c.api.watches <- watchScript{}
	r := o.follow(t, routes(), "shop", large())
	r.want("listed orders")
	r.want(`changed carts {"match":{}}`)
	r.want(`changed orders {"match":null}`)
	r.want("current")
	r.want("deleted carts")
	r.want("listed orders")
	c.waitAsked(t, "list ", "watch 10", "list ", "watch 90")
	q := c.api.requests()[1].query
	if q.Get("allowWatchBookmarks") != "true" || q.Get("timeoutSeconds") == "" {
		t.Errorf("watch query = %v, want bookmarks and a time limit", q)
	}
}

func TestObjectsFollowFailures(t *testing.T) {
	// Each failure names the kind, the namespace and what is missing.
	for _, tc := range []struct {
		name string
		list listScript
		want string
	}{
		{"forbidden", listScript{status: http.StatusForbidden}, "the service account may not read the Route objects of namespace shop (it needs list and watch on routes.ruralz.io)"},
		{"unauthorized", listScript{status: http.StatusUnauthorized}, "refused the service account token for the Route objects of namespace shop"},
		{"no definition", listScript{status: http.StatusNotFound}, "the API server does not serve the Route objects of namespace shop: no CustomResourceDefinition of routes.ruralz.io with the version v1alpha1 is installed"},
		{"server error", listScript{status: http.StatusInternalServerError}, "answered 500 Internal Server Error for the Route objects of namespace shop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			o := c.objects(t, routesPath)
			c.api.lists <- tc.list
			c.api.lists <- listScript{body: routeList("9", "")}
			c.api.watches <- watchScript{}
			r := o.follow(t, routes(), "shop", large())
			r.want("failed", tc.want)
			c.advance(t, time.Minute)
			r.want("listed")
		})
	}
}

// A watch that the API server fails to open may have a reason that only a list
// tells, so one goes next. After any other failure the watch goes on from where
// it was.
func TestObjectsListAfterAFailedWatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		watch watchScript
		next  string
	}{
		{"a cache that does not fill", watchScript{status: http.StatusTooManyRequests}, "list "},
		{"a server error", watchScript{status: http.StatusInternalServerError}, "list "},
		{"a server error in the stream", watchScript{events: []string{event("ERROR", statusBody(http.StatusInternalServerError))}}, "list "},
		{"no answer", watchScript{hang: true}, "list "},
		{"forbidden", watchScript{status: http.StatusForbidden}, "watch 9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			o := c.objects(t, routesPath)
			c.api.lists <- listScript{body: routeList("9", "")}
			c.api.watches <- tc.watch
			r := o.follow(t, routes(), "shop", large())
			r.want("listed")
			c.waitAsked(t, "list ", "watch 9")
			if tc.watch.hang {
				c.advance(t, RequestTimeout)
			}
			r.want("failed")
			c.advance(t, time.Minute)
			c.waitAsked(t, "list ", "watch 9", tc.next)
		})
	}
}

// A definition that changes between a list and its watch expires what the list
// said, so the first watch that is refused for that only lists again. The next
// one in a row is a failure.
func TestObjectsListAgainOnceWhenAFreshListExpires(t *testing.T) {
	c := newCluster(t)
	o := c.objects(t, routesPath)
	for _, rv := range []string{"9", "10", "11"} {
		c.api.lists <- listScript{body: routeList(rv, "")}
	}
	c.api.watches <- watchScript{status: http.StatusGone}
	c.api.watches <- watchScript{status: http.StatusGone}
	c.api.watches <- watchScript{events: []string{routeBookmark("12")}, end: true}
	c.api.watches <- watchScript{status: http.StatusGone}
	c.api.lists <- listScript{body: routeList("13", "")}
	c.api.watches <- watchScript{status: http.StatusGone}
	c.api.lists <- listScript{body: routeList("14", "")}
	r := o.follow(t, routes(), "shop", large())
	r.want("listed")
	r.want("listed")
	r.want("failed", "resourceVersion expired")
	c.waitAsked(t, "list ", "watch 9", "list ", "watch 10")
	c.advance(t, time.Minute)
	r.want("listed")
	// A watch that told something starts the count again.
	r.want("current")
	r.want("listed")
	r.want("listed")
	c.waitAsked(t, "list ", "watch 9", "list ", "watch 10", "list ", "watch 11", "watch 12", "list ", "watch 13", "list ", "watch 14")
}

func TestObjectsFollowStopsAtItsLimit(t *testing.T) {
	// No page is read past the limit on objects or on their text.
	pad := func(name string, n int) string {
		return routeJSON(name, "1", object{"spec": object{"pad": strings.Repeat("a", n)}})
	}
	for _, tc := range []struct {
		name  string
		limit ObjectLimit
		pages []string
		want  string
	}{
		{"objects", ObjectLimit{Objects: 2, Bytes: 1 << 20}, []string{routeList("9", "n", pad("a", 1), pad("b", 1))}, "listed a b and more"},
		{"text", ObjectLimit{Objects: 100, Bytes: 1000}, []string{routeList("9", "n", pad("a", 500)), routeList("9", "n", pad("b", 500))}, "listed a b and more"},
		{"all of them", ObjectLimit{Objects: 2, Bytes: 1000}, []string{routeList("9", "n", pad("a", 1)), routeList("9", "", pad("b", 1), pad("c", 1))}, "listed a b c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			o := c.objects(t, routesPath)
			for _, p := range tc.pages {
				c.api.lists <- listScript{body: p}
			}
			c.api.watches <- watchScript{}
			r := o.follow(t, routes(), "shop", tc.limit)
			select {
			case got := <-r.ch:
				if got != tc.want {
					t.Errorf("told %q, want %q", got, tc.want)
				}
			case <-time.After(waitLimit):
				t.Fatal("nothing told")
			}
		})
	}
	size := Object{Name: "ab", Spec: []byte("{}"), Labels: map[string]string{"k": "vv"}, Annotations: map[string]string{"kk": "v"}}
	if n := size.size(); n != 10 {
		t.Errorf("size = %d, want the 10 bytes of its name, spec, labels and annotations", n)
	}
}

func TestObjectsReadFewPagesAtOnce(t *testing.T) {
	// Follows of many kinds and namespaces read at most maxPages pages at a
	// time; one that waits for its place holds no request open.
	c := newCluster(t)
	var paths []string
	for i := range maxPages + 2 {
		paths = append(paths, strings.Replace(routesPath, "shop", "shop-"+strconv.Itoa(i), 1))
	}
	o := c.objects(t, paths...)
	var rs []*objectRecorder
	for i := range paths {
		rs = append(rs, o.follow(t, routes(), "shop-"+strconv.Itoa(i), large()))
	}
	lists := func() int {
		return len(slices.DeleteFunc(c.asked(), func(s string) bool { return !strings.HasPrefix(s, "list") }))
	}
	deadline := time.Now().Add(waitLimit)
	for lists() < maxPages {
		if time.Now().After(deadline) {
			t.Fatalf("%d lists asked for, want %d at once", lists(), maxPages)
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()
	// Every request that is open has its timeout armed.
	if err := c.clk.BlockUntil(ctx, maxPages); err != nil {
		t.Fatalf("%d requests are open, want %d", c.clk.Pending(), maxPages)
	}
	if n := lists(); n != maxPages {
		t.Errorf("%d lists at once, want %d", n, maxPages)
	}
	for range paths {
		c.api.lists <- listScript{body: routeList("9", "")}
		c.api.watches <- watchScript{}
	}
	for _, r := range rs {
		r.want("listed")
	}
}

func TestWriteConditions(t *testing.T) {
	// Conditions are applied to the status of the object at the version
	// they are about, by ruralz-control, over any other manager's; the
	// answer is the object as it is now.
	c := newCluster(t)
	o := c.objects(t, routesPath, "/apis/ruralz.io/v1alpha1/clusters")
	since := time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC)
	conds := []Condition{
		{Type: "Accepted", Status: ConditionTrue, Reason: "Accepted", Message: "ok", Generation: 7, Since: since},
		{Type: "Programmed", Status: ConditionFalse, Reason: "RolloutPending", Message: "waits", Generation: 7, Since: since},
	}
	c.api.writes <- listScript{body: routeJSON("orders", "13", object{"status": object{"conditions": []object{
		{"type": "Accepted", "status": "True", "reason": "Accepted", "message": "ok", "observedGeneration": 7, "lastTransitionTime": "2026-12-01T08:30:00Z"},
	}}})}
	got, err := o.WriteConditions(t.Context(), routes(), "shop", Object{Name: "orders", Version: "12"}, conds)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != "13" || len(got.Conditions) != 1 || got.Conditions[0].Reason != "Accepted" {
		t.Errorf("answer = %+v, want the object at 13 with its conditions", got)
	}
	r := c.api.requests()[0]
	if r.method != http.MethodPatch || r.path != routesPath+"/orders/status" || r.contentType != "application/apply-patch+yaml" ||
		r.query.Get("fieldManager") != "ruralz-control" || r.query.Get("force") != "true" {
		t.Errorf("request %+v", r)
	}
	var body any
	if err := json.Unmarshal([]byte(r.body), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"apiVersion": "ruralz.io/v1alpha1", "kind": "Route",
		"metadata": object{"name": "orders", "namespace": "shop", "resourceVersion": "12"},
		"status": object{"conditions": []any{
			object{"type": "Accepted", "status": "True", "reason": "Accepted", "message": "ok", "observedGeneration": 7.0, "lastTransitionTime": "2026-12-01T08:30:00Z"},
			object{"type": "Programmed", "status": "False", "reason": "RolloutPending", "message": "waits", "observedGeneration": 7.0, "lastTransitionTime": "2026-12-01T08:30:00Z"},
		}},
	}
	if !reflect.DeepEqual(body, any(want)) {
		t.Errorf("body = %v\nwant   %v", body, want)
	}

	c.api.writes <- listScript{body: `{"kind":"Cluster","apiVersion":"ruralz.io/v1alpha1","metadata":{"name":"eu","resourceVersion":"3"}}`}
	cluster := Resource{Group: "ruralz.io", Kind: "Cluster", Plural: "clusters"}
	if _, err := o.WriteConditions(t.Context(), cluster, "", Object{Name: "eu", Version: "2"}, conds); err != nil {
		t.Fatal(err)
	}
	if r := c.api.requests()[1]; r.path != "/apis/ruralz.io/v1alpha1/clusters/eu/status" || strings.Contains(r.body, "namespace") {
		t.Errorf("cluster-scoped request %+v, want no namespace", r)
	}
}

func TestWriteConditionsFailures(t *testing.T) {
	// An object that changed or is gone is ErrChanged, and a status the API
	// server refuses for what it says ErrInvalid; other failures name the
	// object and the permission.
	for _, tc := range []struct {
		name  string
		write listScript
		want  string
		is    error
	}{
		{"changed", listScript{status: http.StatusConflict}, "", ErrChanged},
		{"deleted", listScript{status: http.StatusNotFound}, "", ErrChanged},
		{"forbidden", listScript{status: http.StatusForbidden}, "the service account may not write the status of Route orders of namespace shop (it needs patch on routes/status.ruralz.io)", nil},
		{"invalid", listScript{status: http.StatusUnprocessableEntity}, "the status of Route orders of namespace shop: the API server finds it invalid", ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			o := c.objects(t, routesPath)
			c.api.writes <- tc.write
			_, err := o.WriteConditions(t.Context(), routes(), "shop", Object{Name: "orders", Version: "12"}, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, ErrChanged) != errors.Is(tc.is, ErrChanged) || errors.Is(err, ErrInvalid) != errors.Is(tc.is, ErrInvalid) {
				t.Errorf("WriteConditions = %v, want %q %v", err, tc.want, tc.is)
			}
		})
	}
	t.Run("no answer", func(t *testing.T) {
		c := newCluster(t)
		o := c.objects(t, routesPath)
		c.api.writes <- listScript{}
		errs := make(chan error, 1)
		go func() {
			_, err := o.WriteConditions(t.Context(), routes(), "shop", Object{Name: "orders", Version: "12"}, nil)
			errs <- err
		}()
		c.advance(t, RequestTimeout)
		if err := <-errs; !errors.Is(err, ErrTimeout) {
			t.Errorf("WriteConditions = %v, want a timeout after RequestTimeout", err)
		}
	})
}
