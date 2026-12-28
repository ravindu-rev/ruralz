// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
)

// ociRegistry is an in-process OCI registry holding signed OCI Revisions
// of one repository.
type ociRegistry struct {
	t    *testing.T
	s    *ociregistry.Server
	repo *signing.Repository
	key  *signingtest.Key
}

func newOCIRegistry(t *testing.T) *ociRegistry {
	t.Helper()
	s := ociregistry.Start(t, ociregistry.Options{})
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: "acme/config"}, signing.RegistryOptions{RootCAs: s.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	return &ociRegistry{t: t, s: s, repo: repo, key: signingtest.NewKey(t)}
}

// canonicalOf renders the Bundle at path to its canonical content.
func canonicalOf(t *testing.T, path string) []byte {
	t.Helper()
	return validatedOf(t, path).Revision.Content
}

// validatedOf renders the Bundle at path, with the files beside it that it
// pins.
func validatedOf(t *testing.T, path string) *hub.Validated {
	t.Helper()
	return validatedAs(t, path, nil)
}

// validatedAs is validatedOf in a build that serves serving, nil for this one.
func validatedAs(t *testing.T, path string, serving *milestone.Serving) *hub.Validated {
	t.Helper()
	celc, err := cel.New()
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := pipeline.New(pipeline.Options{Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), CEL: celc, Now: epoch, Serving: serving})
	if err != nil {
		t.Fatal(err)
	}
	res, err := pipe.Run(t.Context(), pipeline.Request{Source: loader.Source{Path: path}})
	if err != nil || res.HasErrors() || res.Validated == nil {
		t.Fatalf("render %s: %v %+v", path, err, res.Diagnostics)
	}
	return res.Validated
}

// push pushes content as the OCI Revision that the tag prod names, with the
// layers of the files it pins, signed for env at seq unless seq is 0, and
// returns its manifest.
func (r *ociRegistry) push(content []byte, env string, seq uint64, files ...hub.PinnedFile) signing.Descriptor {
	r.t.Helper()
	ctx := r.t.Context()
	cfg, err := r.repo.PushBlob(ctx, signing.MediaTypeEmpty, []byte("{}"))
	if err != nil {
		r.t.Fatal(err)
	}
	layer, err := r.repo.PushBlob(ctx, signing.MediaTypeCanonical, content)
	if err != nil {
		r.t.Fatal(err)
	}
	layers := []any{map[string]any{"mediaType": signing.MediaTypeCanonical, "digest": layer.Digest.String(), "size": layer.Size}}
	for _, f := range files {
		d, err := r.repo.PushBlob(ctx, signing.MediaTypePinned, f.Data)
		if err != nil {
			r.t.Fatal(err)
		}
		layers = append(layers, map[string]any{
			"mediaType": signing.MediaTypePinned, "digest": d.Digest.String(), "size": d.Size, "annotations": map[string]string{signing.AnnotationTitle: f.Path},
		})
	}
	m, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": signing.MediaTypeImageManifest, "artifactType": signing.ArtifactTypeRevision,
		"config":      map[string]any{"mediaType": signing.MediaTypeEmpty, "digest": cfg.Digest.String(), "size": cfg.Size},
		"layers":      layers,
		"annotations": map[string]string{"org.opencontainers.image.created": epoch().Format(time.RFC3339)},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	md, err := r.repo.PushManifest(ctx, signing.MediaTypeImageManifest, m, "prod")
	if err != nil {
		r.t.Fatal(err)
	}
	if seq > 0 {
		st, err := signing.SignatureStatement(md.Digest, signing.RevisionAnnotations(env, seq))
		if err != nil {
			r.t.Fatal(err)
		}
		if _, err := signing.PushSignature(ctx, r.repo, md, r.key.Sign(r.t, st, nil), epoch()); err != nil {
			r.t.Fatal(err)
		}
	}
	return md
}

// mark reads the Node's sequence mark from its data directory.
func mark(t *testing.T, data string) (lkg.Mark, bool) {
	t.Helper()
	dir, err := nodedir.Open(data)
	if err != nil {
		return lkg.Mark{}, false
	}
	store, err := lkg.New(lkg.Config{Dir: dir, Version: "test", Clock: clocktest.New(epoch())})
	if err != nil {
		t.Fatal(err)
	}
	m, ok, err := store.Mark()
	if err != nil {
		return lkg.Mark{}, false
	}
	return m, ok
}

// TestRunPullsOCIRevisions runs a Node in OCI file mode
// (docs/operations/01-deployment-topologies.md "T1 and T2"): it boots the
// signed Revision a tag names, serves it, records its sequence mark,
// follows the tag to a newer signed Revision within a poll interval, and
// refuses an unsigned one, which leaves the mark and the active Revision.
func TestRunPullsOCIRevisions(t *testing.T) {
	up := upstreamServer(t)
	f := newFixture(t, up.Listener.Addr().String())
	reg := newOCIRegistry(t)
	first := reg.push(canonicalOf(t, f.bundle), "prod", 1)

	dir := t.TempDir()
	key := filepath.Join(dir, "release.pem")
	writeFile(t, key, string(reg.key.PublicKeyPEM(t)))
	trust := filepath.Join(dir, "trust.yaml")
	writeFile(t, trust, "environment: prod\nrevisions:\n  keys: [release.pem]\n")
	env := f.env(map[string]string{
		setting.EnvConfig: "oci://" + reg.s.Host() + "/acme/config:prod", setting.EnvTrustPolicyFile: trust,
		setting.EnvOCIPollInterval: "10s",
	})

	n := &testNode{t: t, clk: clocktest.New(epoch()), logs: &syncBuffer{}, stderr: &syncBuffer{}, exited: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	n.cancel = cancel
	p := testProcess(n.clk, env)
	p.roots = reg.s.RootCAs()
	go func() {
		defer close(n.exited)
		n.code = run(ctx, nil, n.logs, n.stderr, p)
	}()
	t.Cleanup(func() { n.stop() })

	adminURL := "http://127.0.0.1:" + strconv.Itoa(f.adminPort)
	webURL := "http://127.0.0.1:" + strconv.Itoa(f.webPort)
	n.eventually("/readyz ready on the OCI Revision", func() bool {
		code, _, _ := get(t.Context(), adminURL+admin.PathReadyz, false)
		return code == http.StatusOK
	})
	if code, _, body := get(t.Context(), webURL+"/c", false); code != http.StatusOK || body != "orders:/c" {
		t.Fatalf("GET /c = %d %q", code, body)
	}
	n.eventually("the sequence mark of the first Revision", func() bool {
		m, ok := mark(t, f.data)
		return ok && m == lkg.Mark{Environment: "prod", Sequence: 1, Manifest: first.Digest}
	})

	// The tag moves to a newer signed Revision routing /v2 only.
	f.write(t, "/v2")
	second := reg.push(canonicalOf(t, f.bundle), "prod", 2)
	n.eventually("the second Revision active", func() bool {
		code, _, _ := get(t.Context(), webURL+"/v2/c", false)
		miss, _, _ := get(t.Context(), webURL+"/c", false)
		return code == http.StatusOK && miss == http.StatusNotFound
	})
	n.eventually("the sequence mark of the second Revision", func() bool {
		m, ok := mark(t, f.data)
		return ok && m.Sequence == 2 && m.Manifest == second.Digest
	})

	// An unsigned Revision is refused: the second keeps serving.
	f.write(t, "/v3")
	reg.push(canonicalOf(t, f.bundle), "", 0)
	n.eventually("the refusal logged", func() bool { return strings.Contains(n.logs.String(), "RZ-CFG-033") })
	if code, _, _ := get(t.Context(), webURL+"/v2/c", false); code != http.StatusOK {
		t.Fatalf("GET /v2/c = %d after the refusal", code)
	}
	if m, _ := mark(t, f.data); m.Sequence != 2 {
		t.Fatalf("mark = %+v after the refusal, want sequence 2", m)
	}
	if code := n.stop(); code != ExitOK {
		t.Fatalf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
	}
	if _, err := os.Stat(filepath.Join(f.data, "lkg", lkg.SequenceFile)); err != nil {
		t.Fatal(err)
	}
}
