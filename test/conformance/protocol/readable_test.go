// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// readableDoc is the document of the form in which a Node asks for a response
// that a Policy reads.
const readableDoc = "docs/architecture/02-configuration-model.md#body-buffering-and-limits"

// cardReaders maps each reader of formsBundle, the last segment of its Routes'
// prefix, to cardContent as its Policy leaves it: a transform.response that masks
// cardNumber wherever it stands in the text, on the Route, on the Upstream and on
// a Route that caches, or that takes the member card out of the JSON.
func cardReaders() map[string]string {
	masked := strings.Replace(cardContent(), cardNumber, "****", 1)
	return map[string]string{
		"route": masked, "upstream": masked, "cached": masked,
		"member": strings.Replace(cardContent(), `"card":"`+cardNumber+`",`, "", 1),
	}
}

// unread is the reader of formsBundle that has no Policy.
const unread = "none"

// formsBundle renders a Bundle with a Route /<transport>/<reader>/ for each
// origin transport and each reader of a bForms response: the cardReaders, and
// unread.
func formsBundle(o *origin) []byte {
	var b strings.Builder
	b.WriteString(`apiVersion: ruralz/v1alpha1
kind: Gateway
metadata:
  name: forms
spec:
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: mask}
spec:
  type: transform.response
  failureMode: closed
  config:
    replace: [{pattern: '\d{4} \d{4} \d{4} \d{4}', replacement: "****"}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: member}
spec:
  type: transform.response
  failureMode: closed
  config:
    remove: [{target: body, name: card}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: cache}
spec:
  type: cache
  config: {}
`)
	policies := map[string]string{
		"route": "\n  policies: [{name: mask}]", "member": "\n  policies: [{name: member}]",
		"cached": "\n  policies: [{name: cache}, {name: mask}]", "upstream": "", unread: "",
	}
	for _, u := range upstreams() {
		tls := ""
		if u != upH1 {
			tls = "\n  tls: {}"
		}
		for name, extra := range map[string]string{"": "", "-masked": "\n  policies: [{name: mask}]"} {
			fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: %[1]s%[2]s
spec:
  protocol: http
  connectTimeout: %[3]s
  endpoints:
    - address: "%[4]s"
  retries:
    attempts: 0%[5]s%[6]s
`, u, name, originConnectTimeout, o.addr(u), tls, extra)
		}
		for reader, extra := range policies {
			to := u.String()
			if reader == "upstream" {
				to += "-masked"
			}
			fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: %[1]s-%[2]s
spec:
  match:
    path: {prefix: /%[1]s/%[2]s/}
  upstreams:
    - name: %[3]s%[4]s
`, u, reader, to, extra)
		}
	}
	return []byte(b.String())
}

// TestReadableResponse checks that a client does not choose a form of a response
// in which a Policy cannot read it. Where a Policy reads the content, the Node
// asks the Upstream for it whole and uncompressed, in the character set that the
// Upstream gives without being asked, whatever the client asked for, and the
// client gets what the Policy made of it, a hit of the Response Cache included.
// Where none does, the request and the response pass as they are. An Upstream
// that compresses or cuts its response although nobody asked for that is the
// problem document of the Policy that cannot decide.
func TestReadableResponse(t *testing.T) {
	t.Parallel()
	top := newTopology(t)
	o := startOrigin(t, top)
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: formsBundle(o)})
	if err != nil {
		t.Fatal(err)
	}
	g := &gateway{top: top, node: nodes[0], origin: o, tls: top.ClientTLS()}
	t.Logf("rule: %s", readableDoc)
	forms := map[string][][2]string{
		"no form":                        nil,
		"gzip":                           {{"Accept-Encoding", "gzip, br;q=0.5"}},
		"UTF-16":                         {{"Accept-Charset", "utf-16"}},
		"a range":                        {{"Range", "bytes=0-"}},
		"a range if it is still the one": {{"Range", "bytes=0-"}, {"If-Range", cardTag}},
		"a delta":                        {{"A-IM", "vcdiff, gzip"}},
		"all of them":                    {{"Accept-Encoding", "gzip"}, {"Accept-Charset", "utf-16"}, {"Range", "bytes=0-"}, {"If-Range", cardTag}, {"A-IM", "gzip"}},
	}
	fields := []string{"Accept-Encoding", "Accept-Charset", "Range", "If-Range", "A-IM"}
	get := func(t *testing.T, u upstream, reader, query string, header [][2]string) (*response, []seen) {
		id := o.newCase()
		r := g.do(t, h1, request{Target: "/" + u.String() + "/" + reader + "/" + bForms + query, Header: withCase(id, header...)})
		return r, o.requests(id)
	}
	each := func(t *testing.T, readers map[string]string, f func(t *testing.T, u upstream, reader, want string)) {
		for _, u := range upstreams() {
			for reader, want := range readers {
				t.Run(u.String()+"/"+reader, func(t *testing.T) {
					f(t, u, reader, want)
				})
			}
		}
	}
	// wantRead checks that r is the whole response as the Policy left it.
	wantRead := func(t *testing.T, form, want string, r *response) {
		t.Helper()
		if r.Status != http.StatusOK || string(r.Body) != want || r.Header.Get("Content-Encoding") != "" || r.Header.Get("Content-Range") != "" {
			t.Errorf("asked for %s: %v with %v, want 200 %s", form, r, r.Header, want)
		}
	}

	t.Run("asked by the client", func(t *testing.T) {
		readers := cardReaders()
		delete(readers, "cached")
		each(t, readers, func(t *testing.T, u upstream, reader, want string) {
			for form, header := range forms {
				r, sent := get(t, u, reader, "", header)
				wantRead(t, form, want, r)
				if len(sent) != 1 {
					t.Fatalf("asked for %s: the origin saw %d requests, want 1", form, len(sent))
				}
				for _, f := range fields {
					if got := sent[0].Header.Get(f); got != map[string]string{"Accept-Encoding": "identity"}[f] {
						t.Errorf("asked for %s: the origin got %s %q", form, f, got)
					}
				}
			}
		})
	})
	t.Run("nobody reads it", func(t *testing.T) {
		each(t, map[string]string{unread: ""}, func(t *testing.T, u upstream, reader, _ string) {
			for form, header := range forms {
				r, sent := get(t, u, reader, "", header)
				if len(sent) != 1 {
					t.Fatalf("asked for %s: the origin saw %d requests, want 1", form, len(sent))
				}
				asked := map[string]string{}
				for _, f := range header {
					asked[f[0]] = f[1]
				}
				for _, f := range fields {
					if got := sent[0].Header.Get(f); got != asked[f] {
						t.Errorf("asked for %s: the origin got %s %q, want %q", form, f, got, asked[f])
					}
				}
				status := http.StatusOK
				if asked["Range"] != "" {
					status = http.StatusPartialContent
				}
				if r.Status != status || (r.Header.Get("Content-Encoding") == "gzip") != (asked["Accept-Encoding"] != "") {
					t.Errorf("asked for %s: %v with %v, want the form the origin gave", form, r, r.Header)
				}
				if plain := asked["Accept-Encoding"]+asked["Accept-Charset"] == ""; strings.Contains(string(r.Body), cardNumber) != plain {
					t.Errorf("asked for %s: %v, want the number in plain text: %v", form, r, plain)
				}
			}
		})
	})
	t.Run("from the Response Cache", func(t *testing.T) {
		each(t, map[string]string{"cached": cardReaders()["cached"]}, func(t *testing.T, u upstream, reader, want string) {
			// The first response is stored after it went out.
			ctx := guard(t, holdWait)
			for {
				r, sent := get(t, u, reader, "", nil)
				wantRead(t, "no form", want, r)
				if len(sent) == 0 {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("no request is served from the Response Cache")
				case <-time.After(topology.PollInterval):
				}
			}
			for form, header := range forms {
				r, sent := get(t, u, reader, "", header)
				wantRead(t, form, want, r)
				// Vary names the other two fields, so that a request with one of
				// them is for a response that is not stored yet.
				if stored := form != "gzip" && form != "UTF-16" && form != "all of them"; stored && len(sent) != 0 {
					t.Errorf("asked for %s: the origin saw %d requests, want the stored response", form, len(sent))
				}
			}
		})
	})
	t.Run("chosen by the Upstream", func(t *testing.T) {
		each(t, cardReaders(), func(t *testing.T, u upstream, reader, _ string) {
			for _, form := range []string{"gzip", "part"} {
				r, _ := get(t, u, reader, "?form="+form, nil)
				wantProblem(t, r, http.StatusBadGateway, "RZ-RT-012")
			}
		})
	})
}
