// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/artifact"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// denyGuest is a Plugin that answers every request 403 "denied" in
// onRequestHeaders.
func denyGuest() []byte {
	g := ht.NewGuest("response_send")
	g.Phase("rz_on_request_headers", nil, ht.Check(g.Call("response_send", ht.I32Const(403), g.Str("denied")), 0), ht.I32Const(1))
	return g.Encode()
}

// writePluginBundle writes f's Bundle with a Route that runs the Plugin of
// image through a plugin Policy.
func writePluginBundle(t *testing.T, f fixture, image string) {
	t.Helper()
	writeFile(t, f.bundle, "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: "+strconv.Itoa(f.adminPort)+
		"\n  listeners:\n    - name: web\n      protocol: http\n      port: "+strconv.Itoa(f.webPort)+"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n  endpoints:\n    - address: \""+f.upstream+"\"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Plugin\nmetadata:\n  name: deny\nspec:\n  image: "+image+
		"\n  abi: ruralz.plugin.v1\n  phases: [onRequestHeaders]\n  capabilities: [response.send]\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata:\n  name: deny-all\nspec:\n  type: plugin\n  plugin: deny\n  filterClass: authz\n  failureMode: closed\n  config: {}\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: orders\nspec:\n  match:\n    path:\n      prefix: /\n  upstreams:\n    - name: orders\n  policies:\n    - name: deny-all\n")
}

// TestRunServesSignedPlugin runs a file-mode Node whose Route runs a
// Plugin (docs/architecture/05-wasm-plugin-system.md "Hot-swap
// lifecycle"): the Node fetches the artifact by digest from the registry
// the image names, through the egress guard and RURALZ_FETCH_ALLOW,
// verifies its signature under the trust policy's plugins policy, caches
// it under the data directory and serves the guest's answer; a Node whose
// trust policy does not hold the signer refuses the Revision with
// RZ-CFG-033 and never turns ready.
func TestRunServesSignedPlugin(t *testing.T) {
	up := upstreamServer(t)
	s := ociregistry.Start(t, ociregistry.Options{})
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: "acme/plugins"}, signing.RegistryOptions{RootCAs: s.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	signer := signingtest.NewKey(t)
	md := pluginartifact.Push(t.Context(), t, repo, denyGuest(), pluginartifact.Options{Sign: signer})
	image := s.Host() + "/acme/plugins:1.0.0@" + md.Digest.String()

	for _, tt := range []struct {
		name    string
		trusted *signingtest.Key
	}{
		{name: "signed by a trusted key", trusted: signer},
		{name: "signed by another key", trusted: signingtest.NewKey(t)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, up.Listener.Addr().String())
			writePluginBundle(t, f, image)
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "plugins.pem"), string(tt.trusted.PublicKeyPEM(t)))
			trust := filepath.Join(dir, "trust.yaml")
			writeFile(t, trust, "plugins:\n  keys: [plugins.pem]\n")
			env := f.env(map[string]string{setting.EnvTrustPolicyFile: trust})

			n := &testNode{t: t, clk: clocktest.New(epoch()), logs: &syncBuffer{}, stderr: &syncBuffer{}, exited: make(chan struct{})}
			ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
			n.cancel = cancel
			p := testProcess(n.clk, env)
			p.registryRoots = s.RootCAs()
			go func() {
				defer close(n.exited)
				n.code = run(ctx, nil, n.logs, n.stderr, p)
			}()
			t.Cleanup(func() {
				n.stop()
				if t.Failed() {
					t.Logf("Node log:\n%s", n.logs.String())
				}
			})
			adminURL := "http://127.0.0.1:" + strconv.Itoa(f.adminPort)
			webURL := "http://127.0.0.1:" + strconv.Itoa(f.webPort)

			if tt.trusted != signer {
				n.still("the refusal logged", func() bool { return strings.Contains(n.logs.String(), "RZ-CFG-033") })
				if code, _, _ := get(t.Context(), adminURL+admin.PathReadyz, false); code == http.StatusOK {
					t.Fatal("a Node turned ready on a Plugin its trust policy does not trust")
				}
				return
			}
			n.still("the Revision activated", func() bool { return strings.Contains(n.logs.String(), `"msg":"revision activated"`) })
			n.eventually("/readyz ready on the Plugin", func() bool {
				code, _, _ := get(t.Context(), adminURL+admin.PathReadyz, false)
				return code == http.StatusOK
			})
			if code, _, body := get(t.Context(), webURL+"/c", false); code != http.StatusForbidden || body != "denied" {
				t.Fatalf("GET /c = %d %q, want the Plugin's 403 denied", code, body)
			}
			cache, err := os.ReadDir(filepath.Join(f.data, filepath.FromSlash(artifact.CacheDir), "sha256"))
			if err != nil || len(cache) == 0 {
				t.Fatalf("artifact cache = %v, %v; want the Plugin cached", cache, err)
			}
			if code := n.stop(); code != ExitOK {
				t.Fatalf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
			}
		})
	}
}
