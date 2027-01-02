// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kubeapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

const (
	alpha = "ruralz.io/v1alpha1"
	beta  = "ruralz.io/v1beta1"
)

// hook is a conversion webhook a test answers for, behind the Service webhook
// of the namespace gateways.
type hook struct {
	addr string

	mu     sync.Mutex
	answer func(w http.ResponseWriter, r *http.Request, review map[string]any)
	seen   []string
	dialed []string
}

// newHook serves a webhook whose certificate names host.
func newHook(t *testing.T, ca *pki.CA, host string) *hook {
	t.Helper()
	h := &hook{answer: rename}
	leaf, err := ca.Server(host)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = ln.Addr().String()
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, TLSConfig: cfg, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		review, err := decode(b)
		if err != nil {
			t.Error(err)
		}
		h.mu.Lock()
		h.seen = append(h.seen, fmt.Sprintf("%s %s %s %s %s certificates=%d response=%s", r.Method, r.RequestURI, r.Host, r.Proto, r.Header.Get("Content-Type"), len(r.TLS.PeerCertificates), at(review, "response")))
		answer := h.answer
		h.mu.Unlock()
		answer(w, r, review)
	})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.ServeTLS(ln, "", "")
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	return h
}

func (h *hook) set(answer func(w http.ResponseWriter, r *http.Request, review map[string]any)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.answer = answer
}

// dial connects to the Service.
func (h *hook) dial(ctx context.Context, namespace, name string, port int) (net.Conn, error) {
	h.mu.Lock()
	h.dialed = append(h.dialed, fmt.Sprintf("%s/%s:%d", namespace, name, port))
	h.mu.Unlock()
	if name != "webhook" {
		return nil, fmt.Errorf("no service %s/%s", namespace, name)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", h.addr)
}

// rename answers a review as a webhook of versions with the same fields does.
func rename(w http.ResponseWriter, _ *http.Request, review map[string]any) {
	reply(w, review, func(o map[string]any) { o["apiVersion"] = field(review, "request")["desiredAPIVersion"] }, nil)
}

// reply answers a review with its objects after change, and lets more change
// the answer.
func reply(w http.ResponseWriter, review map[string]any, change, more func(map[string]any)) {
	request := field(review, "request")
	objects, _ := request["objects"].([]any)
	for _, o := range objects {
		change(o.(map[string]any))
	}
	response := map[string]any{"uid": request["uid"], "convertedObjects": objects, "result": map[string]any{"status": "Success"}}
	out := map[string]any{"apiVersion": definitionsVersion, "kind": "ConversionReview", "response": response}
	if more != nil {
		more(out)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// newConverted starts a server of a definition of Routes with two versions,
// whose webhook is h.
func newConverted(t *testing.T) (*Server, *client, *hook) {
	t.Helper()
	ca := newCA(t)
	h := newHook(t, ca, "webhook.gateways.svc")
	now := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	s, err := New(Options{Services: h.dial, Now: func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Second)
		return now
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	c := newClient(t, s, s.Account("control", All()).Token)
	define(t, s, ClientSide, twoVersions())
	if code, out := c.convertBy(t, "leader", "&force=true", "", stanza(t, "webhook", ca.CertPEM)); code != http.StatusOK {
		t.Fatalf("the leader's apply = %d %v", code, out)
	}
	return s, c, h
}

// get reads the Route a in apiVersion.
func get(t *testing.T, s *Server, apiVersion string) map[string]any {
	t.Helper()
	o, err := s.Get(t.Context(), apiVersion, "routes", "shop", "a")
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func inBeta(text string) string { return strings.Replace(text, alpha, beta, 1) }

// Without a webhook an object is stored in one version, whichever it is
// applied in, and read in both with nothing else changed.
func TestConversionNone(t *testing.T) {
	s, c := newCustom(t)
	define(t, s, ClientSide, twoVersions())
	apply(t, s, "kubectl", "shop", inBeta(routeText("a", `"x":"1"`, `{"big":100000000000000000000}`)), routeText("b", "", `{}`))
	stored, _ := s.Custom("routes", "shop", "a")
	if stored["apiVersion"] != alpha || at(stored, "spec", "big") != "100000000000000000000" {
		t.Errorf("stored object = %v", stored)
	}
	if got := at(stored, "metadata", "managedFields"); !strings.Contains(got, `"apiVersion":"`+beta+`"`) {
		t.Errorf("the manager's version is not told: %s", got)
	}
	for _, v := range []string{alpha, beta} {
		o := get(t, s, v)
		if o["apiVersion"] != v || at(o, "metadata") != at(stored, "metadata") || at(o, "spec") != at(stored, "spec") {
			t.Errorf("the object in %s = %v", v, o)
		}
		if code, out := c.do(http.MethodGet, "/apis/"+v+"/namespaces/shop/routes", nil); code != http.StatusOK || strings.Count(at(out, "items"), `"apiVersion":"`+v+`","kind":"Route"`) != 2 {
			t.Errorf("a list in %s = %d %v", v, code, out)
		}
	}
	// The same object in the other version is no change of its spec.
	apply(t, s, "kubectl", "shop", routeText("a", `"x":"1"`, `{"big":100000000000000000000}`))
	if o := get(t, s, alpha); at(o, "metadata", "generation") != "1" {
		t.Errorf("generation = %s", at(o, "metadata", "generation"))
	}
	if len(s.Conversions()) != 0 {
		t.Errorf("a webhook is called: %v", s.Conversions())
	}
	for _, call := range [][3]string{{"ruralz.io/v1", "routes", "a"}, {beta, "routes", "z"}} {
		if o, err := s.Get(t.Context(), call[0], call[1], "shop", call[2]); err == nil {
			t.Errorf("Get(%v) = %v", call, o)
		}
	}
}

// A definition that stores the objects in another version changes none that is
// there: each stays in the version it was written in until somebody writes it
// again, and is converted for whoever reads the other one.
func TestStoredVersion(t *testing.T) {
	s, c, _ := newConverted(t)
	stored := func() string {
		var out []string
		for _, name := range []string{"a", "b", "c"} {
			if o, ok := s.Custom("routes", "shop", name); ok {
				out = append(out, fmt.Sprintf("%s %v %s", name, o["apiVersion"], at(o, "metadata", "generation")))
			}
		}
		return strings.Join(out, ", ")
	}
	list := func(version string) []Conversion {
		before := len(s.Conversions())
		code, out := c.do(http.MethodGet, "/apis/"+version+"/namespaces/shop/routes", nil)
		if items, _ := out["items"].([]any); code != http.StatusOK || strings.Count(at(out, "items"), `"apiVersion":"`+version+`","kind"`) != len(items) {
			t.Errorf("a list in %s = %d %v", version, code, out)
		}
		return s.Conversions()[before:]
	}
	converted := func(name, from, to string) Conversion {
		return Conversion{Namespace: "gateways", Service: "webhook", Object: "Route " + name, From: from, To: to}
	}
	apply(t, s, "kubectl", "shop", routeText("a", "", `{}`), routeText("b", "", `{}`))
	_, version := conversionOf(t, s)
	watched, _ := c.watchAt(t, "/apis/"+beta+"/namespaces/shop/routes", version)
	for range 2 {
		watched.next()
	}

	define(t, s, ClientSide, nextVersions())
	if !watched.ended() {
		t.Error("a watch goes on after the stored version changed")
	}
	if got, want := stored(), "a "+alpha+" 1, b "+alpha+" 1"; got != want {
		t.Errorf("stored %s, want %s", got, want)
	}
	if got := list(alpha); len(got) != 0 {
		t.Errorf("objects are converted to the version they are stored in: %v", got)
	}
	if got, want := list(beta), []Conversion{converted("a", alpha, beta), converted("b", alpha, beta)}; !slices.Equal(got, want) {
		t.Errorf("a list in the version that is stored now converts %v, want %v", got, want)
	}

	// What is written, in either version, is stored in the new one, and nothing
	// else of the object changes with that.
	apply(t, s, "kubectl", "shop", routeText("b", `"x":"1"`, `{}`), inBeta(routeText("c", "", `{}`)))
	if code, out := c.patch(t, "control", "", "", condition("Accepted", "True")); code != http.StatusOK || out["apiVersion"] != alpha {
		t.Errorf("a status in the version that is not stored = %d %v", code, out)
	}
	if got, want := stored(), "a "+beta+" 1, b "+beta+" 1, c "+beta+" 1"; got != want {
		t.Errorf("stored %s, want %s", got, want)
	}
	if got := list(beta); len(got) != 0 {
		t.Errorf("objects are converted to the version they are stored in: %v", got)
	}

	// Back again, some objects are stored in each.
	define(t, s, ClientSide, twoVersions())
	apply(t, s, "kubectl", "shop", routeText("a", `"x":"2"`, `{}`))
	if got, want := stored(), "a "+alpha+" 1, b "+beta+" 1, c "+beta+" 1"; got != want {
		t.Errorf("stored %s, want %s", got, want)
	}
	if got, want := list(alpha), []Conversion{converted("b", beta, alpha), converted("c", beta, alpha)}; !slices.Equal(got, want) {
		t.Errorf("a list in %s converts %v, want %v", alpha, got, want)
	}
	if got, want := list(beta), []Conversion{converted("a", alpha, beta)}; !slices.Equal(got, want) {
		t.Errorf("a list in %s converts %v, want %v", beta, got, want)
	}
	if o, _ := s.Definition(routes); at(o, "status", "storedVersions") != `["v1alpha1","v1beta1"]` {
		t.Errorf("storedVersions = %s", at(o, "status", "storedVersions"))
	}
}

// The webhook is asked as an API server asks it: one object a call, over TLS
// with the Service's name and without a client certificate, and only for an
// object that is stored in another version. Of the metadata it may change
// labels and annotations.
func TestConversionWebhook(t *testing.T) {
	s, c, h := newConverted(t)
	apply(t, s, "kubectl", "shop", routeText("a", `"x":"1"`, `{}`), routeText("b", "", `{}`))
	if calls := s.Conversions(); len(calls) != 0 {
		t.Fatalf("objects in the stored version are converted: %v", calls)
	}
	h.set(func(w http.ResponseWriter, _ *http.Request, review map[string]any) {
		reply(w, review, func(o map[string]any) {
			o["apiVersion"] = beta
			o["spec"] = map[string]any{"later": true}
			o["metadata"] = map[string]any{
				"name": field(o, "metadata")["name"], "namespace": "shop", "uid": field(o, "metadata")["uid"], "resourceVersion": "0",
				"annotations": map[string]any{"ruralz.io/conversion-data": "{}"}, "generation": 99,
			}
		}, nil)
	})
	was, o := get(t, s, alpha), get(t, s, beta)
	want := field(copied(was), "metadata")
	delete(want, "labels")
	want["annotations"] = map[string]any{"ruralz.io/conversion-data": "{}"}
	if !equal(o["metadata"], want) || at(o, "spec") != `{"later":true}` {
		t.Errorf("converted object = %v", o)
	}
	h.set(rename)
	if code, out := c.do(http.MethodGet, "/apis/"+beta+"/namespaces/shop/routes", nil); code != http.StatusOK || strings.Count(at(out, "items"), `"apiVersion":"`+beta+`","kind"`) != 2 {
		t.Errorf("a list = %d %v", code, out)
	}
	calls := []Conversion{
		{Namespace: "gateways", Service: "webhook", Object: "Route a", From: alpha, To: beta},
		{Namespace: "gateways", Service: "webhook", Object: "Route a", From: alpha, To: beta},
		{Namespace: "gateways", Service: "webhook", Object: "Route b", From: alpha, To: beta},
	}
	if got := s.Conversions(); !slices.Equal(got, calls) {
		t.Errorf("calls = %v, want %v", got, calls)
	}
	request := `POST /convert?timeout=30s webhook.gateways.svc:8093 HTTP/1.1 application/json certificates=0 response={"convertedObjects":null,"result":{},"uid":""}`
	for _, seen := range h.seen {
		if seen != request {
			t.Errorf("request  = %s\nwant       %s", seen, request)
		}
	}
	if !slices.Equal(slices.Compact(h.dialed), []string{"gateways/webhook:8093"}) {
		t.Errorf("services = %v", h.dialed)
	}
}

// An object is written through the webhook where it is applied in another
// version than the stored one, and where another client applied it in one: the
// API server takes the object to the version of each manager.
func TestConversionOfWrites(t *testing.T) {
	s, c, _ := newConverted(t)
	apply(t, s, "kubectl", "shop", inBeta(routeText("a", "", `{"v":1}`)))
	if o, _ := s.Custom("routes", "shop", "a"); o["apiVersion"] != alpha {
		t.Errorf("the object is stored in %v", o["apiVersion"])
	}
	before := len(s.Conversions())
	if code, out := c.patch(t, "control", "", "", condition("Accepted", "True")); code != http.StatusOK || out["apiVersion"] != alpha {
		t.Fatalf("status = %d %v", code, out)
	}
	want := Conversion{Namespace: "gateways", Service: "webhook", Object: "Route a", From: alpha, To: beta}
	if got := s.Conversions()[before:]; !slices.Equal(got, []Conversion{want, want}) {
		t.Errorf("calls of a status that is written in the stored version = %v, want the object before and after", got)
	}
	// The status and its owner are there in both versions.
	for _, v := range []string{alpha, beta} {
		if o := get(t, s, v); !strings.Contains(at(o, "status"), `"type":"Accepted"`) || strings.Count(at(o, "metadata", "managedFields"), `"manager"`) != 2 {
			t.Errorf("the object in %s = %v", v, o)
		}
	}
	// A manager of a version that is no longer served is forgotten.
	if err := s.Define("kubectl", Replace, oneVersion()); err != nil {
		t.Fatal(err)
	}
	before = len(s.Conversions())
	if code, _ := c.patch(t, "control", "", "", condition("Accepted", "False")); code != http.StatusOK {
		t.Errorf("status = %d", code)
	}
	if o := get(t, s, alpha); strings.Contains(at(o, "metadata", "managedFields"), beta) || len(s.Conversions()) != before {
		t.Errorf("managed fields = %s", at(o, "metadata", "managedFields"))
	}
}

// A webhook that does not answer as the contract has it keeps the API server
// from the version it was asked for, on every path, and from nothing else.
func TestConversionFailures(t *testing.T) {
	change := func(fn func(map[string]any)) func(http.ResponseWriter, *http.Request, map[string]any) {
		return func(w http.ResponseWriter, _ *http.Request, review map[string]any) {
			reply(w, review, func(o map[string]any) { o["apiVersion"] = beta; fn(o) }, nil)
		}
	}
	answer := func(fn func(out, response map[string]any)) func(http.ResponseWriter, *http.Request, map[string]any) {
		return func(w http.ResponseWriter, _ *http.Request, review map[string]any) {
			reply(w, review, func(o map[string]any) { o["apiVersion"] = beta }, func(out map[string]any) { fn(out, field(out, "response")) })
		}
	}
	for name, tc := range map[string]struct {
		answer func(http.ResponseWriter, *http.Request, map[string]any)
		want   string
	}{
		"a failure": {answer(func(_, r map[string]any) {
			r["result"], r["convertedObjects"] = map[string]any{"status": "Failed", "message": "Route shop/a is odd"}, []any{}
		}), "Route shop/a is odd"},
		"a failure without a message": {answer(func(_, r map[string]any) { r["result"] = map[string]any{"status": "Failed"} }), "response.result.status was 'Failed', not 'Success'"},
		"another uid":                 {answer(func(_, r map[string]any) { r["uid"] = "x" }), `got "x"`},
		"another review":              {answer(func(out, _ map[string]any) { out["apiVersion"] = definitionsVersion + "beta1" }), "expected webhook response of apiextensions.k8s.io/v1, Kind=ConversionReview, got apiextensions.k8s.io/v1beta1"},
		"no response":                 {answer(func(out, _ map[string]any) { delete(out, "response") }), "no response provided"},
		"no object":                   {answer(func(_, r map[string]any) { r["convertedObjects"] = []any{} }), "returned 0 objects, expected 1"},
		"the version it had":          {change(func(o map[string]any) { o["apiVersion"] = alpha }), "invalid groupVersion (expected ruralz.io/v1beta1, received ruralz.io/v1alpha1)"},
		"another kind":                {change(func(o map[string]any) { o["kind"] = "Policy" }), "invalid kind (expected Route, received Policy)"},
		"another name":                {change(func(o map[string]any) { field(o, "metadata")["name"] = "b" }), "must have the same name: a != b"},
		"another uid of it":           {change(func(o map[string]any) { delete(field(o, "metadata"), "uid") }), "must have the same uid"},
		"a label that is no string":   {change(func(o map[string]any) { field(o, "metadata")["labels"] = map[string]any{"n": 1} }), "invalid metadata.labels[n]"},
		"labels that are none":        {change(func(o map[string]any) { field(o, "metadata")["labels"] = "x" }), "invalid metadata.labels of type string"},
		"an error of HTTP": {func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
			http.Error(w, "no such path", http.StatusNotFound)
		}, "404 Not Found: no such path"},
		"no JSON": {func(w http.ResponseWriter, _ *http.Request, _ map[string]any) { _, _ = io.WriteString(w, "hello") }, "invalid character"},
	} {
		t.Run(name, func(t *testing.T) {
			s, c, h := newConverted(t)
			apply(t, s, "kubectl", "shop", routeText("a", "", `{}`))
			_, from := conversionOf(t, s)
			h.set(tc.answer)
			const path = "/apis/" + beta + "/namespaces/shop/routes"
			for _, p := range []string{path, path + "/a"} {
				code, out := c.do(http.MethodGet, p, nil)
				if text := at(out, "message"); code != http.StatusInternalServerError || !strings.HasPrefix(text, "conversion webhook for ruralz.io/v1alpha1, Kind=Route failed: ") || !strings.Contains(text, tc.want) {
					t.Errorf("%s = %d %q, want 500 with %q", p, code, text, tc.want)
				}
			}
			if _, code := c.watchAt(t, path, from); code != http.StatusTooManyRequests {
				t.Errorf("a watch = %d, want 429 until the object converts", code)
			}
			if err := s.Apply("kubectl", "shop", inBeta(routeText("z", "", `{}`))); err == nil {
				t.Error("an object that does not convert is written")
			}
			if o := get(t, s, alpha); o["apiVersion"] != alpha {
				t.Errorf("the object in its stored version = %v", o)
			}
			if code, _ := c.patch(t, "control", "", "", condition("Accepted", "True")); code != http.StatusOK {
				t.Errorf("a status in the stored version = %d", code)
			}
		})
	}
}

// A watch opens in a version once every object of the kind was converted to it,
// those of other namespaces too, which stays so until the definition changes.
// An object that does not convert ends it. After a change of the definition a
// watch starts from a list that was made since.
func TestConversionOpensWatches(t *testing.T) {
	s, c, h := newConverted(t)
	apply(t, s, "kubectl", "pay", routeText("p", "", `{}`))
	apply(t, s, "kubectl", "shop", routeText("a", "", `{}`))
	_, from := conversionOf(t, s)
	watch := func(when, from string, want int) *events {
		t.Helper()
		w, code := c.watchAt(t, "/apis/"+beta+"/namespaces/shop/routes", from)
		if code != want {
			t.Fatalf("a watch %s = %d, want %d", when, code, want)
		}
		return w
	}
	fails := func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		http.Error(w, "down", http.StatusBadGateway)
	}
	h.set(func(w http.ResponseWriter, r *http.Request, review map[string]any) {
		if strings.Contains(at(review, "request", "objects"), `"namespace":"pay"`) {
			fails(w, r, review)
			return
		}
		rename(w, r, review)
	})
	watch("while an object of another namespace does not convert", from, http.StatusTooManyRequests)
	h.set(rename)
	open := watch("once all do", from, http.StatusOK)
	if got := open.next(); !strings.HasPrefix(got, "ADDED a ") {
		t.Errorf("event %s, want the object", got)
	}
	h.set(fails)
	apply(t, s, "kubectl", "shop", routeText("a", "", `{"v":1}`))
	if got := open.next(); got != "ERROR 500" || !open.ended() {
		t.Errorf("event %s, want the end of the watch", got)
	}
	watch("after all did once", from, http.StatusOK)

	define(t, s, ClientSide, nextVersions())
	watch("after a change of the definition", from, http.StatusTooManyRequests)
	h.set(rename)
	watch("from a version before the change", from, http.StatusGone)
	_, since := conversionOf(t, s)
	watch("from one since", since, http.StatusOK)
}

// The API server verifies the webhook's certificate against the bundle of the
// definition and the name of the Service, and calls no other Service.
func TestConversionVerifiesTheWebhook(t *testing.T) {
	s, c, h := newConverted(t)
	apply(t, s, "kubectl", "shop", routeText("a", "", `{}`))
	fails := func(want string) {
		t.Helper()
		if _, err := s.Get(t.Context(), beta, "routes", "shop", "a"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
	other := stanza(t, "webhook", newCA(t).CertPEM)
	if code, _ := c.convertBy(t, "leader", "&force=true", "", other); code != http.StatusOK {
		t.Fatal("no apply")
	}
	fails("certificate signed by unknown authority")
	if code, _ := c.convertBy(t, "leader", "&force=true", "", stanza(t, "gone", nil)); code != http.StatusOK {
		t.Fatal("no apply")
	}
	fails("no service gateways/gone")
	ca := newCA(t)
	h.addr = newHook(t, ca, "webhook.other.svc").addr
	if code, _ := c.convertBy(t, "leader", "&force=true", "", stanza(t, "webhook", ca.CertPEM)); code != http.StatusOK {
		t.Fatal("no apply")
	}
	fails("certificate is valid for webhook.other.svc, not webhook.gateways.svc")
}

// An answer that asks to come back is tried again.
func TestConversionRetries(t *testing.T) {
	s, _, h := newConverted(t)
	apply(t, s, "kubectl", "shop", routeText("a", "", `{}`))
	tries := 0
	h.set(func(w http.ResponseWriter, r *http.Request, review map[string]any) {
		if tries++; tries < 3 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		rename(w, r, review)
	})
	if o := get(t, s, beta); o["apiVersion"] != beta || tries != 3 || len(s.Conversions()) != 1 {
		t.Errorf("object %v after %d tries", o, tries)
	}
	h.set(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		tries++
		w.Header().Set("Retry-After", "0")
		http.Error(w, "busy", http.StatusServiceUnavailable)
	})
	tries = 0
	if _, err := s.Get(t.Context(), beta, "routes", "shop", "a"); err == nil || tries != webhookRetries+1 {
		t.Errorf("error %v after %d tries", err, tries)
	}
}

// A call whose client leaves before the answer is none of the webhook's.
func TestConversionOfAClientThatLeaves(t *testing.T) {
	s, _, h := newConverted(t)
	apply(t, s, "kubectl", "shop", routeText("a", "", `{}`))
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	h.set(func(_ http.ResponseWriter, r *http.Request, _ map[string]any) {
		leave()
		<-r.Context().Done()
	})
	if o, err := s.Get(ctx, beta, "routes", "shop", "a"); err == nil {
		t.Errorf("a client that left has the object %v", o)
	}
	h.set(rename)
	get(t, s, beta)
	if calls := s.Conversions(); len(calls) != 1 || calls[0].Err != "" {
		t.Errorf("calls = %+v, want the one that was answered", calls)
	}
}

// Watches of either version tell every change in their own version, and end
// when the definition changes.
func TestConversionOfWatches(t *testing.T) {
	s, c, _ := newConverted(t)
	_, from := conversionOf(t, s)
	watched := map[string]*events{}
	for _, v := range []string{alpha, beta} {
		watched[v], _ = c.watchAt(t, "/apis/"+v+"/namespaces/shop/routes", from)
	}
	apply(t, s, "kubectl", "shop", routeText("a", "", `{}`))
	s.Remove("routes", "shop", "a")
	for v, e := range watched {
		for _, want := range []string{"ADDED a ", "DELETED a "} {
			if got := e.next(); !strings.HasPrefix(got, want) {
				t.Errorf("event in %s = %s, want %s", v, got, want)
			}
		}
	}
	if code, _ := c.convertBy(t, "leader", "&force=true", "", map[string]any{"strategy": "None"}); code != http.StatusOK {
		t.Fatal("no apply")
	}
	for v, e := range watched {
		if !e.ended() {
			t.Errorf("a watch in %s goes on after the definition changed", v)
		}
	}
}
