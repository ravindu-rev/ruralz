// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestChartWithHelm: the chart that the release packages from deploy/helm,
// pushes by digest and tags is the one the Helm of PATH, which make
// integration makes the pinned one, packages, pushes, pulls and renders:
//
//   - the audit, whose Helm lints and renders it, finds nothing;
//   - it holds the files `helm package` takes from deploy/helm, so
//     .helmignore and Git agree on them, and the legal files;
//   - `helm push` derives the same configuration from it, byte for byte,
//     and annotations that the release's hold too;
//   - `helm pull` gets the archive back, from a registry of bearer tokens,
//     by the version's tag and by the digest alone, and `helm template`
//     renders the digest as it renders the file.
func TestChartWithHelm(t *testing.T) {
	bin, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed (make tools installs the pinned release into bin/)")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	const version = "1.2.3"
	helm := newHelm(bin)
	run := func(t *testing.T, args ...string) []byte {
		t.Helper()
		out, err := helm(t.Context(), args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	root, dir := repoRoot(), t.TempDir()
	commit := gitIn(t, root, "rev-parse", "HEAD")
	// A contributor's changed checkout is no reason to fail.
	unchanged := func(ctx context.Context, root string, args ...string) ([]byte, error) {
		if args[0] == "diff" || args[0] == "ls-files" && !slices.Contains(args, "--cached") {
			return nil, nil
		}
		return runGit(ctx, root, args...)
	}
	layout, out := filepath.Join(dir, "chart"), filepath.Join(dir, "release")
	c, err := runChart(t.Context(), chartOptions{root: root, version: version, commit: commit, out: layout}, unchanged)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(out, 0o750); err != nil {
		t.Fatal(err)
	}
	info, err := packageChart(packageOptions{chart: layout, out: out, version: version, commit: commit})
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(out, info.Name)
	members, _, err := readTarGz(c.archive)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("audit", func(t *testing.T) {
		mtime, err := commitTime(t.Context(), runGit, root, commit)
		if err != nil {
			t.Fatal(err)
		}
		repo, err := readRepoLegal(root)
		if err != nil {
			t.Fatal(err)
		}
		source, err := readRepoTree(t.Context(), runGit, root, chartSource)
		if err != nil {
			t.Fatal(err)
		}
		var a audit
		m := &manifest{Version: version, Commit: commit, Chart: info}
		if err := verifyChart(t.Context(), &a, out, m, mtime, repo, source, helm); err != nil || len(a.findings) > 0 {
			t.Errorf("findings %q, %v", a.findings, err)
		}
	})

	t.Run("helm package", func(t *testing.T) {
		to := t.TempDir()
		run(t, "package", filepath.Join(root, filepath.FromSlash(chartSource)), "--version", version, "--app-version", version, "--destination", to)
		theirs, _, err := readTarGz(readBack(t, filepath.Join(to, info.Name)))
		if err != nil {
			t.Fatal(err)
		}
		files := func(ms []stored) map[string]string {
			out := map[string]string{}
			for _, m := range ms {
				out[m.Path] = string(m.Data)
			}
			return out
		}
		want, got := files(theirs), files(members)
		for _, legal := range []string{"ruralz/LICENSE", "ruralz/NOTICE"} {
			if _, ok := want[legal]; ok || got[legal] == "" {
				t.Errorf("%s: helm package takes it from deploy/helm, or the release's chart lacks it", legal)
			}
			delete(got, legal)
		}
		// Helm writes its own form of Chart.yaml, without the comments.
		const metadata = "ruralz/Chart.yaml"
		mine, err := readChartMetadata(t.Context(), []byte(got[metadata]))
		if err != nil {
			t.Fatal(err)
		}
		helms, err := readChartMetadata(t.Context(), []byte(want[metadata]))
		if err != nil || !reflect.DeepEqual(mine, helms) {
			t.Errorf("Chart.yaml says %+v, Helm's %+v, %v", mine, helms, err)
		}
		delete(got, metadata)
		delete(want, metadata)
		if !maps.Equal(got, want) {
			t.Errorf("the release's chart holds %v, helm package %v, or their contents differ", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
		}
	})

	r := startRegistry(t)
	ca := filepath.Join(dir, "ca.crt")
	if err := r.CA().WriteFile(ca); err != nil {
		t.Fatal(err)
	}
	access := []string{"--ca-file", ca, "--username", "jane", "--password", "test-token"}

	t.Run("helm push", func(t *testing.T) {
		run(t, slices.Concat([]string{"push", archive, "oci://" + r.Host() + "/helm"}, access)...)
		theirs := registryAt(t, r, "registry.example/helm/ruralz")
		pushed, err := theirs.get(t.Context(), version, theirs.pullScope())
		if err != nil {
			t.Fatal(err)
		}
		var doc ociManifestDoc
		if err := json.Unmarshal(pushed.data, &doc); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(doc.Config, c.doc.Config) || !reflect.DeepEqual(doc.Layers, c.doc.Layers) {
			t.Errorf("Helm's artifact names %+v and %+v, the release's %+v and %+v\n%s\n%s", doc.Config, doc.Layers, c.doc.Config, c.doc.Layers,
				fetch(t, theirs, "/blobs/"+doc.Config.Digest), c.config)
		}
		const created = "org.opencontainers.image.created"
		if doc.Annotations[created] == "" || c.doc.Annotations[created] == "" {
			t.Errorf("an artifact names no time: Helm's %v, the release's %v", doc.Annotations, c.doc.Annotations)
		}
		// Helm dates its push, the release the commit.
		delete(doc.Annotations, created)
		for k, v := range doc.Annotations {
			if c.doc.Annotations[k] != v {
				t.Errorf("annotation %s is %q, Helm's %q", k, c.doc.Annotations[k], v)
			}
		}
	})

	if _, err := pushTo(t, r, layout, "test-token"); err != nil {
		t.Fatal(err)
	}
	ref := "oci://" + r.Host() + "/" + chartRepo
	pull := func(t *testing.T, args ...string) {
		t.Helper()
		to := t.TempDir()
		run(t, slices.Concat([]string{"pull", "--destination", to}, args, access)...)
		pulled, err := filepath.Glob(filepath.Join(to, "*.tgz"))
		if err != nil || len(pulled) != 1 {
			t.Fatalf("helm pull %v wrote %v, %v", args, pulled, err)
		}
		if !bytes.Equal(readBack(t, pulled[0]), c.archive) {
			t.Errorf("helm pull %v got another archive", args)
		}
	}

	t.Run("by digest before the tag", func(t *testing.T) {
		pull(t, ref+"@"+c.digest)
		if out, err := helm(t.Context(), slices.Concat([]string{"pull", "--destination", t.TempDir(), ref, "--version", version}, access)...); err == nil {
			t.Errorf("Helm finds version %s before the release is published: %s", version, out)
		}
		shown := run(t, slices.Concat([]string{"show", "chart", ref + "@" + c.digest}, access)...)
		if !strings.Contains(string(shown), "\nversion: "+version+"\n") {
			t.Errorf("helm show chart by digest:\n%s", shown)
		}
		// Each render draws the credential of the first administrator anew.
		credential := regexp.MustCompile(`(?m)^  credential: \S+$`)
		render := func(args ...string) string {
			out := run(t, slices.Concat([]string{"template", chartName}, args)...)
			if n := len(credential.FindAllIndex(out, -1)); n != 1 {
				t.Fatalf("helm template %v rendered %d credentials, want one", args, n)
			}
			return string(credential.ReplaceAll(out, nil))
		}
		if render(slices.Concat([]string{ref + "@" + c.digest}, access)...) != render(archive) {
			t.Error("helm template renders the chart of the registry otherwise than the release's file")
		}
	})

	t.Run("by version once tagged", func(t *testing.T) {
		mine := registryAt(t, r, chartRepository)
		content, err := mine.get(t.Context(), c.digest, mine.pullScope())
		if err != nil {
			t.Fatal(err)
		}
		if err := mine.put(t.Context(), chartTags(version)[0], content); err != nil {
			t.Fatal(err)
		}
		pull(t, ref, "--version", version)
		pull(t, ref)
		pull(t, ref+":"+version+"@"+c.digest)
	})
}
