// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/profile"
)

// The Helm chart of a release
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// artifacts"): the archive ruralz-<version>.tgz of deploy/helm, a file of
// the release directory, and the OCI artifact in chartRepository that holds
// the same archive.
const (
	chartName       = "ruralz"
	chartSource     = "deploy/helm"
	chartRepository = imageRegistry + "/charts/" + chartName
	// chartMetadataFile is the chart's description, whose version and
	// appVersion packaging sets to the product version.
	chartMetadataFile = "Chart.yaml"
)

// The media types Helm reads a chart from an OCI registry by: the
// configuration, Chart.yaml as JSON, and the one layer, the chart's archive.
const (
	chartConfigType  = "application/vnd.cncf.helm.config.v1+json"
	chartContentType = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
)

// The OCI annotations that the audit and packaging read back; the images
// carry them as labels.
const (
	annotationVersion  = "org.opencontainers.image.version"
	annotationRevision = "org.opencontainers.image.revision"
)

// chartInfo is the Helm chart of the manifest: its archive in the release
// directory and the OCI artifact that holds it.
type chartInfo struct {
	// Name is the archive, ruralz-<version>.tgz, the name `helm pull`
	// writes, and Source the chart's repository directory.
	Name   string `json:"name"`
	Source string `json:"source"`
	// Repository is the chart's OCI repository without its oci://.
	Repository string `json:"repository"`
	// Tags are the tags to push; empty for a version that is no release.
	Tags []string `json:"tags"`
	// Digest is the digest of the OCI manifest.
	Digest string `json:"digest"`
	// Size and SHA256 are the archive's, and Entries its members in stored
	// order.
	Size    int64       `json:"size"`
	SHA256  string      `json:"sha256"`
	Entries []entryInfo `json:"entries"`
}

// recorded reports whether packaging recorded the chart.
func (c chartInfo) recorded() bool { return c.Digest != "" }

// chartPlan is the chart of a release of version, without what packaging
// it records: the digest and the archive's size, checksum and members.
func chartPlan(version string) chartInfo {
	return chartInfo{
		Name: chartName + "-" + version + ".tgz", Source: chartSource, Repository: chartRepository, Tags: chartTags(version),
	}
}

// chartTags are the tags of the chart at version v: X.Y.Z alone for a
// release, none for a development build. Helm reads a tag as the version of
// the chart it names, so the chart has no X.Y as the images do.
func chartTags(v string) []string {
	if versionKind(v) != kindRelease {
		return []string{}
	}
	return []string{v}
}

// chartMetadata is Chart.yaml as Helm stores it in the OCI configuration of
// a chart, in Helm's member order. Packaging refuses a field it does not
// name, such as dependencies: the charts of others in the archive would need
// their licenses there and their versions in an SBOM.
type chartMetadata struct {
	Name        string            `json:"name,omitempty"`
	Home        string            `json:"home,omitempty"`
	Sources     []string          `json:"sources,omitempty"`
	Version     string            `json:"version,omitempty"`
	Description string            `json:"description,omitempty"`
	Keywords    []string          `json:"keywords,omitempty"`
	Maintainers []chartMaintainer `json:"maintainers,omitempty"`
	Icon        string            `json:"icon,omitempty"`
	APIVersion  string            `json:"apiVersion,omitempty"`
	AppVersion  string            `json:"appVersion,omitempty"`
	Deprecated  bool              `json:"deprecated,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	KubeVersion string            `json:"kubeVersion,omitempty"`
	Type        string            `json:"type,omitempty"`
}

// chartMaintainer is one maintainer of Chart.yaml.
type chartMaintainer struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	URL   string `json:"url,omitempty"`
}

// readChartMetadata reads a Chart.yaml strictly.
func readChartMetadata(ctx context.Context, data []byte) (chartMetadata, error) {
	var md chartMetadata
	docs, ds, err := profile.Parse(ctx, data, 0, chartMetadataFile, profile.FormatYAML, profile.Options{})
	switch {
	case err != nil:
		return md, err
	case len(ds) > 0:
		return md, fmt.Errorf("%s", ds[0].AppendText(nil))
	case len(docs) != 1:
		return md, fmt.Errorf("%s holds %d documents, not one", chartMetadataFile, len(docs))
	}
	text, err := json.Marshal(docs[0].Root.JSONValue())
	if err != nil {
		return md, fmt.Errorf("%s: %w", chartMetadataFile, err)
	}
	err = decodeChartMetadata(text, &md)
	return md, err
}

// decodeChartMetadata decodes the JSON of a chart's metadata strictly.
func decodeChartMetadata(text []byte, md *chartMetadata) error {
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(md); err != nil {
		return fmt.Errorf("%s: %w", chartMetadataFile, err)
	}
	return nil
}

// problems checks the metadata of a chart released at version: the name its
// repository has, the version and the appVersion, which both image tags
// default to, and the source repository, which the annotations of the OCI
// manifest name.
func (md chartMetadata) problems(version string) []string {
	var out []string
	if md.Name != chartName {
		out = append(out, fmt.Sprintf("%s names the chart %q, want %q", chartMetadataFile, md.Name, chartName))
	}
	if md.Version != version || md.AppVersion != version {
		out = append(out, fmt.Sprintf("%s has version %q and appVersion %q, want %s for both", chartMetadataFile, md.Version, md.AppVersion, version))
	}
	if len(md.Sources) == 0 || md.Sources[0] != repoURL {
		out = append(out, fmt.Sprintf("%s has the sources %q, want %s first", chartMetadataFile, md.Sources, repoURL))
	}
	return out
}

// versionedMetadata is Chart.yaml with the product version as its version
// and appVersion, each of which is one line of the file, and every other
// line as the repository holds it.
func versionedMetadata(data []byte, version string) ([]byte, error) {
	for _, field := range []string{"version", "appVersion"} {
		line := regexp.MustCompile(`(?m)^` + field + `:.*$`)
		if n := len(line.FindAllIndex(data, -1)); n != 1 {
			return nil, fmt.Errorf("%s/%s has %d lines %q, want one", chartSource, chartMetadataFile, n, field+":")
		}
		data = line.ReplaceAllLiteral(data, []byte(field+": "+version))
	}
	return data, nil
}

// chartMembers are the members of the chart's archive, below ruralz/, where
// Helm reads them: every file of deploy/helm, Chart.yaml at version, and the
// repository's LICENSE and NOTICE, which every artifact of a release
// carries. The chart holds no other project's files, so it has no
// THIRD_PARTY_LICENSES.
func chartMembers(tree repoTree, repo repoFiles, version string) ([]member, error) {
	ms := []member{
		{Path: chartName + "/" + licenseMember, Mode: modeFile, Data: repo.license},
		{Path: chartName + "/" + noticeMember, Mode: modeFile, Data: repo.notice},
	}
	for name, data := range tree {
		if name == chartMetadataFile {
			var err error
			if data, err = versionedMetadata(data, version); err != nil {
				return nil, err
			}
		}
		ms = append(ms, member{Path: chartName + "/" + name, Mode: scriptMode(data), Data: data})
	}
	sortMembers(ms)
	return ms, checkMembers(ms)
}

// chartArtifact is a chart as an OCI artifact: the manifest and the two
// blobs it names, the configuration and the archive.
type chartArtifact struct {
	manifest, config, archive []byte
	// doc is the manifest and metadata the configuration, decoded.
	doc      ociManifestDoc
	metadata chartMetadata
	// digest is the manifest's digest, by which the chart is pushed,
	// signed and installed.
	digest string
}

// descriptor describes a blob.
func descriptor(mediaType string, data []byte) ociDescriptor {
	return ociDescriptor{MediaType: mediaType, Digest: "sha256:" + sha256Hex(data), Size: int64(len(data))}
}

// newChartArtifact is the OCI artifact of a chart's archive, built from the
// commit at its commit time. Its bytes follow from the archive, Chart.yaml
// and the commit alone.
func newChartArtifact(archive []byte, md chartMetadata, commit string, created time.Time) (*chartArtifact, error) {
	c := &chartArtifact{archive: archive, metadata: md}
	var err error
	if c.config, err = json.Marshal(md); err != nil {
		return nil, err
	}
	c.doc = ociManifestDoc{
		SchemaVersion: 2, MediaType: ociManifestType,
		Config: descriptor(chartConfigType, c.config), Layers: []ociDescriptor{descriptor(chartContentType, archive)},
		Annotations: chartAnnotations(md, commit, created),
	}
	if c.manifest, err = json.Marshal(c.doc); err != nil {
		return nil, err
	}
	c.digest = "sha256:" + sha256Hex(c.manifest)
	return c, nil
}

// chartAnnotations are the annotations of the chart's OCI manifest: those
// Helm derives from Chart.yaml when it pushes a chart, dated the commit
// time, and the license, the vendor and the commit, which the images name in
// their labels.
func chartAnnotations(md chartMetadata, commit string, created time.Time) map[string]string {
	var authors []string
	for _, m := range md.Maintainers {
		author := m.Name
		if m.Email != "" {
			author += " (" + m.Email + ")"
		}
		authors = append(authors, author)
	}
	source := ""
	if len(md.Sources) > 0 {
		source = md.Sources[0]
	}
	out := map[string]string{}
	maps.Copy(out, md.Annotations)
	maps.Copy(out, map[string]string{
		"org.opencontainers.image.title":       md.Name,
		"org.opencontainers.image.description": md.Description,
		"org.opencontainers.image.url":         md.Home,
		"org.opencontainers.image.source":      source,
		"org.opencontainers.image.authors":     strings.Join(authors, ", "),
		"org.opencontainers.image.created":     created.UTC().Format(time.RFC3339),
		"org.opencontainers.image.licenses":    "Apache-2.0",
		"org.opencontainers.image.vendor":      "Revington",
		annotationVersion:                      md.Version,
		annotationRevision:                     commit,
	})
	maps.DeleteFunc(out, func(_, v string) bool { return v == "" })
	return out
}

// buildChart packages the chart of the working tree at root as version, from
// the files Git would commit there, every member dated mtime.
func buildChart(ctx context.Context, git gitRunner, root, version, commit string, mtime time.Time, repo repoFiles) (*chartArtifact, error) {
	tree, err := readRepoTree(ctx, git, root, chartSource)
	if err != nil {
		return nil, err
	}
	ms, err := chartMembers(tree, repo, version)
	if err != nil {
		return nil, err
	}
	var archive bytes.Buffer
	if err := writeTarGz(&archive, ms, mtime); err != nil {
		return nil, err
	}
	// No Chart.yaml is an empty one, whose problems name it.
	var md chartMetadata
	for _, m := range ms {
		if m.Path == chartName+"/"+chartMetadataFile {
			if md, err = readChartMetadata(ctx, m.Data); err != nil {
				return nil, err
			}
		}
	}
	if problems := md.problems(version); len(problems) > 0 {
		for i, p := range problems {
			problems[i] = chartSource + ": " + p
		}
		return nil, &findingsError{problems}
	}
	return newChartArtifact(archive.Bytes(), md, commit, mtime)
}

// ociLayoutVersion is the oci-layout file of an image layout.
const ociLayoutVersion = `{"imageLayoutVersion":"1.0.0"}`

// write stores the chart as an OCI image layout in dir: oci-layout, an
// index.json that names the manifest, and the three blobs.
func (c *chartArtifact) write(dir string) error {
	blobs := filepath.Join(dir, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0o750); err != nil {
		return err
	}
	index, err := json.Marshal(ociIndexDoc{
		SchemaVersion: 2, MediaType: ociIndexType, Manifests: []ociDescriptor{descriptor(ociManifestType, c.manifest)},
	})
	if err != nil {
		return err
	}
	files := map[string][]byte{
		filepath.Join(dir, "oci-layout"): []byte(ociLayoutVersion),
		filepath.Join(dir, "index.json"): index,
	}
	for _, blob := range [][]byte{c.manifest, c.config, c.archive} {
		files[filepath.Join(blobs, sha256Hex(blob))] = blob
	}
	for name, data := range files {
		if err := os.WriteFile(name, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// readChart reads the chart of an OCI image layout, as write stores it:
// index.json names one manifest, that of a Helm chart with its one layer,
// and every blob matches its descriptor.
func readChart(dir string) (*chartArtifact, error) {
	data, err := os.ReadFile(filepath.Join(dir, "index.json")) //nolint:gosec // The index of the chart's layout given on the command line.
	if err != nil {
		return nil, err
	}
	var top ociIndexDoc
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("index.json: %w", err)
	}
	if len(top.Manifests) != 1 || top.Manifests[0].MediaType != ociManifestType {
		return nil, fmt.Errorf("index.json names %d manifests, want one %s", len(top.Manifests), ociManifestType)
	}
	c := &chartArtifact{digest: top.Manifests[0].Digest}
	if c.manifest, err = readBlob(dir, top.Manifests[0], maxBlobBytes); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(c.manifest, &c.doc); err != nil {
		return nil, fmt.Errorf("manifest %s: %w", c.digest, err)
	}
	if c.doc.MediaType != ociManifestType || c.doc.Config.MediaType != chartConfigType ||
		len(c.doc.Layers) != 1 || c.doc.Layers[0].MediaType != chartContentType {
		return nil, fmt.Errorf("manifest %s is no Helm chart: want %s with %s and one layer %s", c.digest, ociManifestType, chartConfigType, chartContentType)
	}
	if c.config, err = readBlob(dir, c.doc.Config, maxBlobBytes); err != nil {
		return nil, err
	}
	if c.archive, err = readBlob(dir, c.doc.Layers[0], maxBlobBytes); err != nil {
		return nil, err
	}
	return c, decodeChartMetadata(c.config, &c.metadata)
}

// chartOptions are the flags of `releasekit chart`.
type chartOptions struct {
	// root is the repository root: deploy/helm, LICENSE and NOTICE.
	root string
	// version and commit are the product version and full commit; a release
	// X.Y.Z takes only what the commit holds.
	version, commit string
	// out receives the chart's OCI layout; absent or empty.
	out string
}

// runChart packages the chart into the OCI layout o.out and returns it
// (docs/engineering/04-release-versioning-and-compatibility.md, "Packaging
// and audit", step 3). The same commit and version give the same digest.
func runChart(ctx context.Context, o chartOptions, git gitRunner) (*chartArtifact, error) {
	if err := checkVersion(o.version); err != nil {
		return nil, err
	}
	if err := checkCommit(o.commit); err != nil {
		return nil, err
	}
	mtime, err := commitTime(ctx, git, o.root, o.commit)
	if err != nil {
		return nil, err
	}
	repo, err := readRepoLegal(o.root)
	if err != nil {
		return nil, err
	}
	if versionKind(o.version) == kindRelease {
		files, err := uncommitted(ctx, git, o.root, o.commit, chartSource, licenseMember, noticeMember)
		if err != nil {
			return nil, err
		}
		if len(files) > 0 {
			return nil, &findingsError{[]string{fmt.Sprintf("the release %s packages a chart that %s does not hold: %s", o.version, short(o.commit), someFiles(files))}}
		}
	}
	c, err := buildChart(ctx, git, o.root, o.version, o.commit, mtime, repo)
	if err != nil {
		return nil, err
	}
	if err := ensureEmptyDir(o.out); err != nil {
		return nil, err
	}
	return c, c.write(o.out)
}

// packageChart copies the archive of the chart's OCI layout into the release
// directory and returns its manifest entry. A layout that holds no chart, or
// the chart of another version or commit, is a finding.
func packageChart(o packageOptions) (chartInfo, error) {
	info := chartPlan(o.version)
	c, err := readChart(o.chart)
	if errors.Is(err, fs.ErrNotExist) {
		return info, fmt.Errorf("%w (run releasekit chart first)", err)
	}
	if err != nil {
		return info, &findingsError{[]string{fmt.Sprintf("chart layout %s: %v", o.chart, err)}}
	}
	if commit := c.doc.Annotations[annotationRevision]; c.metadata.Version != o.version || commit != o.commit {
		return info, &findingsError{[]string{fmt.Sprintf("chart layout %s holds the chart %s of commit %q, not %s of %s", o.chart, c.metadata.Version, commit, o.version, o.commit)}}
	}
	members, _, err := readTarGz(c.archive)
	if err != nil {
		return info, &findingsError{[]string{fmt.Sprintf("chart layout %s: unreadable archive: %v", o.chart, err)}}
	}
	info.Digest, info.Size, info.SHA256 = c.digest, int64(len(c.archive)), sha256Hex(c.archive)
	for _, m := range members {
		info.Entries = append(info.Entries, entryOf(m.member))
	}
	return info, os.WriteFile(filepath.Join(o.out, info.Name), c.archive, 0o600)
}

// pushChartOptions are the flags of `releasekit push-chart`.
type pushChartOptions struct {
	registryAccess
	// chart is the chart's OCI layout.
	chart string
}

// runPushChart pushes the chart of an OCI layout to chartRepository by its
// digest, without a tag, which the publish job sets once the release is
// published, and returns its reference, <repository>@<digest>. Helm pushes a
// chart only under its version's tag. A blob or manifest the registry holds
// already stays as it is, so a re-run changes nothing.
func runPushChart(ctx context.Context, o pushChartOptions, client *http.Client) (string, error) {
	c, err := readChart(o.chart)
	if err != nil {
		return "", fmt.Errorf("chart layout %s: %w", o.chart, err)
	}
	r, err := newRegistry(o.registryAccess, chartRepository, client)
	if err != nil {
		return "", err
	}
	if err := r.pushBlob(ctx, c.doc.Config, c.config); err != nil {
		return "", err
	}
	if err := r.pushBlob(ctx, c.doc.Layers[0], c.archive); err != nil {
		return "", err
	}
	if err := r.put(ctx, c.digest, manifestBlob{data: c.manifest, mediaType: ociManifestType, digest: c.digest}); err != nil {
		return "", err
	}
	back, err := r.get(ctx, c.digest, r.pushScope())
	if err != nil {
		return "", err
	}
	if back.digest != c.digest {
		return "", fmt.Errorf("%s@%s: the registry returned content of digest %s", chartRepository, c.digest, back.digest)
	}
	return chartRepository + "@" + c.digest, nil
}
