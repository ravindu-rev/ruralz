// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugins

import (
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// filters are the filters of the proxy-wasm corpus that run on a Node.
func filters() []string {
	return []string{"body", "callout", "counter", "headers", "roots", "timer", "token"}
}

// filterTarget is the wasm32 target that the filters are built for.
const filterTarget = "wasm32-wasip1"

// buildFilters builds the filters, or skips t without their toolchain and crates.
func buildFilters(t *testing.T) map[string][]byte {
	t.Helper()
	workspace := filepath.Join(root, "test", "conformance", "plugin", "proxywasm", "testdata", "filters")
	err := pluginbuild.CargoFetched(t.Context(), workspace, filterTarget)
	var modules map[string][]byte
	if err == nil {
		modules, err = pluginbuild.Cargo(t.Context(), workspace, filterTarget, t.TempDir(), filters()...)
	}
	pluginbuild.Check(t, err)
	return modules
}

// textSchema is the configSchema of a filter that reads its configuration as text, the
// member text of the Policy's config.
const textSchema = `  configSchema:
    type: object
    additionalProperties: false
    properties:
      text: {type: string, x-ruralz-raw: true}
`

// filterDoc is the Plugin name, a filter of the proxy-wasm ABI in image, in phases and
// with caps, both as flow sequences, and the further lines of its spec.
func filterDoc(name, image, phases, caps, spec string) string {
	return fmt.Sprintf("apiVersion: ruralz/v1beta1\nkind: Plugin\nmetadata:\n  name: %s\nspec:\n  abi: proxy-wasm\n  image: %s\n  phases: %s\n  capabilities: %s\n%s",
		name, image, phases, caps, spec)
}

// filterPolicyDoc is the Policy name of the filter plugin, closed when it fails, with the
// further lines of its spec.
func filterPolicyDoc(name, plugin, spec string) string {
	return fmt.Sprintf("apiVersion: ruralz/v1beta1\nkind: Policy\nmetadata:\n  name: %s\nspec:\n  type: plugin\n  plugin: %s\n  failureMode: closed\n%s", name, plugin, spec)
}

// textConfig is the config of a Policy of a filter with textSchema.
func textConfig(text string) string { return fmt.Sprintf("  config:\n    text: %q\n", text) }

// refFile is the secret that the Policy of the filter token names.
const refFile = "file:/etc/ruralz/secrets/token"

// filterBundle is the Bundle of the filters, each on a Route of its name, where timer
// ticks with period. Two Policies run body: one on its Route, on the request, and one on
// the Upstream, on the responses of every Route. The filter roots is the image of three
// Plugins, each with a Policy and a Route of its name: root-one with the root ID one,
// root-two with mark, and root-none without one.
func filterBundle(w *world, period time.Duration, one string) []byte {
	rootDoc := func(name, spec string) string {
		return filterDoc(name, w.images["roots"], "[onRequestHeaders]", "[request.headers.write, response.send]", spec)
	}
	return bundle(
		gatewayDoc(""),
		upstreamDoc(w.mock.Addr())+"  policies:\n    - name: response-body\n",
		filterDoc("headers", w.images["headers"], "[onRequestHeaders, onResponse]", "[request.headers.write, response.headers.write]", textSchema),
		filterPolicyDoc("headers", "headers", textConfig("x-team: payments")),
		filterDoc("body", w.images["body"], "[onRequestHeaders, onRequestBody]", "[request.body.read, request.headers.write, response.send]", textSchema),
		filterPolicyDoc("request-body", "body", textConfig("hello")),
		filterDoc("response", w.images["body"], "[onUpstreamResponseHeaders, onUpstreamResponseBody]", "[response.body.read, response.body.write, response.headers.write]", textSchema),
		filterPolicyDoc("response-body", "response", textConfig("hello")),
		filterDoc("counter", w.images["counter"], "[onRequestHeaders, onResponse]", "[request.metadata.read, response.headers.write, state.read, state.write]", ""),
		filterPolicyDoc("counter", "counter", "  config: {}\n"),
		filterDoc("timer", w.images["timer"], "[onRequestHeaders]", "[clock.read, request.headers.write, request.metadata.read, log.write]", textSchema),
		filterPolicyDoc("timer", "timer", textConfig(strconv.FormatInt(period.Milliseconds(), 10))),
		filterDoc("token", w.images["token"], "[onRequestHeaders]", "[credentials.read, request.headers.read, request.headers.write, response.send]",
			"  configSchema:\n    type: object\n    properties:\n      token: {x-ruralz-secret: true}\n"),
		filterPolicyDoc("token", "token", "  config:\n    token: "+fileRef("/etc/ruralz/secrets/token")+"\n"),
		filterDoc("callout", w.images["callout"], "[onRequestHeaders]", "[request.headers.read, response.send]", ""),
		filterPolicyDoc("callout", "callout", "  config: {}\n"),
		rootDoc("root-one", "  rootId: "+one+"\n"),
		filterPolicyDoc("root-one", "root-one", "  config: {}\n"),
		rootDoc("root-two", "  rootId: mark\n"),
		filterPolicyDoc("root-two", "root-two", "  config: {}\n"),
		rootDoc("root-none", ""),
		filterPolicyDoc("root-none", "root-none", "  config: {}\n"),
		routeDoc("headers", "/headers", "headers"),
		routeDoc("body", "/body", "request-body"),
		routeDoc("counter", "/counter", "counter"),
		routeDoc("timer", "/timer", "timer"),
		routeDoc("token", "/token", "token"),
		routeDoc("callout", "/callout", "callout"),
		routeDoc("root-one", "/root-one", "root-one"),
		routeDoc("root-two", "/root-two", "root-two"),
		routeDoc("root-none", "/root-none", "root-none"),
	)
}

// TestFilters runs filters that are written against the Rust SDK of the proxy-wasm ABI on
// ruralzd: from signed artifacts, over real connections, with the configuration of their
// Policies, one of them a secret, beside each other on one Node.
func TestFilters(t *testing.T) {
	bins.NeedServed(t, milestone.Item{Milestone: 4, Track: milestone.TrafficPlugins})
	w := newWorld(t, buildFilters(t), filters()...)
	const period = 250 * time.Millisecond
	token := w.top.Canary()
	n := w.node(t, filterBundle(w, period, "refuse"), topology.NodeOptions{Secrets: map[string][]byte{refFile: []byte(token)}})
	c := w.top.HTTPClient()
	web := n.URL("web")
	// reload gives the Node the Bundle and waits until it serves its Revision.
	reload := func(t *testing.T, bundle []byte) {
		t.Helper()
		r, err := n.Reload(t.Context(), bundle)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Signal(t.Context(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		if err := n.WaitRevision(t.Context(), r.TestDigest); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("headers changes the request and the response", func(t *testing.T) {
		a := send(t, c, http.MethodGet, web+"/headers", http.Header{"X-Team": {"evil"}, "X-Internal": {"1"}}, "")
		if got := a.header.Values("X-Team"); a.status != http.StatusOK || !slices.Equal(got, []string{"payments"}) {
			t.Errorf("GET /headers = %d with x-team %q, want 200 with payments", a.status, got)
		}
		got := lastRequest(t, w.mock, "/headers").Header
		if !slices.Equal(got.Values("X-Team"), []string{"payments"}) || len(got.Values("X-Internal")) != 0 {
			t.Errorf("the Upstream got x-team %q and x-internal %q, want payments and none", got.Values("X-Team"), got.Values("X-Internal"))
		}
	})
	t.Run("body answers for a request and changes another and its response", func(t *testing.T) {
		before := w.mock.Stats().Requests
		a := send(t, c, http.MethodPost, web+"/body", nil, "they say hello")
		if a.status != http.StatusForbidden || a.body != "the body is refused\n" || a.header.Get("X-Refused-By") != "body" {
			t.Errorf("a body with the word = %d %q of %q, want the filter's 403", a.status, a.body, a.header.Get("X-Refused-By"))
		}
		if got := w.mock.Stats().Requests; got != before {
			t.Error("the refused request reached the Upstream")
		}
		if a = send(t, c, http.MethodPost, web+"/body", nil, "fine"); a.status != http.StatusOK || a.body != "upstream says " {
			t.Errorf("a body without the word = %d %q, want 200 and the response without it", a.status, a.body)
		}
		if got := lastRequest(t, w.mock, "/body"); got.Header.Get("X-Body-Size") != "4" || string(got.Body) != "fine" {
			t.Errorf("the Upstream got %q with x-body-size %q, want the body and its size", got.Body, got.Header.Get("X-Body-Size"))
		}
	})
	t.Run("token gets the secret of its config", func(t *testing.T) {
		if a := send(t, c, http.MethodGet, web+"/token", http.Header{"Authorization": {"Bearer " + token}}, ""); a.status != http.StatusOK {
			t.Errorf("the right token = %d %q, want 200", a.status, a.body)
		}
		if got := lastRequest(t, w.mock, "/token").Header.Values("Authorization"); len(got) != 0 {
			t.Error("the Upstream got the token, want the request without it")
		}
		if a := send(t, c, http.MethodGet, web+"/token", http.Header{"Authorization": {"Bearer other"}}, ""); a.status != http.StatusUnauthorized || a.body != "no token\n" || a.header.Get("Www-Authenticate") != "Bearer" {
			t.Errorf("another token = %d %q, want the filter's 401", a.status, a.body)
		}
	})
	t.Run("callout starts with a warning and answers where it cannot call out", func(t *testing.T) {
		if _, err := n.Process().WaitOutput(t.Context(), regexp.MustCompile(`plugin imports functions that the node does not serve.*"plugin":"callout".*proxy_http_call|proxy_http_call.*"plugin":"callout"`)); err != nil {
			t.Errorf("the log of the activation: %v", err)
		}
		if a := send(t, c, http.MethodGet, web+"/callout", nil, ""); a.status != http.StatusOK {
			t.Errorf("a request that calls nothing = %d %q, want 200", a.status, a.body)
		}
		if a := send(t, c, http.MethodGet, web+"/callout", http.Header{"X-Call": {"http"}}, ""); a.status != http.StatusServiceUnavailable || a.body != "no call: InternalFailure\n" {
			t.Errorf("a request that calls out = %d %q, want the filter's 503", a.status, a.body)
		}
	})
	// marked checks that a request on path goes on, with the mark of the root context mark
	// or, without want, as it is.
	marked := func(t *testing.T, path string, want ...string) {
		t.Helper()
		if a := send(t, c, http.MethodGet, web+path, nil, ""); a.status != http.StatusOK {
			t.Fatalf("GET %s = %d %q, want 200", path, a.status, a.body)
		}
		if got := lastRequest(t, w.mock, path).Header.Values("X-Marked-By"); !slices.Equal(got, want) {
			t.Errorf("the Upstream got x-marked-by %q of %s, want %q", got, path, want)
		}
	}
	t.Run("the rootId of a Plugin picks the root context of one image", func(t *testing.T) {
		before := w.mock.Stats().Requests
		if a := send(t, c, http.MethodGet, web+"/root-one", nil, ""); a.status != http.StatusForbidden || a.body != "refused\n" || a.header.Get("X-Refused-By") != "refuse" {
			t.Errorf("GET /root-one = %d %q of %q, want the 403 of the root context refuse", a.status, a.body, a.header.Get("X-Refused-By"))
		}
		if got := w.mock.Stats().Requests; got != before {
			t.Error("the refused request reached the Upstream")
		}
		marked(t, "/root-two", "mark")
		marked(t, "/root-none")
	})
	t.Run("a Hot Reload of a rootId alone starts the other root context", func(t *testing.T) {
		reload(t, filterBundle(w, period, "mark"))
		marked(t, "/root-one", "mark")
		marked(t, "/root-two", "mark")
		marked(t, "/root-none")
	})

	count := func(t *testing.T, want string) {
		t.Helper()
		if a := send(t, c, http.MethodGet, web+"/counter", nil, ""); a.status != http.StatusOK || a.header.Get("X-Count") != want {
			t.Errorf("GET /counter = %d with x-count %q, want 200 with %s", a.status, a.header.Get("X-Count"), want)
		}
	}
	t.Run("counter counts over requests", func(t *testing.T) {
		count(t, "1")
		count(t, "2")
	})

	// hold sends a request on path, waits until the filter timer holds it, and returns
	// where its answer comes.
	hold := func(t *testing.T, path string) <-chan answer {
		t.Helper()
		done := make(chan answer, 1)
		go func() {
			a, err := exchange(t.Context(), c, http.MethodGet, web+path, nil, "")
			if err != nil {
				a.body = err.Error()
			}
			done <- a
		}()
		if _, err := n.Process().WaitOutput(t.Context(), regexp.MustCompile(`"held `+regexp.QuoteMeta(path)+`"`)); err != nil {
			t.Fatal(err)
		}
		return done
	}
	// goesOn moves the clock by one period after another until the request of done on
	// path goes on, and checks that it does at a tick of an instance with the period
	// want. An instance sets its timer again only once a tick has ended, so an advance
	// can come too early for it.
	goesOn := func(t *testing.T, done <-chan answer, path string, want time.Duration) {
		t.Helper()
		var a answer
		for held, n := true, 0; held; n++ {
			if n == 10 {
				t.Fatalf("GET %s is still held after %d periods", path, n)
			}
			if err := w.top.Advance(t.Context(), period); err != nil {
				t.Fatal(err)
			}
			select {
			case a = <-done:
				held = false
			case <-time.After(time.Second):
			}
		}
		if a.status != http.StatusOK {
			t.Fatalf("GET %s = %d %q, want 200", path, a.status, a.body)
		}
		if got, ms := lastRequest(t, w.mock, path).Header.Values("X-Period"), strconv.FormatInt(want.Milliseconds(), 10); !slices.Equal(got, []string{ms}) {
			t.Errorf("the Upstream got x-period %q of %s, want %s", got, path, ms)
		}
	}
	t.Run("timer holds a request until its tick", func(t *testing.T) {
		goesOn(t, hold(t, "/timer/a"), "/timer/a", period)
		if got := lastRequest(t, w.mock, "/timer/a").Header.Values("X-Tick"); !slices.Equal(got, []string{"1"}) {
			t.Errorf("the Upstream got x-tick %q, want the first tick", got)
		}
	})
	t.Run("a Hot Reload leaves a held request with its instance", func(t *testing.T) {
		old := hold(t, "/timer/b")
		reload(t, filterBundle(w, 2*period, "mark"))
		fresh := hold(t, "/timer/c")
		goesOn(t, old, "/timer/b", period)
		goesOn(t, fresh, "/timer/c", 2*period)
		// The filter counter is the same in both Revisions.
		count(t, "3")
	})
}
