// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeRepository is one repository of a fakeRegistry.
type fakeRepository struct {
	mediaType string            // of every manifest
	manifests map[string][]byte // digest -> bytes
	tags      map[string]string // tag -> digest
	puts      []string
}

// fakeRegistry is an OCI distribution registry of the repositories of the
// release's images and chart that answers anonymous requests with a bearer
// challenge, as ghcr.io does, and issues a pull or push token of one
// repository for the expected credentials.
type fakeRegistry struct {
	t     *testing.T
	mu    sync.Mutex
	srv   *httptest.Server
	repos map[string]*fakeRepository
	// noType answers manifests without a Content-Type.
	noType bool
	// corrupt serves other bytes for a digest.
	corrupt bool
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	t.Helper()
	r := &fakeRegistry{t: t, repos: map[string]*fakeRepository{}}
	for _, spec := range imageSpecs() {
		r.repos[spec.Name] = &fakeRepository{mediaType: ociIndexType, manifests: map[string][]byte{}, tags: map[string]string{}}
	}
	r.repos["charts/ruralz"] = &fakeRepository{mediaType: ociManifestType, manifests: map[string][]byte{}, tags: map[string]string{}}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	return r
}

// add stores a manifest and returns its digest.
func (r *fakeRepository) add(data []byte) string {
	d := "sha256:" + sha256Hex(data)
	r.manifests[d] = data
	return d
}

// push stores the index fakeIndex(n) in every image's repository, each
// repository's a byte apart, and the manifest fakeChart(n) in the chart's,
// and returns the digests in imageSpecs() order, then the chart's.
func (r *fakeRegistry) push(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for i, spec := range imageSpecs() {
		out = append(out, r.repos[spec.Name].add(append(fakeIndex(n), strings.Repeat("\n", i)...)))
	}
	return append(out, r.repos["charts/ruralz"].add(fakeChart(n)))
}

func (r *fakeRegistry) serve(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.URL.Path == "/token" {
		user, pass, ok := req.BasicAuth()
		if !ok || user != "jane" || pass != "test-token" || req.URL.Query().Get("service") != "ghcr.example" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := req.URL.Query().Get("scope")
		writeJSON(w, http.StatusOK, map[string]string{"token": base64.StdEncoding.EncodeToString([]byte(scope))})
		return
	}
	name, ref, ok := strings.Cut(strings.TrimPrefix(req.URL.Path, "/v2/ravindu-rev/"), "/manifests/")
	repo := r.repos[name]
	if !ok || repo == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	want := "repository:ravindu-rev/" + name + ":pull"
	if req.Method == http.MethodPut {
		want += ",push"
	}
	scope, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
	if !strings.HasPrefix(string(scope), want) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+r.srv.URL+`/token",service="ghcr.example",scope="`+want+`"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch req.Method {
	case http.MethodGet:
		d := ref
		if !strings.HasPrefix(ref, "sha256:") {
			d = repo.tags[ref]
		}
		data, ok := repo.manifests[d]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.corrupt {
			data = append(bytes.Clone(data), ' ')
		}
		if r.noType {
			w.Header()["Content-Type"] = nil // no type, and no sniffed one
		} else {
			w.Header().Set("Content-Type", repo.mediaType)
		}
		_, _ = w.Write(data)
	case http.MethodPut:
		data, _ := io.ReadAll(req.Body)
		if req.Header.Get("Content-Type") != repo.mediaType {
			r.t.Errorf("PUT %s with Content-Type %q", ref, req.Header.Get("Content-Type"))
		}
		d := repo.add(data)
		repo.tags[ref] = d
		repo.puts = append(repo.puts, ref)
		w.Header().Set("Docker-Content-Digest", d)
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// fakeIndex is an image index of n placeholder manifests, so each n gives
// another digest.
func fakeIndex(n int) []byte {
	return []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` + strings.Repeat("{},", n) + `{}]}`)
}

// fakeChart is a chart's manifest of n placeholder annotations, so each n
// gives another digest.
func fakeChart(n int) []byte {
	return []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","annotations":{` + strings.Repeat(`"":"",`, n) + `"":""}}`)
}

// taggedManifest writes a release manifest of version whose images and chart
// have the given digests, in imageSpecs() order, then the chart's, and
// returns its path.
func taggedManifest(t *testing.T, version string, digests []string) string {
	t.Helper()
	m := &manifest{Format: manifestFormat, Version: version, Images: images(version), Chart: chartPlan(version)}
	if len(digests) > len(m.Images) {
		m.Chart.Digest, digests = digests[len(m.Images)], digests[:len(m.Images)]
	}
	for i, d := range digests {
		m.Images[i] = m.Images[i].withDigests(d, []platformManifest{
			{Platform: "linux/amd64", Digest: "sha256:" + strings.Repeat("b", 64)}, {Platform: "linux/arm64", Digest: "sha256:" + strings.Repeat("c", 64)},
		})
	}
	data, err := encodeManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), manifestName)
	writeFile(t, p, string(data))
	return p
}

// TestRunTagImage: the publish job tags each verified index of the manifest
// byte for byte, X.Y.Z and, for the newest published release of its line,
// X.Y, and the chart's manifest X.Y.Z alone, after checking that every
// immutable tag is absent or names its digest already; a tag naming another
// digest is never pushed again, X.Y never moves back to an older patch that
// a re-run publishes late, and a refused image or chart leaves every one
// untagged.
func TestRunTagImage(t *testing.T) {
	v := func(major, minor, patch int) releaseVersion { return releaseVersion{major, minor, patch} }
	tagImage := func(t *testing.T, r *fakeRegistry, version string, digests []string, check bool, published ...releaseVersion) ([]string, string, error) {
		t.Helper()
		var out bytes.Buffer
		findings, err := runTagImage(t.Context(), tagImageOptions{
			registryAccess: registryAccess{registry: r.srv.URL, user: "jane", token: "test-token"},
			manifest:       taggedManifest(t, version, digests), check: check,
		}, r.srv.Client(), published, &out)
		return findings, out.String(), err
	}
	r := newFakeRegistry(t)
	gateway, control, chart := r.repos["ruralzd"], r.repos["ruralz-control"], r.repos["charts/ruralz"]
	// tagged reports whether both image repositories name the digests by
	// tag, and the chart's too when the tag is a version.
	tagged := func(tag string, digests []string) bool {
		if strings.Count(tag, ".") == 2 && chart.tags[tag] != digests[2] {
			return false
		}
		return gateway.tags[tag] == digests[0] && control.tags[tag] == digests[1]
	}

	d := r.push(0)
	if findings, out, err := tagImage(t, r, "0.2.0", d, true); err != nil || len(findings) != 0 || len(gateway.puts)+len(control.puts)+len(chart.puts) != 0 ||
		!strings.Contains(out, "ghcr.io/ravindu-rev/charts/ruralz:0.2.0 is absent") {
		t.Fatalf("-check: %q %q %v, puts %v %v %v", findings, out, err, gateway.puts, control.puts, chart.puts)
	}
	if findings, _, err := tagImage(t, r, "0.2.0", d, false, v(0, 2, 0)); err != nil || len(findings) != 0 {
		t.Fatalf("tag: %q %v", findings, err)
	}
	if !tagged("0.2.0", d) || !tagged("0.2", d) || len(gateway.tags) != 2 || len(control.tags) != 2 {
		t.Errorf("tags %v and %v, want 0.2.0 and 0.2 at %s", gateway.tags, control.tags, d)
	}
	if len(chart.tags) != 1 {
		t.Errorf("tags of the chart %v, want 0.2.0 alone: Helm reads a tag as the chart's version", chart.tags)
	}
	// A re-run of the publish job: the tag already names the digest.
	if findings, out, err := tagImage(t, r, "0.2.0", d, false, v(0, 2, 0)); err != nil || len(findings) != 0 ||
		!strings.Contains(out, "ghcr.io/ravindu-rev/ruralzd:0.2.0 already names") || !strings.Contains(out, "ghcr.io/ravindu-rev/ruralz-control:0.2.0 already names") ||
		!strings.Contains(out, "ghcr.io/ravindu-rev/charts/ruralz:0.2.0 already names") {
		t.Errorf("re-run: %q %q %v", findings, out, err)
	}
	// A patch moves X.Y.
	d2 := r.push(1)
	if findings, _, err := tagImage(t, r, "0.2.1", d2, false, v(0, 2, 0), v(0, 2, 1)); err != nil || len(findings) != 0 || !tagged("0.2", d2) || !tagged("0.2.0", d) {
		t.Errorf("patch: %q %v, tags %v %v", findings, err, gateway.tags, control.tags)
	}
	// A release published after a newer patch of its line keeps X.Y on
	// the newer one.
	d3 := r.push(2)
	gateway.puts, control.puts, chart.puts = nil, nil, nil
	if findings, out, err := tagImage(t, r, "0.2.2", d3, false, v(0, 2, 0), v(0, 2, 1), v(0, 2, 2), v(0, 2, 3)); err != nil || len(findings) != 0 ||
		strings.Join(gateway.puts, " ") != "0.2.2" || strings.Join(control.puts, " ") != "0.2.2" || strings.Join(chart.puts, " ") != "0.2.2" || !tagged("0.2", d2) ||
		!strings.Contains(out, "ghcr.io/ravindu-rev/ruralzd:0.2 stays") || !strings.Contains(out, "ghcr.io/ravindu-rev/ruralz-control:0.2 stays") {
		t.Errorf("a late patch: %q %q %v, puts %v %v", findings, out, err, gateway.puts, control.puts)
	}
	// Another digest under an existing version's tag is refused, and the
	// other image is not tagged either.
	mixed := []string{d3[0], d2[1], d3[2]}
	control.tags["0.3.0"] = d[1]
	for _, check := range []bool{true, false} {
		if findings, _, err := tagImage(t, r, "0.3.0", mixed, check, v(0, 3, 0)); err != nil || len(findings) != 1 ||
			!strings.Contains(findings[0], "ghcr.io/ravindu-rev/ruralz-control:0.3.0 already names "+d[1]+"; a version's tag is never pushed again") {
			t.Errorf("re-push, check %t: %q %v", check, findings, err)
		}
	}
	if gateway.tags["0.3.0"] != "" || gateway.tags["0.3"] != "" || chart.tags["0.3.0"] != "" {
		t.Errorf("ruralzd or the chart was tagged although ruralz-control was refused: %v %v", gateway.tags, chart.tags)
	}
	// The same for the chart, which leaves both images untagged.
	chart.tags["0.3.1"] = d[2]
	if findings, _, err := tagImage(t, r, "0.3.1", d3, false, v(0, 3, 1)); err != nil || len(findings) != 1 ||
		!strings.Contains(findings[0], "ghcr.io/ravindu-rev/charts/ruralz:0.3.1 already names "+d[2]+"; a version's tag is never pushed again") ||
		gateway.tags["0.3.1"] != "" || control.tags["0.3.1"] != "" {
		t.Errorf("re-push of the chart: %q %v, tags %v %v", findings, err, gateway.tags, control.tags)
	}

	missing := []string{d[0], "sha256:" + strings.Repeat("0", 64), d[2]}
	if findings, _, err := tagImage(t, r, "0.4.0", missing, false); err != nil || !hasFinding(findings, "ghcr.io/ravindu-rev/ruralz-control@sha256:0000000000000000000000000000000000000000000000000000000000000000 is not in the registry") {
		t.Errorf("unknown digest: %q %v", findings, err)
	}
	r.corrupt = true
	if findings, _, err := tagImage(t, r, "0.4.0", d, false); err != nil || !hasFinding(findings, "returned content of digest") {
		t.Errorf("corrupt registry: %q %v", findings, err)
	}
	r.corrupt, r.noType = false, true
	if findings, _, err := tagImage(t, r, "0.5.0", d, false, v(0, 5, 0)); err != nil || len(findings) != 0 || !tagged("0.5.0", d) || !tagged("0.5", d) {
		t.Errorf("manifest without a Content-Type: %q %v", findings, err)
	}

	// A manifest whose plan is not the release's own images and chart never
	// reaches a registry, whose token service would get the token.
	for name, digests := range map[string][]string{
		"no images": nil, "one image": d[:1], "no chart": d[:2],
		"a bad digest": {"sha256:abc", d[1], d[2]}, "a bad chart digest": {d[0], d[1], "sha256:abc"},
	} {
		if findings, _, err := tagImage(t, r, "0.6.0", digests, false); err != nil || len(findings) == 0 || gateway.tags["0.6.0"] != "" {
			t.Errorf("%s: %q %v, tags %v", name, findings, err, gateway.tags)
		}
	}
	for want, change := range map[string]func(*manifest){
		"manifest image plan": func(m *manifest) { m.Images[1].Repository = "registry.example/other/image" },
		"manifest chart":      func(m *manifest) { m.Chart.Repository = "registry.example/charts/ruralz" },
	} {
		foreign, err := readManifest(taggedManifest(t, "0.6.0", d))
		if err != nil {
			t.Fatal(err)
		}
		change(foreign)
		data, err := encodeManifest(foreign)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), manifestName)
		writeFile(t, p, string(data))
		o := tagImageOptions{registryAccess: registryAccess{registry: r.srv.URL, token: "t"}, manifest: p}
		if findings, err := runTagImage(t.Context(), o, r.srv.Client(), nil, io.Discard); err != nil || !hasFinding(findings, want) {
			t.Errorf("a foreign repository: %q %v, want %q", findings, err, want)
		}
	}

	for _, version := range []string{"0.2.0-rc.1", "0.0.0-dev"} {
		o := tagImageOptions{registryAccess: registryAccess{registry: r.srv.URL, token: "t"}, manifest: taggedManifest(t, version, d)}
		if _, err := runTagImage(t.Context(), o, r.srv.Client(), nil, io.Discard); err == nil ||
			!strings.Contains(err.Error(), "is not a release X.Y.Z") {
			t.Errorf("tag-image of %s: %v, want an error", version, err)
		}
	}
	wrong := tagImageOptions{registryAccess: registryAccess{registry: r.srv.URL, user: "jane", token: "wrong"}, manifest: taggedManifest(t, "0.6.0", d)}
	if _, err := runTagImage(t.Context(), wrong, r.srv.Client(), nil, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "registry token: 401") {
		t.Errorf("wrong credentials: %v", err)
	}
}

// TestNewRegistry: a repository is host/name, whose host serves the API
// unless -registry overrides it; signing in needs a token.
func TestNewRegistry(t *testing.T) {
	r, err := newRegistry(registryAccess{token: "t"}, "ghcr.io/ravindu-rev/ruralzd", nil)
	if err != nil || r.base != "https://ghcr.io" || r.name != "ravindu-rev/ruralzd" || r.pushScope() != "repository:ravindu-rev/ruralzd:pull,push" {
		t.Errorf("newRegistry = %+v, %v", r, err)
	}
	for name, c := range map[string]struct {
		o          registryAccess
		repository string
	}{
		"no host":  {registryAccess{token: "t"}, "ruralzd"},
		"registry": {registryAccess{token: "t", registry: "ghcr.io"}, "ghcr.io/ravindu-rev/ruralzd"},
		"no token": {registryAccess{}, "ghcr.io/ravindu-rev/ruralzd"},
	} {
		if _, err := newRegistry(c.o, c.repository, nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestParseChallenge: the bearer realm, service and scope of a
// WWW-Authenticate header.
func TestParseChallenge(t *testing.T) {
	got, ok := parseChallenge(`Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:a/b:pull"`)
	if !ok || got["realm"] != "https://ghcr.io/token" || got["service"] != "ghcr.io" || got["scope"] != "repository:a/b:pull" {
		t.Errorf("parseChallenge = %v, %t", got, ok)
	}
	if _, ok := parseChallenge(`Basic realm="x"`); ok {
		t.Error("a Basic challenge parsed as bearer")
	}
}

// TestRunTagImageCommand: tag-image reads the published releases through
// the GitHub API and signs in to the registry as GITHUB_ACTOR; -check
// reads no release.
func TestRunTagImageCommand(t *testing.T) {
	r := newFakeRegistry(t)
	d := r.push(0)
	control, chart := r.repos["ruralz-control"], r.repos["charts/ruralz"]
	gh := newFakeGitHub(t, ghRelease{TagName: "v0.1.0"}, ghRelease{TagName: "v0.1.1"})
	// One client reaches both fakes.
	env := gh.env(map[string]string{"GITHUB_ACTOR": "jane"})
	args := []string{"tag-image", "-manifest", taggedManifest(t, "0.1.0", d), "-registry", r.srv.URL}
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), append(args, "-check"), &stdout, &stderr, env); code != 0 || gh.requests != 0 {
		t.Fatalf("-check: exit %d, %d API requests, stderr %q", code, gh.requests, stderr.String())
	}
	if code := run(t.Context(), args, &stdout, &stderr, env); code != 0 || control.tags["0.1.0"] != d[1] || control.tags["0.1"] != "" ||
		chart.tags["0.1.0"] != d[2] || gh.requests == 0 {
		t.Errorf("tag-image of an older patch: exit %d, tags %v and %v, stderr %q", code, control.tags, chart.tags, stderr.String())
	}
	stderr.Reset()
	if code := run(t.Context(), []string{"tag-image", "-manifest", taggedManifest(t, "0.1.0", r.push(1)), "-registry", r.srv.URL}, &stdout, &stderr, env); code != 1 || !strings.Contains(stderr.String(), "is never pushed again") {
		t.Errorf("tag-image of another digest: exit %d, stderr %q; want 1", code, stderr.String())
	}
}
