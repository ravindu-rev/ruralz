// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
)

// publishRegistry stands in for the npm registry, with a package that it
// takes new versions of through trusted publishing, and for the endpoint at
// which GitHub Actions gives a job its identity.
type publishRegistry struct {
	t *testing.T
	// refuse makes it trust no publisher.
	refuse bool

	mu sync.Mutex
	// files are the package's versions, and access what the last upload asks
	// for.
	files  map[string][]byte
	access string
}

// The identity of the job and the token that the registry gives for it. npm
// reads the payload of the identity.
var (
	npmIdentity = "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"repository_visibility":"public"}`)) + ".c2ln"
	npmToken    = "npm_exchanged-for-the-identity" //nolint:gosec // G101: made up.
)

// ServeHTTP implements http.Handler.
func (r *publishRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	const document, exchange = "/@ruralz%2fpdk", "/-/npm/v1/oidc/token/exchange/package/@ruralz%2fpdk"
	auth := req.Header.Get("Authorization")
	switch at := req.Method + " " + req.URL.EscapedPath(); at {
	case "GET /token":
		if audience := req.URL.Query().Get("audience"); auth != "Bearer "+fakeRequestToken || !strings.HasPrefix(audience, "npm:") {
			r.t.Errorf("npm asks for an identity for %q with %q", audience, auth)
		}
		writeJSON(w, http.StatusOK, map[string]string{"value": npmIdentity})
	case "POST " + exchange:
		if auth != "Bearer "+npmIdentity {
			r.t.Errorf("npm exchanges %q", auth)
		}
		if r.refuse {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "no trusted publisher matches"})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"token": npmToken})
	case "GET " + document:
		versions, latest := map[string]any{}, ""
		for v, data := range r.files {
			versions[v] = map[string]any{"name": typeScriptPDKPackage, "version": v, "dist": map[string]string{"integrity": integrity(data), "tarball": npmRegistry + "@ruralz/pdk/-/" + v}}
			latest = max(latest, v)
		}
		writeJSON(w, http.StatusOK, map[string]any{"name": typeScriptPDKPackage, "dist-tags": map[string]string{"latest": latest}, "versions": versions})
	case "PUT " + document:
		var upload struct {
			Access      string `json:"access"`
			Versions    map[string]any
			Attachments map[string]struct{ Data []byte } `json:"_attachments"`
		}
		if err := json.NewDecoder(req.Body).Decode(&upload); err != nil || auth != "Bearer "+npmToken || len(upload.Versions) != 1 || len(upload.Attachments) != 1 {
			r.t.Errorf("npm uploads %d versions in %d files with %q (%v)", len(upload.Versions), len(upload.Attachments), auth, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for v := range upload.Versions {
			for _, a := range upload.Attachments {
				r.files[v] = a.Data
			}
		}
		r.access = upload.Access
		writeJSON(w, http.StatusCreated, map[string]bool{"ok": true})
	default:
		r.t.Errorf("npm asks for %s", at)
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestPublishWithNPM: the npm of PATH, which make integration makes the
// pinned one, packs the TypeScript PDK that make pdk-typescript built into a
// package that passes the audit, and publish-npm has it send those bytes, and
// no others, with a token for the job's identity that the output never holds.
// A registry that trusts no publisher ends the run with npm's reason. The
// package is packed as the release that first publishes it holds it, public,
// and sent to a stand-in without its provenance, for which npm needs
// Sigstore's services.
func TestPublishWithNPM(t *testing.T) {
	root, err := realPath(repoRoot())
	if err != nil {
		t.Fatal(err)
	}
	pluginbuild.Check(t, pluginbuild.TypeScriptPDK(filepath.Join(root, "sdk", "typescript"), "npm", "git"))
	tree, err := readRepoTree(t.Context(), runGit, root, typeScriptPDKDir)
	if err != nil {
		t.Fatal(err)
	}
	tree["package.json"] = bytes.Replace(tree["package.json"], []byte("  \"private\": true,\n"), nil, 1)
	dir, packed := t.TempDir(), t.TempDir()
	for _, name := range append([]string{"package.json", ".prettierrc.json", "src/index.ts"}, pdkLegalFiles()...) {
		writeFile(t, filepath.Join(dir, filepath.FromSlash(name)), string(tree[name]))
	}
	if err := os.CopyFS(filepath.Join(dir, "dist"), os.DirFS(filepath.Join(root, "sdk", "typescript", "dist"))); err != nil {
		t.Fatal(err)
	}
	// The flags of the Makefile.
	m := regexp.MustCompile(`\$\(NPM\) (pack .*) --pack-destination `).FindStringSubmatch(readRepo(t, "Makefile"))
	if m == nil {
		t.Fatal("the Makefile runs no $(NPM) pack")
	}
	pack := exec.CommandContext(t.Context(), "npm", append(strings.Fields(m[1]), "--pack-destination", packed)...) //nolint:gosec // G204: the npm of PATH with the Makefile's arguments.
	pack.Dir, pack.Env = dir, npmEnviron(os.Environ(), t.TempDir(), false)
	if out, err := pack.CombinedOutput(); err != nil {
		t.Fatalf("npm pack: %v\n%s", err, out)
	}
	files := filesBelow(t, packed)
	if len(files) != 1 {
		t.Fatalf("npm packs %q", files)
	}
	file := filepath.Join(packed, files[0])
	data := readBack(t, file)
	p, err := readNPMPackage(data)
	if err != nil {
		t.Fatal(err)
	}
	if p.fileName() != files[0] {
		t.Errorf("npm names the package %s, want %s", files[0], p.fileName())
	}
	repo, err := readRepoLegal(root)
	if err != nil {
		t.Fatal(err)
	}
	if findings := npmProblems(p, tree, repo, root); len(findings) > 0 {
		t.Errorf("the package npm packs has the findings %q", findings)
	}

	t.Setenv("GITHUB_ACTIONS", "true")
	publish := func(t *testing.T, reg *publishRegistry) (findings []string, output string, err error) {
		t.Helper()
		srv := httptest.NewServer(reg)
		t.Cleanup(srv.Close)
		t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", srv.URL+"/token?api-version=2.0")
		t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", fakeRequestToken)
		var stdout bytes.Buffer
		findings, err = runPublishNPM(t.Context(), publishNPMOptions{file: file}, npmDeps{
			getenv: os.Getenv,
			client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.URL.Scheme, req.URL.Host = "http", srv.Listener.Addr().String()
				return srv.Client().Transport.RoundTrip(req)
			})},
			npm: func(ctx context.Context, dir string, identity bool, args ...string) ([]byte, []byte, error) {
				local := map[string]string{"--registry=" + npmRegistry: "--registry=" + srv.URL + "/", "--provenance": "--provenance=false"}
				sent := make([]string, len(args))
				for i, arg := range args {
					if sent[i] = arg; local[arg] != "" {
						sent[i] = local[arg]
						delete(local, arg)
					}
				}
				if len(local) > 0 {
					t.Errorf("npm %q lacks %q", args, slices.Sorted(maps.Keys(local)))
				}
				return runNPMCommand(ctx, dir, identity, sent...)
			},
			wait: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		}, &stdout)
		output = stdout.String()
		for _, secret := range []string{fakeRequestToken, npmIdentity, npmToken} {
			if strings.Contains(output, secret) {
				t.Errorf("the output holds %q:\n%s", secret, output)
			}
		}
		return findings, output, err
	}
	version := p.Manifest.Version
	t.Run("published", func(t *testing.T) {
		reg := &publishRegistry{t: t, files: map[string][]byte{"0.0.0": []byte("the placeholder")}}
		findings, out, err := publish(t, reg)
		if err != nil || len(findings) > 0 || !strings.HasSuffix(out, "releasekit: published @ruralz/pdk "+version+", "+integrity(data)+"\n") {
			t.Fatalf("findings %q, %v\n%s", findings, err, out)
		}
		if !bytes.Equal(reg.files[version], data) || reg.access != "public" {
			t.Errorf("npm sent %d bytes for access %q, want the %d audited ones for the public", len(reg.files[version]), reg.access, len(data))
		}
		if findings, out, err := publish(t, reg); err != nil || len(findings) > 0 || out != "releasekit: npm holds this @ruralz/pdk "+version+" already\n" {
			t.Errorf("a second run: findings %q, %v\n%s", findings, err, out)
		}
	})
	t.Run("no trusted publisher", func(t *testing.T) {
		reg := &publishRegistry{t: t, refuse: true, files: map[string][]byte{"0.0.0": []byte("the placeholder")}}
		findings, out, err := publish(t, reg)
		if err == nil || len(findings) > 0 || !strings.Contains(err.Error(), "check the trusted publisher of @ruralz/pdk") || !strings.Contains(out, "no trusted publisher matches") {
			t.Errorf("findings %q, %v\n%s", findings, err, out)
		}
		if len(reg.files) != 1 {
			t.Errorf("npm published %q", slices.Sorted(maps.Keys(reg.files)))
		}
	})
}
