// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command releasekit decides, packages, audits and publishes a release
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// pipeline", "Release artifacts" and "Packaging and audit"), run by
// release.yml, release-build.yml, `make release-dry-run` and `make release`,
// and writes the copy of the compiler of C# Plugins for `make
// dotnet-compiler-copy`:
//
//	releasekit next          [-C DIR] [-to REF] [-outputs FILE]
//	releasekit tested        [-C DIR] [-to REF] [-outputs FILE] [-api URL] [-repo OWNER/NAME]
//	releasekit image         -dir DIR [-metadata FILE]
//	releasekit chart         [-C DIR] -version V -commit C -out DIR
//	releasekit push-chart    -chart DIR [-registry URL]
//	releasekit scorecard     -result FILE
//	releasekit package       [-C DIR] -dist DIR -notices DIR -chart DIR -out DIR -version V -commit C [-image DIR] [-scorecard FILE]
//	releasekit sbom          -manifest FILE -scans DIR
//	releasekit notes         [-C DIR] -version V [-from REF] -to REF [-manifest FILE] -out FILE
//	releasekit checksums     -dir DIR
//	releasekit verify        [-C DIR] -manifest FILE -dist DIR -notices DIR -helm FILE [-image DIR]
//	releasekit latest        -version V [-api URL] [-repo OWNER/NAME]
//	releasekit tag-image     -manifest FILE [-check] [-registry URL] [-api URL] [-repo OWNER/NAME]
//	releasekit pdk-next      [-C DIR] [-to REF] [-outputs FILE]
//	releasekit pack-nuget    [-C DIR] -out DIR
//	releasekit pdk-package   [-C DIR] -version V -commit C [-crate FILE] [-npm FILE] [-nuget FILE] -out DIR
//	releasekit publish-crate [-C DIR] -crate FILE [-check]
//	releasekit publish-npm   -package FILE [-check]
//	releasekit publish-nuget [-C DIR] -package FILE [-check]
//	releasekit compiler-copy [-C DIR] -packages DIR -out DIR
//
// next decides what a push of the commit -to to main releases, from the
// Conventional Commits titles and footers of the non-merge commits since
// the previous release, the highest vX.Y.Z tag the commit contains besides
// its own: a breaking change ("!" or a BREAKING CHANGE footer) moves the
// minor while the major is 0 and the major from 1.0.0, feat the minor,
// fix, perf and build(deps) the patch, anything else nothing; the first
// release is 0.1.0. A Release-As: X.Y.Z footer above that version, or
// beside commits that release nothing, raises it to X.Y.Z, the highest of
// several counting; one at or below it sets nothing. A footer that is no
// version X.Y.Z or not above the previous release is a finding, unless a
// later commit's valid footer replaces it. A commit that a release tag
// already names resumes that release; one that a later release contains
// releases nothing. It prints the decision and writes version, tag,
// previous and tagged as key=value lines to -outputs ($GITHUB_OUTPUT), or
// to standard output without it; version is empty when nothing is
// released. A release tag of the version due on another commit is a
// finding.
//
// tested decides whether the release of the commit -to runs the tests of the
// PR pipeline again. It writes tested=true to -outputs, or to standard output
// without it, when the commit merges a pull request whose head already
// contained main and has the same files, and GitHub lists a run of pr.yml that
// passed for a pull request with that head. In every other case, a GitHub API
// that does not answer included, it writes tested=false and prints why.
//
// image checks the OCI image layout one image's build wrote (one image
// index holding one image manifest per platform of the image plan, every
// blob matching its digest) and prints the index digest; with -metadata,
// the build's metadata file (docker buildx --metadata-file) must name the
// same index digest as pushed, so the pushed image is the audited one.
//
// chart packages the Helm chart, deploy/helm, into an absent or empty -out
// as an OCI image layout: one manifest of a Helm chart that names the
// chart's configuration and its archive, ruralz-<version>.tgz. The archive
// holds the files Git holds below deploy/helm, with the product version as
// the version and appVersion of Chart.yaml, and the repository's LICENSE and
// NOTICE, deterministically as every archive; the manifest is dated the
// commit time, so the same commit and version give the same digest. A
// release takes only what its commit holds. It prints the manifest's digest.
//
// push-chart pushes that layout to the chart's repository by its digest,
// without a tag, and prints <repository>@<digest>, the reference to sign;
// tag-image tags it once the release is published.
//
// scorecard reads the OpenSSF Scorecard result that Scorecard wrote, with
// its JSON format, about the repository on GitHub and prints its score. A
// file that is none, one of another repository and one that lacks its score,
// its commit or a check are findings, a low score and a check without a
// result are not: what the token may not read has none.
//
// package writes, into an absent or empty -out, one deterministic archive
// per artifact (sorted members, each dated the commit time, owner 0 without
// names; tar.gz, or zip on Windows) named <binary>_<version>_<os>_<arch>,
// holding the binary from -dist/<os>_<arch>/, the repository's LICENSE
// and README.md, NOTICE and THIRD_PARTY_LICENSES from depgate's -notices
// directory and, for linux ruralzd and ruralz-control, the binary's files
// of deploy/systemd/; then the archive of the chart's layout -chart, a byte
// copy of the api/schema/ruralz/<version>/<view>.schema.json of each
// apiVersion the release serves as ruralz-<version>-<view>.schema.json and of
// each other file asset, such as ruralz-control-v1.openapi.yaml, one of the OpenSSF Scorecard result
// -scorecard as scorecard.json, and release-manifest.json with the digests
// of the chart and of each image's layout, -image/<image name>/. It refuses a binary not built with the release flags, one that only an image
// holds included: the pinned toolchain without GOEXPERIMENT, CGO_ENABLED=0,
// -trimpath, no build tags, -s -w, from the commit (and, for a release, from
// a clean checkout of its tag); a chart of another version or commit; a
// result measured before the commit was made; and a release without its
// images or its result.
//
// sbom merges the CycloneDX 1.7 scans of each platform image,
// -scans/<image name>/<os>_<arch>.cdx.json as Syft writes them, into the
// SBOM the manifest names for each image, beside the manifest: one
// document whose subject is the image index and whose components are each
// platform image with its packages.
//
// notes writes the Markdown release notes of the commits -from..-to
// (-from root for the first release; empty, the previous release of -to,
// as next reads it, or root without one): artifacts with the image digests
// of -manifest and the versions of the Plugin PDKs, features, fixes,
// performance, dependency updates,
// deprecations (Deprecated: footers), upgrade notes (breaking titles, and
// BREAKING CHANGE: and Upgrade: footers), schema, Plugin ABI and Control
// Stream changes, the OpenSSF Scorecard result beside -manifest, and
// verification steps.
//
// checksums writes SHA256SUMS (`sha256sum` format) over every other file
// of the release directory (the archives and their SBOMs, the image SBOMs,
// the chart's archive, the schema files and other file assets, the OpenSSF
// Scorecard result, release-manifest.json and NOTES.md), once each file the
// manifest records
// matches its SHA-256 and no other file is present.
//
// verify audits the release directory of -manifest against the manifest
// and the repository (the ADR-0002 release audit of every archive): sizes
// and digests, members, modes and timestamps, LICENSE, README.md and
// deploy/systemd/ equal to the repository's, NOTICE starting with the
// repository NOTICE, THIRD_PARTY_LICENSES and the CycloneDX 1.7 SBOM
// covering every module the binary links, each binary's release build,
// the schema files and other file assets, the OpenSSF Scorecard result,
// SHA256SUMS, the notes, the image plan with the image digests and, per platform, each image of the -image
// layouts and its SBOM, a Sigstore bundle when present, and no stray file.
// It reads a binary that only an image holds from the build output -dist and
// its legal files from -notices. It opens the chart's archive: every file
// equal to deploy/helm, Chart.yaml at the version, the legal files, the
// manifest's digest; and runs the Helm binary -helm over it, which lints it
// strictly and renders it with the chart's own values, naming exactly the
// release's images at its version.
//
// latest prints whether the release V is at or above every published
// release, the only case in which the publish job marks it latest.
// tag-image tags the digest of each image that -manifest records in the
// registry X.Y.Z and, when the manifest's version is the newest published
// release of its line, X.Y, and the chart's digest X.Y.Z alone, copying each
// manifest unchanged; each immutable X.Y.Z tag must be absent or already
// name the artifact's digest, so it is never pushed again, and every
// artifact is checked before the first is tagged. -check only checks that.
//
// pdk-next decides which Plugin PDKs the release of the commit -to
// publishes, from the repository alone, so make supply-chain runs it on
// every change. Each PDK has its own version: the constant Version of
// sdk/go/pdk/version.go, the package version of sdk/rust/Cargo.toml, that of
// sdk/typescript/package.json and the property Version of
// sdk/dotnet/Directory.Build.props. A Go PDK version is due while no tag
// sdk/go/vX.Y.Z names it, another one once the previous release did not
// publish it, a private one never. A PDK that differs from what its
// version published, a version below a published one, one that is no X.Y.Z
// and a Go module path of another major are findings. It writes go-tag, the
// Go PDK tag to push or empty, like next writes its outputs.
//
// pack-nuget writes the package of the C# PDK into an absent or empty -out,
// which NuGet then reads as a feed: the files of sdk/dotnet that the package
// keeps, the nuspec with the version, and the assemblies that make pdk-dotnet
// compiled there, always in the same bytes, since the lock file of a project
// that ruralz plugin init makes names their digest. Another digest than the
// one that command pins is a finding.
//
// pdk-package packages the PDKs into an absent or empty -out without
// publishing them: the Go PDK, the files Git holds below sdk/go, as the
// module proxy tree -out/go, which GOPROXY=file://... serves, the crate that
// cargo package wrote of the Rust PDK, the package that npm pack wrote of
// the TypeScript PDK and the one that pack-nuget wrote of the C# PDK. It
// audits each: members and bytes equal to the repository's, the versions, the
// LICENSE, NOTICE and THIRD_PARTY_LICENSES of each, no nested, vendored or
// replaced Go module, no crate dependency outside crates.io, the commit cargo
// recorded, no dependency and no install script of the npm package, an engine
// that a script links into, and the digest of the C# PDK that ruralz plugin
// init pins; a release takes only what its commit holds. It prints the
// checksums that go.sum, crates.io, npm and a lock file of NuGet list.
//
// publish-crate publishes the audited -crate on crates.io unless it holds
// that version already with the same content: it proves that cargo
// packages the same bytes from sdk/rust, exchanges the GitHub Actions
// identity of the job for a short-lived crates.io token (trusted
// publishing), runs cargo publish, revokes the token and waits until
// crates.io lists the version with the crate's checksum. A version that
// crates.io holds with other content, one below a published version and a
// crate crates.io does not know are findings. -check only checks that.
//
// publish-npm publishes the audited -package on npm as publish-crate does
// the crate: nothing for a version npm holds with the same content or a
// private manifest, else, once a dry run proves that npm sends the audited
// bytes, npm publish, which exchanges the job's identity for a token of the
// package itself (trusted publishing) and signs its provenance; then it
// waits until npm lists the version with the package's integrity.
//
// publish-nuget publishes the audited -package on nuget.org as publish-crate
// does the crate: nothing for a version nuget.org holds in the same bytes or
// while sdk/dotnet/Directory.Build.props keeps the package private, else it
// exchanges the job's identity for a short-lived key of the nuget.org user
// NUGET_USER (trusted publishing), uploads the package and waits until
// nuget.org, which scans and signs it first, serves the version with the
// package's content hash.
//
// compiler-copy writes into an absent or empty -out the copy of the compiler of
// C# Plugins, whose release scripts/install-tools.sh asks for a package that
// its feed does not give: each package that the script pins, as it installed it
// in -packages; README.md, which says what they are, where they come from and
// under which licenses, with the license texts that they lack; and SHA256SUMS
// over these files. It uploads nothing and prints the tag that an owner gives
// the release. A package that is not the pinned one, one under another license
// than MIT and one that nobody has reviewed for the software it holds are
// findings.
//
// The GitHub API root and repository come from GITHUB_API_URL and
// GITHUB_REPOSITORY (-api and -repo override them), the token from GH_TOKEN
// or GITHUB_TOKEN; push-chart and tag-image sign in to the registry with
// that token as GITHUB_ACTOR.
//
// Exit status: 0 success, 1 findings, 2 usage, API or I/O error.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/plugin/csharp"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, environ{
		getenv: os.Getenv, client: &http.Client{Timeout: 2 * time.Minute}, csharpPDK: csharp.ContentHash,
	})
	stop()
	os.Exit(code)
}

// environ is what releasekit reads besides its flags and files; tests
// replace it.
type environ struct {
	getenv func(string) string
	// client reaches the GitHub API, the image registry, crates.io, npm and
	// nuget.org.
	client *http.Client
	// csharpPDK is the content hash by which ruralz plugin init pins the C#
	// PDK.
	csharpPDK string
}

// token is the GitHub token of the environment.
func (e environ) token() string {
	if t := e.getenv("GH_TOKEN"); t != "" {
		return t
	}
	return e.getenv("GITHUB_TOKEN")
}

// github returns the GitHub API client of the flags or the environment.
func (e environ) github(api, repo string) (*github, error) {
	if api == "" {
		api = e.getenv("GITHUB_API_URL")
	}
	if api == "" {
		api = "https://api.github.com"
	}
	if repo == "" {
		repo = e.getenv("GITHUB_REPOSITORY")
	}
	return newGitHub(api, repo, e.token(), e.client)
}

const usage = "usage: releasekit next|tested|image|chart|push-chart|scorecard|package|sbom|notes|checksums|verify|latest|tag-image|pdk-next|pack-nuget|pdk-package|publish-crate|publish-npm|publish-nuget|compiler-copy [flags]"

// run dispatches a subcommand and returns the exit status.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, env environ) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	cmd := args[0]
	fs := flag.NewFlagSet("releasekit "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := "."
	var xo nextOptions
	var tdo testedOptions
	var po packageOptions
	var no notesOptions
	var vo verifyOptions
	var imo imageOptions
	var cho chartOptions
	var pho pushChartOptions
	var so sbomOptions
	var to tagImageOptions
	var pno pdkNextOptions
	var ppo pdkPackageOptions
	var pco publishCrateOptions
	var pnp publishNPMOptions
	var pkn packNuGetOptions
	var pnu publishNuGetOptions
	var cco compilerCopyOptions
	var dir, version, api, repo, helm, result string
	// required flags, in the order a missing one is reported.
	type flagRef struct {
		name, usage string
		value       *string
	}
	var required []flagRef
	need := func(refs ...flagRef) {
		for _, r := range refs {
			fs.StringVar(r.value, r.name, "", r.usage+" (required)")
			required = append(required, r)
		}
	}
	apiFlags := func() {
		fs.StringVar(&api, "api", "", "GitHub API root; default $GITHUB_API_URL or https://api.github.com")
		fs.StringVar(&repo, "repo", "", "repository owner/name; default $GITHUB_REPOSITORY")
	}
	switch cmd {
	case "next":
		fs.StringVar(&root, "C", ".", "repository root: a clone with its whole history and tags")
		fs.StringVar(&xo.to, "to", "HEAD", "the commit a push to main brings")
		fs.StringVar(&xo.outputs, "outputs", "", "append version, tag, previous and tagged to this file ($GITHUB_OUTPUT); empty prints them")
	case "tested":
		fs.StringVar(&root, "C", ".", "repository root: a clone with its whole history")
		fs.StringVar(&tdo.to, "to", "HEAD", "the commit to release")
		fs.StringVar(&tdo.outputs, "outputs", "", "append tested to this file ($GITHUB_OUTPUT); empty prints it")
		apiFlags()
	case "image":
		need(flagRef{"dir", "OCI image layout of the image build", &imo.dir})
		fs.StringVar(&imo.metadata, "metadata", "", "docker buildx --metadata-file of the push; its index digest must be the layout's")
	case "chart":
		fs.StringVar(&root, "C", ".", "repository root")
		need(flagRef{"version", "product version without the leading v", &cho.version},
			flagRef{"commit", "full commit the chart is packaged at", &cho.commit},
			flagRef{"out", "directory to create for the chart's OCI layout; absent or empty", &cho.out})
	case "push-chart":
		need(flagRef{"chart", "OCI layout of the chart", &pho.chart})
		fs.StringVar(&pho.registry, "registry", "", "registry API root; default https:// and the chart repository's host")
	case "scorecard":
		need(flagRef{"result", "OpenSSF Scorecard result of the repository, as scorecard --format=json writes it", &result})
	case "package":
		fs.StringVar(&root, "C", ".", "repository root")
		need(flagRef{"dist", "build output: <os>_<arch>/<binary>", &po.dist},
			flagRef{"notices", "depgate -notices output: <binary>_<os>_<arch>/", &po.notices},
			flagRef{"chart", "OCI layout of the chart", &po.chart},
			flagRef{"out", "release directory to create; absent or empty", &po.out},
			flagRef{"version", "product version without the leading v", &po.version},
			flagRef{"commit", "full commit the binaries were built from", &po.commit})
		fs.StringVar(&po.image, "image", "", "OCI layouts of the image builds, <image name>/, whose digests the manifest records; empty records no images, which only a development build may lack")
		fs.StringVar(&po.scorecard, "scorecard", "", "OpenSSF Scorecard result of the repository, which the release directory carries; empty carries none, which only a development build may lack")
	case "sbom":
		need(flagRef{"manifest", "release-manifest.json of the release directory", &so.manifest},
			flagRef{"scans", "Syft's CycloneDX scan of each platform image: <image name>/<os>_<arch>.cdx.json", &so.scans})
	case "checksums":
		need(flagRef{"dir", "release directory", &dir})
	case "notes":
		fs.StringVar(&root, "C", ".", "repository root")
		need(flagRef{"version", "product version without the leading v", &no.version},
			flagRef{"to", "release commit or tag", &no.to},
			flagRef{"out", "notes file to write", &no.out})
		fs.StringVar(&no.from, "from", "", "previous release tag, or root; empty takes the previous release of -to")
		fs.StringVar(&no.manifest, "manifest", "", "release-manifest.json, whose image digests the notes name; empty names none")
	case "verify":
		fs.StringVar(&root, "C", ".", "repository root")
		need(flagRef{"manifest", "release-manifest.json of the release directory", &vo.manifest},
			flagRef{"dist", "build output, which holds the binaries that only an image carries: <os>_<arch>/<binary>", &vo.dist},
			flagRef{"notices", "depgate -notices output: <binary>_<os>_<arch>/", &vo.notices},
			flagRef{"helm", "Helm binary that lints and renders the chart", &helm})
		fs.StringVar(&vo.image, "image", "", "OCI layouts of the images the manifest records: <image name>/")
	case "latest":
		need(flagRef{"version", "the release, X.Y.Z", &version})
		apiFlags()
	case "tag-image":
		need(flagRef{"manifest", "release-manifest.json of the release directory, which records the verified digests of the images and the chart", &to.manifest})
		fs.BoolVar(&to.check, "check", false, "only check that each immutable X.Y.Z tag is absent or names its artifact's digest")
		fs.StringVar(&to.registry, "registry", "", "registry API root; default https:// and each repository's host")
		apiFlags()
	case "pdk-next":
		fs.StringVar(&root, "C", ".", "repository root: a clone with its whole history and tags")
		fs.StringVar(&pno.to, "to", "HEAD", "the commit to release")
		fs.StringVar(&pno.outputs, "outputs", "", "append go-tag to this file ($GITHUB_OUTPUT); empty prints it")
	case "pack-nuget":
		fs.StringVar(&root, "C", ".", "repository root, in which make pdk-dotnet compiled the C# PDK")
		need(flagRef{"out", "directory to create for the package; absent or empty", &pkn.out})
	case "pdk-package":
		fs.StringVar(&root, "C", ".", "repository root")
		need(flagRef{"version", "product version without the leading v", &ppo.version},
			flagRef{"commit", "full commit the PDKs are packaged at", &ppo.commit},
			flagRef{"out", "directory to create for the packages; absent or empty", &ppo.out})
		fs.StringVar(&ppo.crate, "crate", "", "crate file that cargo package wrote of the Rust PDK; empty packages none, which only a development build may")
		fs.StringVar(&ppo.npm, "npm", "", "package file that npm pack wrote of the TypeScript PDK; empty packages none, which only a development build may")
		fs.StringVar(&ppo.nuget, "nuget", "", "package file that pack-nuget wrote of the C# PDK; empty packages none, which only a development build may")
	case "publish-crate":
		fs.StringVar(&root, "C", ".", "repository root: a clean checkout of the crate's commit")
		need(flagRef{"crate", "audited crate file of pdk-package", &pco.crate})
		fs.BoolVar(&pco.check, "check", false, "only check what crates.io holds; publish nothing")
	case "publish-npm":
		need(flagRef{"package", "audited package file of pdk-package", &pnp.file})
		fs.BoolVar(&pnp.check, "check", false, "only check what npm holds; publish nothing")
	case "publish-nuget":
		fs.StringVar(&root, "C", ".", "repository root: a checkout of the package's commit")
		need(flagRef{"package", "audited package file of pdk-package", &pnu.file})
		fs.BoolVar(&pnu.check, "check", false, "only check what nuget.org holds; publish nothing")
	case "compiler-copy":
		fs.StringVar(&root, "C", ".", "repository root")
		need(flagRef{"packages", "directory into which scripts/install-tools.sh installed the packages it pins", &cco.packages},
			flagRef{"out", "directory to create for the copy; absent or empty", &cco.out})
	default:
		_, _ = fmt.Fprintf(stderr, "releasekit: unknown command %q\n%s\n", cmd, usage)
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "releasekit %s: unexpected arguments %q\n", cmd, fs.Args())
		return 2
	}
	for _, r := range required {
		if *r.value == "" {
			_, _ = fmt.Fprintf(stderr, "releasekit %s: -%s is required\n", cmd, r.name)
			return 2
		}
	}

	var findings []string
	var err error
	// asFindings moves the findings of a findingsError out of err.
	asFindings := func() {
		var fe *findingsError
		if errors.As(err, &fe) {
			findings, err = fe.findings, nil
		}
	}
	switch cmd {
	case "next":
		xo.root = root
		var r nextResult
		if r, err = runNext(ctx, xo, runGit); err == nil {
			_, _ = fmt.Fprintf(stdout, "releasekit: %s\n", r.Reason)
			if xo.outputs == "" {
				err = r.writeOutputs(stdout)
			}
		}
		asFindings()
	case "tested":
		tdo.root = root
		var g *github
		var r testedResult
		if g, err = env.github(api, repo); err == nil {
			r, err = runTested(ctx, tdo, runGit, g)
		}
		if err == nil {
			_, _ = fmt.Fprintf(stdout, "releasekit: %s\n", r.Reason)
			if tdo.outputs == "" {
				err = r.writeOutputs(stdout)
			}
		}
	case "image":
		var digest string
		if digest, err = runImage(imo); err == nil {
			_, _ = fmt.Fprintln(stdout, digest)
		}
		asFindings()
	case "chart":
		cho.root = root
		var c *chartArtifact
		if c, err = runChart(ctx, cho, runGit); err == nil {
			_, _ = fmt.Fprintln(stdout, c.digest)
		}
		asFindings()
	case "push-chart":
		pho.user, pho.token = env.getenv("GITHUB_ACTOR"), env.token()
		var ref string
		if ref, err = runPushChart(ctx, pho, env.client); err == nil {
			_, _ = fmt.Fprintln(stdout, ref)
		}
	case "scorecard":
		var summary string
		if summary, err = runScorecard(result); err == nil {
			_, _ = fmt.Fprintf(stdout, "releasekit: %s\n", summary)
		}
		asFindings()
	case "package":
		po.root = root
		var m *manifest
		m, err = runPackage(ctx, po, packageDeps{git: runGit, facts: readBuildFacts})
		asFindings()
		if err == nil && len(findings) == 0 {
			recorded := "no images"
			if m.imagesRecorded() {
				var digests []string
				for _, img := range m.Images {
					digests = append(digests, img.Repository+"@"+img.Digest)
				}
				recorded = "the images " + strings.Join(digests, " and ")
			}
			measured := "no OpenSSF Scorecard"
			if m.Scorecard != nil {
				measured = fmt.Sprintf("the OpenSSF Scorecard of %.1f", m.Scorecard.Score)
			}
			_, _ = fmt.Fprintf(stdout, "releasekit: packaged %d archives, %d schema files, %d other files and the chart %s@%s of %s with %s and %s into %s\n",
				len(m.Archives), len(m.Schemas), len(m.Files), m.Chart.Repository, m.Chart.Digest, po.version, recorded, measured, po.out)
		}
	case "sbom":
		var names []string
		if names, err = runSBOM(so); err == nil {
			_, _ = fmt.Fprintf(stdout, "releasekit: wrote the image SBOMs %s\n", strings.Join(names, " and "))
		}
		asFindings()
	case "checksums":
		if findings, err = runChecksums(dir); err == nil && len(findings) == 0 {
			_, _ = fmt.Fprintf(stdout, "releasekit: wrote %s in %s\n", checksumsName, dir)
		}
	case "notes":
		no.root = root
		if err = runNotes(ctx, no, runGit); err == nil {
			_, _ = fmt.Fprintf(stdout, "releasekit: wrote the release notes to %s\n", no.out)
		}
	case "verify":
		vo.root = root
		if findings, err = runVerify(ctx, vo, verifyDeps{facts: readBuildFacts, git: runGit, helm: newHelm(helm)}); err == nil && len(findings) == 0 {
			_, _ = fmt.Fprintf(stdout, "releasekit: %s verified\n", vo.manifest)
		}
	case "latest":
		err = runLatest(ctx, env, api, repo, version, stdout)
	case "tag-image":
		to.user, to.token = env.getenv("GITHUB_ACTOR"), env.token()
		var published []releaseVersion
		if !to.check {
			published, err = publishedOf(ctx, env, api, repo)
		}
		if err == nil {
			findings, err = runTagImage(ctx, to, env.client, published, stdout)
		}
	case "pdk-next":
		pno.root = root
		var r pdkNextResult
		if r, err = runPDKNext(ctx, pno, runGit); err == nil {
			for _, line := range strings.Split(r.String(), "\n") {
				_, _ = fmt.Fprintf(stdout, "releasekit: %s\n", line)
			}
			if pno.outputs == "" {
				err = r.writeOutputs(stdout)
			}
		}
		asFindings()
	case "pack-nuget":
		pkn.root, pkn.pinned = root, env.csharpPDK
		var file string
		if file, findings, err = runPackNuGet(ctx, pkn, runGit); err == nil {
			_, _ = fmt.Fprintf(stdout, "releasekit: wrote %s\n", filepath.ToSlash(file))
		}
	case "pdk-package":
		ppo.root, ppo.nugetPinned = root, env.csharpPDK
		var p pdkPackages
		if p, err = runPDKPackage(ctx, ppo, runGit); err == nil {
			_, _ = fmt.Fprintf(stdout, "releasekit: packaged %s %s, %s, go.mod %s\n", p.Module, p.ModuleVersion, p.Sum, p.ModSum)
			if p.Crate != "" {
				_, _ = fmt.Fprintf(stdout, "releasekit: packaged %s, sha256 %s\n", p.Crate, p.CrateSHA256)
			}
			if p.NPM != "" {
				_, _ = fmt.Fprintf(stdout, "releasekit: packaged %s, %s\n", p.NPM, p.NPMIntegrity)
			}
			if p.NuGet != "" {
				_, _ = fmt.Fprintf(stdout, "releasekit: packaged %s, sha512 %s\n", p.NuGet, p.NuGetHash)
			}
		}
		asFindings()
	case "publish-crate":
		pco.root = root
		findings, err = runPublishCrate(ctx, pco, crateDeps{getenv: env.getenv, client: env.client, cargo: runCargoCommand, wait: waitFor}, stdout)
	case "publish-npm":
		findings, err = runPublishNPM(ctx, pnp, npmDeps{getenv: env.getenv, client: env.client, npm: runNPMCommand, wait: waitFor}, stdout)
	case "publish-nuget":
		pnu.root = root
		findings, err = runPublishNuGet(ctx, pnu, nugetDeps{getenv: env.getenv, client: env.client, wait: waitFor}, stdout)
	case "compiler-copy":
		cco.root = root
		var tag string
		if tag, findings, err = runCompilerCopy(cco, compilerReviews()); err == nil && len(findings) == 0 {
			_, _ = fmt.Fprintf(stdout, "releasekit: wrote the copy of the compiler into %s and uploaded nothing: the release %s of it is an owner's to make\n", filepath.ToSlash(cco.out), tag)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "releasekit %s: %v\n", cmd, err)
		return 2
	}
	for _, f := range findings {
		_, _ = fmt.Fprintln(stderr, f)
	}
	if len(findings) > 0 {
		_, _ = fmt.Fprintf(stderr, "releasekit %s: %d finding(s)\n", cmd, len(findings))
		return 1
	}
	return 0
}

// publishedOf lists the published releases through the GitHub API of the
// flags or the environment.
func publishedOf(ctx context.Context, env environ, api, repo string) ([]releaseVersion, error) {
	g, err := env.github(api, repo)
	if err != nil {
		return nil, err
	}
	return publishedReleases(ctx, g)
}

// runLatest prints whether the release version is at or above every
// published release.
func runLatest(ctx context.Context, env environ, api, repo, version string, stdout io.Writer) error {
	v, ok := parseReleaseTag("v" + version)
	if !ok {
		return fmt.Errorf("version %q is not a release X.Y.Z", version)
	}
	published, err := publishedOf(ctx, env, api, repo)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, isLatest(v, published))
	return err
}
