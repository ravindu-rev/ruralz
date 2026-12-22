// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
)

// chartRepo is the chart's repository within its registry.
const chartRepo = "ravindu-rev/charts/ruralz"

// TestChartPlan: a release publishes the chart as ruralz-<version>.tgz and
// tags it X.Y.Z alone, since Helm reads a tag as the chart's version; a
// development build, a pre-release included, publishes no tag.
func TestChartPlan(t *testing.T) {
	for version, tags := range map[string][]string{
		"0.1.0": {"0.1.0"}, "1.12.3": {"1.12.3"}, "0.1.0-rc.2": {}, "0.1.0-3-gabcdef1-dirty": {},
	} {
		got := chartPlan(version)
		if got.Name != "ruralz-"+version+".tgz" || got.Source != "deploy/helm" || got.Repository != "ghcr.io/ravindu-rev/charts/ruralz" ||
			!slices.Equal(got.Tags, tags) || got.Tags == nil || got.Digest != "" {
			t.Errorf("chartPlan(%q) = %+v, want the tags %v", version, got, tags)
		}
	}
}

// TestRunChart: the archive holds every file of deploy/helm below ruralz/,
// Chart.yaml with the product version as its version and appVersion and
// every other line as it is, and the repository's LICENSE and NOTICE, each
// dated the commit time; the OCI artifact has Helm's media types, Chart.yaml
// as its configuration, and the annotations Helm sets beside the images' own.
func TestRunChart(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	c, err := readChart(fx.chart)
	if err != nil {
		t.Fatal(err)
	}
	members, gz, err := readTarGz(c.archive)
	if err != nil {
		t.Fatal(err)
	}
	var a audit
	paths := verifyLayout(&a, "chart", members, fixtureTime())
	if gz.Name != "" || !gz.ModTime.IsZero() || len(a.findings) > 0 {
		t.Errorf("the archive is no deterministic one: gzip header %+v, findings %q", gz, a.findings)
	}
	want := map[string]string{
		"ruralz/.helmignore": "*.tgz\n",
		"ruralz/Chart.yaml":  strings.ReplaceAll(fixtureChart, "ersion: 0.0.0-dev\n", "ersion: 0.1.0\n"),
		"ruralz/LICENSE":     "Apache License\nVersion 2.0, January 2004\n", "ruralz/NOTICE": fixtureNotice,
		"ruralz/values.yaml":            "nodes: {}\n",
		"ruralz/templates/control.yaml": string(readBack(t, filepath.Join(fx.root, "deploy", "helm", "templates", "control.yaml"))),
		"ruralz/templates/nodes.yaml":   string(readBack(t, filepath.Join(fx.root, "deploy", "helm", "templates", "nodes.yaml"))),
	}
	if !slices.Equal(paths, slices.Sorted(maps.Keys(want))) {
		t.Errorf("members %v, want %v", paths, slices.Sorted(maps.Keys(want)))
	}
	for _, m := range members {
		if string(m.Data) != want[m.Path] || m.Mode != modeFile || !m.Regular {
			t.Errorf("%s has mode %04o and content\n%s\nwant 0644 and\n%s", m.Path, m.Mode, m.Data, want[m.Path])
		}
	}

	if got, want := string(c.config), `{"name":"ruralz","home":"https://github.com/ravindu-rev/ruralz",`+
		`"sources":["https://github.com/ravindu-rev/ruralz"],"version":"0.1.0","description":"Ruralz on Kubernetes","keywords":["gateway"],`+
		`"maintainers":[{"name":"Revington","email":"chart@example.com"},{"name":"Contributors"}],"apiVersion":"v2","appVersion":"0.1.0",`+
		`"annotations":{"artifacthub.io/license":"Apache-2.0"},"kubeVersion":"\u003e=1.30.0-0","type":"application"}`; got != want {
		t.Errorf("configuration %s\nwant %s", got, want)
	}
	if c.doc.SchemaVersion != 2 || c.doc.MediaType != "application/vnd.oci.image.manifest.v1+json" ||
		c.doc.Config.MediaType != "application/vnd.cncf.helm.config.v1+json" || len(c.doc.Layers) != 1 ||
		c.doc.Layers[0].MediaType != "application/vnd.cncf.helm.chart.content.v1.tar+gzip" || c.digest != "sha256:"+sha256Hex(c.manifest) {
		t.Errorf("manifest %s", c.manifest)
	}
	if want := map[string]string{
		"artifacthub.io/license":               "Apache-2.0",
		"org.opencontainers.image.authors":     "Revington (chart@example.com), Contributors",
		"org.opencontainers.image.created":     "2026-10-01T12:30:45Z",
		"org.opencontainers.image.description": "Ruralz on Kubernetes",
		"org.opencontainers.image.licenses":    "Apache-2.0",
		"org.opencontainers.image.revision":    fixtureCommit,
		"org.opencontainers.image.source":      "https://github.com/ravindu-rev/ruralz",
		"org.opencontainers.image.title":       "ruralz",
		"org.opencontainers.image.url":         "https://github.com/ravindu-rev/ruralz",
		"org.opencontainers.image.vendor":      "Revington",
		"org.opencontainers.image.version":     "0.1.0",
	}; !maps.Equal(c.doc.Annotations, want) {
		t.Errorf("annotations %v\nwant %v", c.doc.Annotations, want)
	}
	if got := string(readBack(t, filepath.Join(fx.chart, "oci-layout"))); got != `{"imageLayoutVersion":"1.0.0"}` {
		t.Errorf("oci-layout %s", got)
	}
}

// TestRunChartDeterministic: the same commit and version give the same
// digest, another version another one; a file Git ignores stays out.
func TestRunChartDeterministic(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	digest := func(version string, git gitRunner) string {
		t.Helper()
		c, err := runChart(t.Context(), chartOptions{root: fx.root, version: version, commit: fixtureCommit, out: filepath.Join(t.TempDir(), "chart")}, git)
		if err != nil {
			t.Fatal(err)
		}
		return c.digest
	}
	first := digest("0.1.0", stubGit)
	writeFile(t, filepath.Join(fx.root, "deploy", "helm", "ruralz-0.0.9.tgz"), "an ignored package\n")
	ignoring := func(ctx context.Context, root string, args ...string) ([]byte, error) {
		out, err := stubGit(ctx, root, args...)
		return bytes.ReplaceAll(out, []byte("deploy/helm/ruralz-0.0.9.tgz\x00"), nil), err
	}
	if again := digest("0.1.0", ignoring); again != first {
		t.Errorf("the chart of one commit has the digests %s and %s", first, again)
	}
	if other := digest("0.1.0-rc.1", ignoring); other == first {
		t.Errorf("two versions of the chart have the digest %s", first)
	}
}

// TestRunChartFindings: a release holds only what its commit does, in
// deploy/helm, LICENSE and NOTICE; a chart of another name or source is a
// finding for every version.
func TestRunChartFindings(t *testing.T) {
	var asked []string
	changed := func(ctx context.Context, root string, args ...string) ([]byte, error) {
		if args[0] == "diff" {
			asked = args
			return []byte("NOTICE\x00deploy/helm/values.yaml\x00"), nil
		}
		return stubGit(ctx, root, args...)
	}
	options := func(t *testing.T, fx *fixture) chartOptions {
		return chartOptions{root: fx.root, version: fx.version, commit: fixtureCommit, out: filepath.Join(t.TempDir(), "chart")}
	}
	fx := newFixture(t, "0.1.0")
	o := options(t, fx)
	_, err := runChart(t.Context(), o, changed)
	var fe *findingsError
	if !errors.As(err, &fe) || len(fe.findings) != 1 ||
		fe.findings[0] != "the release 0.1.0 packages a chart that 0123456789ab does not hold: NOTICE, deploy/helm/values.yaml" {
		t.Errorf("a changed checkout: %v, want a finding", err)
	}
	if got := strings.Join(asked, " "); !strings.HasSuffix(got, fixtureCommit+" -- deploy/helm LICENSE NOTICE") {
		t.Errorf("git %s does not compare the chart and its legal files", got)
	}
	if _, err := os.Stat(o.out); !os.IsNotExist(err) {
		t.Error("a chart was written despite findings")
	}
	dev := newFixture(t, "0.1.0-3-gabcdef1-dirty")
	if _, err := runChart(t.Context(), options(t, dev), changed); err != nil {
		t.Errorf("a development build of a changed checkout: %v", err)
	}
	for name, c := range map[string]struct{ old, now, want string }{
		"name":      {"name: ruralz\n", "name: gateway\n", `deploy/helm: Chart.yaml names the chart "gateway", want "ruralz"`},
		"source":    {"  - https://github.com/ravindu-rev/ruralz\n", "  - https://github.com/other/ruralz\n", `Chart.yaml has the sources ["https://github.com/other/ruralz"]`},
		"no source": {"sources:\n  - https://github.com/ravindu-rev/ruralz\n", "", "Chart.yaml has the sources []"},
	} {
		writeFile(t, filepath.Join(dev.root, "deploy", "helm", "Chart.yaml"), strings.Replace(fixtureChart, c.old, c.now, 1))
		if _, err := runChart(t.Context(), options(t, dev), stubGit); !errors.As(err, &fe) || !hasFinding(fe.findings, c.want) {
			t.Errorf("%s: %v, want the finding %q", name, err, c.want)
		}
	}
}

// TestRunChartInputErrors: bad flags, a Chart.yaml packaging cannot version
// or describe, a file no archive holds and a used output directory are
// errors, not findings.
func TestRunChartInputErrors(t *testing.T) {
	chartFile := func(old, now string) func(*testing.T, *fixture, *chartOptions) {
		return func(t *testing.T, fx *fixture, _ *chartOptions) {
			writeFile(t, filepath.Join(fx.root, "deploy", "helm", "Chart.yaml"), strings.Replace(fixtureChart, old, now, 1))
		}
	}
	for _, c := range []struct {
		name   string
		change func(*testing.T, *fixture, *chartOptions)
		want   string
	}{
		{"version", func(_ *testing.T, _ *fixture, o *chartOptions) { o.version = "v0.1.0" }, "without its leading v"},
		{"commit", func(_ *testing.T, _ *fixture, o *chartOptions) { o.commit = "HEAD" }, "not a full lower-case Git commit"},
		{"NOTICE missing", func(_ *testing.T, fx *fixture, _ *chartOptions) { _ = os.Remove(filepath.Join(fx.root, "NOTICE")) }, "NOTICE"},
		{"no chart", func(_ *testing.T, fx *fixture, _ *chartOptions) {
			_ = os.RemoveAll(filepath.Join(fx.root, "deploy", "helm", "templates"))
			for _, name := range []string{".helmignore", "Chart.yaml", "values.yaml"} {
				_ = os.Remove(filepath.Join(fx.root, "deploy", "helm", name))
			}
		}, "no files below deploy/helm"},
		{"no version", chartFile("version: 0.0.0-dev\nappVersion", "appVersion"), `deploy/helm/Chart.yaml has 0 lines "version:", want one`},
		{"two appVersions", chartFile("appVersion: 0.0.0-dev\n", "appVersion: 0.0.0-dev\nappVersion: 0.0.1\n"), `deploy/helm/Chart.yaml has 2 lines "appVersion:", want one`},
		{"dependencies", chartFile("type: application\n", "type: application\ndependencies:\n  - name: redis\n"), `Chart.yaml: json: unknown field "dependencies"`},
		{"no YAML", chartFile("type: application\n", "type: [application\n"), "Chart.yaml"},
		{"its own LICENSE", func(t *testing.T, fx *fixture, _ *chartOptions) {
			writeFile(t, filepath.Join(fx.root, "deploy", "helm", "LICENSE"), "MIT\n")
		}, `archive member "ruralz/LICENSE" appears twice`},
		{"a link", func(t *testing.T, fx *fixture, _ *chartOptions) {
			if err := os.Symlink("values.yaml", filepath.Join(fx.root, "deploy", "helm", "link.yaml")); err != nil {
				t.Skipf("no symbolic links here: %v", err)
			}
		}, "deploy/helm/link.yaml is not a regular file"},
		{"out not empty", func(t *testing.T, _ *fixture, o *chartOptions) {
			writeFile(t, filepath.Join(o.out, "index.json"), "{}")
		}, "is not empty"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, "0.1.0")
			o := chartOptions{root: fx.root, version: "0.1.0", commit: fixtureCommit, out: filepath.Join(t.TempDir(), "chart")}
			c.change(t, fx, &o)
			_, err := runChart(t.Context(), o, stubGit)
			var fe *findingsError
			if err == nil || errors.As(err, &fe) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want an error containing %q", err, c.want)
			}
		})
	}
}

// chartLayout writes an OCI layout of the given index manifests and blobs
// and returns its directory.
func chartLayout(t *testing.T, manifests []ociDescriptor, blobs ...[]byte) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "index.json"), string(mustJSON(t, ociIndexDoc{SchemaVersion: 2, MediaType: ociIndexType, Manifests: manifests})))
	for _, b := range blobs {
		writeBlob(t, dir, "", b)
	}
	return dir
}

// TestReadChart: a layout holds one manifest, of a Helm chart with one
// archive, and blobs that match it; packaging records its archive only when
// it is the chart of the release's version and commit.
func TestReadChart(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	good, err := readChart(fx.chart)
	if err != nil {
		t.Fatal(err)
	}
	// manifest is the layout's manifest after change, and its descriptor.
	manifest := func(change func(*ociManifestDoc)) ([]byte, ociDescriptor) {
		doc := good.doc
		doc.Layers = slices.Clone(good.doc.Layers)
		change(&doc)
		data := mustJSON(t, doc)
		return data, descriptor(ociManifestType, data)
	}
	layout := func(change func(*ociManifestDoc)) string {
		data, desc := manifest(change)
		return chartLayout(t, []ociDescriptor{desc}, data, good.config, good.archive)
	}
	desc := descriptor(ociManifestType, good.manifest)
	notJSON := t.TempDir()
	writeFile(t, filepath.Join(notJSON, "index.json"), "not JSON")
	unknown := []byte(`{"name":"ruralz","dependencies":[]}`)
	for _, c := range []struct{ name, dir, want string }{
		{"index not JSON", notJSON, "index.json"},
		{"two manifests", chartLayout(t, []ociDescriptor{desc, desc}, good.manifest), "index.json names 2 manifests, want one application/vnd.oci.image.manifest.v1+json"},
		{"an image index", chartLayout(t, []ociDescriptor{descriptor(ociIndexType, good.manifest)}, good.manifest), "index.json names 1 manifests, want one"},
		{"manifest missing", chartLayout(t, []ociDescriptor{desc}), "no such file"},
		{"manifest of another digest", chartLayout(t, []ociDescriptor{{MediaType: ociManifestType, Digest: desc.Digest, Size: 1}}, good.manifest), "does not match its descriptor's digest and size"},
		{"an image", layout(func(m *ociManifestDoc) { m.Config.MediaType = ociConfigType }), "is no Helm chart"},
		{"a provenance layer", layout(func(m *ociManifestDoc) { m.Layers = append(m.Layers, m.Layers[0]) }), "is no Helm chart"},
		{"another layer", layout(func(m *ociManifestDoc) { m.Layers[0].MediaType = ociLayerGzip }), "is no Helm chart"},
		{"config of another digest", layout(func(m *ociManifestDoc) { m.Config.Size++ }), "does not match its descriptor's digest and size"},
		{"archive missing", chartLayout(t, []ociDescriptor{desc}, good.manifest, good.config), "no such file"},
		{"config with an unknown field", func() string {
			data, desc := manifest(func(m *ociManifestDoc) { m.Config = descriptor(chartConfigType, unknown) })
			return chartLayout(t, []ociDescriptor{desc}, data, unknown, good.archive)
		}(), `unknown field "dependencies"`},
	} {
		if _, err := readChart(c.dir); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error containing %q", c.name, err, c.want)
		}
	}

	garbage := []byte("no gzip")
	for _, c := range []struct{ name, dir, version, want string }{
		{"no chart", layout(func(m *ociManifestDoc) { m.Config.MediaType = ociConfigType }), "0.1.0", "is no Helm chart"},
		{"another version", fx.chart, "0.1.1", "holds the chart 0.1.0 of commit \"" + fixtureCommit + "\", not 0.1.1 of " + fixtureCommit},
		{"another commit", layout(func(m *ociManifestDoc) {
			m.Annotations = map[string]string{annotationRevision: strings.Repeat("f", 40)}
		}), "0.1.0", "holds the chart 0.1.0 of commit \"" + strings.Repeat("f", 40) + "\""},
		{"unreadable archive", func() string {
			data, desc := manifest(func(m *ociManifestDoc) { m.Layers[0] = descriptor(chartContentType, garbage) })
			return chartLayout(t, []ociDescriptor{desc}, data, good.config, garbage)
		}(), "0.1.0", "unreadable archive"},
	} {
		o := fx.options()
		o.chart, o.version, o.out = c.dir, c.version, t.TempDir()
		_, err := packageChart(o)
		var fe *findingsError
		if !errors.As(err, &fe) || !hasFinding(fe.findings, "chart layout "+c.dir) || !hasFinding(fe.findings, c.want) {
			t.Errorf("package %s: %v, want a finding %q", c.name, err, c.want)
		}
		if entries, _ := os.ReadDir(o.out); len(entries) != 0 {
			t.Errorf("package %s wrote %v despite the finding", c.name, entries)
		}
	}
}

// TestPackageChart: package copies the archive of the chart's layout byte
// for byte into the release directory and records it with the digest of the
// OCI artifact.
func TestPackageChart(t *testing.T) {
	fx := newFixture(t, "0.2.1")
	m, err := runPackage(t.Context(), fx.options(), fx.pkgDeps())
	if err != nil {
		t.Fatal(err)
	}
	c, err := readChart(fx.chart)
	if err != nil {
		t.Fatal(err)
	}
	data := readBack(t, filepath.Join(fx.out, "ruralz-0.2.1.tgz"))
	if !bytes.Equal(data, c.archive) || m.Chart.Size != int64(len(data)) || m.Chart.SHA256 != sha256Hex(data) {
		t.Errorf("the release's chart is not the layout's: %+v", m.Chart)
	}
	if m.Chart.Digest != c.digest || !slices.Equal(m.Chart.Tags, []string{"0.2.1"}) || m.Chart.Repository != chartRepository || m.Chart.Source != chartSource {
		t.Errorf("chart = %+v, want the digest %s", m.Chart, c.digest)
	}
	if e := m.Chart.Entries; len(e) != 7 || e[1].Path != "ruralz/Chart.yaml" || e[1].Mode != "0644" || e[1].Type != entryFile || e[1].SHA256 == "" {
		t.Errorf("entries = %+v", e)
	}
	var stored struct {
		Chart map[string]json.RawMessage `json:"chart"`
	}
	if err := json.Unmarshal(readBack(t, filepath.Join(fx.out, manifestName)), &stored); err != nil {
		t.Fatal(err)
	}
	if got, want := slices.Sorted(maps.Keys(stored.Chart)), []string{"digest", "entries", "name", "repository", "sha256", "size", "source", "tags"}; !slices.Equal(got, want) {
		t.Errorf("the manifest's chart has the members %v, want %v", got, want)
	}
}

// startRegistry starts a registry of bearer tokens, as ghcr.io is one, with
// the user jane, whose password is test-token.
func startRegistry(t *testing.T) *ociregistry.Server {
	t.Helper()
	return ociregistry.Start(t, ociregistry.Options{Auth: ociregistry.AuthBearer, Users: map[string]string{"jane": "test-token"}})
}

// registryAt is a client of one repository of the registry, such as
// ghcr.io/ravindu-rev/charts/ruralz, as jane.
func registryAt(t *testing.T, r *ociregistry.Server, repository string) *registry {
	t.Helper()
	c, err := newRegistry(registryAccess{registry: r.URL(), user: "jane", token: "test-token"}, repository, registryClient(t, r))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// registryClient is an HTTP client that trusts the registry's certificate.
func registryClient(t *testing.T, r *ociregistry.Server) *http.Client {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: r.RootCAs(), MinVersion: tls.VersionTLS12}}}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

// fetch reads a path of the client's repository, such as /tags/list.
func fetch(t *testing.T, r *registry, path string) []byte {
	t.Helper()
	resp, err := r.send(t.Context(), http.MethodGet, r.base+"/v2/"+r.name+path, r.pullScope(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d, %v", path, resp.StatusCode, err)
	}
	return body
}

// pushTo pushes the fixture's chart to the registry as jane.
func pushTo(t *testing.T, r *ociregistry.Server, chart, token string) (string, error) {
	t.Helper()
	return runPushChart(t.Context(), pushChartOptions{
		registryAccess: registryAccess{registry: r.URL(), user: "jane", token: token}, chart: chart,
	}, registryClient(t, r))
}

// TestRunPushChart: the chart's configuration, archive and manifest reach
// its repository byte for byte under the manifest's digest, without a tag,
// with a token of the repository; pushing it again uploads nothing.
func TestRunPushChart(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	c, err := readChart(fx.chart)
	if err != nil {
		t.Fatal(err)
	}
	r := startRegistry(t)
	ref, err := pushTo(t, r, fx.chart, "test-token")
	if err != nil || ref != "ghcr.io/ravindu-rev/charts/ruralz@"+c.digest {
		t.Fatalf("runPushChart = %q, %v, want the reference by the digest %s", ref, err, c.digest)
	}
	if got, ok := r.Manifest(chartRepo, c.digest); !ok || !bytes.Equal(got, c.manifest) {
		t.Errorf("the registry holds the manifest %s, want %s", got, c.manifest)
	}
	read := registryAt(t, r, chartRepository)
	if !bytes.Equal(fetch(t, read, "/blobs/"+c.doc.Config.Digest), c.config) || !bytes.Equal(fetch(t, read, "/blobs/"+c.doc.Layers[0].Digest), c.archive) {
		t.Error("the registry holds other blobs than the layout")
	}
	var tags struct {
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal(fetch(t, read, "/tags/list"), &tags); err != nil || len(tags.Tags) != 0 {
		t.Errorf("the chart has the tags %v before its release is published, %v", tags.Tags, err)
	}

	before := len(r.Requests())
	if _, err := pushTo(t, r, fx.chart, "test-token"); err != nil {
		t.Fatal(err)
	}
	for _, req := range r.Requests()[before:] {
		if req.Method == http.MethodPost || req.Method == http.MethodPut && !strings.HasSuffix(req.Path, "/manifests/"+c.digest) {
			t.Errorf("pushing the chart again uploads: %s %s", req.Method, req.Path)
		}
	}
}

// TestRunPushChartErrors: a refused sign-in, an answer the push does not
// expect and an upload elsewhere stop it; the token reaches no other host.
func TestRunPushChartErrors(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	c, err := readChart(fx.chart)
	if err != nil {
		t.Fatal(err)
	}
	other := ociregistry.Start(t, ociregistry.Options{})
	// answer answers the requests of a method to a path with a status.
	answer := func(method, path string, status int, header map[string]string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != method || !strings.Contains(r.URL.Path, path) || r.Header.Get("Authorization") == "" {
				return false
			}
			for k, v := range header {
				w.Header().Set(k, v)
			}
			w.WriteHeader(status)
			return true
		}
	}
	for _, tc := range []struct {
		name, token string
		intercept   func(http.ResponseWriter, *http.Request) bool
		tamper      []byte
		want        string
	}{
		{name: "credentials", token: "wrong", want: "registry token: 401"},
		{name: "no token", want: "no registry token"},
		{name: "blob check", token: "test-token", intercept: answer(http.MethodHead, "/blobs/", 500, nil), want: "HEAD blob " + c.doc.Config.Digest + ": 500"},
		{name: "upload refused", token: "test-token", intercept: answer(http.MethodPost, "/blobs/uploads/", 403, nil), want: "POST upload of blob " + c.doc.Config.Digest + ": 403"},
		{name: "upload without a location", token: "test-token", intercept: answer(http.MethodPost, "/blobs/uploads/", 202, nil), want: "no Location header"},
		{
			name: "upload at another host", token: "test-token",
			intercept: answer(http.MethodPost, "/blobs/uploads/", 202, map[string]string{"Location": other.URL() + "/v2/" + chartRepo + "/blobs/uploads/1"}),
			want:      "names the upload of blob " + c.doc.Config.Digest + " at another host, " + other.URL(),
		},
		{
			name: "upload without TLS", token: "test-token",
			intercept: func(w http.ResponseWriter, r *http.Request) bool {
				return answer(http.MethodPost, "/blobs/uploads/", 202, map[string]string{"Location": "http://" + r.Host + "/v2/"})(w, r)
			},
			want: "at another host, http://",
		},
		{name: "blob refused", token: "test-token", intercept: answer(http.MethodPut, "/blobs/uploads/", 400, nil), want: "PUT blob " + c.doc.Config.Digest + ": 400"},
		{name: "manifest refused", token: "test-token", intercept: answer(http.MethodPut, "/manifests/", 400, nil), want: "PUT manifest " + c.digest + ": 400"},
		{
			name: "another digest stored", token: "test-token",
			intercept: answer(http.MethodPut, "/manifests/", 201, map[string]string{"Docker-Content-Digest": "sha256:" + strings.Repeat("0", 64)}),
			want:      "the registry stored sha256:0000",
		},
		{name: "another manifest returned", token: "test-token", tamper: []byte("{}"), want: "the registry returned content of digest sha256:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startRegistry(t)
			r.Intercept(tc.intercept)
			if tc.tamper != nil {
				r.Tamper(c.digest, tc.tamper)
			}
			if ref, err := pushTo(t, r, fx.chart, tc.token); err == nil || ref != "" || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("runPushChart = %q, %v, want an error containing %q", ref, err, tc.want)
			}
		})
	}
	if got := other.Requests(); len(got) != 0 {
		t.Errorf("the push reached another host: %+v", got)
	}
	r := ociregistry.Start(t, ociregistry.Options{})
	if _, err := pushTo(t, r, t.TempDir(), "test-token"); err == nil || !strings.Contains(err.Error(), "chart layout ") || len(r.Requests()) != 0 {
		t.Errorf("a missing layout: %v after %d requests, want an error before any", err, len(r.Requests()))
	}
}

// TestRepositoryChart: the repository's own chart packages, and its
// Chart.yaml names a development version, the chart and this repository.
func TestRepositoryChart(t *testing.T) {
	data := []byte(readRepo(t, chartSource+"/"+chartMetadataFile))
	md, err := readChartMetadata(t.Context(), data)
	if err != nil {
		t.Fatal(err)
	}
	if problems := md.problems("0.0.0-dev"); len(problems) > 0 {
		t.Errorf("%s/%s: %q", chartSource, chartMetadataFile, problems)
	}
	versioned, err := versionedMetadata(data, "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if md, err = readChartMetadata(t.Context(), versioned); err != nil || len(md.problems("1.2.3")) > 0 {
		t.Errorf("Chart.yaml at 1.2.3: %+v, %v", md, err)
	}
}
