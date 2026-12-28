// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// logged reports whether a log of the Node n's processes holds text.
func logged(t *testing.T, n *topology.Node, text string) bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(n.LogDir(), "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // G304: a log of the test's own Node.
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), text) {
			return true
		}
	}
	return false
}

// TestBuiltNodePinnedContent drives a built ruralzd over a one-file Bundle
// that pins a file beside it and a signed image of a registry
// (docs/architecture/02-configuration-model.md "Content pinned by digest"):
// it keeps both in its artifact cache, so that it restarts while the registry
// is down and hands over and restarts after the file is gone; it refuses a
// cached file whose bytes changed, and takes the file from its source again
// once that has it.
func TestBuiltNodePinnedContent(t *testing.T) {
	set := builtNode(t, true)
	set.NeedServed(t, milestone.Item{Milestone: 3, Track: milestone.GRPCGraphQL})
	ctx := t.Context()

	reg := ociregistry.Start(t, ociregistry.Options{})
	var down atomic.Bool
	reg.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	repo, err := signing.NewRepository(signing.Reference{Registry: reg.Host(), Repository: "acme/stock"}, signing.RegistryOptions{RootCAs: reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	const file = "pb/cart.pb"
	one, two, stock := descriptortest.Named("cart one"), descriptortest.Named("cart two"), descriptortest.Named("stock")
	key := signingtest.NewKey(t)
	md := pluginartifact.Push(ctx, t, repo, []byte(stock), pluginartifact.Options{
		Sign: key, ArtifactType: "application/vnd.acme.descriptors", ConfigMediaType: signing.MediaTypeEmpty, LayerMediaType: "application/x-protobuf",
	})
	bundle := func(prefix, cart string) []byte {
		return []byte(string(topologyBundle(prefix)) +
			pinningUpstream("cart", `{file: `+file+`, digest: "`+revision.Sum([]byte(cart)).String()+`"}`) +
			pinningUpstream("stock", `{image: "`+reg.Host()+`/acme/stock:1@`+md.Digest.String()+`"}`))
	}

	top := topology.New(t, topology.Config{Binary: set.Ruralzd, TestClock: set.TestClock, Digest: revisionDigest(t)})
	if err := top.TrustCA(reg.CA().CertPEM); err != nil {
		t.Fatal(err)
	}
	if _, err := top.File("release.pem", key.PublicKeyPEM(t)); err != nil {
		t.Fatal(err)
	}
	trust, err := top.File("trust.yaml", []byte("plugins:\n  keys: [release.pem]\n"))
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := top.AddNodes(ctx, 1, topology.NodeOptions{
		Bundle: bundle("/orders", one), Pinned: map[string][]byte{file: []byte(one)}, Env: []string{setting.EnvTrustPolicyFile + "=" + trust},
	})
	if err != nil {
		t.Fatal(err)
	}
	n := nodes[0]
	cached := func(content string) string { return cachedBlob(n.DataDir(), content) }
	until := func(what string, done func() bool) {
		t.Helper()
		if err := advancing(ctx, top, func() error {
			wait, cancel := context.WithTimeout(ctx, topology.DefaultReadyTimeout)
			defer cancel()
			for !done() {
				select {
				case <-wait.Done():
					return wait.Err()
				case <-time.After(topology.PollInterval):
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	// holds waits until the artifact cache has the contents, and serves until
	// the Node runs a Revision and keeps it as Last-Known-Good: the Node writes
	// both once it reports the Revision.
	holds := func(step string, contents ...string) {
		t.Helper()
		for _, want := range contents {
			until(fmt.Sprintf("%s: the artifact cache lacks %q", step, want), func() bool {
				got, err := os.ReadFile(cached(want))
				return err == nil && string(got) == want
			})
		}
	}
	serves := func(step, testDigest string) {
		t.Helper()
		if err := advancing(ctx, top, func() error { return n.WaitRevision(ctx, testDigest) }); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		until(step+": Last-Known-Good is not the Revision", func() bool {
			resp, err := n.Admin(ctx, admin.PathSnapshots)
			var v adminapi.Snapshots
			return err == nil && json.Unmarshal(resp.Body, &v) == nil && v.LastKnownGood != nil && *v.LastKnownGood == testDigest
		})
	}
	restart := func(step string) {
		t.Helper()
		if code, err := n.Stop(ctx); err != nil || code != ExitOK {
			t.Fatalf("%s: the Node exited %d, %v", step, code, err)
		}
		if err := n.Start(ctx); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
	holds("the boot", one, stock)

	// The file and its pin change together; the image is fetched once.
	if err := n.WritePinned(map[string][]byte{file: []byte(two)}); err != nil {
		t.Fatal(err)
	}
	r, err := n.Reload(ctx, bundle("/v2", two))
	if err != nil {
		t.Fatal(err)
	}
	serves("the changed file", r.TestDigest)
	holds("the changed file", two, stock)

	down.Store(true)
	asked := len(reg.Requests())
	restart("a restart while the registry is down")
	serves("a restart while the registry is down", r.TestDigest)
	if got := len(reg.Requests()); got != asked {
		t.Errorf("a restarted Node asked the registry %d times for an image it holds", got-asked)
	}

	// Without the file the source loads nothing: a successor gets it from the
	// cache with the holder's candidate, a restart with Last-Known-Good.
	if err := os.Remove(n.PinnedPath(file)); err != nil {
		t.Fatal(err)
	}
	p, err := n.Handover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := advancing(ctx, top, func() error { return n.WaitHolder(ctx, p) }); err != nil {
		t.Fatalf("the successor did not take the lock: %v", err)
	}
	serves("a handover without the file", r.TestDigest)
	restart("a restart without the file")
	serves("a restart without the file", r.TestDigest)
	if !logged(t, n, "is not beside bundle.yaml") {
		t.Error("the Node did not log that the source lacks the file")
	}

	// A cached file of other bytes activates nothing.
	if code, err := n.Stop(ctx); err != nil || code != ExitOK {
		t.Fatalf("the Node exited %d, %v", code, err)
	}
	if err := os.WriteFile(cached(two), []byte(descriptortest.Named("cart owt")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := n.Start(ctx); err != nil {
		t.Fatal(err)
	}
	until("a changed cache file is not refused", func() bool { return logged(t, n, "RZ-CFG-027") })
	if doc, status, err := n.Readyz(ctx); err != nil || status != http.StatusServiceUnavailable || doc.Revision != "" {
		t.Errorf("/readyz with a changed cache file = %d %+v, %v, want 503 without a Revision", status, doc, err)
	}
	if err := n.WritePinned(map[string][]byte{file: []byte(two)}); err != nil {
		t.Fatal(err)
	}
	serves("the file is back", r.TestDigest)
	holds("the file is back", two, stock)
	if code, err := n.Stop(ctx); err != nil || code != ExitOK {
		t.Errorf("the Node exited %d, %v", code, err)
	}
}
