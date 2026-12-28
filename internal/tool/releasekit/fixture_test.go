// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fixtureCommit and fixtureTime are the commit and commit time of the
// fixture release.
const fixtureCommit = "0123456789abcdef0123456789abcdef01234567"

func fixtureTime() time.Time { return time.Date(2026, 10, 1, 12, 30, 45, 0, time.UTC) }

// fixtureNotice is the fixture repository's NOTICE.
const fixtureNotice = "Ruralz\nCopyright 2026 Revington\n"

// fixtureChart is the Chart.yaml of the fixture repository, and
// fixtureTemplate one of its templates, which names an image of a release at
// the chart's appVersion.
const (
	fixtureChart = `# Packaging sets both to the product version.
apiVersion: v2
name: ruralz
description: Ruralz on Kubernetes
type: application
version: 0.0.0-dev
appVersion: 0.0.0-dev
kubeVersion: ">=1.30.0-0"
home: https://github.com/ravindu-rev/ruralz
sources:
  - https://github.com/ravindu-rev/ruralz
keywords: [gateway]
maintainers:
  - name: Revington
    email: chart@example.com
  - name: Contributors
annotations:
  artifacthub.io/license: Apache-2.0
`
	fixtureTemplate = `apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: {{ .Release.Name }}-%[1]s
spec:
  template:
    spec:
      initContainers:
        - name: volume
          image: ghcr.io/ravindu-rev/%[2]s:{{ .Chart.AppVersion }}
      containers:
        - name: %[1]s
          image: "ghcr.io/ravindu-rev/%[2]s:{{ .Chart.AppVersion }}"
`
)

// fixture is a repository root, build output, notices, the chart's and the
// images' layouts and an OpenSSF Scorecard result for package, with a stub
// git, a stub Helm and stub build facts.
type fixture struct {
	root, dist, notices, out string
	// chart is the OCI layout of the chart.
	chart string
	// image holds the OCI layout of each fixture image, <image name>/;
	// empty packages none.
	image string
	// scorecard is the OpenSSF Scorecard result; empty packages none.
	scorecard string
	version   string
	// helm stands in for Helm.
	helm helmRunner
	// deps are the modules every fake binary links.
	deps []*debug.Module
	// tweak changes the facts of one target, such as "ruralz_linux_amd64".
	tweak map[string]func(*buildFacts)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readBack reads a file the test wrote or built. It reads through os.Open,
// which gosec does not count as a taint source as it does os.ReadFile, so
// data the tests write back never makes writeFile, which has more callers
// than gosec examines, a nondeterministic finding.
func readBack(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // A file the test itself wrote or built.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// thirdPartyText is a THIRD_PARTY_LICENSES with a section per component.
func thirdPartyText(goVersion string, deps []*debug.Module) string {
	var b strings.Builder
	b.WriteString("THIRD_PARTY_LICENSES\n\n" + sectionRule + "\n" + stdHeading + " " + goVersion + "\nLicense: BSD-3-Clause\n")
	for _, d := range deps {
		fmt.Fprintf(&b, "\n%s\n%s %s\nLicense: MIT\n", sectionRule, d.Path, d.Version)
	}
	return b.String()
}

// newFixture lays out a repository, every artifact's fake binary and its
// notices for version, those that only an image holds included, the layouts
// of its chart and images and an OpenSSF Scorecard result.
func newFixture(t *testing.T, version string) *fixture {
	t.Helper()
	base := t.TempDir()
	fx := &fixture{
		root: filepath.Join(base, "repo"), dist: filepath.Join(base, "dist"),
		notices: filepath.Join(base, "dist", "notices"), out: filepath.Join(base, "release"),
		scorecard: filepath.Join(base, "dist", "scorecard", scorecardName), version: version, helm: stubHelm,
		deps:  []*debug.Module{{Path: "example.com/Upper/mod", Version: "v1.2.3+incompatible"}},
		tweak: map[string]func(*buildFacts){},
	}
	files := map[string]string{
		"LICENSE":                                          "Apache License\nVersion 2.0, January 2004\n",
		"README.md":                                        "# Ruralz\n",
		"NOTICE":                                           fixtureNotice,
		"go.mod":                                           "module github.com/ravindu-rev/ruralz\n\ngo 1.26.0\n\ntoolchain go1.27.3\n",
		"deploy/systemd/ruralzd.service":                   "[Service]\nType=notify\n",
		"deploy/systemd/ruralzd-handover":                  "#!/usr/bin/env bash\nexit 0\n",
		"deploy/systemd/ruralzd.env":                       "RURALZ_CONFIG=/etc/ruralzd/bundle\n",
		"deploy/systemd/99-ruralzd.conf":                   "net.ipv4.tcp_migrate_req = 1\n",
		"deploy/systemd/ruralzd.sysusers":                  "u ruralz - \"Ruralz Gateway\" /var/lib/ruralz\n",
		"deploy/systemd/ruralz-control.service":            "[Service]\nType=notify\n",
		"deploy/systemd/ruralz-control.env":                "RURALZ_ADVERTISE=control-1.example.internal:8092\n",
		"deploy/systemd/ruralz-control.sysusers":           "u ruralz-control - \"Ruralz Control\" /var/lib/ruralz-control\n",
		"api/schema/ruralz/v1alpha1/authoring.schema.json": `{"title":"authoring"}` + "\n",
		"api/schema/ruralz/v1alpha1/rendered.schema.json":  `{"title":"rendered"}` + "\n",
		"api/schema/ruralz/v1beta1/authoring.schema.json":  `{"title":"authoring v1beta1"}` + "\n",
		"api/schema/ruralz/v1beta1/rendered.schema.json":   `{"title":"rendered v1beta1"}` + "\n",
		"api/openapi/ruralz-control-v1.yaml":               "openapi: 3.1.0\n",
		"deploy/crds/ruralz-crds.yaml":                     "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n",
		"deploy/helm/.helmignore":                          "*.tgz\n",
		"deploy/helm/Chart.yaml":                           fixtureChart,
		"deploy/helm/values.yaml":                          "nodes: {}\n",
		"deploy/helm/templates/control.yaml":               fmt.Sprintf(fixtureTemplate, "control", "ruralz-control"),
		"deploy/helm/templates/nodes.yaml":                 fmt.Sprintf(fixtureTemplate, "nodes", "ruralzd"),
	}
	for name, content := range files {
		writeFile(t, filepath.Join(fx.root, filepath.FromSlash(name)), content)
	}
	for _, a := range slices.Concat(artifacts(), imageArtifacts()) {
		writeFile(t, filepath.Join(fx.dist, a.distDir(), a.executable()), "fake:"+a.Binary+":"+a.OS+":"+a.Arch)
		writeFile(t, filepath.Join(fx.notices, a.target(), noticeMember), fixtureNotice+"\nThird-party notices\n")
		writeFile(t, filepath.Join(fx.notices, a.target(), thirdPartyMember), thirdPartyText("go1.27.3", fx.deps))
	}
	writeFile(t, fx.scorecard, fixtureScorecard(t))
	fx.writeChart(t)
	fx.writeImages(t, "", nil)
	return fx
}

// fixtureScorecard is a result as Scorecard 5.7.0 writes it, of every check
// it runs, measured on fixtureCommit after it was made; the checks
// Branch-Protection and Packaging have no result.
func fixtureScorecard(t *testing.T) string {
	t.Helper()
	return string(readBack(t, filepath.Join("testdata", scorecardName)))
}

// writeChart packages the fixture's chart into a fresh layout.
func (fx *fixture) writeChart(t *testing.T) {
	t.Helper()
	fx.chart = filepath.Join(t.TempDir(), "chart")
	if _, err := runChart(t.Context(), chartOptions{root: fx.root, version: fx.version, commit: fixtureCommit, out: fx.chart}, stubGit); err != nil {
		t.Fatal(err)
	}
}

// layout is the OCI layout of the fixture image name.
func (fx *fixture) layout(name string) string { return filepath.Join(fx.image, name) }

// stubGit answers the commit time of fixtureCommit, lists every file below a
// directory as tracked at that commit and none as changed since, and fails
// otherwise.
func stubGit(_ context.Context, root string, args ...string) ([]byte, error) {
	switch {
	case len(args) > 0 && args[0] == "show" && slices.Contains(args, fixtureCommit):
		return []byte(strconv.FormatInt(fixtureTime().Unix(), 10) + "\n"), nil
	case len(args) > 0 && args[0] == "diff" && slices.Contains(args, fixtureCommit):
		return nil, nil
	case len(args) > 0 && args[0] == "ls-files" && !slices.Contains(args, "--cached"):
		return nil, nil
	case len(args) > 0 && args[0] == "ls-files":
		var out []byte
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(args[len(args)-1])), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, path)
			out = append(out, filepath.ToSlash(rel)+"\x00"...)
			return err
		})
		return out, err
	}
	return nil, fmt.Errorf("stub git: unexpected %q", args)
}

// stubHelm stands in for Helm over the archive its last argument names: it
// refuses a chart whose templates call fail, and renders the others with the
// release's name and the appVersion of the archive's Chart.yaml.
func stubHelm(ctx context.Context, args ...string) ([]byte, error) {
	data, err := os.ReadFile(args[len(args)-1])
	if err != nil {
		return nil, err
	}
	members, _, err := readTarGz(data)
	if err != nil {
		return nil, &helmRefusal{args: args, output: err.Error()}
	}
	var md chartMetadata
	templates := ""
	for _, m := range members {
		switch {
		case m.Path == "ruralz/Chart.yaml":
			if md, err = readChartMetadata(ctx, m.Data); err != nil {
				return nil, err
			}
		case strings.HasPrefix(m.Path, "ruralz/templates/"):
			templates += "---\n# Source: " + m.Path + "\n" + string(m.Data)
		}
	}
	if strings.Contains(templates, "{{ fail") {
		return nil, &helmRefusal{args: args, output: "Error: execution error\n  at (ruralz/templates):\n"}
	}
	switch strings.Join(args[:len(args)-1], " ") {
	case "lint --strict":
		return []byte("==> Linting\n"), nil
	case "template ruralz":
		return []byte(strings.NewReplacer("{{ .Release.Name }}", "ruralz", "{{ .Chart.AppVersion }}", md.AppVersion).Replace(templates)), nil
	}
	return nil, fmt.Errorf("stub helm: unexpected %q", args)
}

// facts returns stub build facts: a fake binary "fake:<binary>:<os>:<arch>"
// reads as a release build of that artifact at the fixture commit.
func (fx *fixture) facts() func([]byte) (buildFacts, error) {
	return func(data []byte) (buildFacts, error) {
		parts := strings.Split(string(data), ":")
		if len(parts) != 4 || parts[0] != "fake" {
			return buildFacts{}, errors.New("not a Go binary with build information")
		}
		bin, goos, goarch := parts[1], parts[2], parts[3]
		f := buildFacts{
			Info: &buildinfo.BuildInfo{
				GoVersion: "go1.27.3",
				Path:      modulePath + "/cmd/" + bin,
				Main:      debug.Module{Path: modulePath, Version: "v" + fx.version},
				Deps:      fx.deps,
				Settings: []debug.BuildSetting{
					{Key: "-trimpath", Value: "true"},
					{Key: "CGO_ENABLED", Value: "0"},
					{Key: "GOARCH", Value: goarch},
					{Key: "GOOS", Value: goos},
					{Key: "vcs.revision", Value: fixtureCommit},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			Stripped: true,
			Format:   formatFor(goos),
		}
		if tw := fx.tweak[bin+"_"+goos+"_"+goarch]; tw != nil {
			tw(&f)
		}
		return f, nil
	}
}

// options are the package flags of the fixture.
func (fx *fixture) options() packageOptions {
	return packageOptions{
		root: fx.root, dist: fx.dist, notices: fx.notices, out: fx.out, version: fx.version, commit: fixtureCommit,
		chart: fx.chart, image: fx.image, scorecard: fx.scorecard,
	}
}

func (fx *fixture) pkgDeps() packageDeps {
	return packageDeps{git: stubGit, facts: fx.facts()}
}

// sbomFor is a CycloneDX 1.7 SBOM naming the given modules.
func sbomFor(deps []*debug.Module) string {
	var comps []string
	for _, d := range deps {
		comps = append(comps, fmt.Sprintf(`{"type":"library","purl":"pkg:golang/%s@%s?type=module"}`,
			strings.ToLower(d.Path), strings.ReplaceAll(d.Version, "+", "%2B")))
	}
	return `{"bomFormat":"CycloneDX","specVersion":"1.7","components":[` + strings.Join(comps, ",") + `]}`
}

// release builds a complete release directory in the order of make
// release-dry-run: package, an SBOM per archive, each image's SBOM merged
// from a scan per platform image, the notes, then SHA256SUMS.
func (fx *fixture) release(t *testing.T) *manifest {
	t.Helper()
	m, err := runPackage(t.Context(), fx.options(), fx.pkgDeps())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range m.Archives {
		writeFile(t, filepath.Join(fx.out, a.SBOM), sbomFor(fx.deps))
	}
	if m.imagesRecorded() {
		if _, err := runSBOM(sbomOptions{manifest: filepath.Join(fx.out, manifestName), scans: fx.writeScans(t, m)}); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(fx.out, notesName), notesTitle(fx.version)+"\n\nnotes\n")
	findings, err := runChecksums(fx.out)
	if err != nil || len(findings) > 0 {
		t.Fatalf("checksums: %v %v", findings, err)
	}
	return m
}

// verifyOptions are the verify flags of the fixture, and verifyDeps its
// stand-ins.
func (fx *fixture) verifyOptions() verifyOptions {
	return verifyOptions{
		root: fx.root, manifest: filepath.Join(fx.out, manifestName), image: fx.image, dist: fx.dist, notices: fx.notices,
	}
}

func (fx *fixture) verifyDeps() verifyDeps {
	return verifyDeps{facts: fx.facts(), git: stubGit, helm: fx.helm}
}

// verify audits the fixture's release directory and images.
func (fx *fixture) verify(t *testing.T) []string {
	t.Helper()
	findings, err := runVerify(t.Context(), fx.verifyOptions(), fx.verifyDeps())
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

// resum rewrites SHA256SUMS after a test changed a release file, so the
// audit reports the change itself rather than stale checksums.
func (fx *fixture) resum(t *testing.T) {
	t.Helper()
	_ = os.Remove(filepath.Join(fx.out, checksumsName))
	findings, err := runChecksums(fx.out)
	if err != nil || len(findings) > 0 {
		t.Fatalf("checksums: %v %v", findings, err)
	}
}

// hasFinding reports whether a finding contains want.
func hasFinding(findings []string, want string) bool {
	return slices.ContainsFunc(findings, func(f string) bool { return strings.Contains(f, want) })
}
