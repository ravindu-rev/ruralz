// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The file system and configuration every image shares
// (docs/engineering/04-release-versioning-and-compatibility.md, "Packaging
// and audit"): deploy/container/Dockerfile builds them, and the audit
// checks every platform image against them and its imageSpec.
const (
	imageBinDir   = "/usr/local/bin"
	imageDocRoot  = "/usr/share/doc"
	imageCABundle = "/etc/ssl/certs/ca-certificates.crt"
	imageDataDir  = "/var/lib/ruralz"
	// imageUID is the user and group the image runs as and that owns the
	// data directory.
	imageUID  = 65532
	imageUser = "65532:65532"
)

// imageBinary is the path of a released binary in an image.
func imageBinary(binary string) string { return imageBinDir + "/" + binary }

// imageDoc is the path of a released binary's legal file in an image.
func imageDoc(binary, member string) string { return imageDocRoot + "/" + binary + "/" + member }

// imageLabels are the OCI labels of an image of version at commit.
func imageLabels(spec imageSpec, version, commit string) map[string]string {
	return map[string]string{
		"org.opencontainers.image.title":       spec.Name,
		"org.opencontainers.image.description": spec.Description,
		"org.opencontainers.image.source":      repoURL,
		"org.opencontainers.image.licenses":    "Apache-2.0",
		"org.opencontainers.image.vendor":      "Revington",
		"org.opencontainers.image.version":     version,
		"org.opencontainers.image.revision":    commit,
	}
}

// caNotice matches the CA bundle's section the image build appends to the
// entrypoint's THIRD_PARTY_LICENSES: the Debian package and version, its
// MPL-2.0 license, its source address, then its copyright file.
func caNotice() *regexp.Regexp {
	return regexp.MustCompile(`^\n` + regexp.QuoteMeta(sectionRule) + `\n` +
		`ca-certificates (\S+) \(Debian\): ` + regexp.QuoteMeta(imageCABundle) + `\n` +
		`License: MPL-2\.0 \(certificate data\)\n` +
		`Source: https://snapshot\.debian\.org/package/ca-certificates/(\S+)/\n` +
		`MPL-2\.0 Source Code Form: the Source address above\.\n` +
		`-+\ncopyright:\n\n\S`)
}

// imageFile is a regular file the image holds, owned by 0:0: its mode
// and, when known, content and what that content is, for a finding.
type imageFile struct {
	mode   fs.FileMode
	data   []byte
	source string
}

// wantedImageFiles are the regular files of an image for one platform, from
// that platform's linux binaries: each binary of the image with its legal
// files. The content of the CA bundle and of the entrypoint's
// THIRD_PARTY_LICENSES, which ends with the CA bundle's notice, is checked
// apart: the build takes them from the pinned base image.
func wantedImageFiles(spec imageSpec, license []byte, binaries map[string]releasedBinary) map[string]imageFile {
	out := map[string]imageFile{imageCABundle: {mode: modeFile}}
	for i, binary := range spec.Binaries {
		released := binaries[binary]
		from := "the linux " + binary + " " + released.source + "'s "
		out[imageBinary(binary)] = imageFile{mode: modeExec, data: released.binary, source: from + "binary"}
		out[imageDoc(binary, licenseMember)] = imageFile{mode: modeFile, data: license, source: "the repository's " + licenseMember}
		out[imageDoc(binary, noticeMember)] = imageFile{mode: modeFile, data: released.notice, source: from + noticeMember}
		third := imageFile{mode: modeFile}
		if i > 0 {
			third.data, third.source = released.thirdParty, from+thirdPartyMember
		}
		out[imageDoc(binary, thirdPartyMember)] = third
	}
	return out
}

// ancestors returns every directory above the paths, without "/".
func ancestors(paths []string) map[string]bool {
	out := map[string]bool{}
	for _, p := range paths {
		for d := path.Dir(p); d != "/" && d != "."; d = path.Dir(d) {
			out[d] = true
		}
	}
	return out
}

// verifyImages audits every image the manifest records from its OCI layout
// layouts/<image name>.
func verifyImages(a *audit, dir, layouts string, m *manifest, repo repoFiles, linux linuxBinaries) error {
	for i, spec := range imageSpecs() {
		if !m.Images[i].recorded() {
			continue
		}
		layout := ""
		if layouts != "" {
			layout = filepath.Join(layouts, spec.Name)
		}
		if err := verifyImage(a, dir, layout, spec, m, m.Images[i], repo, linux); err != nil {
			return err
		}
	}
	return nil
}

// verifyImage audits one image the manifest records: the layout's image
// index and platform manifests are the manifest's digests, every platform
// image is the one the Dockerfile builds from that platform's linux
// binaries, and the image SBOM covers every platform image.
func verifyImage(a *audit, dir, layout string, spec imageSpec, m *manifest, plan imagePlan, repo repoFiles, linux linuxBinaries) error {
	if layout == "" {
		a.add("the manifest records the image %s@%s: give the image layouts with -image to audit it", plan.Repository, plan.Digest)
	} else {
		img, manifests, err := layoutImage(layout)
		var fe *findingsError
		switch {
		case errors.As(err, &fe):
			a.findings = append(a.findings, fe.findings...)
		case err != nil:
			return err
		case img.Digest != plan.Digest:
			a.add("image layout %s holds the index %s, but the manifest records %s", layout, img.Digest, plan.Digest)
		case !slices.Equal(manifests, plan.Manifests):
			a.add("image layout %s holds the platform manifests %s, but the manifest records %s", layout, jsonText(manifests), jsonText(plan.Manifests))
		default:
			for _, pm := range manifests {
				d := img.descriptorOf(pm.Platform)
				p, err := readPlatform(layout, d)
				if err != nil {
					a.add("image %s, %s: %v", plan.Digest, pm.Platform, err)
					continue
				}
				if missing := missingBinaries(spec, linux[pm.Platform]); len(missing) > 0 {
					a.add("image %s, %s: the audit read no %s of the release to compare it with", plan.Digest, pm.Platform, strings.Join(missing, " and "))
					continue
				}
				for _, f := range platformProblems(p, pm.Platform, spec, m, repo, linux[pm.Platform]) {
					a.add("image %s, %s: %s", plan.Digest, pm.Platform, f)
				}
			}
		}
	}
	linked := map[string][]linkedBinary{}
	for platform, binaries := range linux {
		for _, binary := range spec.Binaries {
			linked[platform] = append(linked[platform], linkedBinary{name: binary, info: binaries[binary].info})
		}
	}
	problems, err := imageSBOMProblems(filepath.Join(dir, plan.SBOM), plan, linked)
	if err != nil {
		return err
	}
	a.findings = append(a.findings, problems...)
	return nil
}

// missingBinaries lists the image's binaries that the audit could not read
// among a platform's binaries.
func missingBinaries(spec imageSpec, binaries map[string]releasedBinary) []string {
	var out []string
	for _, binary := range spec.Binaries {
		if _, ok := binaries[binary]; !ok {
			out = append(out, binary)
		}
	}
	return out
}

// platformProblems audits one platform image: its configuration (the
// platform, USER 65532:65532, the exposed ports, the entrypoint, the OCI
// labels) and its exported file system (each binary byte-equal to its linux
// archive's or, for one that no archive carries, to the build's, the CA
// bundle, LICENSE, NOTICE and THIRD_PARTY_LICENSES as built, the data
// directory owner-only for 65532, every directory above them 0755 and
// owned by root, so user 65532 reaches the files and writes none of the
// directories, each of these dated the commit time, so that a rebuild of
// the commit gives the same digest, and no other file).
func platformProblems(p *imagePlatform, platform string, spec imageSpec, m *manifest, repo repoFiles, binaries map[string]releasedBinary) []string {
	var out []string
	c := p.Config
	if got := c.OS + "/" + c.Architecture; got != platform {
		out = append(out, fmt.Sprintf("configuration is for %s", got))
	}
	if c.Config.User != imageUser {
		out = append(out, fmt.Sprintf("USER %q, want %s", c.Config.User, imageUser))
	}
	if ports := slices.Sorted(maps.Keys(c.Config.ExposedPorts)); !slices.Equal(ports, spec.Ports) {
		out = append(out, fmt.Sprintf("exposes %v, want %v", ports, spec.Ports))
	}
	entrypoint := imageBinary(spec.Binaries[0])
	if !slices.Equal(c.Config.Entrypoint, []string{entrypoint}) || len(c.Config.Cmd) > 0 {
		out = append(out, fmt.Sprintf("entrypoint %q and command %q, want [%s] alone", c.Config.Entrypoint, c.Config.Cmd, entrypoint))
	}
	if want := imageLabels(spec, m.Version, m.Commit); !maps.Equal(c.Config.Labels, want) {
		out = append(out, fmt.Sprintf("labels %s, want %s", jsonText(c.Config.Labels), jsonText(want)))
	}

	// A commit time that does not parse is a finding on the manifest.
	committed, _ := parseCommitTime(m.CommitTime)
	files := wantedImageFiles(spec, repo.license, binaries)
	dirs := ancestors(append(slices.Collect(maps.Keys(files)), imageDataDir))
	for _, name := range slices.Sorted(maps.Keys(p.Files)) {
		e := p.Files[name]
		w, isFile := files[name]
		switch {
		case name == imageDataDir:
			if !e.Dir || e.Mode != 0o700 || e.UID != imageUID || e.GID != imageUID {
				out = append(out, fmt.Sprintf("%s is %s, want a directory of mode 0700 owned by %s", name, describe(e), imageUser))
			}
		case isFile:
			if !e.Regular || e.Mode != w.mode || e.UID != 0 || e.GID != 0 {
				out = append(out, fmt.Sprintf("%s is %s, want a file of mode %04o owned by 0:0", name, describe(e), w.mode))
			}
			if w.source != "" && !bytes.Equal(e.Data, w.data) {
				out = append(out, fmt.Sprintf("%s differs from %s", name, w.source))
			}
		case dirs[name]:
			if !e.Dir || e.Mode != 0o755 || e.UID != 0 || e.GID != 0 {
				out = append(out, fmt.Sprintf("%s is %s, want a directory of mode 0755 owned by 0:0", name, describe(e)))
			}
		default:
			out = append(out, fmt.Sprintf("unexpected %s", name))
			continue
		}
		if !committed.IsZero() && !e.ModTime.Equal(committed) {
			out = append(out, fmt.Sprintf("%s is dated %s, want the commit time %s", name, e.ModTime.UTC().Format(time.RFC3339), m.CommitTime))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if _, ok := p.Files[name]; !ok {
			out = append(out, fmt.Sprintf("missing %s", name))
		}
	}
	if _, ok := p.Files[imageDataDir]; !ok {
		out = append(out, fmt.Sprintf("missing %s", imageDataDir))
	}
	if e, ok := p.Files[imageCABundle]; ok && e.Regular {
		if n, bad := pemCertificates(e.Data); n == 0 || bad {
			out = append(out, fmt.Sprintf("%s is not a PEM bundle of certificates", imageCABundle))
		}
	}
	third := imageDoc(spec.Binaries[0], thirdPartyMember)
	if e, ok := p.Files[third]; ok && e.Regular {
		built := binaries[spec.Binaries[0]].thirdParty
		rest, found := bytes.CutPrefix(e.Data, built)
		if !found || len(built) == 0 {
			out = append(out, fmt.Sprintf("%s does not start with the archive's %s", third, thirdPartyMember))
		} else if mm := caNotice().FindSubmatch(rest); mm == nil || !bytes.Equal(mm[1], mm[2]) {
			out = append(out, fmt.Sprintf("%s does not end with the CA bundle's MPL-2.0 notice and source address", third))
		}
	}
	return out
}

// describe renders an image entry's type, mode and owner for a finding.
func describe(e imageEntry) string {
	kind := "a special file"
	switch {
	case e.Dir:
		kind = "a directory"
	case e.Regular:
		kind = "a file"
	}
	return fmt.Sprintf("%s of mode %04o owned by %d:%d", kind, e.Mode, e.UID, e.GID)
}

// pemCertificates counts the PEM blocks of data and reports whether any is
// not a certificate or anything but white space surrounds them.
func pemCertificates(data []byte) (n int, bad bool) {
	rest := data
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" || len(b.Bytes) == 0 {
			bad = true
		}
		n++
	}
	return n, strings.TrimSpace(string(rest)) != "" || bad
}
