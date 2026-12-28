// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
)

// pushPolicy pushes a policy artifact holding text, one layer of media type
// layer, signed by k, to s's acme/policies, and returns its pinned reference.
func pushPolicy(t *testing.T, s *ociregistry.Server, k *signingtest.Key, layer, text string) string {
	t.Helper()
	ctx := t.Context()
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: "acme/policies"}, signing.RegistryOptions{RootCAs: s.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := repo.PushBlob(ctx, signing.MediaTypeEmpty, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := repo.PushBlob(ctx, layer, []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": signing.MediaTypeImageManifest, "artifactType": hub.ArtifactTypePolicy,
		"config": map[string]any{"mediaType": cfg.MediaType, "digest": cfg.Digest.String(), "size": cfg.Size},
		"layers": []any{map[string]any{
			"mediaType": l.MediaType, "digest": l.Digest.String(), "size": l.Size,
			"annotations": map[string]string{signing.AnnotationTitle: "policies/gate"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	md, err := repo.PushManifest(ctx, signing.MediaTypeImageManifest, raw, "")
	if err != nil {
		t.Fatal(err)
	}
	st, err := signing.SignatureStatement(md.Digest, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signing.PushSignature(ctx, repo, md, k.Sign(t, st, nil), epoch()); err != nil {
		t.Fatal(err)
	}
	return s.Host() + "/acme/policies:1.0@" + md.Digest.String()
}

// writePolicyBundle writes f's Bundle with a Route that runs an authz.opa
// Policy of the policy artifact ref.
func writePolicyBundle(t *testing.T, f fixture, ref string) {
	t.Helper()
	writeFile(t, f.bundle, "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: "+strconv.Itoa(f.adminPort)+
		"\n  listeners:\n    - name: web\n      protocol: http\n      port: "+strconv.Itoa(f.webPort)+"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n  endpoints:\n    - address: \""+f.upstream+"\"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata:\n  name: gate\nspec:\n  type: authz.opa\n  config:\n    bundle: "+ref+"\n    query: data.ruralz.allow\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: orders\nspec:\n  match:\n    path:\n      prefix: /\n  upstreams:\n    - name: orders\n  policies:\n    - name: gate\n")
}

// TestRunPullsPolicyArtifacts checks an authz.opa Policy whose Rego is a
// signed policy artifact: the Node fetches it through the egress guard,
// verifies it under the trust policy's plugins policy and decides with
// it, reports the engine's estimated memory, and boots it from the cache
// after a restart while the registry is down.
func TestRunPullsPolicyArtifacts(t *testing.T) {
	up := upstreamServer(t)
	f := newFixture(t, up.Listener.Addr().String())
	s := ociregistry.Start(t, ociregistry.Options{})
	var down atomic.Bool
	s.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	k := signingtest.NewKey(t)
	ref := pushPolicy(t, s, k, hub.MediaTypeRego, "package ruralz\n\nallow if input.request.method == \"GET\"\n")
	writePolicyBundle(t, f, ref)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "plugins.pem"), string(k.PublicKeyPEM(t)))
	trust := filepath.Join(dir, "trust.yaml")
	writeFile(t, trust, "plugins:\n  keys: [plugins.pem]\n")
	env := f.env(map[string]string{setting.EnvTrustPolicyFile: trust})
	adminURL := "http://127.0.0.1:" + strconv.Itoa(f.adminPort)
	webURL := "http://127.0.0.1:" + strconv.Itoa(f.webPort)

	start := func() *testNode {
		n := &testNode{t: t, clk: clocktest.New(epoch()), logs: &syncBuffer{}, stderr: &syncBuffer{}, exited: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
		n.cancel = cancel
		p := testProcess(n.clk, env)
		p.roots = s.RootCAs()
		go func() {
			defer close(n.exited)
			n.code = run(ctx, nil, n.logs, n.stderr, p)
		}()
		t.Cleanup(func() { n.stop() })
		n.eventually("/readyz ready with the policy artifact", func() bool {
			code, _, _ := get(t.Context(), adminURL+admin.PathReadyz, false)
			return code == http.StatusOK
		})
		return n
	}
	decide := func(n *testNode) {
		t.Helper()
		if code, _, body := get(t.Context(), webURL+"/c", false); code != http.StatusOK || body != "orders:/c" {
			t.Fatalf("GET /c = %d %q, want the artifact's allow", code, body)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, webURL+"/c", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /c = %d, want 403 RZ-AUTH-011\n%s", resp.StatusCode, n.logs.String())
		}
	}

	n := start()
	decide(n)
	_, _, metrics := get(t.Context(), adminURL+admin.PathMetrics, true)
	m := regexp.MustCompile(`(?m)^ruralz_config_engine_memory_bytes (\d+)`).FindStringSubmatch(metrics)
	if m == nil || m[1] == "0" {
		t.Errorf("ruralz_config_engine_memory_bytes = %v, want the engine's estimate", m)
	}
	if code := n.stop(); code != ExitOK {
		t.Fatalf("Run() = %d\n%s", code, n.logs.String())
	}

	// With the registry down, the restarted Node reads the verified
	// artifact from its cache.
	down.Store(true)
	before := len(s.Requests())
	n = start()
	decide(n)
	if strings.Contains(n.logs.String(), "RZ-CFG-054") {
		t.Errorf("the restart refused the cached artifact:\n%s", n.logs.String())
	}
	if after := len(s.Requests()); after != before {
		t.Errorf("the restart called the registry %d times, want none", after-before)
	}
	if code := n.stop(); code != ExitOK {
		t.Fatalf("Run() = %d\n%s", code, n.logs.String())
	}
}

// echoUpstream answers every request with its body and keeps each body it
// got.
type echoUpstream struct {
	addr string
	mu   sync.Mutex
	got  []string
}

// newEchoUpstream returns a running echoUpstream.
func newEchoUpstream(t *testing.T) *echoUpstream {
	t.Helper()
	u := &echoUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.got = append(u.got, string(b))
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	u.addr = srv.Listener.Addr().String()
	return u
}

// take returns the bodies the Upstream got since the last take.
func (u *echoUpstream) take() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := u.got
	u.got = nil
	return out
}

// TestRunHoldsPolicyBodiesToStrictJSON checks the request body of a Route
// whose Policies read its JSON by themselves: an authz.opa and an
// authz.cedar Policy, inline and from a policy artifact, on the client leg,
// and a transform.request with failureMode open that removes a member, on the
// Upstream leg. A body that claims to be JSON and is not strict JSON, or whose
// Content-Type names JSON among several lines or in a list, which a lax reader
// takes the role admin from, is refused with 400 RZ-RT-028 and reaches no
// Upstream; a strict one gets the Policy's answer, and one of another media
// type is null to them. A Route whose Policies read the head of the request
// alone forwards each of these bodies unchanged.
func TestRunHoldsPolicyBodiesToStrictJSON(t *testing.T) {
	const (
		rego = "package ruralz\n\ndefault allow := false\n\nallow if not deny\n\ndeny if input.request.body.role == \"admin\"\n"
		text = "permit(principal, action, resource);\nforbid(principal, action, resource) when {\n" +
			"  context.request has body && context.request.body has role && context.request.body.role == \"admin\"\n};\n"
	)
	up := newEchoUpstream(t)
	f := newFixture(t, up.addr)
	s := ociregistry.Start(t, ociregistry.Options{})
	k := signingtest.NewKey(t)
	resource := func(kind, name, spec string) string {
		return "---\napiVersion: ruralz/v1alpha1\nkind: " + kind + "\nmetadata:\n  name: " + name + "\nspec:\n" + spec
	}
	upstream := "  protocol: http\n  endpoints:\n    - address: \"" + f.upstream + "\"\n"
	bundle := "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: " + strconv.Itoa(f.adminPort) +
		"\n  listeners:\n    - name: web\n      protocol: http\n      port: " + strconv.Itoa(f.webPort) + "\n" +
		resource("Upstream", "plain", upstream) +
		resource("Upstream", "edited", upstream+"  policies:\n    - name: strip\n") +
		resource("Policy", "strip", "  type: transform.request\n  failureMode: open\n  config:\n    remove:\n      - target: body\n        name: role\n") +
		resource("Route", "edited", "  match:\n    path:\n      prefix: /edited\n  upstreams:\n    - name: edited\n")
	for name, p := range map[string]struct {
		typ    string
		config map[string]any
	}{
		"rego":         {"authz.opa", map[string]any{"query": "data.ruralz.allow", "module": rego}},
		"rego-bundle":  {"authz.opa", map[string]any{"query": "data.ruralz.allow", "bundle": pushPolicy(t, s, k, hub.MediaTypeRego, rego), "readsBody": true}},
		"cedar":        {"authz.cedar", map[string]any{"policies": text}},
		"cedar-bundle": {"authz.cedar", map[string]any{"bundle": pushPolicy(t, s, k, hub.MediaTypeCedar, text), "readsBody": true}},
		"rego-head":    {"authz.opa", map[string]any{"query": "data.ruralz.allow", "module": "package ruralz\n\nallow if input.request.method == \"POST\"\n"}},
		"cedar-head":   {"authz.cedar", map[string]any{"policies": "permit(principal, action == Ruralz::Action::\"POST\", resource);"}},
	} {
		config, err := json.Marshal(p.config)
		if err != nil {
			t.Fatal(err)
		}
		bundle += resource("Policy", name, "  type: "+p.typ+"\n  config: "+string(config)+"\n") +
			resource("Route", name, "  match:\n    path:\n      exact: /"+name+"\n  upstreams:\n    - name: plain\n  policies:\n    - name: "+name+"\n")
	}
	writeFile(t, f.bundle, bundle)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "plugins.pem"), string(k.PublicKeyPEM(t)))
	trust := filepath.Join(dir, "trust.yaml")
	writeFile(t, trust, "plugins:\n  keys: [plugins.pem]\n")
	n := startNode(t, f.env(map[string]string{setting.EnvTrustPolicyFile: trust}), func(p *process) { p.roots = s.RootCAs() })
	adminURL := "http://127.0.0.1:" + strconv.Itoa(f.adminPort)
	n.eventually("/readyz ready with the policy artifacts", func() bool {
		code, _, _ := get(t.Context(), adminURL+admin.PathReadyz, false)
		return code == http.StatusOK
	})

	const jsonType = "application/json"
	// post sends body to the Route name and returns the status, the RZ code
	// of a problem document and the bodies the Upstream got.
	post := func(t *testing.T, name, body string, contentType ...string) (int, string, []string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(f.webPort)+"/"+name, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header["Content-Type"] = contentType
		resp, err := client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var problem struct{ Code string }
		if resp.StatusCode != http.StatusOK {
			if err := json.Unmarshal(b, &problem); err != nil {
				t.Fatalf("POST /%s = %d %q, no problem document: %v", name, resp.StatusCode, b, err)
			}
		}
		return resp.StatusCode, problem.Code, up.take()
	}
	denied := map[string]string{"rego": "RZ-AUTH-011", "rego-bundle": "RZ-AUTH-011", "cedar": "RZ-AUTH-012", "cedar-bundle": "RZ-AUTH-012"}
	readers, heads := []string{"rego", "rego-bundle", "cedar", "cedar-bundle", "edited"}, []string{"rego-head", "cedar-head"}

	for name, lax := range map[string]struct {
		body        string
		contentType []string
	}{
		"a member twice":                       {`{"role":"user","role":"admin"}`, []string{jsonType}},
		"invalid UTF-8":                        {"{\"role\":\"admin\",\"x\":\"\xff\"}", []string{jsonType}},
		"65 levels":                            {`{"role":"admin","x":` + strings.Repeat("[", 64) + strings.Repeat("]", 64) + "}", []string{jsonType}},
		"Content-Type twice":                   {`{"role":"admin"}`, []string{jsonType, jsonType}},
		"JSON on the second Content-Type line": {`{"role":"admin"}`, []string{"text/plain", jsonType}},
		"JSON last in a Content-Type list":     {`{"role":"admin"}`, []string{"text/plain, " + jsonType}},
		"JSON first in a Content-Type list":    {`{"role":"admin"}`, []string{jsonType + ", text/plain"}},
		"JSON twice in a Content-Type list":    {`{"role":"admin"}`, []string{jsonType + ", " + jsonType}},
		"JSON behind an open quote":            {`{"role":"admin"}`, []string{`text/plain; a="x, ` + jsonType}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, route := range readers {
				if status, code, got := post(t, route, lax.body, lax.contentType...); status != http.StatusBadRequest || code != "RZ-RT-028" || len(got) != 0 {
					t.Errorf("POST /%s = %d %s, the Upstream got %q; want 400 RZ-RT-028 and nothing", route, status, code, got)
				}
			}
			for _, route := range heads {
				if status, code, got := post(t, route, lax.body, lax.contentType...); status != http.StatusOK || len(got) != 1 || got[0] != lax.body {
					t.Errorf("POST /%s = %d %s, the Upstream got %q; want 200 and the body unchanged", route, status, code, got)
				}
			}
		})
	}
	t.Run("strict JSON", func(t *testing.T) {
		for route, code := range denied {
			if status, _, got := post(t, route, `{"role":"user"}`, jsonType); status != http.StatusOK || len(got) != 1 || got[0] != `{"role":"user"}` {
				t.Errorf("POST /%s as user = %d, the Upstream got %q; want 200 and the body", route, status, got)
			}
			if status, c, got := post(t, route, `{"role":"admin"}`, jsonType); status != http.StatusForbidden || c != code || len(got) != 0 {
				t.Errorf("POST /%s as admin = %d %s, the Upstream got %q; want 403 %s and nothing", route, status, c, got, code)
			}
		}
		if status, _, got := post(t, "edited", `{"role":"admin","a":1}`, jsonType); status != http.StatusOK || len(got) != 1 || got[0] != `{"a":1}` {
			t.Errorf("POST /edited = %d, the Upstream got %q; want 200 and the body without its role", status, got)
		}
	})
	t.Run("a quoted comma in a parameter", func(t *testing.T) {
		const quoted = jsonType + `; a="x, y"`
		for route, code := range denied {
			if status, _, got := post(t, route, `{"role":"user"}`, quoted); status != http.StatusOK || len(got) != 1 {
				t.Errorf("POST /%s as user = %d, the Upstream got %q; want 200 and the body", route, status, got)
			}
			if status, c, got := post(t, route, `{"role":"admin"}`, quoted); status != http.StatusForbidden || c != code || len(got) != 0 {
				t.Errorf("POST /%s as admin = %d %s, the Upstream got %q; want 403 %s and nothing", route, status, c, got, code)
			}
		}
	})
	t.Run("another media type", func(t *testing.T) {
		const body = `{"role":"user","role":"admin"}`
		for _, contentType := range []string{"text/plain", "text/plain, text/html"} {
			for _, route := range append(readers, heads...) {
				if status, code, got := post(t, route, body, contentType); status != http.StatusOK || len(got) != 1 || got[0] != body {
					t.Errorf("POST /%s as %s = %d %s, the Upstream got %q; want 200 and the body unchanged", route, contentType, status, code, got)
				}
			}
		}
	})
}
