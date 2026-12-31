// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package artifact

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// noLimit is the limit of a read that no test content passes.
const noLimit = 1 << 20

// imageOptions are the options of an image that holds pinned content: its
// types are free.
func imageOptions() pluginartifact.Options {
	return pluginartifact.Options{
		ArtifactType: "application/vnd.acme.descriptors", ConfigMediaType: signing.MediaTypeEmpty, LayerMediaType: "application/x-protobuf",
	}
}

// blobPath is the path of the blob of digest d in the cache under dir.
func blobPath(dir string, d revision.Digest) string {
	return filepath.Join(dir, filepath.FromSlash(CacheDir), "sha256", d.Hex())
}

// damage writes content as the cached blob of digest d under dir.
func damage(t *testing.T, dir string, d revision.Digest, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(blobPath(dir, d)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath(dir, d), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// codeIs reports whether err carries code, "" for none.
func codeIs(err error, code string) bool {
	got, _ := errcode.CodeOf(err)
	return err != nil && got == code
}

// TestPinnedImage covers a pinned image: its one layer is the content,
// whatever its types, and stays in the cache for a restart while the registry
// is down. A cached layer whose bytes changed is a miss, so it comes from the
// registry again or, while that is down, from nowhere.
func TestPinnedImage(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	ref, _ := g.pushPlugin(t, []byte("descriptors"), k, imageOptions())
	dir := t.TempDir()
	if got, err := newStore(t, dir, verifier(t, k), g).Pinned().Fetch(t.Context(), ref, noLimit); err != nil || string(got) != "descriptors" {
		t.Fatalf("Fetch = %q, %v", got, err)
	}
	g.down.Store(true)
	restarted := newStore(t, dir, verifier(t, k), g).Pinned()
	if got, err := restarted.Fetch(t.Context(), ref, noLimit); err != nil || string(got) != "descriptors" {
		t.Errorf("Fetch of a restarted Node while the registry is down = %q, %v, want the cached content", got, err)
	}
	layer := revision.Sum([]byte("descriptors"))
	damage(t, dir, layer, "descriptorz")
	if got, err := restarted.Fetch(t.Context(), ref, noLimit); !codeIs(err, "") {
		t.Errorf("Fetch of a changed cache file while the registry is down = %q, %v, want an error without a code", got, err)
	}
	g.down.Store(false)
	if got, err := restarted.Fetch(t.Context(), ref, noLimit); err != nil || string(got) != "descriptors" {
		t.Errorf("Fetch of a changed cache file = %q, %v, want the content of the registry", got, err)
	}
	if got, err := os.ReadFile(blobPath(dir, layer)); err != nil || string(got) != "descriptors" {
		t.Errorf("the changed cache file is %q, %v after a pull, want it repaired", got, err)
	}
}

// TestPinnedImageRefusals covers the images a Node does not take, each with
// its code: those are lasting, and only a registry that does not answer
// carries none (docs/architecture/02-configuration-model.md "Content pinned
// by digest"). Those whose signature does not pass say so under their code.
func TestPinnedImageRefusals(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	signed, d := g.pushPlugin(t, []byte("signed"), k, imageOptions())
	unsigned, _ := g.pushPlugin(t, []byte("unsigned"), nil, imageOptions())
	foreign, _ := g.pushPlugin(t, []byte("foreign"), signingtest.NewKey(t), imageOptions())
	changed, _ := g.pushPlugin(t, []byte("content"), k, imageOptions())
	g.s.Tamper(revision.Sum([]byte("content")).String(), []byte("CONTENT"))
	other, od := g.pushPlugin(t, []byte("manifest"), k, imageOptions())
	g.s.Tamper(od.String(), []byte(`{"schemaVersion":2}`))
	for _, tt := range []struct {
		name, ref, code string
		down, signature bool
	}{
		{name: "two layers", ref: g.push(t, "application/vnd.acme", k, rego("a", "1"), rego("b", "2")), code: hub.CodePinnedContent},
		{name: "unsigned", ref: unsigned, code: hub.CodePinnedContent, signature: true},
		{name: "signed by another key", ref: foreign, code: hub.CodePinnedContent, signature: true},
		{name: "a layer of other bytes", ref: changed, code: hub.CodePinnedDigest},
		{name: "a manifest of other bytes", ref: other, code: hub.CodePinnedDigest},
		{name: "not pinned", ref: g.s.Host() + "/acme/policies:1", code: hub.CodePinnedContent},
		{name: "a registry that does not answer", ref: signed, down: true},
		{name: "an image the registry does not hold", ref: g.s.Host() + "/acme/other@" + d.String()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g.down.Store(tt.down)
			s := newStore(t, t.TempDir(), verifier(t, k), g)
			if got, err := s.Pinned().Fetch(t.Context(), tt.ref, noLimit); !codeIs(err, tt.code) || hub.SignatureFailed(err) != tt.signature {
				t.Errorf("Fetch = %q, %v, want code %q and a failed signature %v", got, err, tt.code, tt.signature)
			}
		})
	}
	g.down.Store(false)
	cause := errors.New("pluginTrustPolicy holds an unknown member")
	s := newStore(t, t.TempDir(), verifier(t, k), g)
	s.Distrust(cause)
	if _, err := s.Pinned().Fetch(t.Context(), signed, noLimit); !codeIs(err, hub.CodePinnedContent) || !errors.Is(err, cause) || !hub.SignatureFailed(err) {
		t.Errorf("Fetch without a usable trust policy = %v, want RZ-CFG-063 with its cause, as a failed signature", err)
	}
	if got, err := newStore(t, t.TempDir(), nil, g).Pinned().Fetch(t.Context(), unsigned, noLimit); err != nil || string(got) != "unsigned" {
		t.Errorf("Fetch under a trust policy of mode off = %q, %v", got, err)
	}
}

// TestPinnedImageLimit covers an image of more bytes than the source limit
// leaves: RZ-CFG-001, from the registry and from the cache, which knows the size
// without asking a registry. One that fits is served from either place, with
// nothing left empty content too.
func TestPinnedImageLimit(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	full, _ := g.pushPlugin(t, []byte("descriptors"), k, imageOptions())
	empty, _ := g.pushPlugin(t, nil, k, imageOptions())
	src := newStore(t, t.TempDir(), verifier(t, k), g).Pinned()
	for _, from := range []string{"the registry", "the cache"} {
		for _, limit := range []int64{10, 0, -1} {
			if got, err := src.Fetch(t.Context(), full, limit); !codeIs(err, hub.CodePinnedLimit) {
				t.Errorf("Fetch of 11 bytes from %s with %d left = %q, %v, want RZ-CFG-001", from, limit, got, err)
			}
		}
		if got, err := src.Fetch(t.Context(), full, 11); err != nil || string(got) != "descriptors" {
			t.Errorf("Fetch of 11 bytes from %s with 11 left = %q, %v", from, got, err)
		}
		if got, err := src.Fetch(t.Context(), empty, 0); err != nil || len(got) != 0 {
			t.Errorf("Fetch of empty content from %s with 0 left = %q, %v", from, got, err)
		}
		g.down.Store(true)
	}
}

// pin records content as a file that a Revision pins, which the relay then
// serves, and returns its digest.
func (r *relayRig) pin(content string) revision.Digest {
	r.registry.PutBlob(relayref.Pinned, "application/octet-stream", []byte(content))
	return revision.Sum([]byte(content))
}

// TestPinnedFileThroughTheRelay covers a pinned file in Control mode: it
// comes through the relay once, over the Node's certificate, and from the
// cache afterwards, a restart during an outage included. A cache file whose
// bytes changed comes through the relay again, as does one of more bytes than
// the read takes.
func TestPinnedFileThroughTheRelay(t *testing.T) {
	r := newRelayRig(t)
	d := r.pin("type Query")
	dir := t.TempDir()
	src := r.store(t, dir, nil).Pinned()
	for range 2 {
		if got, err := src.Read(t.Context(), "shop.graphql", d, noLimit); err != nil || string(got) != "type Query" {
			t.Fatalf("Read = %q, %v", got, err)
		}
	}
	pulls := r.relay.Pulls()
	if len(pulls) != 1 || pulls[0].Node != r.node || pulls[0].Repository != relayref.Pinned || pulls[0].Kind != "blobs" || pulls[0].Digest != d.String() || pulls[0].UserAgent != "ruralzd/test" {
		t.Errorf("pulls = %+v, want the Node's own of the file, once", pulls)
	}
	r.control.Down()
	restarted := r.store(t, dir, nil).Pinned()
	if got, err := restarted.Read(t.Context(), "shop.graphql", d, noLimit); err != nil || string(got) != "type Query" {
		t.Errorf("Read of a restarted Node while Ruralz Control is down = %q, %v, want the cached file", got, err)
	}
	r.control.Up()
	for _, content := range []string{"type Quarz", strings.Repeat("x", 4096)} {
		damage(t, dir, d, content)
		if got, err := restarted.Read(t.Context(), "shop.graphql", d, 1024); err != nil || string(got) != "type Query" {
			t.Errorf("Read of a changed cache file = %q, %v, want the file of the relay", got, err)
		}
		if got, err := os.ReadFile(blobPath(dir, d)); err != nil || string(got) != "type Query" {
			t.Errorf("the changed cache file is %q, %v after a read, want it repaired", got, err)
		}
	}
}

// TestPinnedFileRelayFailures: what the relay answers that is not the file is
// RZ-CFG-027 and lasting, while a relay that does not answer, does not hold
// the file yet or does not know the Node carries no code, so the Node asks
// again (docs/architecture/05-wasm-plugin-system.md "OCI artifact"). A file
// that passes what is left of the source limit is that, from either place.
func TestPinnedFileRelayFailures(t *testing.T) {
	r := newRelayRig(t)
	held, changed := r.pin("type Query"), r.pin("type Mutation")
	r.registry.Tamper(changed.String(), []byte("type Subscribe"))
	missing := revision.Sum([]byte("not recorded"))
	for _, tt := range []struct {
		name      string
		transport func() *http.Transport // nil is the Node's own
		d         revision.Digest
		down      bool
		code      string
	}{
		{name: "other bytes", d: changed, code: hub.CodePinnedDigest},
		{name: "a file the relay does not serve", d: missing},
		{name: "a relay that does not answer", d: held, down: true},
		{name: "a Node without a certificate", d: held, transport: r.client(t, nil).Transport},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r.relay.SetDown(tt.down)
			defer r.relay.SetDown(false)
			dir := t.TempDir()
			src := r.store(t, dir, nil, func(c *Config) {
				if tt.transport != nil {
					c.Relay.Transport = tt.transport
				}
			}).Pinned()
			if got, err := src.Read(t.Context(), "shop.graphql", tt.d, noLimit); !codeIs(err, tt.code) || !strings.Contains(err.Error(), "relay") {
				t.Errorf("Read = %q, %v, want code %q and the relay named", got, err, tt.code)
			}
			if _, err := os.Stat(blobPath(dir, tt.d)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the cache holds a file that did not arrive: %v", err)
			}
		})
	}

	dir := t.TempDir()
	src := r.store(t, dir, nil).Pinned()
	for _, from := range []string{"the relay", "the cache"} {
		if got, err := src.Read(t.Context(), "shop.graphql", held, 9); !errors.Is(err, pinned.ErrLimit) {
			t.Errorf("Read of 10 bytes from %s with 9 left = %q, %v, want ErrLimit", from, got, err)
		}
		if _, err := src.Read(t.Context(), "shop.graphql", held, 10); err != nil {
			t.Errorf("Read of 10 bytes from %s with 10 left = %v", from, err)
		}
	}
	one, empty := r.pin("x"), r.pin("")
	if got, err := src.Read(t.Context(), "one", one, 0); !errors.Is(err, pinned.ErrLimit) {
		t.Errorf("Read of 1 byte with 0 left = %q, %v, want ErrLimit", got, err)
	}
	if got, err := src.Read(t.Context(), "empty", empty, 0); err != nil || len(got) != 0 {
		t.Errorf("Read of an empty file with 0 left = %q, %v", got, err)
	}
}

// TestPinnedFileWithoutARelay: in file mode the cache is the one place of the
// files that Last-Known-Good and a handover's candidate pin, so asking again
// finds none of these.
func TestPinnedFileWithoutARelay(t *testing.T) {
	d := revision.Sum([]byte("type Query"))
	for _, tt := range []struct {
		name  string
		cache func(t *testing.T, dir string)
		limit int64
		want  string
		code  string
		text  string
	}{
		{name: "there", cache: func(t *testing.T, dir string) { damage(t, dir, d, "type Query") }, limit: 10, want: "type Query"},
		{name: "not there", cache: func(*testing.T, string) {}, limit: 10, code: hub.CodePinnedContent, text: `file "a" is not in the artifact cache`},
		{
			name: "other bytes", cache: func(t *testing.T, dir string) { damage(t, dir, d, "type Quarz") }, limit: 10,
			code: hub.CodePinnedDigest, text: `file "a": the artifact cache holds other bytes`,
		},
		{
			name: "more bytes, and others", cache: func(t *testing.T, dir string) { damage(t, dir, d, "type Queries") }, limit: 10,
			code: hub.CodePinnedDigest, text: `file "a": the artifact cache holds other bytes`,
		},
		{
			name: "a directory", cache: func(t *testing.T, dir string) {
				if err := os.MkdirAll(blobPath(dir, d), 0o700); err != nil {
					t.Fatal(err)
				}
			}, limit: 10, code: hub.CodePinnedContent, text: `file "a" is no regular file in the artifact cache`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.cache(t, dir)
			s, err := New(Config{DataDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.Pinned().Read(t.Context(), "a", d, tt.limit)
			if tt.code == "" {
				if err != nil || string(got) != tt.want {
					t.Errorf("Read = %q, %v, want %q", got, err, tt.want)
				}
				return
			}
			if !codeIs(err, tt.code) || pinned.Describe(`file "a"`, err) != tt.text {
				t.Errorf("Read = %q, %v, want %s: %s", got, err, tt.code, tt.text)
			}
		})
	}
	dir := t.TempDir()
	damage(t, dir, d, "type Query")
	s, err := New(Config{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Pinned().Read(t.Context(), "a", d, 9); !errors.Is(err, pinned.ErrLimit) {
		t.Errorf("Read of the pinned bytes past the limit = %q, %v, want ErrLimit", got, err)
	}
}

// TestPinnedKey: pins of one digest are one file of the cache, whatever their
// paths.
func TestPinnedKey(t *testing.T) {
	a, b := revision.Sum([]byte("a")), revision.Sum([]byte("b"))
	if (Pinned{}).Key("x", a) != (Pinned{}).Key("y", a) || (Pinned{}).Key("x", a) == (Pinned{}).Key("x", b) {
		t.Error("Key tells files apart by something else than their digests")
	}
}

// TestKeep covers what an activation needs before lkg/ names its Revision:
// everything a restart needs, so that it needs no fetch: the pinned files and
// images, the Plugin and policy artifacts. A file, or a part of an artifact,
// that is not there or changed is put there again, and a cache that cannot take
// one says so.
func TestKeep(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	file := hub.PinnedFile{Digest: revision.Sum([]byte("type Query")), Path: "shop.graphql", Data: []byte("type Query")}
	image, id := g.pushPlugin(t, []byte("descriptors"), k, imageOptions())
	plugin, pd := g.pushPlugin(t, []byte("guest"), k, pluginartifact.Options{})
	policy := g.push(t, hub.ArtifactTypePolicy, k, rego("a.rego", "package a"), rego("b.rego", "package b"))
	ref, err := signing.ParseReference(policy)
	if err != nil {
		t.Fatal(err)
	}
	pins := pinned.Pins{Files: []hub.PinnedFile{file}, Images: []string{image}}
	dir := t.TempDir()
	s := newStore(t, dir, verifier(t, k), g)
	// held reads everything as a restart during an outage does.
	held := func(t *testing.T) {
		t.Helper()
		g.down.Store(true)
		defer g.down.Store(false)
		restarted := newStore(t, dir, verifier(t, k), g)
		if got, err := restarted.Pinned().Read(t.Context(), file.Path, file.Digest, noLimit); err != nil || string(got) != "type Query" {
			t.Errorf("the pinned file after a restart = %q, %v", got, err)
		}
		if got, err := restarted.Pinned().Fetch(t.Context(), image, noLimit); err != nil || string(got) != "descriptors" {
			t.Errorf("the pinned image after a restart = %q, %v", got, err)
		}
		if got, err := restarted.Plugins().Fetch(t.Context(), plugin, pd); err != nil || string(got) != "guest" {
			t.Errorf("the Plugin artifact after a restart = %q, %v", got, err)
		}
		if got, err := restarted.Fetch(t.Context(), policy); err != nil || len(got) != 2 || string(got[1].Data) != "package b" {
			t.Errorf("the policy artifact after a restart = %+v, %v", got, err)
		}
	}
	type loss struct {
		name string
		lose func(t *testing.T)
	}
	losses := []loss{
		{name: "nothing is there", lose: func(*testing.T) {}},
		{name: "the file changed", lose: func(t *testing.T) { damage(t, dir, file.Digest, "type Quarz") }},
	}
	for what, parts := range map[string]struct {
		manifest revision.Digest
		layer    string
	}{
		"image": {id, "descriptors"}, "Plugin artifact": {pd, "guest"}, "policy artifact": {ref.Digest, "package b"},
	} {
		losses = append(losses,
			loss{name: "a layer of the " + what + " changed", lose: func(t *testing.T) {
				damage(t, dir, revision.Sum([]byte(parts.layer)), strings.ToUpper(parts.layer))
			}},
			loss{name: "the manifest of the " + what + " is gone", lose: func(t *testing.T) {
				if err := os.Remove(blobPath(dir, parts.manifest)); err != nil {
					t.Fatal(err)
				}
			}},
			loss{name: "the signatures of the " + what + " are gone", lose: func(t *testing.T) {
				if err := os.Remove(blobPath(dir, parts.manifest) + signaturesSuffix); err != nil {
					t.Fatal(err)
				}
			}},
		)
	}
	for _, tt := range losses {
		t.Run(tt.name, func(t *testing.T) {
			tt.lose(t)
			if err := s.Keep(t.Context(), pins, []string{plugin}, []string{policy}); err != nil {
				t.Fatalf("Keep = %v", err)
			}
			held(t)
		})
	}

	g.down.Store(true)
	if err := s.Keep(t.Context(), pins, []string{plugin}, []string{policy}); err != nil {
		t.Errorf("Keep of what is there while the registry is down = %v", err)
	}
	g.down.Store(false)

	broken := hub.PinnedFile{Digest: file.Digest, Path: "shop.graphql", Data: []byte("type Quarz")}
	fresh := t.TempDir()
	if err := newStore(t, fresh, nil, g).Keep(t.Context(), pinned.Pins{Files: []hub.PinnedFile{broken}}, nil, nil); err == nil {
		t.Error("Keep wrote bytes that do not hash to their digest")
	}
	if _, err := os.Stat(blobPath(fresh, file.Digest)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the cache holds bytes that do not hash to their digest: %v", err)
	}

	full := t.TempDir()
	if err := os.WriteFile(filepath.Join(full, "cache"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unwritable := newStore(t, full, verifier(t, k), g)
	for _, tt := range []struct {
		name, ref         string
		pins              pinned.Pins
		plugins, policies []string
	}{
		{name: "pinned file", ref: file.Path, pins: pinned.Pins{Files: []hub.PinnedFile{file}}},
		{name: "pinned image", ref: image, pins: pinned.Pins{Images: []string{image}}},
		{name: "Plugin artifact", ref: plugin, plugins: []string{plugin}},
		{name: "policy artifact", ref: policy, policies: []string{policy}},
	} {
		if err := unwritable.Keep(t.Context(), tt.pins, tt.plugins, tt.policies); err == nil || !strings.Contains(err.Error(), "keep the "+tt.name) || !strings.Contains(err.Error(), tt.ref) {
			t.Errorf("Keep of a %s in a cache that takes nothing = %v, want an error that names it", tt.name, err)
		}
		if tt.name == "pinned file" {
			continue
		}
		g.down.Store(true)
		if err := newStore(t, t.TempDir(), verifier(t, k), g).Keep(t.Context(), tt.pins, tt.plugins, tt.policies); !codeIs(err, "") || !strings.Contains(err.Error(), tt.ref) {
			t.Errorf("Keep of a lost %s while the registry is down = %v, want an error that names it, without a code", tt.name, err)
		}
		g.down.Store(false)
	}
	// What the cache does not take serves all the same.
	if got, err := unwritable.Pinned().Fetch(t.Context(), image, noLimit); err != nil || string(got) != "descriptors" {
		t.Errorf("Fetch of an image with a cache that takes nothing = %q, %v, want the content", got, err)
	}
	if got, err := unwritable.Plugins().Fetch(t.Context(), plugin, pd); err != nil || string(got) != "guest" {
		t.Errorf("Fetch of a Plugin with a cache that takes nothing = %q, %v, want the guest", got, err)
	}
	if got, err := unwritable.Fetch(t.Context(), policy); err != nil || len(got) != 2 {
		t.Errorf("Fetch of a policy artifact with a cache that takes nothing = %+v, %v, want its layers", got, err)
	}
}

// TestRetainPinned: Retain keeps the blob of each digest that names a pinned
// file and every part of a pinned image, those of Config.Kept included, and
// drops the others.
func TestRetainPinned(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	file := func(content string) hub.PinnedFile {
		return hub.PinnedFile{Digest: revision.Sum([]byte(content)), Path: content, Data: []byte(content)}
	}
	active, kept, old := file("active"), file("kept"), file("old")
	image, _ := g.pushPlugin(t, []byte("active image"), k, imageOptions())
	oldImage, _ := g.pushPlugin(t, []byte("old image"), k, imageOptions())
	s, err := New(Config{
		DataDir: t.TempDir(), Verifier: verifier(t, k), Registry: g.options(),
		Kept: func() []string { return []string{kept.Digest.String()} },
	})
	if err != nil {
		t.Fatal(err)
	}
	src := s.Pinned()
	if err := s.Keep(t.Context(), pinned.Pins{Files: []hub.PinnedFile{active, kept, old}, Images: []string{image, oldImage}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	s.Retain(context.Background(), []string{active.Digest.String(), image})
	g.down.Store(true)
	for _, tt := range []struct {
		f    hub.PinnedFile
		held bool
	}{{active, true}, {kept, true}, {old, false}} {
		if _, err := src.Read(t.Context(), tt.f.Path, tt.f.Digest, noLimit); (err == nil) != tt.held {
			t.Errorf("the %s file after Retain: %v, want it held: %v", tt.f.Path, err, tt.held)
		}
	}
	for ref, held := range map[string]bool{image: true, oldImage: false} {
		if _, err := src.Fetch(t.Context(), ref, noLimit); (err == nil) != held {
			t.Errorf("image %s after Retain: %v, want it held: %v", ref, err, held)
		}
	}
}
