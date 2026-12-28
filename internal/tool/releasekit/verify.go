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
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// verifyOptions are the flags of `releasekit verify`.
type verifyOptions struct {
	// root is the repository root the archives are compared with.
	root string
	// manifest is the release directory's release-manifest.json.
	manifest string
	// image holds the OCI layout of each image the manifest records,
	// <image name>/.
	image string
	// dist and notices are package's build output and legal files, of
	// which the audit reads the binaries that only an image holds.
	dist, notices string
}

// verifyDeps are what verify reads and runs besides files; tests replace
// them.
type verifyDeps struct {
	facts func(data []byte) (buildFacts, error)
	// git lists the files of deploy/helm, and helm lints and renders the
	// chart.
	git  gitRunner
	helm helmRunner
	// toolchain, artifacts and imageOnly, when set, replace go.mod's
	// toolchain line, artifacts() and imageArtifacts().
	toolchain            string
	artifacts, imageOnly []artifact
}

// sigstoreBundleType prefixes the media type of a Sigstore bundle.
const sigstoreBundleType = "application/vnd.dev.sigstore.bundle"

// audit collects findings.
type audit struct{ findings []string }

func (a *audit) add(format string, args ...any) {
	a.findings = append(a.findings, fmt.Sprintf(format, args...))
}

// linuxBinaries are the linux binaries of the release that the audit read,
// from the archives or, for one that only an image holds, from the build
// output, by platform, such as linux/amd64, then by binary.
type linuxBinaries map[string]map[string]releasedBinary

// add records the binary of a linux artifact.
func (l linuxBinaries) add(art artifact, got releasedBinary) {
	platform := art.OS + "/" + art.Arch
	if l[platform] == nil {
		l[platform] = map[string]releasedBinary{}
	}
	l[platform][art.Binary] = got
}

// runVerify audits a release directory against its manifest and the
// repository (the ADR-0002 release audit of archives,
// docs/engineering/04-release-versioning-and-compatibility.md, "Packaging
// and audit"): the manifest's fields, every archive's bytes, members,
// timestamps, legal files and binary build, the build of every binary that
// only an image holds, every SBOM, the chart, the schema files and the other
// file assets, the OpenSSF Scorecard result, the image plan with its digests
// and, per platform, the images themselves, SHA256SUMS, the notes, the
// signature when present, and no stray file. It returns the findings.
func runVerify(ctx context.Context, o verifyOptions, d verifyDeps) ([]string, error) {
	m, manifestData, err := loadManifest(o.manifest)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(o.manifest)
	repo, err := readRepoFiles(o.root)
	if err != nil {
		return nil, err
	}
	toolchain := d.toolchain
	if toolchain == "" {
		if toolchain, err = readToolchain(o.root); err != nil {
			return nil, err
		}
	}
	arts, imageOnly := d.artifacts, d.imageOnly
	if arts == nil {
		arts = artifacts()
	}
	if imageOnly == nil {
		imageOnly = imageArtifacts()
	}
	var a audit

	// The manifest's own fields.
	if m.Format != manifestFormat {
		a.add("manifest format %q, want %q", m.Format, manifestFormat)
	}
	if err := checkVersion(m.Version); err != nil {
		a.add("manifest: %v", err)
	}
	if err := checkCommit(m.Commit); err != nil {
		a.add("manifest: %v", err)
	}
	mtime, err := parseCommitTime(m.CommitTime)
	if err != nil {
		a.add("manifest: %v", err)
	}
	if m.Toolchain != toolchain {
		a.add("manifest toolchain %q, want go.mod's %q", m.Toolchain, toolchain)
	}
	if m.Checksums != checksumsName || m.Signature != signatureName || m.Notes != notesName {
		a.add("manifest names checksums %q, signature %q and notes %q, want %q, %q and %q",
			m.Checksums, m.Signature, m.Notes, checksumsName, signatureName, notesName)
	}
	planOK := verifyImagePlan(&a, m)
	chartOK := verifyChartPlan(&a, m)

	// Every archive the release must have, and no other.
	var wantNames, gotNames []string
	for _, art := range arts {
		wantNames = append(wantNames, art.archiveName(m.Version))
	}
	for _, info := range m.Archives {
		gotNames = append(gotNames, info.Name)
	}
	if !slices.Equal(gotNames, wantNames) {
		a.add("manifest archives %v, want %v", gotNames, wantNames)
	}
	linux := linuxBinaries{}
	for _, info := range m.Archives {
		i := slices.Index(wantNames, info.Name)
		if i < 0 {
			continue
		}
		got, err := verifyArchive(&a, dir, info, arts[i], m, mtime, toolchain, repo, d)
		if err != nil {
			return nil, err
		}
		if got != nil && arts[i].OS == "linux" {
			linux.add(arts[i], *got)
		}
	}

	// The binaries that only an image holds, as the build made them.
	builds := buildReader{
		dist: o.dist, notices: o.notices, version: m.Version, commit: m.Commit, toolchain: toolchain, repo: repo, facts: d.facts,
	}
	for _, art := range imageOnly {
		got, problems, err := builds.read(art)
		if err != nil {
			return nil, err
		}
		for _, p := range problems {
			a.add("%s: %s", art.target(), p)
		}
		linux.add(art, got)
	}

	// The chart, unless its manifest entry names another one.
	if chartOK {
		source, err := readRepoTree(ctx, d.git, o.root, chartSource)
		if err != nil {
			return nil, err
		}
		if err := verifyChart(ctx, &a, dir, m, mtime, repo, source, d.helm); err != nil {
			return nil, err
		}
	}

	// The schema files, byte copies of those of every served apiVersion
	// under api/schema/ruralz/, and the other file assets.
	schemas, err := schemaSources(o.root, milestone.Released())
	if err != nil {
		return nil, err
	}
	if err := verifyAssets(&a, dir, o.root, "schema", m.Schemas, schemas); err != nil {
		return nil, err
	}
	if err := verifyAssets(&a, dir, o.root, "file", m.Files, fileAssets()); err != nil {
		return nil, err
	}

	// The OpenSSF Scorecard result.
	if err := verifyScorecard(&a, dir, m, mtime); err != nil {
		return nil, err
	}

	// The images, per platform, and their SBOMs.
	switch {
	case !planOK:
	case m.imagesRecorded():
		if err := verifyImages(&a, dir, o.image, m, repo, linux); err != nil {
			return nil, err
		}
	case o.image != "":
		a.add("the manifest records no images, but -image names the layouts in %s", o.image)
	}

	// SHA256SUMS over every other file of the directory.
	want, sumFindings, err := checksumLines(dir, m, manifestData)
	if err != nil {
		return nil, err
	}
	a.findings = append(a.findings, sumFindings...)
	sums, err := os.ReadFile(filepath.Join(dir, checksumsName)) //nolint:gosec // A file of the release directory.
	switch {
	case errors.Is(err, fs.ErrNotExist):
		a.add("%s is missing (releasekit checksums)", checksumsName)
	case err != nil:
		return nil, err
	case !bytes.Equal(sums, want):
		a.add("%s does not list exactly every other file of the release directory with its SHA-256", checksumsName)
	}

	// The release notes.
	notes, err := os.ReadFile(filepath.Join(dir, notesName)) //nolint:gosec // A file of the release directory.
	switch {
	case errors.Is(err, fs.ErrNotExist):
		a.add("%s is missing (releasekit notes)", notesName)
	case err != nil:
		return nil, err
	default:
		first, _, _ := strings.Cut(string(notes), "\n")
		if first != notesTitle(m.Version) {
			a.add("%s starts with %q, want %q", notesName, first, notesTitle(m.Version))
		}
	}

	// The signature exists only after `make release`; when present it is a
	// Sigstore bundle.
	if sig, err := os.ReadFile(filepath.Join(dir, signatureName)); err == nil { //nolint:gosec // A file of the release directory.
		var bundle struct {
			MediaType string `json:"mediaType"`
		}
		if json.Unmarshal(sig, &bundle) != nil || !strings.HasPrefix(bundle.MediaType, sigstoreBundleType) {
			a.add("%s is not a Sigstore bundle", signatureName)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	// Nothing else.
	stray, err := strayFiles(dir, m)
	if err != nil {
		return nil, err
	}
	a.findings = append(a.findings, stray...)
	return a.findings, nil
}

// verifyImagePlan checks the manifest's image plan against images(): the
// same images with the digests a build recorded, which a release must
// have; a development build records all of them or none. It reports whether
// the plan is fit for the image audit.
func verifyImagePlan(a *audit, m *manifest) bool {
	want := images(m.Version)
	if len(m.Images) != len(want) {
		a.add("manifest image plan %s, want %s", jsonText(m.Images), jsonText(want))
		return false
	}
	ok := true
	for i, got := range m.Images {
		switch bare := got.withDigests("", []platformManifest{}); {
		case !reflect.DeepEqual(bare, want[i]):
			a.add("manifest image plan %s, want %s with the image digests", jsonText(got), jsonText(want[i]))
			ok = false
		case got.recorded():
			ok = verifyPlanDigests(a, got) && ok
		case len(got.Manifests) > 0:
			a.add("manifest image plan of %s lists platform manifests %s without an index digest", got.Repository, jsonText(got.Manifests))
			ok = false
		case versionKind(m.Version) == kindRelease:
			a.add("the release %s records no image %s: a release ships its images", m.Version, got.Repository)
		case m.imagesRecorded():
			a.add("the manifest records no image %s beside the others of its build", got.Repository)
		}
	}
	return ok
}

// verifyPlanDigests checks the digests a build recorded for one image: the
// index's and one per platform, in the plan's order.
func verifyPlanDigests(a *audit, plan imagePlan) bool {
	ok := true
	if !digestPattern().MatchString(plan.Digest) {
		a.add("manifest image index digest %q of %s is not sha256:<64 hex>", plan.Digest, plan.Repository)
		ok = false
	}
	var platforms []string
	for _, pm := range plan.Manifests {
		platforms = append(platforms, pm.Platform)
		if !digestPattern().MatchString(pm.Digest) {
			a.add("manifest %s image digest %q of %s is not sha256:<64 hex>", pm.Platform, pm.Digest, plan.Repository)
			ok = false
		}
	}
	if !slices.Equal(platforms, plan.Platforms) {
		a.add("manifest image digests of %s are for %v, want one per platform %v in that order", plan.Repository, platforms, plan.Platforms)
		ok = false
	}
	return ok
}

// verifyAssets checks the file assets of one kind, the schema files or the
// other files: exactly a byte copy of each source of want, as the manifest
// lists them.
func verifyAssets(a *audit, dir, root, kind string, got []assetInfo, want []fileAsset) error {
	var wantNames, gotNames []string
	for _, w := range want {
		wantNames = append(wantNames, w.Name+" "+w.Source)
	}
	for _, g := range got {
		gotNames = append(gotNames, g.Name+" "+g.Source)
	}
	if !slices.Equal(gotNames, wantNames) {
		a.add("manifest %ss %v, want %v", kind, gotNames, wantNames)
	}
	for _, g := range got {
		// Only expected names and sources are read, so a manifest cannot
		// point the audit outside the release directory.
		if !slices.Contains(wantNames, g.Name+" "+g.Source) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, g.Name)) //nolint:gosec // An expected file asset of the release directory.
		if err != nil {
			a.add("%s %s: %v", kind, g.Name, err)
			continue
		}
		if int64(len(data)) != g.Size || sha256Hex(data) != g.SHA256 {
			a.add("%s %s does not match its manifest size and SHA-256", kind, g.Name)
		}
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(g.Source))) //nolint:gosec // G304: the expected repository source of a file asset.
		if err != nil {
			return err
		}
		if !bytes.Equal(data, src) {
			a.add("%s %s is not a byte copy of %s", kind, g.Name, g.Source)
		}
	}
	return nil
}

// verifyLayout checks an archive's deterministic layout: sorted unique
// paths, files and directories only, the commit time, owner and group 0
// without names. It returns the paths in stored order.
func verifyLayout(a *audit, name string, members []stored, mtime time.Time) []string {
	var paths []string
	for _, s := range members {
		paths = append(paths, s.Path)
		switch {
		case !s.Regular && !s.Dir:
			a.add("%s: %s is neither a file nor a directory", name, s.Path)
		case s.Dir != s.isDir():
			a.add("%s: %s has a type its path does not show", name, s.Path)
		}
		if !mtime.IsZero() && !s.ModTime.Equal(mtime) {
			a.add("%s: %s is dated %s, want the commit time %s", name, s.Path, s.ModTime.UTC().Format(time.RFC3339), mtime.Format(time.RFC3339))
		}
		if s.UID != 0 || s.GID != 0 || s.Uname != "" || s.Gname != "" {
			a.add("%s: %s has owner %d:%d (%q:%q), want 0:0 without names", name, s.Path, s.UID, s.GID, s.Uname, s.Gname)
		}
	}
	if !slices.IsSorted(paths) || len(slices.Compact(slices.Clone(paths))) != len(paths) {
		a.add("%s: members are not sorted and unique: %v", name, paths)
	}
	return paths
}

// verifyArchive audits one archive against its manifest entry, the
// artifact registry and the repository. It returns what an image holding
// the archive's binary must carry, or nil when the archive is unreadable.
func verifyArchive(a *audit, dir string, info archiveInfo, art artifact, m *manifest, mtime time.Time, toolchain string, repo repoFiles, d verifyDeps) (*releasedBinary, error) {
	name := info.Name
	if info.Binary != art.Binary || info.OS != art.OS || info.Arch != art.Arch || info.Support != art.Support || info.SBOM != name+sbomSuffix {
		a.add("%s: manifest says %s %s/%s %s with SBOM %s, want %s %s/%s %s with SBOM %s", name,
			info.Binary, info.OS, info.Arch, info.Support, info.SBOM, art.Binary, art.OS, art.Arch, art.Support, name+sbomSuffix)
	}
	data, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // An archive of the release directory named by the manifest.
	if errors.Is(err, fs.ErrNotExist) {
		a.add("%s is missing", name)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != info.Size || sha256Hex(data) != info.SHA256 {
		a.add("%s does not match its manifest size and SHA-256", name)
	}

	var members []stored
	if art.OS == "windows" {
		members, err = readZip(data)
	} else {
		var gz gzipFacts
		members, gz, err = readTarGz(data)
		if err == nil && (gz.Name != "" || !gz.ModTime.IsZero()) {
			a.add("%s: gzip header carries a name or time", name)
		}
	}
	if err != nil {
		a.add("%s: unreadable archive: %v", name, err)
		return nil, nil
	}

	paths := verifyLayout(a, name, members, mtime)
	var got []entryInfo
	for _, s := range members {
		got = append(got, entryOf(s.member))
	}
	if !reflect.DeepEqual(got, info.Entries) {
		a.add("%s: members differ from the manifest", name)
	}

	// Exactly the members the artifact carries, with the repository's
	// LICENSE, README.md and deploy/systemd/.
	byPath := map[string]stored{}
	for _, s := range members {
		byPath[s.Path] = s
	}
	want := archiveMembers(art, nil, nil, nil, repo)
	var wantPaths []string
	for _, w := range want {
		wantPaths = append(wantPaths, w.Path)
		s, ok := byPath[w.Path]
		switch {
		case !ok:
			a.add("%s: missing %s", name, w.Path)
			continue
		case s.Mode != w.Mode:
			a.add("%s: %s has mode %04o, want %04o", name, w.Path, s.Mode, w.Mode)
		}
		if w.Data != nil && !bytes.Equal(s.Data, w.Data) {
			a.add("%s: %s differs from the repository's", name, w.Path)
		}
	}
	for _, p := range paths {
		if !slices.Contains(wantPaths, p) {
			a.add("%s: unexpected member %s", name, p)
		}
	}

	bin, ok := byPath[art.executable()]
	if !ok {
		return nil, nil
	}
	out := &releasedBinary{
		binary: bin.Data, notice: byPath[noticeMember].Data, thirdParty: byPath[thirdPartyMember].Data, source: sourceArchive,
	}
	facts, err := d.facts(bin.Data)
	if err != nil {
		a.add("%s: %s: %v", name, art.executable(), err)
		return out, nil
	}
	out.info = facts.Info
	for _, p := range buildProblems(facts, art, m.Version, m.Commit, toolchain) {
		a.add("%s: %s", name, p)
	}
	for _, p := range legalProblems(out.notice, out.thirdParty, repo.notice, facts.Info) {
		a.add("%s: %s", name, p)
	}
	problems, err := sbomProblems(filepath.Join(dir, name+sbomSuffix), facts.Info)
	if err != nil {
		return nil, err
	}
	for _, p := range problems {
		a.add("%s: %s", name, p)
	}
	return out, nil
}

// jsonText renders v as compact JSON for a finding.
func jsonText(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(data)
}
