// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"regexp"
	"strings"
)

// modulePath is the Ruralz module.
const modulePath = "github.com/ravindu-rev/ruralz"

// imageRegistry is where the container images are published.
const imageRegistry = "ghcr.io/ravindu-rev"

// Support levels of an archive's platform
// (docs/engineering/01-tech-stack-and-libraries.md, "Static builds").
const (
	supportProduction  = "production"
	supportDevelopment = "development"
)

// File names of the release directory besides the archives, the SBOMs, the
// schema files and the file assets.
const (
	manifestName  = "release-manifest.json"
	checksumsName = "SHA256SUMS"
	signatureName = "SHA256SUMS.sigstore.json"
	notesName     = "NOTES.md"
)

// sbomSuffix names the CycloneDX SBOM of an archive: <archive>.cdx.json.
const sbomSuffix = ".cdx.json"

// cycloneDXVersion is the SBOM specification version.
const cycloneDXVersion = "1.7"

// Legal and documentation members of every archive (ADR-0002 release
// audit), taken from the repository root (LICENSE, README.md) or from the
// artifact's notices directory written by depgate (NOTICE,
// THIRD_PARTY_LICENSES).
const (
	licenseMember    = "LICENSE"
	noticeMember     = "NOTICE"
	readmeMember     = "README.md"
	thirdPartyMember = "THIRD_PARTY_LICENSES"
)

// systemdDir is the repository directory whose files the linux archives of
// the binaries that run as services carry at the same path.
const systemdDir = "deploy/systemd"

// systemdFiles are the files of systemdDir that the linux archives of
// binary carry, exactly its T5 table in
// docs/operations/01-deployment-topologies.md: the unit, the example
// EnvironmentFile and the sysusers.d entry that creates the unit's user;
// for ruralzd also the ExecReload helper and the sysctl settings. The CLI
// runs as no service and has none.
func systemdFiles(binary string) []string {
	switch binary {
	case "ruralzd":
		return []string{"99-ruralzd.conf", "ruralzd-handover", "ruralzd.env", "ruralzd.service", "ruralzd.sysusers"}
	case "ruralz-control":
		return []string{"ruralz-control.env", "ruralz-control.service", "ruralz-control.sysusers"}
	default:
		return nil
	}
}

// serviceBinaries are the binaries systemdFiles names files for.
func serviceBinaries() []string { return []string{"ruralz-control", "ruralzd"} }

// artifact is a binary of a release built for one platform: one archive, or
// for imageArtifacts() a binary that only an image holds.
type artifact struct {
	Binary, OS, Arch, Support string
}

// artifacts lists the archives of a release
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// artifacts"): ruralzd and ruralz-control for linux/amd64 and linux/arm64
// and, for development only, darwin/arm64 and darwin/amd64; ruralz for
// those and windows/amd64.
func artifacts() []artifact {
	return []artifact{
		{"ruralzd", "linux", "amd64", supportProduction},
		{"ruralzd", "linux", "arm64", supportProduction},
		{"ruralzd", "darwin", "arm64", supportDevelopment},
		{"ruralzd", "darwin", "amd64", supportDevelopment},
		{"ruralz-control", "linux", "amd64", supportProduction},
		{"ruralz-control", "linux", "arm64", supportProduction},
		{"ruralz-control", "darwin", "arm64", supportDevelopment},
		{"ruralz-control", "darwin", "amd64", supportDevelopment},
		{"ruralz", "linux", "amd64", supportProduction},
		{"ruralz", "linux", "arm64", supportProduction},
		{"ruralz", "darwin", "arm64", supportProduction},
		{"ruralz", "darwin", "amd64", supportProduction},
		{"ruralz", "windows", "amd64", supportProduction},
	}
}

// imageArtifacts lists the binaries a release ships in a container image
// alone, one per platform of the images, which no archive carries:
// ruralz-control-kube, the Helm chart's helper, which runs only in the pods
// of Ruralz Control (docs/operations/01-deployment-topologies.md, "Install
// and replacement of replicas"). It is admitted by the same build and legal
// rules as an archive's binary, and the audit compares the images with the
// build output.
func imageArtifacts() []artifact {
	return []artifact{
		{"ruralz-control-kube", "linux", "amd64", supportProduction},
		{"ruralz-control-kube", "linux", "arm64", supportProduction},
	}
}

// executable is the binary's file name in the archive and in dist/.
func (a artifact) executable() string {
	if a.OS == "windows" {
		return a.Binary + ".exe"
	}
	return a.Binary
}

// archiveName is "<binary>_<version>_<os>_<arch>.tar.gz", or ".zip" on
// Windows.
func (a artifact) archiveName(version string) string {
	ext := ".tar.gz"
	if a.OS == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("%s_%s_%s_%s%s", a.Binary, version, a.OS, a.Arch, ext)
}

// target is "<binary>_<os>_<arch>", the artifact's notices directory.
func (a artifact) target() string { return a.Binary + "_" + a.OS + "_" + a.Arch }

// distDir is the artifact's build output directory below dist/.
func (a artifact) distDir() string { return a.OS + "_" + a.Arch }

// withSystemd reports whether the archive carries files of deploy/systemd/:
// linux ruralzd and ruralz-control archives do
// (docs/operations/01-deployment-topologies.md, "T5 and T6").
func (a artifact) withSystemd() bool { return a.OS == "linux" && len(systemdFiles(a.Binary)) > 0 }

// fileAsset is one file a release publishes as a byte copy of a repository
// file, besides the JSON Schema files, which schemaSources finds.
type fileAsset struct {
	// Name is the file's name in the release directory and Source its
	// repository path.
	Name, Source string
	// Title says what the file is, for the release notes.
	Title string
}

// fileAssets lists the file assets of a release, by name
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// artifacts"). The manifest, SHA256SUMS, the release notes and the audit
// read this table, so another file asset is one more entry.
func fileAssets() []fileAsset {
	return []fileAsset{
		{Name: "ruralz-control-v1.openapi.yaml", Source: "api/openapi/ruralz-control-v1.yaml", Title: "the OpenAPI 3.1 description of `/api/v1/`"},
		{Name: "ruralz-crds.yaml", Source: "deploy/crds/ruralz-crds.yaml", Title: "the Kubernetes CustomResourceDefinitions of `ruralz.io`"},
	}
}

// imageSpec is one container image of a release: what its final stage in
// deploy/container/Dockerfile builds and the audit checks.
type imageSpec struct {
	// Name is the image's repository below imageRegistry, its final stage
	// in the Dockerfile, its OCI title and its directory below the image
	// build's output.
	Name string
	// Description is the OCI description.
	Description string
	// Binaries are the released linux binaries the image holds, each of
	// artifacts() or imageArtifacts(); the first is its entrypoint.
	Binaries []string
	// Ports are the ports the image exposes, sorted.
	Ports []string
}

// imageSpecs lists the container images of a release. The manifest, the
// SBOMs, the release notes, the audit and the tags read this table, so
// another image is one more entry beside its final stage in the Dockerfile
// and its name in the Makefile's IMAGES.
func imageSpecs() []imageSpec {
	return []imageSpec{
		{
			Name: "ruralzd", Description: "Ruralz Gateway", Binaries: []string{"ruralzd"},
			// Traffic, that of HTTP/3 over UDP, then the admin API.
			Ports: []string{"8080/tcp", "8443/tcp", "8443/udp", "9901/tcp"},
		},
		{
			// `ruralz control serve` and `ruralz control join` run in the
			// pods of Ruralz Control, as the Helm chart's helper does, so
			// its image holds both too.
			Name: "ruralz-control", Description: "Ruralz Control", Binaries: []string{"ruralz-control", "ruralz", "ruralz-control-kube"},
			// The API with Ruralz Console, the Control Stream, the replicas'
			// Raft, the conversion webhook and the admin API.
			Ports: []string{"8090/tcp", "8091/tcp", "8092/tcp", "8093/tcp", "9902/tcp"},
		},
	}
}

// imagePlan is one container image of a release.
type imagePlan struct {
	// Repository is the image name, such as ghcr.io/ravindu-rev/ruralzd.
	Repository string `json:"repository"`
	// Binary is the binary the image runs and Binaries every released
	// binary it holds, that one first.
	Binary   string   `json:"binary"`
	Binaries []string `json:"binaries"`
	// Dockerfile and Target select the build.
	Dockerfile string `json:"dockerfile"`
	Target     string `json:"target"`
	// Platforms are the image's platforms.
	Platforms []string `json:"platforms"`
	// Tags are the tags to push; empty for a version that is no release.
	Tags []string `json:"tags"`
	// SBOM names the image SBOM, one CycloneDX document whose subject is
	// the image index.
	SBOM string `json:"sbom"`
	// Digest is the image index digest the build recorded and Manifests
	// each platform's manifest digest, in Platforms order; both are empty
	// when the build recorded no image (a development dry run without
	// Docker).
	Digest    string             `json:"digest"`
	Manifests []platformManifest `json:"manifests"`
}

// platformManifest is one platform's manifest digest of an image index.
type platformManifest struct {
	Platform string `json:"platform"`
	Digest   string `json:"digest"`
}

// recorded reports whether the build recorded the image.
func (p imagePlan) recorded() bool { return p.Digest != "" }

// imagePlatforms are the platforms of every image, in the order the
// manifest lists their manifest digests.
func imagePlatforms() []string { return []string{"linux/amd64", "linux/arm64"} }

// plan is the image of a release of version, without the digests a build
// records.
func (s imageSpec) plan(version string) imagePlan {
	return imagePlan{
		Repository: imageRegistry + "/" + s.Name,
		Binary:     s.Binaries[0],
		Binaries:   s.Binaries,
		Dockerfile: "deploy/container/Dockerfile",
		Target:     s.Name,
		Platforms:  imagePlatforms(),
		Tags:       imageTags(version),
		SBOM:       s.sbomName(version),
		Manifests:  []platformManifest{},
	}
}

// sbomName is the image's SBOM: <name>_<version>_image.cdx.json.
func (s imageSpec) sbomName(version string) string {
	return fmt.Sprintf("%s_%s_image%s", s.Name, version, sbomSuffix)
}

// images lists the container images of a release in imageSpecs() order,
// without the digests a build records.
func images(version string) []imagePlan {
	var out []imagePlan
	for _, s := range imageSpecs() {
		out = append(out, s.plan(version))
	}
	return out
}

// withDigests returns the plan with the digests an image build recorded.
func (p imagePlan) withDigests(index string, manifests []platformManifest) imagePlan {
	p.Digest, p.Manifests = index, manifests
	return p
}

// Version kinds: a release X.Y.Z, which the release pipeline tags and
// publishes, or any other build, a development build.
const (
	kindRelease = "release"
	kindDev     = "development"
)

// semver matches a Semantic Versioning 2.0.0 version without a leading "v"
// and without build metadata, which image tags cannot carry.
func semver() *regexp.Regexp {
	return regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)` +
		`(-(0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*)(\.(0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*))*)?$`)
}

// checkVersion validates a product version as the Makefile derives it from
// `git describe`: X.Y.Z on a release tag, or a development version such as
// 0.0.0-dev or 0.1.0-3-gabcdef1-dirty.
func checkVersion(v string) error {
	if strings.HasPrefix(v, "v") {
		return fmt.Errorf("version %q: give the version without its leading v", v)
	}
	if !semver().MatchString(v) {
		return fmt.Errorf("version %q is not MAJOR.MINOR.PATCH[-PRERELEASE] (Semantic Versioning 2.0.0, no build metadata)", v)
	}
	return nil
}

// versionKind classifies a valid version: a release X.Y.Z, or a
// development build for any other version, a pre-release included.
func versionKind(v string) string {
	if regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(v) {
		return kindRelease
	}
	return kindDev
}

// imageTags are the tags of a version's images: X.Y.Z and X.Y for a
// release, none for a development build, and never latest. A pushed X.Y.Z
// tag is never pushed again; X.Y names the newest published release of its
// line (releasekit tag-image).
func imageTags(v string) []string {
	if versionKind(v) != kindRelease {
		return []string{}
	}
	parts := strings.SplitN(v, ".", 3)
	return []string{v, parts[0] + "." + parts[1]}
}

// checkCommit validates a full Git commit: SHA-1 or SHA-256 in lower-case
// hex.
func checkCommit(c string) error {
	if !regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`).MatchString(c) {
		return fmt.Errorf("commit %q is not a full lower-case Git commit", c)
	}
	return nil
}
