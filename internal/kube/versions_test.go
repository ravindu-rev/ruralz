// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// logged is a log that several goroutines write to.
type logged struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// lines returns the lines that hold every one of parts.
func (l *logged) lines(parts ...string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(strings.Split(l.b.String(), "\n"), func(line string) bool {
		return line == "" || slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(line, p) })
	})
}

// versioned is an API server with a definition of Routes, and the objects of
// a client that reads them in v1beta1 and v1alpha1.
type versioned struct {
	t       *testing.T
	api     *kubeapi.Server
	clk     *clocktest.Fake
	objects *Objects
	logs    *logged
	// seen is how many of the requests next returned.
	seen int
}

// storing is the definition of Routes that serves versions and stores the
// objects in one of them.
func storing(t *testing.T, stored string, versions ...string) string {
	t.Helper()
	d, err := kubeapi.InVersions(definitionText(""), stored, versions...)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func newVersioned(t *testing.T, o kubeapi.Options, definition string) *versioned {
	t.Helper()
	v := &versioned{t: t, clk: clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)), logs: &logged{}}
	var err error
	if v.api, err = kubeapi.New(o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.api.Close)
	v.define(definition)
	dir := t.TempDir()
	account := v.api.Account("ruralz-control", kubeapi.Rule{Resource: "routes", Verbs: []string{"list", "watch"}}, kubeapi.Rule{Resource: "routes/status", Verbs: []string{"patch"}})
	if err := account.WriteFiles(dir); err != nil {
		t.Fatal(err)
	}
	env := v.api.Env()
	c, err := NewInCluster(Options{
		LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }, ServiceAccountDir: dir, Clock: v.clk, QPS: -1,
		UserAgent: "ruralz-control", Logger: slog.New(slog.NewTextHandler(v.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	if v.objects, err = c.Objects("ruralz.io", "v1beta1", "v1alpha1"); err != nil {
		t.Fatal(err)
	}
	return v
}

// define applies the definition as kubectl does with the file of a release.
func (v *versioned) define(definition string) {
	v.t.Helper()
	if err := v.api.Define("kubectl", kubeapi.ClientSide, definition); err != nil {
		v.t.Fatal(err)
	}
}

// apply applies a Route of namespace shop in a version.
func (v *versioned) apply(version, name string) {
	v.t.Helper()
	if err := v.api.Apply("kubectl", "shop", `{"apiVersion":"ruralz.io/`+version+`","kind":"Route","metadata":{"name":"`+name+`"},"spec":{}}`); err != nil {
		v.t.Fatal(err)
	}
}

// convertThrough names a webhook in the definition, that nobody serves, or
// takes it out with "".
func (v *versioned) convertThrough(service string) {
	v.t.Helper()
	dir := v.t.TempDir()
	if err := v.api.Account("admin", kubeapi.All()).WriteFiles(dir); err != nil {
		v.t.Fatal(err)
	}
	env := v.api.Env()
	c, err := NewInCluster(Options{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }, ServiceAccountDir: dir, Clock: v.clk})
	if err != nil {
		v.t.Fatal(err)
	}
	d, err := c.Definitions()
	if err != nil {
		v.t.Fatal(err)
	}
	def, err := d.Get(v.t.Context(), routesDefinition)
	if err != nil {
		v.t.Fatal(err)
	}
	var webhook *ConversionWebhook
	if service != "" {
		webhook = &ConversionWebhook{Namespace: "gateways", Service: service, Path: "/convert", Port: 8093, ReviewVersions: []string{"v1"}}
	}
	if _, err := d.Convert(v.t.Context(), ConversionManager, def, webhook); err != nil {
		v.t.Fatal(err)
	}
}

// advance waits until a timer due in d is armed, then moves the clock on.
func (v *versioned) advance(d time.Duration) {
	v.t.Helper()
	(&cluster{clk: v.clk}).advance(v.t, d)
}

// asked are the client's requests so far, for the kinds of a version as "kinds
// v1beta1" and for objects as "list v1beta1", or as "not served" in a version
// that the definition does not serve.
func (v *versioned) asked() []string {
	var out []string
	for _, r := range v.api.Requests() {
		switch {
		case r.Account != "ruralz-control":
		case r.Resource == kubeapi.Discovery:
			out = append(out, "kinds "+path.Base(r.Name))
		case r.Verb == "":
			out = append(out, "not served")
		default:
			out = append(out, r.Verb+" "+r.Version)
		}
	}
	return out
}

// next waits for the client's next requests, which are want.
func (v *versioned) next(want ...string) {
	v.t.Helper()
	deadline := time.Now().Add(waitLimit)
	for {
		got := v.asked()[v.seen:]
		if len(got) >= len(want) {
			if !slices.Equal(got[:len(want)], want) {
				v.t.Fatalf("asked for %q, want %q", got, want)
			}
			v.seen += len(want)
			return
		}
		if time.Now().After(deadline) {
			v.t.Fatalf("asked for %q, want %q", got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// quiet reports what was told, or asked for, that no test wants.
func (v *versioned) quiet(r *objectRecorder) {
	v.t.Helper()
	select {
	case got := <-r.ch:
		v.t.Errorf("told %q, want nothing", got)
	default:
	}
	if got := v.asked()[v.seen:]; len(got) > 0 {
		v.t.Errorf("asked for %q besides", got)
	}
}

// Objects are read in the version that the definition stores. When it comes to
// store another one, and when it goes back, the next watch is in that. The API
// server then has the objects listed again: they are those from before, down to
// their resourceVersions.
func TestObjectsFollowTheStoredVersion(t *testing.T) {
	v := newVersioned(t, kubeapi.Options{}, storing(t, "v1alpha1", "v1alpha1", "v1beta1"))
	v.apply("v1alpha1", "a")
	r := v.objects.follow(t, routes(), "shop", large())
	r.want("listed a")
	before := r.objects()
	v.next("kinds v1beta1", "kinds v1alpha1", "list v1alpha1", "watch v1alpha1")
	v.advance(watchSettle)
	r.want("current")

	v.define(storing(t, "v1beta1", "v1alpha1", "v1beta1"))
	r.want("listed a")
	if got := r.objects(); !reflect.DeepEqual(got, before) {
		t.Errorf("listed %+v in the new version, want %+v", got, before)
	}
	v.next("kinds v1beta1", "kinds v1alpha1", "watch v1beta1", "list v1beta1", "watch v1beta1")
	// An author's apply counts once, whichever version it is in.
	v.apply("v1alpha1", "b")
	r.want("changed b {}")
	v.advance(watchSettle)
	v.quiet(r)

	v.define(storing(t, "v1alpha1", "v1alpha1", "v1beta1"))
	r.want("listed a b")
	v.next("kinds v1beta1", "kinds v1alpha1", "watch v1alpha1", "list v1alpha1", "watch v1alpha1")
	v.apply("v1beta1", "c")
	r.want("changed c {}")
	v.quiet(r)

	var stored []string
	for _, line := range v.logs.lines("level=INFO", msgStored, "resource_name=routes.ruralz.io") {
		_, reference, _ := strings.Cut(line, "reference=")
		stored = append(stored, strings.Fields(reference)[0])
	}
	if want := []string{"ruralz.io/v1alpha1", "ruralz.io/v1beta1", "ruralz.io/v1alpha1"}; !slices.Equal(stored, want) {
		t.Errorf("the log tells the stored versions %q, want %q", stored, want)
	}
}

// Where the API server does not say which version is stored, the newest one
// that the caller reads takes its place, and the next one that of a version
// which is not served: no failure either way.
func TestObjectsWithoutAStoredVersion(t *testing.T) {
	none := func(string, string, string) string { return "" }
	other := func(group, version, kind string) string { return kind + "." + version + "." + group }
	both, older, newer := storing(t, "v1alpha1", "v1alpha1", "v1beta1"), storing(t, "v1alpha1", "v1alpha1"), storing(t, "v1beta1", "v1beta1")
	for _, tc := range []struct {
		name       string
		definition string
		hash       func(group, version, kind string) string
		// refused is what the API server answers to who asks for the kinds.
		refused int
		want    []string
		log     string
	}{
		{"nothing said", both, none, 0, []string{"kinds v1beta1", "kinds v1alpha1", "list v1beta1", "watch v1beta1"}, msgStoredUnknown},
		{"a hash of another kind", both, other, 0, []string{"kinds v1beta1", "kinds v1alpha1", "list v1beta1", "watch v1beta1"}, msgStoredUnknown},
		{"the kinds not to be read", both, nil, http.StatusForbidden, []string{"kinds v1beta1", "list v1beta1", "watch v1beta1"}, msgStoredUnread},
		{"the newest not served", older, none, 0, []string{"kinds v1beta1", "kinds v1alpha1", "not served", "list v1alpha1", "watch v1alpha1"}, msgNextVersion},
		{"the older one not served", newer, none, 0, []string{"kinds v1beta1", "kinds v1alpha1", "list v1beta1", "watch v1beta1"}, msgStoredUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newVersioned(t, kubeapi.Options{StorageVersionHash: tc.hash}, tc.definition)
			if tc.refused != 0 {
				v.api.Fail(100, "get", kubeapi.Discovery, "", tc.refused)
			}
			r := v.objects.follow(t, routes(), "shop", large())
			r.want("listed")
			v.next(tc.want...)
			v.advance(watchSettle)
			r.want("current")
			v.quiet(r)
			if len(v.logs.lines(tc.log)) != 1 {
				t.Errorf("the log has %q, want %q once", v.logs.lines(), tc.log)
			}
			if stored := v.logs.lines(msgStored); len(stored) > 0 {
				t.Errorf("the log tells a stored version: %q", stored)
			}
		})
	}
}

// Before its stored version changed, a definition had its objects written in
// the earlier one, where they stay until someone writes them. While nothing
// serves its webhook, they are read in that one. Once some are stored in each,
// none are read until a webhook is served or the definition names none: the
// follow tells why, and then nothing is missing.
func TestObjectsStoredInAnEarlierVersion(t *testing.T) {
	v := newVersioned(t, kubeapi.Options{}, storing(t, "v1alpha1", "v1alpha1", "v1beta1"))
	v.apply("v1alpha1", "a")
	v.define(storing(t, "v1beta1", "v1alpha1", "v1beta1"))
	v.convertThrough("nobody")
	r := v.objects.follow(t, routes(), "shop", large())
	r.want("listed a")
	v.next("kinds v1beta1", "kinds v1alpha1", "list v1beta1", "list v1alpha1", "watch v1alpha1")
	v.advance(watchSettle)
	r.want("current")
	v.quiet(r)

	// A new object is stored in the new version. The API server opens no watch in
	// that one and does not say why, so the follow lists in the other one.
	v.apply("v1beta1", "b")
	r.want("failed: the API server does not read the Route objects of namespace shop: conversion webhook for ruralz.io/v1beta1, Kind=Route failed: ")
	v.next("kinds v1beta1", "kinds v1alpha1", "watch v1beta1", "list v1alpha1")
	v.quiet(r)

	// The follow of a new leader begins with a list.
	next := v.objects.follow(t, routes(), "shop", large())
	next.want("failed: the API server does not read the Route objects of namespace shop: conversion webhook for ruralz.io/v1alpha1, Kind=Route failed: ")
	v.next("list v1beta1", "list v1alpha1")
	v.quiet(next)
	v.convertThrough("")
	v.advance(time.Minute)
	r.want("listed a b")
	next.want("listed a b")
}

// Watches that end together ask for the stored version once.
func TestObjectsShareTheStoredVersion(t *testing.T) {
	const namespaces = 12
	v := newVersioned(t, kubeapi.Options{}, storing(t, "v1alpha1", "v1alpha1", "v1beta1"))
	kinds := func() (n int) {
		for _, line := range v.asked() {
			if strings.HasPrefix(line, "kinds ") {
				n++
			}
		}
		return n
	}
	watches := func(version string, n int) {
		t.Helper()
		deadline := time.Now().Add(waitLimit)
		for got := 0; got != n; {
			if got = len(slices.DeleteFunc(v.asked(), func(s string) bool { return s != "watch "+version })); got != n && time.Now().After(deadline) {
				t.Fatalf("%d watches in %s, want %d", got, version, n)
			}
			time.Sleep(time.Millisecond)
		}
	}
	var rs []*objectRecorder
	for i := range namespaces {
		rs = append(rs, v.objects.follow(t, routes(), "shop-"+strconv.Itoa(i), large()))
	}
	watches("v1alpha1", namespaces)
	if n := kinds(); n != 2 {
		t.Errorf("%d requests for the kinds of two versions by %d follows that begin together, want 2", n, namespaces)
	}
	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()
	if err := v.clk.BlockUntilAllDue(ctx, v.clk.Now().Add(watchSettle), namespaces); err != nil {
		t.Fatal("the watches did not open")
	}
	v.clk.Advance(watchSettle)
	for _, r := range rs {
		r.want("listed")
		r.want("current")
	}
	v.define(storing(t, "v1beta1", "v1alpha1", "v1beta1"))
	// The first watch of each is told to start from a new list.
	watches("v1beta1", 2*namespaces)
	if n := kinds(); n != 4 {
		t.Errorf("%d requests for the kinds after the definition changed, want 4", n)
	}
}

// routesIn is where the scripted API server serves the Routes of namespace
// shop in a version, and kindsOf where it says which kinds a version has.
func routesIn(version string) string { return "/apis/ruralz.io/" + version + "/namespaces/shop/routes" }
func kindsOf(version string) string  { return "/apis/ruralz.io/" + version }

// kindsText says that Routes are stored in a version.
func kindsText(stored string) string {
	return `{"kind":"APIResourceList","apiVersion":"v1","resources":[{"name":"routes","kind":"Route","storageVersionHash":"` + storageVersionHash("ruralz.io", stored, "Route") +
		`"},{"name":"routes/status","kind":"Route"}]}`
}

// scripted returns the custom objects of a client that reads v1beta1 and
// v1alpha1 of an API server that answers by script, which says first that it
// stores Routes in v1beta1.
func (c *cluster) scripted(t *testing.T) *Objects {
	t.Helper()
	for _, version := range []string{"v1beta1", "v1alpha1"} {
		c.api.collections[routesIn(version)] = true
		c.api.collections[kindsOf(version)] = true
		c.api.lists <- listScript{body: kindsText("v1beta1")}
	}
	client, err := NewInCluster(c.options())
	if err != nil {
		t.Fatal(err)
	}
	o, err := client.Objects("ruralz.io", "v1beta1", "v1alpha1")
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// objectsAsked are the lists, watches and writes of objects so far, each with
// its version.
func (c *cluster) objectsAsked() []string {
	var out []string
	for _, r := range c.api.requests() {
		parts := strings.Split(r.path, "/")
		if len(parts) < 5 {
			continue
		}
		verb := "list"
		switch {
		case r.method == http.MethodPatch:
			verb = "write"
		case r.query.Get("watch") == "true":
			verb = "watch from " + r.query.Get("resourceVersion")
		}
		out = append(out, verb+" in "+parts[3])
	}
	return out
}

// waitObjectsAsked waits until the requests for objects are want.
func (c *cluster) waitObjectsAsked(t *testing.T, want ...string) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for !slices.Equal(c.objectsAsked(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("asked %q, want %q", c.objectsAsked(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// failureText is the Status of an API server that failed for a reason.
func failureText(code int, message string) string {
	b, _ := json.Marshal(object{"kind": "Status", "apiVersion": "v1", "status": "Failure", "code": code, "message": message})
	return string(b)
}

const unconverted = "conversion webhook for ruralz.io/v1alpha1, Kind=Route failed: Post \"https://webhook.gateways.svc:8093/convert\": connection refused"

// A list that fails in one version is tried in the next one at once. When all
// failed, the observer hears why: of the first one, but rather of a conversion
// that failed, and never that a version is not served while another one is.
func TestObjectsListInTheNextVersion(t *testing.T) {
	conversion := listScript{status: http.StatusInternalServerError, body: failureText(http.StatusInternalServerError, unconverted)}
	for _, tc := range []struct {
		name  string
		lists []listScript
		want  string
	}{
		{"both failed", []listScript{{status: http.StatusInternalServerError}, {status: http.StatusTooManyRequests}}, "failed: the API server answered 500 Internal Server Error for the Route objects of namespace shop"},
		{"a conversion first", []listScript{conversion, {status: http.StatusInternalServerError}}, "failed: the API server does not read the Route objects of namespace shop: " + unconverted},
		{"a conversion last", []listScript{{status: http.StatusInternalServerError}, conversion}, "failed: the API server does not read the Route objects of namespace shop: " + unconverted},
		{"not served, then forbidden", []listScript{{status: http.StatusNotFound}, {status: http.StatusForbidden}}, "failed: the service account may not read the Route objects of namespace shop (it needs list and watch on routes.ruralz.io)"},
		{"failed, then not served", []listScript{{status: http.StatusServiceUnavailable}, {status: http.StatusNotFound}}, "failed: the API server answered 503 Service Unavailable for the Route objects of namespace shop"},
		{"neither served", []listScript{{status: http.StatusNotFound}, {status: http.StatusNotFound}}, "failed: the API server does not serve the Route objects of namespace shop: no CustomResourceDefinition of routes.ruralz.io with the version v1beta1 or v1alpha1 is installed"},
		{"the next one served", []listScript{conversion, {body: routeList("9", "", routeJSON("a", "4", nil))}}, "listed a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			o := c.scripted(t)
			for _, l := range tc.lists {
				c.api.lists <- l
			}
			r := o.follow(t, routes(), "shop", large())
			select {
			case got := <-r.ch:
				if got != tc.want {
					t.Errorf("told %q\nwant %q", got, tc.want)
				}
			case <-time.After(waitLimit):
				t.Fatal("nothing told")
			}
			if got := c.objectsAsked(); !slices.Equal(got[:2], []string{"list in v1beta1", "list in v1alpha1"}) {
				t.Errorf("asked %q", got)
			}
		})
	}
}

// A failure that the version has no part in is told at once: the others would
// fail alike.
func TestObjectsKeepTheVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		list listScript
		want string
	}{
		{"forbidden", listScript{status: http.StatusForbidden}, "may not read"},
		{"unauthorized", listScript{status: http.StatusUnauthorized}, "refused the service account token"},
		{"no resourceVersion", listScript{body: routeList("", "")}, "without a resourceVersion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			o := c.scripted(t)
			c.api.lists <- tc.list
			r := o.follow(t, routes(), "shop", large())
			r.want("failed", tc.want)
			c.waitObjectsAsked(t, "list in v1beta1")
		})
	}
	t.Run("connection refused", func(t *testing.T) {
		c := newCluster(t)
		o := c.scripted(t)
		c.api.srv.Close()
		r := o.follow(t, routes(), "shop", large())
		r.want("failed", "refused")
		if got := len(c.api.requests()); got != 0 {
			t.Errorf("%d requests arrived", got)
		}
	})
}

// A webhook that is behind a firewall keeps the API server waiting, and a list
// or a watch without an answer is followed by a list in the next version, as
// one that failed is. The one after it begins with the stored version again.
func TestObjectsTimeOutInAVersion(t *testing.T) {
	c := newCluster(t)
	o := c.scripted(t)
	c.api.lists <- listScript{} // no answer
	c.api.lists <- listScript{body: routeList("9", "", routeJSON("a", "4", nil))}
	c.api.watches <- watchScript{events: []string{routeBookmark("12")}, end: true}
	c.api.watches <- watchScript{hang: true}
	r := o.follow(t, routes(), "shop", large())
	c.waitObjectsAsked(t, "list in v1beta1")
	c.advance(t, RequestTimeout)
	r.want("listed a")
	r.want("current")
	c.api.lists <- listScript{body: kindsText("v1beta1")}
	c.api.lists <- listScript{body: kindsText("v1beta1")}
	// Some API servers have words before the text of the webhook.
	c.api.lists <- listScript{status: http.StatusInternalServerError, body: failureText(http.StatusInternalServerError, "failed to read one or more routes.ruralz.io from the storage: "+unconverted)}
	want := []string{"list in v1beta1", "list in v1alpha1", "watch from 9 in v1alpha1", "watch from 12 in v1beta1"}
	c.waitObjectsAsked(t, want...)
	c.advance(t, RequestTimeout)
	// Both versions failed.
	r.want("failed: the API server does not read the Route objects of namespace shop: " + unconverted)
	c.waitObjectsAsked(t, append(want, "list in v1alpha1")...)
}

// Who stops asking takes no answer away from the others, and one that waits
// for its turn stops with its own context.
func TestStoredVersionOfACanceledCaller(t *testing.T) {
	c := newCluster(t)
	client, err := NewInCluster(c.options())
	if err != nil {
		t.Fatal(err)
	}
	o, err := client.Objects("ruralz.io", "v1beta1", "v1alpha1")
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"v1beta1", "v1alpha1"} {
		c.api.collections[kindsOf(version)] = true
	}
	learn := func() (cancel func(), done chan struct{}) {
		ctx, stop := context.WithCancel(t.Context())
		done = make(chan struct{})
		go func() {
			defer close(done)
			o.versions.learn(ctx)
		}()
		return stop, done
	}
	c.api.lists <- listScript{} // no answer
	cancel, done := learn()
	c.waitAsked(t, "list ")
	waits, waited := learn()
	waits()
	<-waited
	cancel()
	<-done
	if got := o.versions.order("routes"); !slices.Equal(got, []string{"v1beta1", "v1alpha1"}) {
		t.Errorf("the order without an answer = %q", got)
	}
	c.api.lists <- listScript{body: kindsText("v1alpha1")}
	c.api.lists <- listScript{body: kindsText("v1alpha1")}
	o.versions.learn(t.Context())
	if got := o.versions.order("routes"); !slices.Equal(got, []string{"v1alpha1", "v1beta1"}) {
		t.Errorf("the order after the answer = %q, want the stored version first", got)
	}
	// What an API server said stays while it says nothing.
	c.clk.Advance(storedFor)
	c.api.lists <- listScript{status: http.StatusInternalServerError}
	o.versions.learn(t.Context())
	if got := o.versions.order("routes"); !slices.Equal(got, []string{"v1alpha1", "v1beta1"}) {
		t.Errorf("the order after a failure = %q, want what it was", got)
	}
	c.waitAsked(t, "list ", "list ", "list ", "list ")
}

// Conditions are written in the version the objects are stored in, or in the
// one they were read in last where that is not known.
func TestWriteConditionsInTheStoredVersion(t *testing.T) {
	conditions := []Condition{{Type: "Accepted", Status: ConditionTrue, Reason: "Accepted", Generation: 1, Since: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}}
	none := func(string, string, string) string { return "" }
	for _, tc := range []struct {
		name       string
		definition string
		hash       func(group, version, kind string) string
		want       string
	}{
		{"the older one stored", storing(t, "v1alpha1", "v1alpha1", "v1beta1"), nil, "v1alpha1"},
		{"the newer one stored", storing(t, "v1beta1", "v1alpha1", "v1beta1"), nil, "v1beta1"},
		{"not known, the newest served", storing(t, "v1alpha1", "v1alpha1", "v1beta1"), none, "v1beta1"},
		{"not known, the newest not served", storing(t, "v1alpha1", "v1alpha1"), none, "v1alpha1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newVersioned(t, kubeapi.Options{StorageVersionHash: tc.hash}, tc.definition)
			v.apply("v1alpha1", "a")
			r := v.objects.follow(t, routes(), "shop", large())
			r.want("listed a")
			got, err := v.objects.WriteConditions(t.Context(), routes(), "shop", r.objects()[0], conditions)
			if err != nil || len(got.Conditions) != 1 {
				t.Fatalf("WriteConditions = %+v, %v", got, err)
			}
			r.want("changed a")
			i := slices.IndexFunc(v.asked(), func(s string) bool { return strings.HasPrefix(s, "patch ") })
			if i < 0 || v.asked()[i] != "patch "+tc.want {
				t.Errorf("asked %q, want a patch in %s", v.asked(), tc.want)
			}
		})
	}
	t.Run("a webhook that nobody serves", func(t *testing.T) {
		v := newVersioned(t, kubeapi.Options{}, storing(t, "v1alpha1", "v1alpha1", "v1beta1"))
		v.apply("v1alpha1", "a")
		v.define(storing(t, "v1beta1", "v1alpha1", "v1beta1"))
		v.convertThrough("nobody")
		r := v.objects.follow(t, routes(), "shop", large())
		r.want("listed a")
		const want = "the API server does not write the status of Route a of namespace shop: conversion webhook for ruralz.io/v1alpha1, Kind=Route failed: "
		if _, err := v.objects.WriteConditions(t.Context(), routes(), "shop", r.objects()[0], conditions); !errors.Is(err, ErrFailed) || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("WriteConditions = %v, want %s", err, want)
		}
	})
}

// Only an API server that took the request and failed says something of the
// webhook that converts.
func TestObjectsReadsFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		list listScript
		want string
		// failed is set for ErrFailed.
		failed bool
	}{
		{"a conversion", listScript{status: http.StatusInternalServerError, body: failureText(http.StatusInternalServerError, unconverted)}, "the API server does not read the Route objects of namespace shop in ruralz.io/v1beta1: " + unconverted, true},
		{"an error of its own", listScript{status: http.StatusInternalServerError}, "the API server answered 500 Internal Server Error for the Route objects of namespace shop in ruralz.io/v1beta1", true},
		{"a cache that does not fill", listScript{status: http.StatusTooManyRequests}, "the API server answered 429 Too Many Requests for the Route objects of namespace shop in ruralz.io/v1beta1", true},
		{"forbidden", listScript{status: http.StatusForbidden}, "the service account may not read the Route objects of namespace shop in ruralz.io/v1beta1 (it needs list on routes.ruralz.io)", false},
		{"not served", listScript{status: http.StatusNotFound}, "the API server answered 404 Not Found for the Route objects of namespace shop in ruralz.io/v1beta1", false},
		{"no answer", listScript{}, "the Route objects of namespace shop in ruralz.io/v1beta1: the request timed out", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			o := c.objects(t, routesIn("v1beta1"))
			c.api.lists <- tc.list
			errs := make(chan error, 1)
			go func() {
				_, err := o.Reads(t.Context(), routes(), "v1beta1", "shop")
				errs <- err
			}()
			if tc.list == (listScript{}) {
				c.advance(t, RequestTimeout)
			}
			if err := <-errs; err == nil || err.Error() != tc.want || errors.Is(err, ErrFailed) != tc.failed {
				t.Errorf("Reads = %v, failed %t\nwant %s, failed %t", err, errors.Is(err, ErrFailed), tc.want, tc.failed)
			}
		})
	}
	t.Run("connection refused", func(t *testing.T) {
		c := newCluster(t)
		o := c.objects(t)
		c.api.srv.Close()
		if _, err := o.Reads(t.Context(), routes(), "v1beta1", "shop"); err == nil || errors.Is(err, ErrFailed) {
			t.Errorf("Reads of an API server that is not reached = %v, want another error than ErrFailed", err)
		}
	})
}

// The hash is the one that API servers give for resources of their own.
func TestStorageVersionHash(t *testing.T) {
	for _, tc := range []struct{ group, version, kind, want string }{
		{"", "v1", "Pod", "xPOwRZ+Yhw8="},
		{"", "v1", "ConfigMap", "qFsyl6wFWjQ="},
		{"apps", "v1", "Deployment", "8aSe+NMegvE="},
	} {
		if got := storageVersionHash(tc.group, tc.version, tc.kind); got != tc.want {
			t.Errorf("storageVersionHash(%s, %s, %s) = %s, want %s", tc.group, tc.version, tc.kind, got, tc.want)
		}
	}
}

// The caller names its versions in any order, and the newest one is the one
// that Kubernetes prefers.
func TestObjectsOrderTheirVersions(t *testing.T) {
	client, err := NewInCluster(newCluster(t).options())
	if err != nil {
		t.Fatal(err)
	}
	o, err := client.Objects("ruralz.io", "v1", "v1alpha1", "v1beta1", "v2alpha1")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := o.versions.order("routes"), []string{"v1", "v1beta1", "v2alpha1", "v1alpha1"}; !slices.Equal(got, want) {
		t.Errorf("the order = %q, want %q", got, want)
	}
	if _, err := client.Objects("ruralz.io"); err == nil || !strings.Contains(err.Error(), "no version of ruralz.io") {
		t.Errorf("Objects without a version = %v", err)
	}
}
