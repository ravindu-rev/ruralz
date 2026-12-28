// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// packageOptions are the flags of `releasekit package`.
type packageOptions struct {
	// root is the repository root: LICENSE, README.md, deploy/systemd/,
	// api/ and go.mod.
	root string
	// dist holds <os>_<arch>/<binary> from `make build` and the dry run.
	dist string
	// notices holds <binary>_<os>_<arch>/{NOTICE,THIRD_PARTY_LICENSES}
	// from `depgate -notices`.
	notices string
	// out receives the release directory; absent or empty.
	out string
	// version and commit are the product version and full commit.
	version, commit string
	// chart is the OCI layout of the chart from `releasekit chart`.
	chart string
	// image holds the OCI layout of each image build, <image name>/, whose
	// digests the manifest records; empty when the build made no image,
	// which only a development build may lack.
	image string
	// scorecard is the OpenSSF Scorecard result of the repository; empty
	// when the build measured none, which only a development build may lack.
	scorecard string
}

// packageDeps are what package reads besides files; tests replace them.
type packageDeps struct {
	git   gitRunner
	facts func(data []byte) (buildFacts, error)
	// toolchain, when set, replaces go.mod's toolchain line.
	toolchain string
	// artifacts and imageOnly, when set, replace artifacts() and
	// imageArtifacts().
	artifacts, imageOnly []artifact
}

// findingsError carries audit findings, which exit 1, apart from usage and
// I/O errors, which exit 2.
type findingsError struct{ findings []string }

func (e *findingsError) Error() string {
	return fmt.Sprintf("%d finding(s):\n%s", len(e.findings), strings.Join(e.findings, "\n"))
}

// repoFiles are the repository files every archive carries, and the
// repository NOTICE every artifact NOTICE starts with.
type repoFiles struct {
	license, readme, notice []byte
	// systemd are the deploy/systemd/ files of each binary, sorted by
	// name.
	systemd map[string][]member
}

// readRepoLegal reads the repository's LICENSE and NOTICE alone, which the
// PDK packages carry.
func readRepoLegal(root string) (repoFiles, error) {
	var r repoFiles
	var err error
	if r.license, err = os.ReadFile(filepath.Join(root, licenseMember)); err != nil { //nolint:gosec // A repository file under the root given on the command line.
		return r, err
	}
	r.notice, err = os.ReadFile(filepath.Join(root, noticeMember)) //nolint:gosec // A repository file under the root given on the command line.
	return r, err
}

// readRepoFiles reads LICENSE, README.md, NOTICE and deploy/systemd/.
func readRepoFiles(root string) (repoFiles, error) {
	r, err := readRepoLegal(root)
	if err != nil {
		return r, err
	}
	if r.readme, err = os.ReadFile(filepath.Join(root, readmeMember)); err != nil { //nolint:gosec // A repository file under the root given on the command line.
		return r, err
	}
	r.systemd, err = readSystemd(filepath.Join(root, filepath.FromSlash(systemdDir)))
	return r, err
}

// readSystemd reads the shipped files of deploy/systemd, by the binary
// whose archives carry them. The directory holds exactly systemdFiles() of
// each binary, so an archive never ships a stray file or lacks one of its
// T5 table.
func readSystemd(dir string) (map[string][]member, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var shipped []string
	out := map[string][]member{}
	for _, binary := range serviceBinaries() {
		for _, name := range systemdFiles(binary) {
			data, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // A shipped file of the repository root given on the command line.
			if err != nil {
				return nil, err
			}
			shipped = append(shipped, name)
			out[binary] = append(out[binary], member{Path: path.Join(systemdDir, name), Mode: scriptMode(data), Data: data})
		}
		sortMembers(out[binary])
	}
	for _, e := range entries {
		if !slices.Contains(shipped, e.Name()) || !e.Type().IsRegular() {
			return nil, fmt.Errorf("%s/%s is not one of the shipped files %s", systemdDir, e.Name(), strings.Join(shipped, ", "))
		}
	}
	return out, nil
}

// scriptMode is 0755 for a file starting with "#!" and 0644 otherwise, so
// archive modes never depend on the build host's file system.
func scriptMode(data []byte) fs.FileMode {
	if bytes.HasPrefix(data, []byte("#!")) {
		return modeExec
	}
	return modeFile
}

// releasedBinary is one binary of a release with its legal files: what an
// archive carries, and what every image holding the binary must hold for the
// same platform.
type releasedBinary struct {
	binary, notice, thirdParty []byte
	// info is the binary's build information, nil when it is no Go
	// binary.
	info *buildinfo.BuildInfo
	// source names where it was read, in a finding: sourceArchive or
	// sourceBuild.
	source string
}

// Sources of a releasedBinary: the release's archive, or the build output
// for a binary that only an image holds.
const (
	sourceArchive = "archive"
	sourceBuild   = "build"
)

// buildReader reads the binaries that a build made, with the legal files
// depgate wrote for them, and checks each against the release build rules.
type buildReader struct {
	// dist and notices are the directories of the -dist and -notices
	// flags.
	dist, notices string
	// version, commit and toolchain are what every binary was built from.
	version, commit, toolchain string
	repo                       repoFiles
	facts                      func(data []byte) (buildFacts, error)
}

// read reads one binary and its legal files. The problems say what stops
// its release: a build that breaks the rules, and legal files that do not
// cover it. A file that is missing is an error naming the step that writes
// it.
func (r buildReader) read(a artifact) (releasedBinary, []string, error) {
	out := releasedBinary{source: sourceBuild}
	legal := filepath.Join(r.notices, a.target())
	for _, f := range []struct {
		path, step string
		data       *[]byte
	}{
		{filepath.Join(r.dist, a.distDir(), a.executable()), "make build and the dry run's darwin builds", &out.binary},
		{filepath.Join(legal, noticeMember), "depgate -notices", &out.notice},
		{filepath.Join(legal, thirdPartyMember), "depgate -notices", &out.thirdParty},
	} {
		var err error
		if *f.data, err = os.ReadFile(f.path); err != nil {
			return out, nil, fmt.Errorf("%s: %w (run %s first)", a.target(), err, f.step)
		}
	}
	// A file that is no Go binary is a finding about the input, not a
	// tool error.
	facts, err := r.facts(out.binary)
	if err != nil {
		return out, []string{err.Error()}, nil //nolint:nilerr // the finding carries the error.
	}
	out.info = facts.Info
	problems := buildProblems(facts, a, r.version, r.commit, r.toolchain)
	return out, append(problems, legalProblems(out.notice, out.thirdParty, r.repo.notice, facts.Info)...), nil
}

// archiveMembers assembles the members of one archive: the binary, the
// legal files and README.md, and for linux the binary's deploy/systemd/
// files.
func archiveMembers(a artifact, binary, notice, thirdParty []byte, repo repoFiles) []member {
	ms := []member{
		{Path: a.executable(), Mode: modeExec, Data: binary},
		{Path: licenseMember, Mode: modeFile, Data: repo.license},
		{Path: noticeMember, Mode: modeFile, Data: notice},
		{Path: readmeMember, Mode: modeFile, Data: repo.readme},
		{Path: thirdPartyMember, Mode: modeFile, Data: thirdParty},
	}
	if a.withSystemd() {
		ms = append(ms, member{Path: "deploy/", Mode: modeDir}, member{Path: systemdDir + "/", Mode: modeDir})
		ms = append(ms, repo.systemd[a.Binary]...)
	}
	sortMembers(ms)
	return ms
}

// schemaSources lists the JSON Schema files of every apiVersion that a
// release serving s serves, by asset name:
// api/schema/ruralz/<version>/<view>.schema.json ships as
// ruralz-<version>-<view>.schema.json. The files of an apiVersion that is
// still planned are no assets, and a served one without files is an error.
func schemaSources(root string, s milestone.Serving) ([]fileAsset, error) {
	var out []fileAsset
	for _, v := range convert.DefaultFor(s).Served() {
		dir := path.Join("api/schema", v)
		files, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(dir)))
		if err != nil {
			return nil, err
		}
		found := len(out)
		for _, f := range files {
			view, ok := strings.CutSuffix(f.Name(), ".schema.json")
			if !ok || !f.Type().IsRegular() {
				continue
			}
			out = append(out, fileAsset{
				Name:   fmt.Sprintf("%s-%s.schema.json", strings.ReplaceAll(v, "/", "-"), view),
				Source: path.Join(dir, f.Name()),
			})
		}
		if len(out) == found {
			return nil, fmt.Errorf("no JSON Schema of %s under %s", v, dir)
		}
	}
	slices.SortFunc(out, func(a, b fileAsset) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// packageAssets writes a byte copy of each asset's source into the release
// directory and returns their manifest entries.
func packageAssets(o packageOptions, assets []fileAsset) ([]assetInfo, error) {
	var out []assetInfo
	for _, a := range assets {
		data, err := os.ReadFile(filepath.Join(o.root, filepath.FromSlash(a.Source)))
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(o.out, a.Name), data, 0o600); err != nil { //nolint:gosec // The asset name is one of fileAssets() or built from file names under api/schema/ruralz.
			return nil, err
		}
		out = append(out, assetInfo{Name: a.Name, Source: a.Source, Size: int64(len(data)), SHA256: sha256Hex(data)})
	}
	return out, nil
}

// packageImages returns the image plan of the release with the digests of
// the layouts below o.image, or without digests when the build made no
// image, which a release is refused for.
func packageImages(o packageOptions) ([]imagePlan, error) {
	plans := images(o.version)
	if o.image == "" {
		if versionKind(o.version) == kindRelease {
			return nil, &findingsError{[]string{fmt.Sprintf("the release %s has no images: build them with Docker (make release-dry-run builds them when Docker is present)", o.version)}}
		}
		return plans, nil
	}
	var findings []string
	for i, s := range imageSpecs() {
		img, ordered, err := layoutImage(filepath.Join(o.image, s.Name))
		var fe *findingsError
		switch {
		case errors.As(err, &fe):
			findings = append(findings, fe.findings...)
		case err != nil:
			return nil, err
		default:
			plans[i] = plans[i].withDigests(img.Digest, ordered)
		}
	}
	if len(findings) > 0 {
		return nil, &findingsError{findings}
	}
	return plans, nil
}

// runPackage builds the release directory: one deterministic archive per
// artifact, the chart's archive, the JSON Schema files, the other file
// assets, the OpenSSF Scorecard result and release-manifest.json with the
// digests of the images and of the chart. A binary that breaks the release
// build rules is a finding, one that only an image holds included; nothing
// is packaged for it. A release without its images or its Scorecard is
// refused.
func runPackage(ctx context.Context, o packageOptions, d packageDeps) (*manifest, error) {
	if err := checkVersion(o.version); err != nil {
		return nil, err
	}
	if err := checkCommit(o.commit); err != nil {
		return nil, err
	}
	plans, err := packageImages(o)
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
	mtime, err := commitTime(ctx, d.git, o.root, o.commit)
	if err != nil {
		return nil, err
	}
	card, cardData, err := packageScorecard(o, mtime)
	if err != nil {
		return nil, err
	}
	repo, err := readRepoFiles(o.root)
	if err != nil {
		return nil, err
	}
	if err := ensureEmptyDir(o.out); err != nil {
		return nil, err
	}

	m := &manifest{
		Format: manifestFormat, Version: o.version, Commit: o.commit,
		CommitTime: mtime.Format(time.RFC3339), Toolchain: toolchain,
		Images: plans, Scorecard: card, Checksums: checksumsName, Signature: signatureName, Notes: notesName,
	}
	builds := buildReader{
		dist: o.dist, notices: o.notices, version: o.version, commit: o.commit, toolchain: toolchain, repo: repo, facts: d.facts,
	}
	var findings []string
	for _, a := range slices.Concat(arts, imageOnly) {
		built, problems, err := builds.read(a)
		if err != nil {
			return nil, err
		}
		for _, p := range problems {
			findings = append(findings, fmt.Sprintf("%s: %s", a.target(), p))
		}
		// An image holds a binary without problems as the build made it.
		if len(problems) > 0 || slices.Contains(imageOnly, a) {
			continue
		}
		info, err := packageArtifact(o, a, built, mtime, repo)
		if err != nil {
			return nil, err
		}
		m.Archives = append(m.Archives, info)
	}
	if len(findings) > 0 {
		return nil, &findingsError{findings}
	}
	if m.Chart, err = packageChart(o); err != nil {
		return nil, err
	}

	schemas, err := schemaSources(o.root, milestone.Released())
	if err != nil {
		return nil, err
	}
	if m.Schemas, err = packageAssets(o, schemas); err != nil {
		return nil, err
	}
	if m.Files, err = packageAssets(o, fileAssets()); err != nil {
		return nil, err
	}
	if card != nil {
		if err := os.WriteFile(filepath.Join(o.out, card.Name), cardData, 0o600); err != nil {
			return nil, err
		}
	}

	data, err := encodeManifest(m)
	if err != nil {
		return nil, err
	}
	return m, os.WriteFile(filepath.Join(o.out, manifestName), data, 0o600)
}

// packageArtifact writes the archive of one checked binary and returns its
// manifest entry.
func packageArtifact(o packageOptions, a artifact, built releasedBinary, mtime time.Time, repo repoFiles) (archiveInfo, error) {
	ms := archiveMembers(a, built.binary, built.notice, built.thirdParty, repo)
	var buf bytes.Buffer
	var err error
	if a.OS == "windows" {
		err = writeZip(&buf, ms, mtime)
	} else {
		err = writeTarGz(&buf, ms, mtime)
	}
	if err != nil {
		return archiveInfo{}, fmt.Errorf("%s: %w", a.target(), err)
	}
	name := a.archiveName(o.version)
	if err := os.WriteFile(filepath.Join(o.out, name), buf.Bytes(), 0o600); err != nil {
		return archiveInfo{}, err
	}
	info := archiveInfo{
		Name: name, Binary: a.Binary, OS: a.OS, Arch: a.Arch, Support: a.Support,
		Size: int64(buf.Len()), SHA256: sha256Hex(buf.Bytes()), SBOM: name + sbomSuffix,
	}
	for _, mb := range ms {
		info.Entries = append(info.Entries, entryOf(mb))
	}
	return info, nil
}
