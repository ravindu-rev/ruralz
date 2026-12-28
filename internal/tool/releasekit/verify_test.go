// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestVerifyRelease: a complete release directory and its images pass the
// audit, with or without the Sigstore bundle, for a release and for a
// development build; a development build may record no images, but not only
// some of them.
func TestVerifyRelease(t *testing.T) {
	for _, version := range []string{"0.1.0", "0.1.0-3-gabcdef1", "0.0.0-dev"} {
		fx := newFixture(t, version)
		fx.release(t)
		if got := fx.verify(t); len(got) != 0 {
			t.Errorf("%s: findings %q", version, got)
		}
		writeFile(t, filepath.Join(fx.out, signatureName), `{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json"}`)
		if got := fx.verify(t); len(got) != 0 {
			t.Errorf("%s with a signature: findings %q", version, got)
		}
	}
	dev := newFixture(t, "0.0.0-dev")
	layouts := dev.image
	dev.image = ""
	dev.release(t)
	if got := dev.verify(t); len(got) != 0 {
		t.Errorf("a development build without images: findings %q", got)
	}
	unmeasured := newFixture(t, "0.0.0-dev")
	unmeasured.scorecard = ""
	unmeasured.release(t)
	if got := unmeasured.verify(t); len(got) != 0 {
		t.Errorf("a development build without an OpenSSF Scorecard result: findings %q", got)
	}
	// Image layouts given for a build that recorded none are a finding.
	dev.image = layouts
	if got := dev.verify(t); !hasFinding(got, "the manifest records no images, but -image names the layouts in") {
		t.Errorf("layouts for a build without images: findings %q", got)
	}
	some := newFixture(t, "0.0.0-dev")
	some.release(t)
	rewriteManifest(t, some, func(m *manifest) { m.Images[1] = images(m.Version)[1] })
	_ = os.Remove(filepath.Join(some.out, "ruralz-control_0.0.0-dev_image.cdx.json"))
	some.resum(t)
	if got := some.verify(t); len(got) != 1 || !hasFinding(got, "the manifest records no image ghcr.io/ravindu-rev/ruralz-control beside the others of its build") {
		t.Errorf("a development build with one image of two: findings %q", got)
	}
}

// rewriteManifest applies change to the release manifest on disk.
func rewriteManifest(t *testing.T, fx *fixture, change func(*manifest)) {
	t.Helper()
	p := filepath.Join(fx.out, manifestName)
	m, err := readManifest(p)
	if err != nil {
		t.Fatal(err)
	}
	change(m)
	data, err := encodeManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, p, string(data))
}

// TestVerifyFindings: each way a release directory can drift from its
// manifest, the repository or the release rules is its own finding.
func TestVerifyFindings(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, fx *fixture)
		want   string
	}{
		{"archive bytes", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.out, "ruralz_0.1.0_linux_arm64.tar.gz"), "other bytes")
		}, "ruralz_0.1.0_linux_arm64.tar.gz does not match its manifest size and SHA-256"},
		{"archive missing", func(_ *testing.T, fx *fixture) {
			_ = os.Remove(filepath.Join(fx.out, "ruralz_0.1.0_windows_amd64.zip"))
		}, "ruralz_0.1.0_windows_amd64.zip is missing"},
		{"repository LICENSE", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.root, "LICENSE"), "changed\n")
		}, "LICENSE differs from the repository's"},
		{"repository unit", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.root, "deploy", "systemd", "ruralzd.service"), "[Service]\nType=simple\n")
		}, "ruralzd_0.1.0_linux_amd64.tar.gz: deploy/systemd/ruralzd.service differs from the repository's"},
		{"repository sysusers", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.root, "deploy", "systemd", "ruralzd.sysusers"), "u ruralz 990 \"Ruralz Gateway\" /var/lib/ruralz\n")
		}, "ruralzd_0.1.0_linux_arm64.tar.gz: deploy/systemd/ruralzd.sysusers differs from the repository's"},
		{"repository ruralz-control unit", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.root, "deploy", "systemd", "ruralz-control.service"), "[Service]\nType=simple\n")
		}, "ruralz-control_0.1.0_linux_arm64.tar.gz: deploy/systemd/ruralz-control.service differs from the repository's"},
		{"SBOM missing", func(_ *testing.T, fx *fixture) {
			_ = os.Remove(filepath.Join(fx.out, "ruralzd_0.1.0_darwin_arm64.tar.gz"+sbomSuffix))
		}, "ruralzd_0.1.0_darwin_arm64.tar.gz.cdx.json is missing"},
		{"SBOM without the modules", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.out, "ruralz_0.1.0_darwin_amd64.tar.gz"+sbomSuffix), sbomFor(nil))
		}, "lacks example.com/Upper/mod v1.2.3+incompatible"},
		{"SHA256SUMS missing", func(_ *testing.T, fx *fixture) {
			_ = os.Remove(filepath.Join(fx.out, checksumsName))
		}, "SHA256SUMS is missing"},
		{"SHA256SUMS altered", func(t *testing.T, fx *fixture) {
			data := readBack(t, filepath.Join(fx.out, checksumsName))
			writeFile(t, filepath.Join(fx.out, checksumsName), string(data)+strings.Repeat("0", 64)+"  extra.zip\n")
		}, "SHA256SUMS does not list exactly"},
		// The manifest is published and listed in SHA256SUMS: even an edit
		// that keeps its content, such as compact JSON, is found.
		{"manifest reformatted", func(t *testing.T, fx *fixture) {
			m, err := readManifest(filepath.Join(fx.out, manifestName))
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(fx.out, manifestName), string(data)+"\n")
		}, "SHA256SUMS does not list exactly every other file of the release directory with its SHA-256"},
		{"SHA256SUMS without the SBOMs", func(t *testing.T, fx *fixture) {
			var kept []string
			for _, l := range strings.SplitAfter(string(readBack(t, filepath.Join(fx.out, checksumsName))), "\n") {
				if !strings.HasSuffix(strings.TrimSpace(l), sbomSuffix) {
					kept = append(kept, l)
				}
			}
			writeFile(t, filepath.Join(fx.out, checksumsName), strings.Join(kept, ""))
		}, "SHA256SUMS does not list exactly every other file"},
		{"release without its images", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Images = images(m.Version) })
			_ = os.Remove(filepath.Join(fx.out, "ruralzd_0.1.0_image.cdx.json"))
			_ = os.Remove(filepath.Join(fx.out, "ruralz-control_0.1.0_image.cdx.json"))
			fx.resum(t)
		}, "the release 0.1.0 records no image ghcr.io/ravindu-rev/ruralzd: a release ships its images"},
		{"release without one image", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Images[1] = images(m.Version)[1] })
			_ = os.Remove(filepath.Join(fx.out, "ruralz-control_0.1.0_image.cdx.json"))
			fx.resum(t)
		}, "the release 0.1.0 records no image ghcr.io/ravindu-rev/ruralz-control: a release ships its images"},
		{"image digest", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Images[0].Digest = "sha256:abc" })
		}, `manifest image index digest "sha256:abc" of ghcr.io/ravindu-rev/ruralzd is not sha256:<64 hex>`},
		{"platform digests without an index", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Images[1].Digest = "" })
		}, "manifest image plan of ghcr.io/ravindu-rev/ruralz-control lists platform manifests"},
		{"image digests out of order", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { slices.Reverse(m.Images[0].Manifests) })
		}, "manifest image digests of ghcr.io/ravindu-rev/ruralzd are for [linux/arm64 linux/amd64], want one per platform [linux/amd64 linux/arm64] in that order"},
		{"layout of another image", func(t *testing.T, fx *fixture) {
			fx.writeImages(t, "ruralz-control", func(s *platformFixture) { s.Config["created"] = "2026-10-02T00:00:00Z" })
		}, "ruralz-control holds the index"},
		{"no layouts", func(_ *testing.T, fx *fixture) { fx.image = "" }, "give the image layouts with -image to audit it"},
		{"one layout missing", func(_ *testing.T, fx *fixture) {
			_ = os.RemoveAll(fx.layout("ruralz-control"))
		}, "ruralz-control: open "},
		{"image SBOM missing", func(_ *testing.T, fx *fixture) {
			_ = os.Remove(filepath.Join(fx.out, "ruralz-control_0.1.0_image.cdx.json"))
		}, "image SBOM ruralz-control_0.1.0_image.cdx.json is missing"},
		{"image SBOM without the modules", func(t *testing.T, fx *fixture) {
			m, err := readManifest(filepath.Join(fx.out, manifestName))
			if err != nil {
				t.Fatal(err)
			}
			scans := fx.writeScans(t, m)
			for _, pm := range m.Images[0].Manifests {
				writeFile(t, filepath.Join(scans, "ruralzd", scanName(pm.Platform)), string(fakeScan(t, pm.Digest, nil)))
			}
			if _, err := runSBOM(sbomOptions{manifest: filepath.Join(fx.out, manifestName), scans: scans}); err != nil {
				t.Fatal(err)
			}
		}, "image SBOM ruralzd_0.1.0_image.cdx.json: the linux/arm64 image lacks example.com/Upper/mod v1.2.3+incompatible, which its ruralzd links"},
		// The CLI beside ruralz-control links modules of its own, which the
		// image's SBOM must name too.
		{"image SBOM without the second binary's modules", func(_ *testing.T, fx *fixture) {
			fx.tweak["ruralz_linux_arm64"] = func(f *buildFacts) {
				f.Info.Deps = append(f.Info.Deps, &debug.Module{Path: "example.com/cli", Version: "v0.3.0"})
			}
		}, "image SBOM ruralz-control_0.1.0_image.cdx.json: the linux/arm64 image lacks example.com/cli v0.3.0, which its ruralz links"},
		// The helper is read from the build output, since no archive
		// carries it.
		{"image SBOM without the helper's modules", func(_ *testing.T, fx *fixture) {
			fx.tweak["ruralz-control-kube_linux_amd64"] = func(f *buildFacts) {
				f.Info.Deps = append(f.Info.Deps, &debug.Module{Path: "example.com/kube", Version: "v0.36.0"})
			}
		}, "image SBOM ruralz-control_0.1.0_image.cdx.json: the linux/amd64 image lacks example.com/kube v0.36.0, which its ruralz-control-kube links"},
		{"helper's build", func(_ *testing.T, fx *fixture) {
			fx.tweak["ruralz-control-kube_linux_arm64"] = func(f *buildFacts) { withSetting(f, "CGO_ENABLED", "1") }
		}, `ruralz-control-kube_linux_arm64: build setting CGO_ENABLED="1", want "0"`},
		{"helper's build with other notices", func(t *testing.T, fx *fixture) {
			fx.tweak["ruralz-control-kube_linux_amd64"] = func(f *buildFacts) { withSetting(f, "CGO_ENABLED", "1") }
			writeFile(t, filepath.Join(fx.notices, "ruralz-control-kube_linux_amd64", noticeMember), "Something else\n")
		}, "ruralz-control-kube_linux_amd64: NOTICE does not start with the repository NOTICE"},
		{"helper's notices", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.notices, "ruralz-control-kube_linux_amd64", thirdPartyMember), thirdPartyText("go1.27.3", nil))
		}, "ruralz-control-kube_linux_amd64: THIRD_PARTY_LICENSES has no section for example.com/Upper/mod v1.2.3+incompatible, which the binary links"},
		{"image SBOM of another image", func(t *testing.T, fx *fixture) {
			rewriteJSON(t, filepath.Join(fx.out, "ruralzd_0.1.0_image.cdx.json"), func(doc map[string]any) {
				doc["metadata"].(map[string]any)["component"].(map[string]any)["version"] = "sha256:" + strings.Repeat("f", 64)
			})
		}, "describes the container ghcr.io/ravindu-rev/ruralzd sha256:ffff"},
		{"image SBOM platforms", func(t *testing.T, fx *fixture) {
			rewriteJSON(t, filepath.Join(fx.out, "ruralzd_0.1.0_image.cdx.json"), func(doc map[string]any) {
				doc["components"] = doc["components"].([]any)[:1]
			})
		}, "lists 1 platform images, want 2"},
		{"notes missing", func(_ *testing.T, fx *fixture) {
			_ = os.Remove(filepath.Join(fx.out, notesName))
		}, "NOTES.md is missing"},
		{"notes title", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.out, notesName), "# Ruralz 0.0.1\n")
		}, `NOTES.md starts with "# Ruralz 0.0.1", want "# Ruralz 0.1.0"`},
		{"stray file", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.out, "extra.txt"), "x")
		}, "unexpected extra.txt in the release directory"},
		{"signature", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.out, signatureName), "{}")
		}, "SHA256SUMS.sigstore.json is not a Sigstore bundle"},
		{"schema asset", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.out, "ruralz-v1alpha1-rendered.schema.json"), "{}\n")
		}, "schema ruralz-v1alpha1-rendered.schema.json does not match its manifest size and SHA-256"},
		{"schema source", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.root, "api", "schema", "ruralz", "v1alpha1", "authoring.schema.json"), "{}\n")
		}, "schema ruralz-v1alpha1-authoring.schema.json is not a byte copy of api/schema/ruralz/v1alpha1/authoring.schema.json"},
		{"file asset", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.out, "ruralz-control-v1.openapi.yaml"), "openapi: 3.0.0\n")
		}, "file ruralz-control-v1.openapi.yaml does not match its manifest size and SHA-256"},
		{"file asset missing", func(_ *testing.T, fx *fixture) {
			_ = os.Remove(filepath.Join(fx.out, "ruralz-control-v1.openapi.yaml"))
		}, "ruralz-control-v1.openapi.yaml is missing"},
		{"file asset source", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.root, "api", "openapi", "ruralz-control-v1.yaml"), "openapi: 3.1.1\n")
		}, "file ruralz-control-v1.openapi.yaml is not a byte copy of api/openapi/ruralz-control-v1.yaml"},
		{"file asset list", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Files = nil })
		}, "manifest files [], want [ruralz-control-v1.openapi.yaml api/openapi/ruralz-control-v1.yaml ruralz-crds.yaml deploy/crds/ruralz-crds.yaml]"},
		{"CRD file", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.out, "ruralz-crds.yaml"), "apiVersion: apiextensions.k8s.io/v1beta1\n")
		}, "file ruralz-crds.yaml does not match its manifest size and SHA-256"},
		{"CRD file missing", func(_ *testing.T, fx *fixture) {
			_ = os.Remove(filepath.Join(fx.out, "ruralz-crds.yaml"))
		}, "ruralz-crds.yaml is missing"},
		{"CRD source", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.root, "deploy", "crds", "ruralz-crds.yaml"), "kind: CustomResourceDefinition\n")
		}, "file ruralz-crds.yaml is not a byte copy of deploy/crds/ruralz-crds.yaml"},
		{"release without a Scorecard result", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Scorecard = nil })
			_ = os.Remove(filepath.Join(fx.out, "scorecard.json"))
			fx.resum(t)
		}, "the release 0.1.0 has no OpenSSF Scorecard result: a release measures its repository"},
		{"Scorecard result the manifest lacks", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Scorecard = nil })
		}, "unexpected scorecard.json in the release directory"},
		{"Scorecard result missing", func(_ *testing.T, fx *fixture) {
			_ = os.Remove(filepath.Join(fx.out, "scorecard.json"))
		}, "scorecard.json is missing"},
		{"Scorecard result with another score", func(t *testing.T, fx *fixture) {
			rewriteJSON(t, filepath.Join(fx.out, "scorecard.json"), func(doc map[string]any) { doc["score"] = 9.9 })
		}, `manifest OpenSSF Scorecard result {"name":"scorecard.json","size":`},
		{"manifest with another score", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Scorecard.Score = 9.9 })
			fx.resum(t)
		}, `"score":9.9,"tool":"v5.7.0","date":"2026-10-01T13:05:10Z","commit":"` + fixtureCommit + `"}, want {"name":"scorecard.json"`},
		{"Scorecard result of another repository", func(t *testing.T, fx *fixture) {
			rewriteJSON(t, filepath.Join(fx.out, "scorecard.json"), func(doc map[string]any) {
				doc["repo"].(map[string]any)["name"] = "github.com/ossf/scorecard"
			})
		}, `scorecard.json measures the repository "github.com/ossf/scorecard", want "github.com/ravindu-rev/ruralz"`},
		{"Scorecard result of an earlier build", func(t *testing.T, fx *fixture) {
			rewriteJSON(t, filepath.Join(fx.out, "scorecard.json"), func(doc map[string]any) { doc["date"] = "2026-10-01T14:30:44+02:00" })
		}, "scorecard.json was measured at 2026-10-01T12:30:44Z, before the release's commit of 2026-10-01T12:30:45Z: measure the repository again"},
		{"Scorecard result under another name", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Scorecard.Name = "../scorecard.json" })
		}, `manifest names the OpenSSF Scorecard result "../scorecard.json", want "scorecard.json"`},
		{"go.mod toolchain", func(t *testing.T, fx *fixture) {
			writeFile(t, filepath.Join(fx.root, "go.mod"), "module m\n\ngo 1.26.0\n\ntoolchain go1.27.4\n")
		}, `manifest toolchain "go1.27.3", want go.mod's "go1.27.4"`},
		{"image plan", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Images[0].Tags = append(m.Images[0].Tags, "latest") })
		}, "manifest image plan"},
		{"archive list", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Archives = m.Archives[:8] })
		}, "manifest archives"},
		{"archive metadata", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Archives[2].Support = supportProduction })
		}, "ruralzd_0.1.0_darwin_arm64.tar.gz: manifest says ruralzd darwin/arm64 production"},
		{"commit time", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.CommitTime = "2026-10-02T00:00:00Z" })
		}, "want the commit time 2026-10-02T00:00:00Z"},
		{"manifest format", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Format = "ruralz.release.v0" })
		}, `manifest format "ruralz.release.v0"`},
		{"manifest version", func(t *testing.T, fx *fixture) {
			rewriteManifest(t, fx, func(m *manifest) { m.Version = "v0.1.0" })
		}, "manifest: version \"v0.1.0\""},
		{"binary build", func(_ *testing.T, fx *fixture) {
			fx.tweak["ruralz_linux_amd64"] = func(f *buildFacts) { f.Stripped = false }
		}, "ruralz_0.1.0_linux_amd64.tar.gz: symbol table or DWARF present"},
		{"unlisted module", func(_ *testing.T, fx *fixture) {
			fx.tweak["ruralzd_linux_amd64"] = func(f *buildFacts) {
				f.Info.Deps = append(f.Info.Deps, &debug.Module{Path: "example.com/late", Version: "v0.1.0"})
			}
		}, "ruralzd_0.1.0_linux_amd64.tar.gz: THIRD_PARTY_LICENSES has no section for example.com/late v0.1.0"},
	}
	for _, c := range cases {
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

// rewriteJSON applies change to the JSON document at p.
func rewriteJSON(t *testing.T, p string, change func(map[string]any)) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(readBack(t, p), &doc); err != nil {
		t.Fatal(err)
	}
	change(doc)
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, p, string(data))
}

// entryNamed returns the index of the layer entry named name, or -1.
func entryNamed(s *platformFixture, name string) int {
	return slices.IndexFunc(s.Entries, func(e layerEntry) bool { return e.Name == name })
}

// TestVerifyImage: each way a platform image of either image can differ
// from the one the Dockerfile builds from the release's linux binaries is a
// finding naming the image digest and platform.
func TestVerifyImage(t *testing.T) {
	setEntry := func(name string, change func(*layerEntry)) func(*platformFixture) {
		return func(s *platformFixture) {
			if i := entryNamed(s, name); i >= 0 {
				change(&s.Entries[i])
			}
		}
	}
	type imageCase struct {
		name   string
		mutate func(*platformFixture)
		want   string
	}
	gateway := []imageCase{
		{
			"binary bytes", setEntry("usr/local/bin/ruralzd", func(e *layerEntry) { e.Data = []byte("another build") }),
			"linux/amd64: /usr/local/bin/ruralzd differs from the linux ruralzd archive's binary",
		},
		{
			"binary mode", setEntry("usr/local/bin/ruralzd", func(e *layerEntry) { e.Mode = 0o700 }),
			"/usr/local/bin/ruralzd is a file of mode 0700 owned by 0:0, want a file of mode 0755 owned by 0:0",
		},
		{
			"binary owner", setEntry("usr/local/bin/ruralzd", func(e *layerEntry) { e.UID, e.GID = imageUID, imageUID }),
			"/usr/local/bin/ruralzd is a file of mode 0755 owned by 65532:65532",
		},
		{
			"data directory mode", setEntry("var/lib/ruralz/", func(e *layerEntry) { e.Mode = 0o755 }),
			"/var/lib/ruralz is a directory of mode 0755 owned by 65532:65532, want a directory of mode 0700 owned by 65532:65532",
		},
		{
			"data directory owner", setEntry("var/lib/ruralz/", func(e *layerEntry) { e.UID, e.GID = 0, 0 }),
			"/var/lib/ruralz is a directory of mode 0700 owned by 0:0",
		},
		{
			"directory untraversable", setEntry("etc/", func(e *layerEntry) { e.Mode = 0o644 }),
			"linux/amd64: /etc is a directory of mode 0644 owned by 0:0, want a directory of mode 0755 owned by 0:0",
		},
		{
			"directory writable by the Node", setEntry("var/lib/", func(e *layerEntry) { e.UID, e.GID = imageUID, imageUID }),
			"/var/lib is a directory of mode 0755 owned by 65532:65532, want a directory of mode 0755 owned by 0:0",
		},
		{
			"directory a file", setEntry("usr/share/doc/", func(e *layerEntry) { e.Name, e.Type = "usr/share/doc", tar.TypeReg }),
			"/usr/share/doc is a file of mode 0755 owned by 0:0, want a directory of mode 0755 owned by 0:0",
		},
		{
			"data directory missing", func(s *platformFixture) {
				s.Entries = slices.Delete(s.Entries, entryNamed(s, "var/lib/ruralz/"), entryNamed(s, "var/lib/ruralz/")+1)
			},
			"missing /var/lib/ruralz",
		},
		// BuildKit clamps the time of a file to the commit's and never raises
		// it: a file kept from a checkout or a cached layer older than the
		// commit gives the image another digest on another machine.
		{
			"file older than the commit", setEntry("usr/share/doc/ruralzd/LICENSE", func(e *layerEntry) { e.ModTime = fixtureTime().Add(-time.Hour) }),
			"linux/arm64: /usr/share/doc/ruralzd/LICENSE is dated 2026-10-01T11:30:45Z, want the commit time 2026-10-01T12:30:45Z",
		},
		{
			"directory newer than the commit", setEntry("usr/local/bin/", func(e *layerEntry) { e.ModTime = fixtureTime().Add(time.Second) }),
			"/usr/local/bin is dated 2026-10-01T12:30:46Z, want the commit time 2026-10-01T12:30:45Z",
		},
		{
			"data directory of a cached layer", setEntry("var/lib/ruralz/", func(e *layerEntry) { e.ModTime = fixtureTime().Add(-24 * time.Hour) }),
			"/var/lib/ruralz is dated 2026-09-30T12:30:45Z, want the commit time 2026-10-01T12:30:45Z",
		},
		{"extra file", func(s *platformFixture) {
			s.Entries = append(s.Entries, layerEntry{Name: "etc/passwd", Type: tar.TypeReg, Mode: 0o644, Data: []byte("root:x:0:0::/:/bin/sh\n")})
		}, "linux/arm64: unexpected /etc/passwd"},
		{
			"special file", setEntry("etc/ssl/certs/ca-certificates.crt", func(e *layerEntry) { e.Type, e.Data = tar.TypeSymlink, nil }),
			"/etc/ssl/certs/ca-certificates.crt is a special file of mode 0644 owned by 0:0",
		},
		{"CA bundle missing", func(s *platformFixture) {
			i := entryNamed(s, "etc/ssl/certs/ca-certificates.crt")
			s.Entries = slices.Delete(s.Entries, i, i+1)
		}, "missing /etc/ssl/certs/ca-certificates.crt"},
		{
			"CA bundle not PEM", setEntry("etc/ssl/certs/ca-certificates.crt", func(e *layerEntry) { e.Data = []byte("not a certificate\n") }),
			"/etc/ssl/certs/ca-certificates.crt is not a PEM bundle of certificates",
		},
		{"CA bundle with a key", setEntry("etc/ssl/certs/ca-certificates.crt", func(e *layerEntry) {
			e.Data = append(fixtureCABundle(), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("k")})...)
		}), "/etc/ssl/certs/ca-certificates.crt is not a PEM bundle of certificates"},
		{
			"LICENSE", setEntry("usr/share/doc/ruralzd/LICENSE", func(e *layerEntry) { e.Data = []byte("MIT\n") }),
			"/usr/share/doc/ruralzd/LICENSE differs from the repository's LICENSE",
		},
		{
			"NOTICE", setEntry("usr/share/doc/ruralzd/NOTICE", func(e *layerEntry) { e.Data = []byte("another\n") }),
			"/usr/share/doc/ruralzd/NOTICE differs from the linux ruralzd archive's NOTICE",
		},
		{"THIRD_PARTY_LICENSES without the CA bundle", setEntry("usr/share/doc/ruralzd/THIRD_PARTY_LICENSES", func(e *layerEntry) {
			e.Data = []byte(thirdPartyText("go1.27.3", []*debug.Module{{Path: "example.com/Upper/mod", Version: "v1.2.3+incompatible"}}))
		}), "/usr/share/doc/ruralzd/THIRD_PARTY_LICENSES does not end with the CA bundle's MPL-2.0 notice and source address"},
		{"THIRD_PARTY_LICENSES of another binary", setEntry("usr/share/doc/ruralzd/THIRD_PARTY_LICENSES", func(e *layerEntry) {
			e.Data = []byte(thirdPartyText("go1.27.3", nil) + caSection())
		}), "/usr/share/doc/ruralzd/THIRD_PARTY_LICENSES does not start with the archive's THIRD_PARTY_LICENSES"},
		{"CA source of another version", setEntry("usr/share/doc/ruralzd/THIRD_PARTY_LICENSES", func(e *layerEntry) {
			e.Data = bytes.Replace(e.Data, []byte("ca-certificates/"+fixtureCAVersion+"/"), []byte("ca-certificates/20210119/"), 1)
		}), "does not end with the CA bundle's MPL-2.0 notice and source address"},
		{"user", func(s *platformFixture) { s.configOf()["User"] = "0:0" }, `USER "0:0", want 65532:65532`},
		{
			"ports", func(s *platformFixture) { s.configOf()["ExposedPorts"].(map[string]any)["22/tcp"] = map[string]any{} },
			"exposes [22/tcp 8080/tcp 8443/tcp 8443/udp 9901/tcp], want [8080/tcp 8443/tcp 8443/udp 9901/tcp]",
		},
		{"entrypoint", func(s *platformFixture) { s.configOf()["Entrypoint"] = []any{"/bin/sh"} }, `entrypoint ["/bin/sh"]`},
		{"command", func(s *platformFixture) { s.configOf()["Cmd"] = []any{"--help"} }, `and command ["--help"], want [/usr/local/bin/ruralzd] alone`},
		{"labels", func(s *platformFixture) {
			s.configOf()["Labels"].(map[string]any)["org.opencontainers.image.revision"] = strings.Repeat("e", 40)
		}, "labels {"},
		{"platform", func(s *platformFixture) {
			if s.Platform == "linux/arm64" {
				s.Config["architecture"] = "amd64"
			}
		}, "linux/arm64: configuration is for linux/amd64"},
	}
	// The ruralz-control image holds the ruralz CLI and the chart's helper
	// beside its entrypoint; the helper is compared with the build output.
	control := []imageCase{
		{
			"entrypoint bytes", setEntry("usr/local/bin/ruralz-control", func(e *layerEntry) { e.Data = []byte("another build") }),
			"/usr/local/bin/ruralz-control differs from the linux ruralz-control archive's binary",
		},
		{
			"CLI bytes", setEntry("usr/local/bin/ruralz", func(e *layerEntry) { e.Data = []byte("another build") }),
			"/usr/local/bin/ruralz differs from the linux ruralz archive's binary",
		},
		{"CLI missing", func(s *platformFixture) {
			i := entryNamed(s, "usr/local/bin/ruralz")
			s.Entries = slices.Delete(s.Entries, i, i+1)
		}, "missing /usr/local/bin/ruralz"},
		{
			"CLI's NOTICE", setEntry("usr/share/doc/ruralz/NOTICE", func(e *layerEntry) { e.Data = []byte("another\n") }),
			"/usr/share/doc/ruralz/NOTICE differs from the linux ruralz archive's NOTICE",
		},
		{"CLI's THIRD_PARTY_LICENSES with the CA bundle", setEntry("usr/share/doc/ruralz/THIRD_PARTY_LICENSES", func(e *layerEntry) {
			e.Data = append(e.Data, caSection()...)
		}), "/usr/share/doc/ruralz/THIRD_PARTY_LICENSES differs from the linux ruralz archive's THIRD_PARTY_LICENSES"},
		{
			"helper bytes", setEntry("usr/local/bin/ruralz-control-kube", func(e *layerEntry) { e.Data = []byte("another build") }),
			"linux/amd64: /usr/local/bin/ruralz-control-kube differs from the linux ruralz-control-kube build's binary",
		},
		{
			"helper mode", setEntry("usr/local/bin/ruralz-control-kube", func(e *layerEntry) { e.Mode = 0o644 }),
			"/usr/local/bin/ruralz-control-kube is a file of mode 0644 owned by 0:0, want a file of mode 0755 owned by 0:0",
		},
		{"helper missing", func(s *platformFixture) {
			i := entryNamed(s, "usr/local/bin/ruralz-control-kube")
			s.Entries = slices.Delete(s.Entries, i, i+1)
		}, "missing /usr/local/bin/ruralz-control-kube"},
		{
			"helper's NOTICE", setEntry("usr/share/doc/ruralz-control-kube/NOTICE", func(e *layerEntry) { e.Data = []byte("another\n") }),
			"/usr/share/doc/ruralz-control-kube/NOTICE differs from the linux ruralz-control-kube build's NOTICE",
		},
		{
			"helper's THIRD_PARTY_LICENSES", setEntry("usr/share/doc/ruralz-control-kube/THIRD_PARTY_LICENSES", func(e *layerEntry) {
				e.Data = []byte(thirdPartyText("go1.27.3", nil))
			}), "/usr/share/doc/ruralz-control-kube/THIRD_PARTY_LICENSES differs from the linux ruralz-control-kube build's THIRD_PARTY_LICENSES",
		},
		{"entrypoint's THIRD_PARTY_LICENSES without the CA bundle", setEntry("usr/share/doc/ruralz-control/THIRD_PARTY_LICENSES", func(e *layerEntry) {
			e.Data = bytes.TrimSuffix(e.Data, []byte(caSection()))
		}), "/usr/share/doc/ruralz-control/THIRD_PARTY_LICENSES does not end with the CA bundle's MPL-2.0 notice and source address"},
		{
			"ports of the other image", func(s *platformFixture) {
				s.configOf()["ExposedPorts"] = map[string]any{"8080/tcp": map[string]any{}, "8443/tcp": map[string]any{}, "9901/tcp": map[string]any{}}
			},
			"exposes [8080/tcp 8443/tcp 9901/tcp], want [8090/tcp 8091/tcp 8092/tcp 8093/tcp 9902/tcp]",
		},
		{
			"the CLI as entrypoint", func(s *platformFixture) { s.configOf()["Entrypoint"] = []any{"/usr/local/bin/ruralz"} },
			"want [/usr/local/bin/ruralz-control] alone",
		},
		{"labels of the other image", func(s *platformFixture) {
			s.configOf()["Labels"].(map[string]any)["org.opencontainers.image.title"] = "ruralzd"
		}, "labels {"},
	}
	for i, image := range []struct {
		name  string
		cases []imageCase
	}{{"ruralzd", gateway}, {"ruralz-control", control}} {
		for _, c := range image.cases {
			t.Run(image.name+"/"+c.name, func(t *testing.T) {
				fx := newFixture(t, "0.1.0")
				fx.writeImages(t, image.name, c.mutate)
				m := fx.release(t)
				got := fx.verify(t)
				if !hasFinding(got, c.want) || !hasFinding(got, "image "+m.Images[i].Digest+", linux/") {
					t.Errorf("findings %q\nlack %q", got, c.want)
				}
				if other := m.Images[1-i].Digest; hasFinding(got, "image "+other+", ") {
					t.Errorf("findings %q name the unchanged image %s", got, other)
				}
			})
		}
	}
}

// craft replaces the first archive of the fixture's release (ruralzd for
// linux/amd64) with a gzip-compressed tar written by write, and records
// its new size and digest in the manifest.
func craft(t *testing.T, fx *fixture, gzName string, write func(tw *tar.Writer, members []stored)) {
	t.Helper()
	path := filepath.Join(fx.out, artifacts()[0].archiveName(fx.version))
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
	rewriteManifest(t, fx, func(m *manifest) {
		m.Archives[0].Size, m.Archives[0].SHA256 = int64(buf.Len()), sha256Hex(buf.Bytes())
	})
}

// put writes one stored member with its own metadata, changed by edit.
func put(t *testing.T, tw *tar.Writer, s stored, edit func(*tar.Header)) {
	t.Helper()
	h := &tar.Header{Name: s.Path, Mode: int64(s.Mode), ModTime: s.ModTime, Typeflag: tar.TypeReg, Size: int64(len(s.Data))}
	if s.Dir {
		h.Typeflag, h.Size = tar.TypeDir, 0
	}
	if edit != nil {
		edit(h)
	}
	if err := tw.WriteHeader(h); err != nil {
		t.Fatal(err)
	}
	if h.Typeflag == tar.TypeReg {
		if _, err := tw.Write(s.Data); err != nil {
			t.Fatal(err)
		}
	}
}

// TestVerifyArchiveLayout: unsorted members, an owner, a gzip name, a link
// or an extra member each break the deterministic layout the audit checks.
func TestVerifyArchiveLayout(t *testing.T) {
	cases := []struct {
		name   string
		gzName string
		write  func(t *testing.T, tw *tar.Writer, ms []stored)
		want   string
	}{
		{"unsorted", "", func(t *testing.T, tw *tar.Writer, ms []stored) {
			for i := len(ms) - 1; i >= 0; i-- {
				put(t, tw, ms[i], nil)
			}
		}, "members are not sorted and unique"},
		{"owner", "", func(t *testing.T, tw *tar.Writer, ms []stored) {
			for _, s := range ms {
				put(t, tw, s, func(h *tar.Header) { h.Uid, h.Uname = 1000, "builder" })
			}
		}, `has owner 1000:0 ("builder":"")`},
		{"gzip name", "ruralzd.tar", func(t *testing.T, tw *tar.Writer, ms []stored) {
			for _, s := range ms {
				put(t, tw, s, nil)
			}
		}, "gzip header carries a name or time"},
		{"link", "", func(t *testing.T, tw *tar.Writer, ms []stored) {
			for _, s := range ms {
				put(t, tw, s, nil)
			}
			put(t, tw, stored{member: member{Path: "zlink", Mode: modeFile}}, func(h *tar.Header) {
				h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, "ruralzd", 0
			})
		}, "zlink is neither a file nor a directory"},
		{"extra member", "", func(t *testing.T, tw *tar.Writer, ms []stored) {
			for _, s := range ms {
				put(t, tw, s, nil)
			}
			put(t, tw, stored{member: member{Path: "zz-extra", Mode: modeFile, Data: []byte("x")}, ModTime: fixtureTime()}, nil)
		}, "unexpected member zz-extra"},
		{"mode", "", func(t *testing.T, tw *tar.Writer, ms []stored) {
			for _, s := range ms {
				put(t, tw, s, func(h *tar.Header) {
					if h.Name == "ruralzd" {
						h.Mode = 0o700
					}
				})
			}
		}, "ruralzd has mode 0700, want 0755"},
		{"without the sysusers entry", "", func(t *testing.T, tw *tar.Writer, ms []stored) {
			for _, s := range ms {
				if s.Path != "deploy/systemd/ruralzd.sysusers" {
					put(t, tw, s, nil)
				}
			}
		}, "ruralzd_0.1.0_linux_amd64.tar.gz: missing deploy/systemd/ruralzd.sysusers"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, "0.1.0")
			fx.release(t)
			craft(t, fx, c.gzName, func(tw *tar.Writer, ms []stored) { c.write(t, tw, ms) })
			if got := fx.verify(t); !hasFinding(got, c.want) {
				t.Errorf("findings %q\nlack %q", got, c.want)
			}
		})
	}
}

// TestVerifyInputErrors: an unreadable or malformed manifest is an error,
// not a finding.
func TestVerifyInputErrors(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	fx.release(t)
	p := filepath.Join(fx.out, manifestName)
	for name, content := range map[string]string{
		"unknown member": `{"format":"ruralz.release.v1","extra":true}`,
		"two objects":    `{"format":"ruralz.release.v1"}{}`,
		"not JSON":       `format: ruralz.release.v1`,
	} {
		writeFile(t, p, content)
		if _, err := runVerify(t.Context(), fx.verifyOptions(), fx.verifyDeps()); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	absent := fx.verifyOptions()
	absent.manifest = filepath.Join(fx.out, "absent.json")
	if _, err := runVerify(t.Context(), absent, fx.verifyDeps()); err == nil {
		t.Error("missing manifest: no error")
	}
}
