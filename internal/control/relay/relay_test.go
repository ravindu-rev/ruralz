// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

func TestNodePullsAnArtifactAndItsSignatureThroughTheRelay(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	h.store.record("prod", "one", ref)

	got, err := h.pull(h.node(h.relay, ref), ref)
	if err != nil || got != "module" {
		t.Fatalf("pull = %q, %v, want the module", got, err)
	}
	// A second Node's pull ends at the relay: the registry sees nothing.
	before := len(h.upstream.Requests())
	if got, err := h.pull(h.node(h.relay, ref), ref); err != nil || got != "module" {
		t.Fatalf("second pull = %q, %v, want the module", got, err)
	}
	if n := len(h.upstream.Requests()); n != before {
		t.Errorf("the second pull made %d requests to the registry, want 0", n-before)
	}
}

// TestSignaturesStayTheNodesCheck serves an unsigned artifact and one
// signed by another key: the relay checks no signature, the Node refuses
// both.
func TestSignaturesStayTheNodesCheck(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", false)
	h.store.record("prod", "one", ref)
	repo := h.node(h.relay, ref)
	if _, err := h.pull(repo, ref); codeIs(err) != signing.CodeSignature {
		t.Errorf("pull of an unsigned artifact = %v, want %s", err, signing.CodeSignature)
	}
	if raw, err := repo.FetchManifest(t.Context(), signing.Descriptor{Digest: digestOf(t, ref)}); err != nil || len(raw) == 0 {
		t.Errorf("the relay withheld an unsigned artifact: %v", err)
	}
}

// codeIs returns the RZ code of err, "" for none.
func codeIs(err error) string {
	code, _ := errcode.CodeOf(err)
	return code
}

func TestOnlyTheArtifactsOfTheNodesEnvironmentAreServed(t *testing.T) {
	h := newHarness(t)
	prod, staging := h.plugin("prod module", true), h.plugin("staging module", true)
	// Neither Environment names this one, which its repository holds too.
	other := h.plugin("other module", true)
	h.store.record("prod", "one", prod)
	h.store.record("staging", "one", staging)

	for _, tc := range []struct {
		environment, ref string
		want             int
	}{
		{"prod", prod, http.StatusOK},
		{"prod", staging, http.StatusNotFound},
		{"prod", other, http.StatusNotFound},
		{"staging", staging, http.StatusOK},
		{"staging", prod, http.StatusNotFound},
		{"dev", prod, http.StatusNotFound},
	} {
		h.in(tc.environment)
		for kind, d := range map[string]revision.Digest{"manifests": digestOf(t, tc.ref), "blobs": h.layerOf(tc.ref)} {
			resp := do(t, h.relay, http.MethodGet, h.path(kind, d))
			if b := resp.body; resp.StatusCode != tc.want {
				t.Errorf("a Node of %s asks for %s %s: %d %s, want %d", tc.environment, kind, tc.ref, resp.StatusCode, b, tc.want)
			}
		}
	}
	// What no Revision names never makes the relay fetch it.
	for _, d := range []revision.Digest{digestOf(t, other), h.layerOf(other)} {
		if n := h.asked(d.String()); n != 0 {
			t.Errorf("the relay asked the registry %d times for %s, which no Revision names", n, d)
		}
	}
}

func TestARequestNeedsAnEnrolledNode(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	h.store.record("prod", "one", ref)
	path := h.path("manifests", digestOf(t, ref))
	before := len(h.upstream.Requests())

	w := httptest.NewRecorder()
	h.relay.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	if b := w.Body.String(); w.Code != http.StatusUnauthorized || !strings.Contains(b, "UNAUTHORIZED") || !strings.Contains(b, controlstream.CodeIdentity) {
		t.Errorf("without a certificate: %d %s, want 401 UNAUTHORIZED with %s", w.Code, b, controlstream.CodeIdentity)
	}
	revoked := errcode.Errorf(controlstream.CodeIdentity, "the Node is revoked")
	h.revoked.Store(&revoked)
	for _, p := range []string{path, Prefix} {
		resp := do(t, h.relay, http.MethodGet, p)
		if b := resp.body; resp.StatusCode != http.StatusUnauthorized || !strings.Contains(b, controlstream.CodeIdentity) {
			t.Errorf("a revoked Node asks for %s: %d %s, want 401 with %s", p, resp.StatusCode, b, controlstream.CodeIdentity)
		}
	}
	// Of a Node that it cannot judge the replica or relay says so, and the Node's
	// pull is tried again.
	for _, cannot := range []error{errcode.Errorf(controlstream.CodeNoLeader, "this regional relay does not serve Cluster other"), errors.New("its record does not decode")} {
		h.revoked.Store(&cannot)
		for _, p := range []string{path, Prefix} {
			resp := do(t, h.relay, http.MethodGet, p)
			if b := resp.body; resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(b, `"UNAVAILABLE"`) || !strings.Contains(b, cannot.Error()) {
				t.Errorf("a Node asks for %s that cannot be judged: %d %s, want 503 UNAVAILABLE with %q", p, resp.StatusCode, b, cannot)
			}
		}
	}
	if n := len(h.upstream.Requests()); n != before {
		t.Errorf("refused requests made the relay ask the registry %d times", n-before)
	}
	h.revoked.Store(nil)
	if resp := do(t, h.relay, http.MethodGet, Prefix); resp.StatusCode != http.StatusOK || resp.body != "{}" {
		t.Errorf("the base path = %d, want 200 {}", resp.StatusCode)
	}
}

// TestFailuresKeepTheirMeaning gives the Node's pull the error a pull from
// the registry itself would end with: content that is wrong or too large
// fails for good, all else is worth another try.
func TestFailuresKeepTheirMeaning(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(h *harness, ref string)
		want   error
		code   string
		text   string
	}{
		{"not in the allowlist", func(h *harness, _ string) { h.allowed.Store(false) }, signing.ErrDenied, "", "is not in registries[]"},
		{"registry down", func(h *harness, _ string) { h.down.Store(true) }, signing.ErrUnavailable, "", ""},
		{"credentials refused", func(h *harness, _ string) { h.status(http.StatusForbidden) }, signing.ErrDenied, "", ""},
		{"gone from the registry", func(h *harness, _ string) { h.status(http.StatusNotFound) }, signing.ErrNotFound, "", ""},
		{
			"other manifest under the digest", func(h *harness, ref string) { h.upstream.Tamper(digestOf(h.t, ref).String(), []byte("{}")) },
			signing.ErrMismatch, signing.CodeArtifact, "DIGEST_INVALID",
		},
		{
			"other binary under the digest", func(h *harness, ref string) { h.upstream.Tamper(h.layerOf(ref).String(), []byte("modulE")) },
			signing.ErrMismatch, signing.CodeArtifact, "DIGEST_INVALID",
		},
		{"manifest past the limit", func(h *harness, ref string) {
			h.upstream.Tamper(digestOf(h.t, ref).String(), make([]byte, signing.MaxManifestBytes+1))
		}, signing.ErrTooLarge, signing.CodeArtifact, "SIZE_INVALID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ref := h.plugin("module", true)
			h.store.record("prod", "one", ref)
			tc.damage(h, ref)
			_, err := h.pull(h.node(h.relay, ref), ref)
			if !errors.Is(err, tc.want) || codeIs(err) != tc.code || !strings.Contains(err.Error(), tc.text) {
				t.Errorf("pull = %v, want %v with code %q and %q", err, tc.want, tc.code, tc.text)
			}
		})
	}
}

// status makes the registry answer every request with status.
func (h *harness) status(status int) {
	h.answer(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(status)
		return true
	})
}

func TestAFailedFetchIsHeld(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	h.store.record("prod", "one", ref)
	d := digestOf(t, ref)
	h.down.Store(true)
	ask := func() int { return do(t, h.relay, http.MethodGet, h.path("manifests", d)).StatusCode }

	before := h.asked(d.String())
	for range 3 {
		if got := ask(); got != http.StatusServiceUnavailable {
			t.Fatalf("registry down: %d, want 503", got)
		}
	}
	if n := h.asked(d.String()) - before; n != 1 {
		t.Errorf("three requests within the hold asked the registry %d times, want once", n)
	}
	h.down.Store(false)
	h.clk.Advance(FailureHold - time.Nanosecond)
	if got := ask(); got != http.StatusServiceUnavailable {
		t.Errorf("before the hold passed: %d, want 503", got)
	}
	h.clk.Advance(time.Nanosecond)
	if got := ask(); got != http.StatusOK {
		t.Errorf("after the hold: %d, want 200", got)
	}
}

func TestConcurrentPullsFetchAnObjectOnce(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	h.store.record("prod", "one", ref)
	d := digestOf(t, ref)
	release, entered := make(chan struct{}), make(chan struct{}, 1)
	h.answer(func(http.ResponseWriter, *http.Request) bool {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return false
	})
	before := h.asked(d.String())
	// The first Node to ask leaves before the registry answers; the others
	// still get what it asked for.
	leaving, leave := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	left := make(chan error, 1)
	wg.Go(func() {
		f, err := h.relay.open(leaving, h.relay.artifact(mustRef(t, ref)), object{kind: kindManifest, desc: signing.Descriptor{Digest: d}, limit: signing.MaxManifestBytes})
		if err == nil {
			_ = f.Close()
		}
		left <- err
	})
	wait(t, "the first registry request", entered)
	var served atomic.Int32
	for range 8 {
		wg.Go(func() {
			if do(t, h.relay, http.MethodGet, h.path("manifests", d)).StatusCode == http.StatusOK {
				served.Add(1)
			}
		})
	}
	leave()
	if err := <-left; !errors.Is(err, context.Canceled) {
		t.Errorf("the Node that left got %v, want context.Canceled", err)
	}
	close(release)
	wg.Wait()
	if n := h.asked(d.String()) - before; served.Load() != 8 || n != 1 {
		t.Errorf("%d of 8 Nodes served by %d registry requests, want 8 by 1", served.Load(), n)
	}
}

// wait waits for ch to be ready.
func wait(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatalf("still waiting for %s", what)
	}
}

func mustRef(t *testing.T, s string) signing.Reference {
	t.Helper()
	ref, err := signing.ParseReference(s)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestRegistryRequestsAreBounded(t *testing.T) {
	h := newHarness(t)
	const artifacts = MaxFetches + 4
	var refs []string
	for i := range artifacts {
		refs = append(refs, h.plugin(fmt.Sprintf("module %d", i), false))
	}
	h.store.record("prod", "one", refs...)
	var in, most atomic.Int32
	full, release := make(chan struct{}, artifacts), make(chan struct{})
	h.answer(func(http.ResponseWriter, *http.Request) bool {
		n := in.Add(1)
		defer in.Add(-1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		full <- struct{}{}
		<-release
		return false
	})
	var wg sync.WaitGroup
	for _, ref := range refs {
		wg.Go(func() {
			if got := do(t, h.relay, http.MethodGet, h.path("manifests", digestOf(t, ref))).StatusCode; got != http.StatusOK {
				t.Errorf("pull of %s = %d, want 200", ref, got)
			}
		})
	}
	for range MaxFetches {
		wait(t, "a registry request", full)
	}
	close(release)
	wg.Wait()
	if got := most.Load(); got != MaxFetches {
		t.Errorf("%d registry requests at once, want %d", got, MaxFetches)
	}
}

func TestASignatureAttachedLaterIsServed(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", false)
	h.store.record("prod", "one", ref)
	repo := h.node(h.relay, ref)
	if _, err := h.pull(repo, ref); codeIs(err) != signing.CodeSignature {
		t.Fatalf("pull of an unsigned artifact = %v", err)
	}
	h.sign(ref)
	h.clk.Advance(ListingAge - time.Nanosecond)
	if _, err := h.pull(repo, ref); codeIs(err) != signing.CodeSignature {
		t.Errorf("within the listing's age: %v, want the listing before the signature", err)
	}
	h.clk.Advance(time.Nanosecond)
	if got, err := h.pull(repo, ref); err != nil || got != "module" {
		t.Errorf("after it: %q, %v, want the module", got, err)
	}
	// A registry that is down leaves the last listing in force.
	h.down.Store(true)
	h.clk.Advance(2 * ListingAge)
	if got, err := h.pull(repo, ref); err != nil || got != "module" {
		t.Errorf("with the registry down: %q, %v, want the module", got, err)
	}
}

// TestReferrersOfAnUnknownArtifactAreUnavailable keeps a client from
// reading "no signatures" out of a replica that lags the one that recorded
// the Revision: oras-go takes a 404 and an empty list for an unsigned
// artifact.
func TestReferrersOfAnUnknownArtifactAreUnavailable(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	repo := h.node(h.relay, ref)
	subject := signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: digestOf(t, ref)}
	if list, err := repo.Referrers(t.Context(), subject, signing.MediaTypeSigstoreBundle, signing.MaxSignatures); !errors.Is(err, signing.ErrUnavailable) {
		t.Errorf("referrers before the Revision is recorded = %v, %v, want ErrUnavailable", list, err)
	}
	h.store.record("prod", "one", ref)
	if list, err := repo.Referrers(t.Context(), subject, signing.MediaTypeSigstoreBundle, signing.MaxSignatures); err != nil || len(list) != 1 {
		t.Errorf("referrers after it = %v, %v, want one", list, err)
	}
	// The same holds when the registry lost the artifact.
	h.store.record("prod", "two", h.upstream.Host()+"/"+repository+"@"+revision.Sum([]byte("lost")).String())
	subject.Digest = revision.Sum([]byte("lost"))
	if list, err := repo.Referrers(t.Context(), subject, signing.MediaTypeSigstoreBundle, signing.MaxSignatures); !errors.Is(err, signing.ErrUnavailable) {
		t.Errorf("referrers of an artifact the registry lost = %v, %v, want ErrUnavailable", list, err)
	}
}

// TestAnotherReplicaServesTheRestOfAPull asks a replica that served none
// of a pull's earlier requests for each object of it: the artifact's
// binary, a signature's manifest and its bundle.
func TestAnotherReplicaServesTheRestOfAPull(t *testing.T) {
	h := newHarness(t)
	older, newer := h.plugin("older", true), h.plugin("newer", true)
	h.store.record("prod", "one", older)
	h.store.record("prod", "two", newer)
	for _, ref := range []string{newer, older} {
		manifests, bundles := h.signaturesOf(ref)
		for _, o := range []struct {
			kind string
			d    revision.Digest
		}{{"blobs", h.layerOf(ref)}, {"manifests", manifests[0]}, {"blobs", bundles[0]}} {
			h.dir = t.TempDir()
			resp := do(t, h.start(), http.MethodGet, h.path(o.kind, o.d))
			b := resp.body
			if resp.StatusCode != http.StatusOK || revision.Sum([]byte(b)) != o.d {
				t.Errorf("%s %s of %s = %d %s, want the object", o.kind, o.d, ref, resp.StatusCode, b)
			}
		}
	}
	// One artifact the registry cannot give hides none of another.
	h.answer(func(w http.ResponseWriter, req *http.Request) bool {
		if !strings.HasSuffix(req.URL.Path, digestOf(t, newer).String()) {
			return false
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	})
	h.dir = t.TempDir()
	r := h.start()
	if resp := do(t, r, http.MethodGet, h.path("blobs", h.layerOf(older))); resp.StatusCode != http.StatusOK || resp.body != "older" {
		t.Errorf("the older binary with the newer artifact unavailable = %d, want 200", resp.StatusCode)
	}
	// An object that may belong to it is not unknown.
	if resp := do(t, r, http.MethodGet, h.path("blobs", h.layerOf(newer))); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("the newer binary = %d, want 503", resp.StatusCode)
	}
}

func TestTheCacheOutlivesTheProcess(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	h.store.record("prod", "one", ref)
	if _, err := h.pull(h.node(h.relay, ref), ref); err != nil {
		t.Fatal(err)
	}
	h.relay.stop()
	file := filepath.Join(h.dir, contentDir, h.layerOf(ref).Hex())
	half := filepath.Join(h.dir, contentDir, tempPrefix+"half")
	if err := os.WriteFile(half, []byte("mod"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.down.Store(true)
	next := h.start()
	if _, err := os.Stat(half); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a half-written file is still there: %v", err)
	}
	if got, err := h.pull(h.node(next, ref), ref); err != nil || got != "module" {
		t.Errorf("pull from the cache with the registry down = %q, %v, want the module", got, err)
	}

	// A file that no longer hashes to its name is fetched again, both one
	// found so at the first use and one cut while the relay runs.
	for _, tc := range []struct {
		name string
		stop bool
	}{{"changed while stopped", true}, {"cut while running", false}} {
		h.down.Store(false)
		if tc.stop {
			next.stop()
		}
		if err := os.WriteFile(file, []byte("modulE"[:5]), 0o600); err != nil {
			t.Fatal(err)
		}
		if tc.stop {
			next = h.start()
		}
		h.clk.Advance(FailureHold)
		if got, err := h.pull(h.node(next, ref), ref); err != nil || got != "module" {
			t.Errorf("%s: pull = %q, %v, want the module", tc.name, got, err)
		}
	}
}

func TestEviction(t *testing.T) {
	h := newHarness(t)
	// Two artifacts share the config blob; each has its own binary.
	gone, kept := h.plugin("gone", true), h.plugin("kept", true)
	first := h.store.record("prod", "one", gone)
	h.store.record("staging", "one", kept)
	pull := func(environment, ref string) {
		t.Helper()
		h.in(environment)
		if _, err := h.pull(h.node(h.relay, ref), ref); err != nil {
			t.Fatal(err)
		}
	}
	pull("prod", gone)
	pull("staging", kept)
	files := func() []string {
		t.Helper()
		var out []string
		for _, dir := range []string{contentDir, listingsDir} {
			entries, err := os.ReadDir(filepath.Join(h.dir, dir))
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				out = append(out, e.Name())
			}
		}
		slices.Sort(out)
		return out
	}
	objects := func(ref string) []string {
		manifests, bundles := h.signaturesOf(ref)
		return []string{digestOf(t, ref).Hex(), h.layerOf(ref).Hex(), manifests[0].Hex(), bundles[0].Hex(), listingFile(ref)}
	}
	if got, want := files(), slices.Sorted(slices.Values(append(objects(gone), objects(kept)...))); !slices.Equal(got, want) {
		t.Fatalf("the cache holds %v, want %v", got, want)
	}

	run, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); h.relay.Run(run) }()
	defer func() { stop(); <-done }()
	h.store.retire("prod", first)
	await(t, "the retired Revision's artifact is evicted", func() bool {
		return slices.Equal(files(), slices.Sorted(slices.Values(objects(kept))))
	})
	size := int64(0)
	for _, name := range files() {
		if name == listingFile(kept) {
			continue
		}
		info, err := os.Stat(filepath.Join(h.dir, contentDir, name))
		if err != nil {
			t.Fatal(err)
		}
		size += info.Size()
	}
	await(t, "the cache's size follows", func() bool { return h.relay.cache.bytes() == size })
	pull("staging", kept)
	h.in("prod")
	if got := do(t, h.relay, http.MethodGet, h.path("manifests", digestOf(t, gone))).StatusCode; got != http.StatusNotFound {
		t.Errorf("an evicted artifact = %d, want 404", got)
	}

	// The hourly sweep takes what a fetch that outlived its Revision left.
	stray := filepath.Join(h.dir, contentDir, revision.Sum([]byte("stray")).Hex())
	if err := os.WriteFile(stray, []byte("stray"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.clk.BlockUntil(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(SweepInterval)
	await(t, "the stray file is swept", func() bool { _, err := os.Stat(stray); return errors.Is(err, os.ErrNotExist) })
}

// await polls cond, which another goroutine makes true.
func await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("still waiting: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAnUnreadableRecordStopsEviction(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	h.store.record("prod", "one", ref)
	if _, err := h.pull(h.node(h.relay, ref), ref); err != nil {
		t.Fatal(err)
	}
	for name, meta := range map[string]string{
		"no JSON":        `x`,
		"no digest":      `{"artifacts":["ghcr.io/acme/geo:1"]}`,
		"no reference":   `{"artifacts":["geo"]}`,
		"a bad registry": `{"artifacts":["a_b/geo@` + digestOf(t, ref).String() + `"]}`,
	} {
		rec := controlstore.RevisionRecord{Environment: "prod", Digest: controlstore.Sum([]byte(name)), Meta: []byte(meta)}
		h.store.apply(controlstore.RecordRevision{Revision: rec})
		if err := h.relay.evict(); err == nil {
			t.Errorf("%s: evict succeeded, want the record's error", name)
		}
	}
	if !h.relay.cache.check(h.layerOf(ref)) {
		t.Error("the cache lost an artifact that a readable Revision names")
	}
	// The other Revisions' artifacts are still served.
	if got := do(t, h.relay, http.MethodGet, h.path("blobs", h.layerOf(ref))).StatusCode; got != http.StatusOK {
		t.Errorf("an artifact of a readable Revision = %d, want 200", got)
	}
}

func TestPullAPI(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	h.store.record("prod", "one", ref)
	d, layer := digestOf(t, ref), h.layerOf(ref)
	unknown := revision.Sum([]byte("unknown"))
	type want struct {
		status int
		code   string
		body   string
		header map[string]string
	}
	for _, tc := range []struct {
		name, method, path string
		header             []string
		want               want
	}{
		{"base", http.MethodGet, Prefix, nil, want{status: 200, body: "{}", header: map[string]string{"Docker-Distribution-Api-Version": "registry/2.0"}}},
		{"manifest", http.MethodGet, h.path("manifests", d), nil, want{status: 200, header: map[string]string{
			"Content-Type": signing.MediaTypeImageManifest, "Docker-Content-Digest": d.String(), "X-Content-Type-Options": "nosniff",
		}}},
		{"head of a manifest", http.MethodHead, h.path("manifests", d), nil, want{status: 200, header: map[string]string{"Docker-Content-Digest": d.String()}}},
		{"blob", http.MethodGet, h.path("blobs", layer), nil, want{status: 200, body: "module", header: map[string]string{
			"Content-Type": "application/octet-stream", "Content-Length": "6", "Accept-Ranges": "bytes",
		}}},
		{"head of a blob", http.MethodHead, h.path("blobs", layer), nil, want{status: 200, header: map[string]string{"Content-Length": "6"}}},
		{"range of a blob", http.MethodGet, h.path("blobs", layer), []string{"Range", "bytes=3-"}, want{status: 206, body: "ule"}},
		{"unchanged blob", http.MethodGet, h.path("blobs", layer), []string{"If-None-Match", `"` + layer.String() + `"`}, want{status: 304}},
		{"unknown blob", http.MethodGet, h.path("blobs", unknown), nil, want{status: 404, code: "BLOB_UNKNOWN"}},
		{"unknown manifest", http.MethodGet, h.path("manifests", unknown), nil, want{status: 404, code: "MANIFEST_UNKNOWN"}},
		{"unknown repository", http.MethodGet, Prefix + "ghcr.io/acme/geo/manifests/" + d.String(), nil, want{status: 404, code: "NAME_UNKNOWN"}},
		{"manifest by tag", http.MethodGet, strings.TrimSuffix(h.path("manifests", d), d.String()) + "1.0", nil, want{status: 404, code: "MANIFEST_UNKNOWN"}},
		{"blob by another algorithm", http.MethodGet, strings.TrimSuffix(h.path("blobs", d), d.String()) + "sha512:00", nil, want{status: 400, code: "DIGEST_INVALID"}},
		{"referrers without a digest", http.MethodGet, strings.TrimSuffix(h.path("referrers", d), d.String()) + "x", nil, want{status: 400, code: "DIGEST_INVALID"}},
		{"referrers of another type", http.MethodGet, h.path("referrers", d) + "?artifactType=application/x", nil, want{
			status: 200, body: `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`,
			header: map[string]string{"Oci-Filters-Applied": "artifactType", "Content-Type": signing.MediaTypeImageIndex},
		}},
		{"tags", http.MethodGet, strings.TrimSuffix(h.path("manifests", d), "manifests/"+d.String()) + "tags/list", nil, want{status: 404, code: "UNSUPPORTED"}},
		{"no object", http.MethodGet, Prefix + "geo", nil, want{status: 404, code: "UNSUPPORTED"}},
		{"no repository", http.MethodGet, Prefix + "manifests/" + d.String(), nil, want{status: 404, code: "UNSUPPORTED"}},
		{"no digest", http.MethodGet, Prefix + "geo/manifests/", nil, want{status: 404, code: "UNSUPPORTED"}},
		{"push", http.MethodPut, h.path("manifests", d), nil, want{status: 405, code: "UNSUPPORTED", header: map[string]string{"Allow": "GET, HEAD"}}},
		{"upload", http.MethodPost, h.path("blobs", d), nil, want{status: 405, code: "UNSUPPORTED"}},
		{"delete", http.MethodDelete, h.path("manifests", d), nil, want{status: 405, code: "UNSUPPORTED"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := do(t, h.relay, tc.method, tc.path, tc.header...)
			b := resp.body
			if resp.StatusCode != tc.want.status {
				t.Fatalf("status = %d %s, want %d", resp.StatusCode, b, tc.want.status)
			}
			if tc.want.body != "" && b != tc.want.body {
				t.Errorf("body = %s, want %s", b, tc.want.body)
			}
			if tc.want.code != "" {
				var e struct {
					Errors []struct{ Code, Message string }
				}
				if err := json.Unmarshal([]byte(b), &e); err != nil || len(e.Errors) != 1 || e.Errors[0].Code != tc.want.code || e.Errors[0].Message == "" {
					t.Errorf("body = %s, want one %s error with a message", b, tc.want.code)
				}
			}
			for k, v := range tc.want.header {
				if got := resp.Header.Get(k); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
		})
	}
}

// TestBasePathSaysWhetherAStreamWouldStay: the base path answers a Node that
// asks before it changes its address with 503 while the replica would keep no
// stream, which ends no pull; a Node the replica refuses learns that first.
func TestBasePathSaysWhetherAStreamWouldStay(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	h.store.record("prod", "one", ref)
	blob := h.path("blobs", h.layerOf(ref))
	check := func(when string, base, pull int) {
		t.Helper()
		got := do(t, h.relay, http.MethodGet, Prefix)
		if got.StatusCode != base {
			t.Errorf("%s the base path answers %d %s, want %d", when, got.StatusCode, got.body, base)
		}
		if base == http.StatusServiceUnavailable && (!strings.Contains(got.body, `"UNAVAILABLE"`) || !strings.Contains(got.body, "no leader")) {
			t.Errorf("%s the base path answers %s, want UNAVAILABLE and why", when, got.body)
		}
		if got := do(t, h.relay, http.MethodGet, blob); got.StatusCode != pull {
			t.Errorf("%s a pull answers %d %s, want %d", when, got.StatusCode, got.body, pull)
		}
	}
	check("while it serves", http.StatusOK, http.StatusOK)
	stale := errors.New("the replica heard no leader for too long")
	h.unserving.Store(&stale)
	check("while it would keep no stream", http.StatusServiceUnavailable, http.StatusOK)
	revoked := errcode.Errorf(controlstream.CodeIdentity, "the Node is revoked")
	h.revoked.Store(&revoked)
	check("for a revoked Node", http.StatusUnauthorized, http.StatusUnauthorized)
	h.revoked.Store(nil)
	h.unserving.Store(nil)
	check("once it serves again", http.StatusOK, http.StatusOK)

	h.relay.o.Serving = nil
	check("of a replica that always serves", http.StatusOK, http.StatusOK)
}

// TestRoute covers repositories with components that are the API's own
// words.
func TestRoute(t *testing.T) {
	for _, tc := range []struct {
		path, repository string
		k                kind
		arg              string
		ok               bool
	}{
		{"/v2/", "", 0, "", true},
		{"/v2/ghcr.io/acme/blobs/manifests/x", "ghcr.io/acme/blobs", kindManifest, "x", true},
		{"/v2/ghcr.io/referrers/blobs/x", "ghcr.io/referrers", kindBlob, "x", true},
		{"/v2/a/referrers/x", "a", kindReferrers, "x", true},
		{"/v2/a/tags/list", "", 0, "", false},
		{"/v2//manifests/x", "", 0, "", false},
		{"/v2/manifests/x", "", 0, "", false},
		{"/v2/a", "", 0, "", false},
		{"/v1/", "", 0, "", false},
	} {
		repository, k, arg, ok := route(tc.path)
		if repository != tc.repository || k != tc.k || arg != tc.arg || ok != tc.ok {
			t.Errorf("route(%q) = %q, %d, %q, %v, want %q, %d, %q, %v", tc.path, repository, k, arg, ok, tc.repository, tc.k, tc.arg, tc.ok)
		}
	}
}

func TestSeries(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	h.store.record("prod", "one", ref)
	if _, err := h.pull(h.node(h.relay, ref), ref); err != nil {
		t.Fatal(err)
	}
	do(t, h.relay, http.MethodGet, h.path("blobs", revision.Sum([]byte("x"))))
	h.allowed.Store(false)
	lost := h.plugin("lost", true)
	h.store.record("prod", "two", lost)
	do(t, h.relay, http.MethodGet, h.path("manifests", digestOf(t, lost)))

	got := h.meter.values()
	want := map[string]int64{
		"ruralz_control_relay_requests_total manifest served":  2,
		"ruralz_control_relay_requests_total blob served":      2,
		"ruralz_control_relay_requests_total referrers served": 1,
		"ruralz_control_relay_requests_total blob refused":     1,
		"ruralz_control_relay_requests_total manifest refused": 1,
		"ruralz_control_relay_fetches_total manifest fetched":  2,
		"ruralz_control_relay_fetches_total blob fetched":      2,
		"ruralz_control_relay_fetches_total referrers fetched": 1,
		"ruralz_control_relay_fetches_total manifest denied":   1,
		catalog.ControlRelayCacheBytes:                         h.relay.cache.bytes(),
	}
	if len(got) != len(want) {
		t.Errorf("series = %v, want %v", got, want)
	}
	for name, n := range want {
		if got[name] != n || n == 0 {
			t.Errorf("%s = %d, want %d", name, got[name], n)
		}
	}
}

func TestAStoppedRelayFetchesNothing(t *testing.T) {
	h := newHarness(t)
	ref := h.plugin("module", true)
	h.store.record("prod", "one", ref)
	entered := make(chan struct{}, 1)
	h.answer(func(_ http.ResponseWriter, req *http.Request) bool {
		entered <- struct{}{}
		<-req.Context().Done()
		return true
	})
	run, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() { defer close(ended); h.relay.Run(run) }()
	got := make(chan int, 1)
	go func() { got <- do(t, h.relay, http.MethodGet, h.path("manifests", digestOf(t, ref))).StatusCode }()
	wait(t, "the registry request", entered)
	stop()
	wait(t, "the end of Run", ended)
	if status := <-got; status != http.StatusServiceUnavailable {
		t.Errorf("a pull the relay's end cut = %d, want 503", status)
	}
	h.answer(nil)
	h.clk.Advance(FailureHold)
	before := len(h.upstream.Requests())
	if status := do(t, h.relay, http.MethodGet, h.path("manifests", digestOf(t, ref))).StatusCode; status != http.StatusServiceUnavailable {
		t.Errorf("a pull after the relay's end = %d, want 503", status)
	}
	if n := len(h.upstream.Requests()); n != before {
		t.Error("the stopped relay asked the registry")
	}
}

func TestNewNeedsItsOptions(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("New without options succeeded")
	}
	h := newHarness(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	o := h.relay.o
	o.Dir = file
	if _, err := New(o); err == nil {
		t.Error("New over a file succeeded")
	}
}
