// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugins

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockup"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// world is a topology whose Nodes trust an in-process OCI registry holding
// modules as signed Plugin artifacts, with a trust policy of the signing
// key and an Upstream mock.
type world struct {
	top *topology.Topology
	// images are the pushed Plugins' images, by name.
	images map[string]string
	// env gives a Node the trust policy.
	env  []string
	mock *mockup.Server
}

// newWorld pushes the named Plugins of modules, signed by a fresh key, to
// a new registry and returns their world, skipping t against a release
// build.
func newWorld(t *testing.T, modules map[string][]byte, names ...string) *world {
	t.Helper()
	if !bins.TestClock {
		t.Skip("needs the controllable-clock ruralzd build; " + binaries.EnvBinDir + " names a release build")
	}
	top := topology.New(t, topology.Config{Binary: bins.Ruralzd, TestClock: true, Digest: digest})
	reg := ociregistry.Start(t, ociregistry.Options{})
	if err := top.TrustCA(reg.CA().CertPEM); err != nil {
		t.Fatal(err)
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: reg.Host(), Repository: "acme/plugins"}, signing.RegistryOptions{RootCAs: reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	signer := signingtest.NewKey(t)
	w := &world{top: top, images: map[string]string{}}
	for _, n := range names {
		md := pluginartifact.Push(t.Context(), t, repo, modules[n], pluginartifact.Options{Sign: signer})
		w.images[n] = reg.Host() + "/acme/plugins:" + n + "@" + md.Digest.String()
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plugins.pem"), signer.PublicKeyPEM(t), 0o600); err != nil {
		t.Fatal(err)
	}
	trust := filepath.Join(dir, "trust.yaml")
	if err := os.WriteFile(trust, []byte("plugins:\n  keys: [plugins.pem]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.env = []string{setting.EnvTrustPolicyFile + "=" + trust}
	if w.mock, err = top.StartMockUpstream(mockup.Config{Behavior: mockup.Behavior{Body: []byte("upstream says hello"), ContentType: "text/plain"}}); err != nil {
		t.Fatal(err)
	}
	return w
}

// node starts one Node of w on rendered, with the trust policy and o's
// secrets and State Stores.
func (w *world) node(t *testing.T, rendered []byte, o topology.NodeOptions) *topology.Node {
	t.Helper()
	o.Bundle, o.Env = rendered, append(o.Env, w.env...)
	nodes, err := w.top.AddNodes(t.Context(), 1, o)
	if err != nil {
		t.Fatal(err)
	}
	return nodes[0]
}

// readmeYAML returns the one yaml block of example's README, its Plugin and
// Policy, with the Plugin's image replaced by image.
func readmeYAML(t *testing.T, example, image string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "examples", "plugins", example, "README.md")) //nolint:gosec // G304: a README of the repository's examples.
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```yaml\n(.*?)```").FindAllSubmatch(b, -1)
	if len(blocks) != 1 {
		t.Fatalf("%s/README.md has %d yaml blocks, want one: its Plugin and Policy", example, len(blocks))
	}
	image = strings.ReplaceAll(image, "$", "$$")
	return regexp.MustCompile(`(?m)^  image: .*$`).ReplaceAllString(string(blocks[0][1]), "  image: "+image)
}

// bundle joins resources into one rendered Bundle.
func bundle(resources ...string) []byte {
	return []byte(strings.Join(resources, "---\n"))
}

// gatewayDoc is the Gateway edge with a cleartext listener web and the
// extra spec lines.
func gatewayDoc(extra string) string {
	return "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  listeners:\n    - name: web\n      protocol: http\n      port: 8080\n" + extra
}

// upstreamDoc is the Upstream backend to addr.
func upstreamDoc(addr string) string {
	return fmt.Sprintf("apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata:\n  name: backend\nspec:\n  protocol: http\n  endpoints:\n    - address: %q\n", addr)
}

// pluginPolicyDoc is a plugin Policy of plugin with the config lines
// indented by four spaces under config.
func pluginPolicyDoc(name, plugin, config string) string {
	return fmt.Sprintf("apiVersion: ruralz/v1beta1\nkind: Policy\nmetadata:\n  name: %s\nspec:\n  type: plugin\n  plugin: %s\n  failureMode: closed\n  config:\n%s", name, plugin, config)
}

// routeDoc is the Route name for the path prefix to backend, with the
// Policies attached in order.
func routeDoc(name, prefix string, policies ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata:\n  name: %s\nspec:\n  match:\n    path:\n      prefix: %q\n", name, prefix)
	if len(policies) > 0 {
		b.WriteString("  policies:\n")
		for _, p := range policies {
			fmt.Fprintf(&b, "    - name: %s\n", p)
		}
	}
	b.WriteString("  upstreams:\n    - name: backend\n")
	return b.String()
}

// fileRef is a file SecretValue as a flow mapping.
func fileRef(name string) string { return fmt.Sprintf("{secretRef: {provider: file, name: %q}}", name) }

// answer is a response's status, header and body.
type answer struct {
	status int
	header http.Header
	body   string
}

// send sends a request and returns its answer.
func send(t *testing.T, c *http.Client, method, url string, header http.Header, body string) answer {
	t.Helper()
	a, err := exchange(t.Context(), c, method, url, header, body)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// exchange sends a request and returns its answer, or why there is none.
func exchange(ctx context.Context, c *http.Client, method, url string, header http.Header, body string) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	for k, vs := range header {
		req.Header[k] = vs
	}
	resp, err := c.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return answer{}, err
	}
	return answer{status: resp.StatusCode, header: resp.Header, body: string(b)}, nil
}

// lastRequest returns the newest request the mock got on path.
func lastRequest(t *testing.T, m *mockup.Server, path string) mockup.Request {
	t.Helper()
	reqs := m.Requests()
	for i := len(reqs) - 1; i >= 0; i-- {
		if reqs[i].Path == path {
			return reqs[i]
		}
	}
	t.Fatalf("the Upstream got no request on %s", path)
	return mockup.Request{}
}
