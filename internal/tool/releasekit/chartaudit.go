// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// helmRunner runs Helm and returns its standard output. A chart that Helm
// refuses is a *helmRefusal, any other error a Helm that did not run; tests
// replace the runner.
type helmRunner func(ctx context.Context, args ...string) ([]byte, error)

// helmRefusal is what Helm printed when it exited with a failure.
type helmRefusal struct {
	args   []string
	output string
}

func (e *helmRefusal) Error() string {
	return fmt.Sprintf("helm %s: %s", strings.Join(e.args, " "), strings.Join(strings.Fields(e.output), " "))
}

// newHelm returns the helmRunner that executes the Helm binary bin, with an
// empty home of its own and no cluster, so what it prints follows from the
// chart alone and not from the host's plugins, repositories or clusters.
func newHelm(bin string) helmRunner {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		home, err := os.MkdirTemp("", "releasekit-helm-")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(home) }()
		cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // The Helm binary given on the command line, with fixed subcommands and the audited chart.
		cmd.Env = []string{
			"HOME=" + home, "HELM_CACHE_HOME=" + filepath.Join(home, "cache"), "HELM_CONFIG_HOME=" + filepath.Join(home, "config"),
			"HELM_DATA_HOME=" + filepath.Join(home, "data"), "KUBECONFIG=" + filepath.Join(home, "kubeconfig"),
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err = cmd.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) && ctx.Err() == nil {
			return nil, &helmRefusal{args: args, output: stdout.String() + stderr.String()}
		}
		return stdout.Bytes(), err
	}
}

// verifyChartPlan checks the manifest's chart against chartPlan(): the same
// archive, source, repository and tags, with a digest. It reports whether
// the entry is fit for the audit of the archive.
func verifyChartPlan(a *audit, m *manifest) bool {
	want, got := chartPlan(m.Version), m.Chart
	got.Digest, got.Size, got.SHA256, got.Entries = "", 0, "", nil
	ok := true
	if !reflect.DeepEqual(got, want) {
		a.add("manifest chart %s, want %s with its digest, size, checksum and members", jsonText(got), jsonText(want))
		ok = false
	}
	if !digestPattern().MatchString(m.Chart.Digest) {
		a.add("manifest chart digest %q of %s is not sha256:<64 hex>", m.Chart.Digest, chartRepository)
		ok = false
	}
	return ok
}

// verifyChart audits the chart of the release: its archive against the
// manifest, the repository's deploy/helm, LICENSE and NOTICE, the version and
// the appVersion; the digest of the OCI artifact, which follows from the
// archive and the commit; and what Helm makes of it, which lints the archive
// strictly and renders it with the chart's own values, naming exactly the
// images of the release at its version.
func verifyChart(ctx context.Context, a *audit, dir string, m *manifest, mtime time.Time, repo repoFiles, source repoTree, helm helmRunner) error {
	name := m.Chart.Name
	file := filepath.Join(dir, name)
	data, err := os.ReadFile(file) //nolint:gosec // The chart's archive of the release directory, whose name the plan check compared.
	if errors.Is(err, fs.ErrNotExist) {
		a.add("%s is missing", name)
		return nil
	}
	if err != nil {
		return err
	}
	if int64(len(data)) != m.Chart.Size || sha256Hex(data) != m.Chart.SHA256 {
		a.add("%s does not match its manifest size and SHA-256", name)
	}
	members, gz, err := readTarGz(data)
	if err != nil {
		a.add("%s: unreadable archive: %v", name, err)
		return nil
	}
	if gz.Name != "" || !gz.ModTime.IsZero() {
		a.add("%s: gzip header carries a name or time", name)
	}
	verifyLayout(a, name, members, mtime)
	var entries []entryInfo
	files := map[string][]byte{}
	for _, s := range members {
		entries = append(entries, entryOf(s.member))
		files[s.Path] = s.Data
	}
	if !reflect.DeepEqual(entries, m.Chart.Entries) {
		a.add("%s: members differ from the manifest", name)
	}

	// Exactly the files of deploy/helm with the version in Chart.yaml, and
	// the repository's legal files.
	want, err := chartMembers(source, repo, m.Version)
	if err != nil {
		return err
	}
	var paths []string
	for _, w := range want {
		paths = append(paths, w.Path)
		i := slices.IndexFunc(members, func(s stored) bool { return s.Path == w.Path })
		if i < 0 {
			a.add("%s: missing %s", name, w.Path)
			continue
		}
		if members[i].Mode != w.Mode {
			a.add("%s: %s has mode %04o, want %04o", name, w.Path, members[i].Mode, w.Mode)
		}
		if !bytes.Equal(members[i].Data, w.Data) {
			a.add("%s: %s differs from the repository's%s", name, w.Path, atVersion(w.Path, m.Version))
		}
	}
	for _, s := range members {
		if !slices.Contains(paths, s.Path) {
			a.add("%s: unexpected member %s", name, s.Path)
		}
	}

	md, err := readChartMetadata(ctx, files[chartName+"/"+chartMetadataFile])
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		a.add("%s: %v", name, err)
		return nil
	}
	for _, p := range md.problems(m.Version) {
		a.add("%s: %s", name, p)
	}
	built, err := newChartArtifact(data, md, m.Commit, mtime)
	if err != nil {
		return err
	}
	if built.digest != m.Chart.Digest {
		a.add("%s is the OCI artifact %s, but the manifest records %s", name, built.digest, m.Chart.Digest)
	}
	return verifyChartRender(ctx, a, name, file, m.Version, helm)
}

// atVersion qualifies a finding about Chart.yaml, two lines of which are not
// the repository's.
func atVersion(path, version string) string {
	if path == chartName+"/"+chartMetadataFile {
		return " at version " + version
	}
	return ""
}

// verifyChartRender runs Helm over the chart's archive file: a strict lint,
// and a render with the chart's own values, whose containers name exactly
// the images of the release at its version.
func verifyChartRender(ctx context.Context, a *audit, name, file, version string, helm helmRunner) error {
	var refused *helmRefusal
	if _, err := helm(ctx, "lint", "--strict", file); errors.As(err, &refused) {
		a.add("%s: %v", name, refused)
	} else if err != nil {
		return err
	}
	rendered, err := helm(ctx, "template", chartName, file)
	if errors.As(err, &refused) {
		a.add("%s: %v", name, refused)
		return nil
	}
	if err != nil {
		return err
	}
	got, err := renderedImages(ctx, rendered)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		a.add("%s: helm template printed no YAML the audit reads: %v", name, err)
		return nil
	}
	var want []string
	for _, img := range images(version) {
		want = append(want, img.Repository+":"+version)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		a.add("%s: the chart's own values deploy the images %v, want %v", name, got, want)
	}
	return nil
}

// renderedImages lists the image of every container of rendered manifests,
// each once, sorted: every string that a member named image holds, at any
// depth.
func renderedImages(ctx context.Context, rendered []byte) ([]string, error) {
	docs, ds, err := profile.Parse(ctx, rendered, 0, "helm template", profile.FormatYAML, profile.Options{})
	if err != nil {
		return nil, err
	}
	if len(ds) > 0 {
		return nil, fmt.Errorf("%s", ds[0].AppendText(nil))
	}
	var out []string
	var walk func(n *tree.Node)
	walk = func(n *tree.Node) {
		for _, m := range n.Members {
			if m.Key == "image" && m.Value.Kind == tree.KindString {
				out = append(out, m.Value.Text)
			}
			walk(m.Value)
		}
		for _, item := range n.Items {
			walk(item)
		}
	}
	for _, d := range docs {
		walk(d.Root)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
