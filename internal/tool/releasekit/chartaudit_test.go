// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// craftChart replaces the archive of the fixture's chart with a
// gzip-compressed tar written by write, and records its size and digest in
// the manifest.
func craftChart(t *testing.T, fx *fixture, gzName string, write func(tw *tar.Writer, members []stored)) {
	t.Helper()
	path := filepath.Join(fx.out, "ruralz-"+fx.version+".tgz")
	members, _, err := readTarGz(readBack(t, path))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.Name = gzName
	tw := tar.NewWriter(gz)
	write(tw, members)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, buf.String())
	rewriteManifest(t, fx, func(m *manifest) { m.Chart.Size, m.Chart.SHA256 = int64(buf.Len()), sha256Hex(buf.Bytes()) })
}

// replaceIn rewrites the archive of the fixture's chart with old replaced by
// now in the member name.
func replaceIn(name, old, now string) func(t *testing.T, fx *fixture) {
	return func(t *testing.T, fx *fixture) {
		craftChart(t, fx, "", func(tw *tar.Writer, ms []stored) {
			for _, s := range ms {
				if s.Path == name {
					if !bytes.Contains(s.Data, []byte(old)) {
						t.Fatalf("%s holds no %q", name, old)
					}
					s.Data = bytes.ReplaceAll(s.Data, []byte(old), []byte(now))
				}
				put(t, tw, s, nil)
			}
		})
	}
}

// helmPrinting is a Helm that lints every chart and renders text.
func helmPrinting(text string) helmRunner {
	return func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "template" {
			return []byte(text), nil
		}
		return nil, nil
	}
}

// TestVerifyChart: each way the chart of a release can differ from its
// manifest, the repository, the version or what Helm accepts is its own
// finding.
func TestVerifyChart(t *testing.T) {
	inRepo := func(name, content string) func(*testing.T, *fixture) {
		return func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.root, filepath.FromSlash(name)), content)
		}
	}
	inManifest := func(change func(*chartInfo)) func(*testing.T, *fixture) {
		return func(t *testing.T, fx *fixture) { rewriteManifest(t, fx, func(m *manifest) { change(&m.Chart) }) }
	}
	each := func(edit func(*tar.Header)) func(*testing.T, *fixture) {
		return func(t *testing.T, fx *fixture) {
			craftChart(t, fx, "", func(tw *tar.Writer, ms []stored) {
				for _, s := range ms {
					put(t, tw, s, edit)
				}
			})
		}
	}
	const archive = "ruralz-0.1.0.tgz"
	for _, c := range []struct {
		name   string
		change func(t *testing.T, fx *fixture)
		want   string
	}{
		{"archive bytes", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.out, archive), "other bytes")
		}, archive + " does not match its manifest size and SHA-256"},
		{"archive unreadable", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.out, archive), "other bytes")
		}, archive + ": unreadable archive"},
		{"archive missing", func(_ *testing.T, fx *fixture) {
			_ = os.Remove(filepath.Join(fx.out, archive))
		}, archive + " is missing"},
		{"repository template", inRepo("deploy/helm/templates/nodes.yaml", "kind: List\n"), archive + ": ruralz/templates/nodes.yaml differs from the repository's"},
		{"repository template added", inRepo("deploy/helm/templates/late.yaml", "kind: List\n"), archive + ": missing ruralz/templates/late.yaml"},
		{"repository template removed", func(_ *testing.T, fx *fixture) {
			_ = os.Remove(filepath.Join(fx.root, "deploy", "helm", "templates", "nodes.yaml"))
		}, archive + ": unexpected member ruralz/templates/nodes.yaml"},
		{
			"repository Chart.yaml", inRepo("deploy/helm/Chart.yaml", strings.Replace(fixtureChart, "on Kubernetes", "everywhere", 1)),
			archive + ": ruralz/Chart.yaml differs from the repository's at version 0.1.0",
		},
		{"repository LICENSE", inRepo("LICENSE", "changed\n"), archive + ": ruralz/LICENSE differs from the repository's"},
		{"repository NOTICE", inRepo("NOTICE", "Ruralz\nCopyright 2027 Revington\n"), archive + ": ruralz/NOTICE differs from the repository's"},
		{
			"version", replaceIn("ruralz/Chart.yaml", "\nversion: 0.1.0\n", "\nversion: 0.0.9\n"),
			archive + `: Chart.yaml has version "0.0.9" and appVersion "0.1.0", want 0.1.0 for both`,
		},
		{
			"appVersion", replaceIn("ruralz/Chart.yaml", "\nappVersion: 0.1.0\n", "\nappVersion: 0.0.9\n"),
			archive + `: Chart.yaml has version "0.1.0" and appVersion "0.0.9", want 0.1.0 for both`,
		},
		{
			"images of another appVersion", replaceIn("ruralz/Chart.yaml", "\nappVersion: 0.1.0\n", "\nappVersion: 0.0.9\n"),
			archive + ": the chart's own values deploy the images [ghcr.io/ravindu-rev/ruralz-control:0.0.9 ghcr.io/ravindu-rev/ruralzd:0.0.9]," +
				" want [ghcr.io/ravindu-rev/ruralz-control:0.1.0 ghcr.io/ravindu-rev/ruralzd:0.1.0]",
		},
		{"Chart.yaml", replaceIn("ruralz/Chart.yaml", "type: application\n", "dependencies: []\n"), archive + `: Chart.yaml: json: unknown field "dependencies"`},
		{"mode", each(func(h *tar.Header) { h.Mode = 0o755 }), archive + ": ruralz/values.yaml has mode 0755, want 0644"},
		{"owner", each(func(h *tar.Header) { h.Uid = 1000 }), archive + ": ruralz/values.yaml has owner 1000:0"},
		{"time", each(func(h *tar.Header) { h.ModTime = h.ModTime.AddDate(0, 0, 1) }), archive + ": ruralz/values.yaml is dated 2026-10-02T12:30:45Z, want the commit time 2026-10-01T12:30:45Z"},
		{"gzip name", func(t *testing.T, fx *fixture) {
			craftChart(t, fx, "ruralz.tar", func(tw *tar.Writer, ms []stored) {
				for _, s := range ms {
					put(t, tw, s, nil)
				}
			})
		}, archive + ": gzip header carries a name or time"},
		{"directory", func(t *testing.T, fx *fixture) {
			craftChart(t, fx, "", func(tw *tar.Writer, ms []stored) {
				put(t, tw, stored{member: member{Path: "ruralz/", Mode: modeDir}, Dir: true, ModTime: fixtureTime()}, nil)
				for _, s := range ms {
					put(t, tw, s, nil)
				}
			})
		}, archive + ": unexpected member ruralz/"},
		{"unsorted", func(t *testing.T, fx *fixture) {
			craftChart(t, fx, "", func(tw *tar.Writer, ms []stored) {
				for _, s := range slices.Backward(ms) {
					put(t, tw, s, nil)
				}
			})
		}, archive + ": members are not sorted and unique"},
		{"manifest name", inManifest(func(c *chartInfo) { c.Name = "ruralz.tgz" }), `manifest chart {"name":"ruralz.tgz"`},
		{"manifest repository", inManifest(func(c *chartInfo) { c.Repository = "ghcr.io/ravindu-rev/ruralz" }), "manifest chart {"},
		{"manifest tags", inManifest(func(c *chartInfo) { c.Tags = append(c.Tags, "0.1") }), `"tags":["0.1.0","0.1"]`},
		{"manifest digest", inManifest(func(c *chartInfo) { c.Digest = "sha256:" + strings.Repeat("a", 64) }), ", but the manifest records sha256:aaaa"},
		{"manifest digest form", inManifest(func(c *chartInfo) { c.Digest = "sha256:abc" }), `manifest chart digest "sha256:abc" of ghcr.io/ravindu-rev/charts/ruralz is not sha256:<64 hex>`},
		{"manifest members", inManifest(func(c *chartInfo) { c.Entries = c.Entries[1:] }), archive + ": members differ from the manifest"},
		{"lint", func(_ *testing.T, fx *fixture) {
			fx.helm = func(ctx context.Context, args ...string) ([]byte, error) {
				if args[0] == "lint" {
					return nil, &helmRefusal{args: args, output: "[ERROR] values.yaml: bad\n\nError: 1 chart(s) failed\n"}
				}
				return stubHelm(ctx, args...)
			}
		}, archive + ": [ERROR] values.yaml: bad Error: 1 chart(s) failed"},
		{"template", replaceIn("ruralz/templates/nodes.yaml", "kind: StatefulSet", `{{ fail "no" }}`), archive + ": helm template ruralz "},
		{"another image", func(_ *testing.T, fx *fixture) {
			fx.helm = helmPrinting("containers:\n  - image: ghcr.io/ravindu-rev/ruralzd:0.1.0\n  - image: docker.io/library/redis:8\n")
		}, "deploy the images [docker.io/library/redis:8 ghcr.io/ravindu-rev/ruralzd:0.1.0], want ["},
		{"nothing rendered", func(_ *testing.T, fx *fixture) { fx.helm = helmPrinting("") }, "deploy the images [], want ["},
		{"no YAML rendered", func(_ *testing.T, fx *fixture) { fx.helm = helmPrinting("image: [unclosed\n") }, archive + ": helm template printed no YAML the audit reads"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, "0.1.0")
			fx.release(t)
			c.change(t, fx)
			if got := fx.verify(t); !hasFinding(got, c.want) {
				t.Errorf("findings %q\nlack %q", got, c.want)
			}
		})
	}
}

// TestVerifyChartErrors: a Helm that cannot run and a Git that cannot list
// the chart are errors, not findings.
func TestVerifyChartErrors(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	fx.release(t)
	broken := errors.New("exec format error")
	for _, command := range []string{"lint", "template"} {
		d := fx.verifyDeps()
		d.helm = func(ctx context.Context, args ...string) ([]byte, error) {
			if args[0] == command {
				return nil, broken
			}
			return stubHelm(ctx, args...)
		}
		if findings, err := runVerify(t.Context(), fx.verifyOptions(), d); !errors.Is(err, broken) {
			t.Errorf("helm %s that cannot run: %q %v, want the error", command, findings, err)
		}
	}
	d := fx.verifyDeps()
	d.git = func(context.Context, string, ...string) ([]byte, error) { return nil, broken }
	if findings, err := runVerify(t.Context(), fx.verifyOptions(), d); !errors.Is(err, broken) {
		t.Errorf("a Git that cannot run: %q %v, want the error", findings, err)
	}
}

// TestRenderedImages: every image a rendered object names, init containers
// and custom resources included, once and sorted.
func TestRenderedImages(t *testing.T) {
	got, err := renderedImages(t.Context(), []byte(`---
# Source: ruralz/templates/a.yaml
kind: StatefulSet
spec:
  template:
    spec:
      initContainers:
        - {name: a, image: "example.com/b:1"}
      containers:
        - name: b
          image: example.com/a:1@sha256:0
        - name: c
          image: example.com/b:1
---
kind: Other
spec:
  image:
    repository: example.com/c
  imagePullPolicy: Always
`))
	if want := []string{"example.com/a:1@sha256:0", "example.com/b:1"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("renderedImages = %q, %v, want %q", got, err, want)
	}
}
