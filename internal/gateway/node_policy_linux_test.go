// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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

// pushPolicy pushes an authz.opa policy artifact holding module, signed
// by k, to s's acme/policies, and returns its pinned reference.
func pushPolicy(t *testing.T, s *ociregistry.Server, k *signingtest.Key, module string) string {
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
	l, err := repo.PushBlob(ctx, hub.MediaTypeRego, []byte(module))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": signing.MediaTypeImageManifest, "artifactType": hub.ArtifactTypePolicy,
		"config": map[string]any{"mediaType": cfg.MediaType, "digest": cfg.Digest.String(), "size": cfg.Size},
		"layers": []any{map[string]any{
			"mediaType": l.MediaType, "digest": l.Digest.String(), "size": l.Size,
			"annotations": map[string]string{signing.AnnotationTitle: "policies/gate.rego"},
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
	ref := pushPolicy(t, s, k, "package ruralz\n\nallow if input.request.method == \"GET\"\n")
	writeFile(t, f.bundle, "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: "+strconv.Itoa(f.adminPort)+
		"\n  listeners:\n    - name: web\n      protocol: http\n      port: "+strconv.Itoa(f.webPort)+"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n  endpoints:\n    - address: \""+f.upstream+"\"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata:\n  name: gate\nspec:\n  type: authz.opa\n  config:\n    bundle: "+ref+"\n    query: data.ruralz.allow\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: orders\nspec:\n  match:\n    path:\n      prefix: /\n  upstreams:\n    - name: orders\n  policies:\n    - name: gate\n")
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
		p.registryRoots = s.RootCAs()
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
