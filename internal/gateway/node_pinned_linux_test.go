// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/artifact"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// pinningUpstream is the document of a grpc Upstream whose descriptors are
// the pin given. No Route names it, so only its pin is under test.
func pinningUpstream(name, pin string) string {
	return "---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: " + name + "}\nspec:\n  protocol: grpc\n" +
		"  endpoints: [{address: \"127.0.0.1:9\"}]\n  grpc: {descriptors: " + pin + "}\n"
}

// cachedBlob is where the artifact cache of the data directory data keeps
// content.
func cachedBlob(data, content string) string {
	return filepath.Join(data, filepath.FromSlash(artifact.CacheDir), "sha256", revision.Sum([]byte(content)).Hex())
}

// TestRunWithServing: of two Nodes of one Bundle with an item of M3, the one
// whose Options serve M3 serves it, and the one whose Options stop at M2
// refuses it with RZ-CFG-040 and never gets ready.
func TestRunWithServing(t *testing.T) {
	up := upstreamServer(t)
	f := newFixture(t, up.Listener.Addr().String())
	b, err := os.ReadFile(f.bundle)
	if err != nil {
		t.Fatal(err)
	}
	cart := descriptortest.Named("cart")
	writeFile(t, filepath.Join(filepath.Dir(f.bundle), "cart.pb"), cart)
	writeFile(t, f.bundle, string(b)+pinningUpstream("cart", `{file: cart.pb, digest: "`+revision.Sum([]byte(cart)).String()+`"}`))
	for _, tt := range []struct {
		name    string
		release int
		ready   bool
	}{
		{"the milestone of the item", 3, true},
		{"the milestone before", 2, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Both releases read this apiVersion.
			f.in(t, v1alpha1.APIVersion)
			env := f.env(map[string]string{setting.EnvDataDir: filepath.Join(t.TempDir(), "data")})
			o := Options{Serving: &milestone.Serving{Release: tt.release}}
			n := startNode(t, env, func(p *process) { p.serving = o.process().serving })
			readyz := func() int {
				code, _, _ := get(t.Context(), "http://127.0.0.1:"+strconv.Itoa(f.adminPort)+admin.PathReadyz, false)
				return code
			}
			if tt.ready {
				n.eventually("the Node to be ready", func() bool { return readyz() == http.StatusOK })
				return
			}
			n.eventually("the Revision to be refused", func() bool { return strings.Contains(n.logs.String(), "RZ-CFG-040") })
			if code := readyz(); code != http.StatusServiceUnavailable {
				t.Errorf("/readyz = %d of a Node that serves nothing of the Bundle, want 503", code)
			}
		})
	}
}

// TestRunPullsPinnedFiles runs a Node in OCI file mode on Revisions that pin a
// file (docs/architecture/02-configuration-model.md "Content pinned by
// digest"): it takes the file from the layer its pin names and keeps it in its
// artifact cache; it refuses a Revision that lacks the layer and one with a
// layer that nothing pins; each activation drops the files that neither the
// Revision nor Last-Known-Good pins; and after a restart it serves from its
// data directory while the registry does not answer.
func TestRunPullsPinnedFiles(t *testing.T) {
	up := upstreamServer(t)
	f := newFixture(t, up.Listener.Addr().String())
	reg := newOCIRegistry(t)
	var down atomic.Bool
	reg.s.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	const file = "pb/cart.pb"
	if err := os.Mkdir(filepath.Join(filepath.Dir(f.bundle), "pb"), 0o750); err != nil {
		t.Fatal(err)
	}
	// revise renders the Bundle that routes prefix and pins the set cart.
	revise := func(prefix, cart string) *hub.Validated {
		cart = descriptortest.Named(cart)
		t.Helper()
		f.write(t, prefix)
		b, err := os.ReadFile(f.bundle)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(filepath.Dir(f.bundle), filepath.FromSlash(file)), cart)
		writeFile(t, f.bundle, string(b)+pinningUpstream("cart", `{file: `+file+`, digest: "`+revision.Sum([]byte(cart)).String()+`"}`))
		return validatedOf(t, f.bundle)
	}
	first := revise("/", "cart one")
	reg.push(first.Revision.Content, "prod", 1, first.PinnedFiles...)

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "release.pem"), string(reg.key.PublicKeyPEM(t)))
	trust := filepath.Join(dir, "trust.yaml")
	writeFile(t, trust, "environment: prod\nrevisions:\n  keys: [release.pem]\n")
	env := f.env(map[string]string{
		setting.EnvConfig: "oci://" + reg.s.Host() + "/acme/config:prod", setting.EnvTrustPolicyFile: trust, setting.EnvOCIPollInterval: "10s",
	})
	preview := milestone.Preview()
	start := func() *testNode {
		return startNode(t, env, func(p *process) { p.roots, p.serving = reg.s.RootCAs(), &preview })
	}
	serves := func(path string) bool {
		code, _, _ := get(t.Context(), "http://127.0.0.1:"+strconv.Itoa(f.webPort)+path, false)
		return code == http.StatusOK
	}
	holds := func(cart string) bool {
		content := descriptortest.Named(cart)
		b, err := os.ReadFile(cachedBlob(f.data, content))
		return err == nil && string(b) == content
	}

	n := start()
	n.eventually("the first Revision served, its file cached", func() bool { return serves("/c") && holds("cart one") })
	second := revise("/v2", "cart two")
	reg.push(second.Revision.Content, "prod", 2, second.PinnedFiles...)
	n.eventually("the second Revision served, its file cached", func() bool { return serves("/v2/c") && holds("cart two") })

	// A layer missing and a layer too many each refuse the Revision.
	third := revise("/v3", "cart three")
	reg.push(third.Revision.Content, "prod", 3)
	n.eventually("the Revision without its layer refused", func() bool {
		return strings.Contains(n.logs.String(), "RZ-CFG-063") && strings.Contains(n.logs.String(), "has no layer in the OCI Revision")
	})
	more := slices.SortedFunc(slices.Values(slices.Concat(second.PinnedFiles, third.PinnedFiles)), func(a, b hub.PinnedFile) int {
		return strings.Compare(a.Digest.String(), b.Digest.String())
	})
	reg.push(third.Revision.Content, "prod", 4, more...)
	n.eventually("the Revision with a layer that nothing pins refused", func() bool {
		return strings.Contains(n.logs.String(), "RZ-CFG-027") && strings.Contains(n.logs.String(), "is no file that the Revision pins")
	})
	if serves("/v3/c") || !serves("/v2/c") {
		t.Error("the Node left the Revision it served for one it refused")
	}
	reg.push(third.Revision.Content, "prod", 5, third.PinnedFiles...)
	n.eventually("the third Revision served, its file cached", func() bool { return serves("/v3/c") && holds("cart three") })
	n.eventually("Last-Known-Good written", func() bool { return f.lastKnownGood(t.Context()) == third.Revision.Digest.String() })
	if holds("cart one") {
		t.Error("the artifact cache holds a file that neither the Revision nor Last-Known-Good pinned as the third activated")
	}
	if code := n.stop(); code != ExitOK {
		t.Fatalf("Run() = %d\n%s", code, n.logs.String())
	}

	down.Store(true)
	n = start()
	n.eventually("the restarted Node to serve while the registry is away", func() bool { return serves("/v3/c") })
	if code := n.stop(); code != ExitOK {
		t.Fatalf("Run() = %d\n%s", code, n.logs.String())
	}
}
