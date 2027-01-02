// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"fmt"
	"go/token"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// repoURL is the source repository the notes link to.
const repoURL = "https://github.com/ravindu-rev/ruralz"

// signerIdentity is the certificate identity of the keyless signatures:
// the reusable release-build.yml workflow at the ref of the release run,
// main, whose push starts every release; its jobs sign and attest
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// pipeline").
const signerIdentity = repoURL + "/.github/workflows/release-build.yml@refs/heads/main"

// oidcIssuer is the OIDC issuer of GitHub Actions.
const oidcIssuer = "https://token.actions.githubusercontent.com"

// rootRef names the start of history as the notes range's start, for the
// first release.
const rootRef = "root"

// Footer tokens the notes read (Conventional Commits footers).
const (
	footerBreaking   = "BREAKING CHANGE"
	footerBreakingH  = "BREAKING-CHANGE"
	footerDeprecated = "Deprecated"
	footerUpgrade    = "Upgrade"
)

// notesTitle is the first line of the notes.
func notesTitle(version string) string { return "# Ruralz " + version }

// roadmapFile is the document that says what each milestone and each track
// delivers.
const roadmapFile = "docs/roadmap/01-roadmap-and-milestones.md"

// servingNote returns the paragraph of the notes that says what of the
// roadmap a release of the commit, serving s, serves: the milestones up to
// its own and, of the one in progress, the tracks that have exited. The lists
// of the notes hold every change of the range, so they also name what the
// release still refuses
// (docs/engineering/02-repository-layout-and-conventions.md "Release
// milestone and tracks").
func servingNote(s milestone.Serving, commit string) string {
	note := fmt.Sprintf("This release serves the milestones of the [roadmap](%s/blob/%s/%s) up to M%d", repoURL, commit, roadmapFile, s.Release)
	if s.Release >= milestone.Last {
		return note + "."
	}
	next := milestone.Item{Milestone: s.Release + 1}.Label()
	var items []milestone.Item
	for _, t := range s.Exited {
		items = append(items, milestone.Item{Milestone: s.Release + 1, Track: t})
	}
	slices.SortFunc(items, milestone.Compare)
	var names []string
	for _, i := range items {
		names = append(names, strings.TrimPrefix(i.Label(), next+": "))
	}
	rest := next
	switch len(names) {
	case 0:
	case 1:
		note += fmt.Sprintf(" and, of %s, the track %s", next, names[0])
		rest = "the rest of " + next
	default:
		note += fmt.Sprintf(" and, of %s, these tracks: %s", next, strings.Join(names, "; "))
		rest = "the rest of " + next
	}
	return note + ". What the lists below name of " + rest + " is in the code and not served yet: a Bundle or a command that needs it is refused."
}

// notesOptions are the flags of `releasekit notes`.
type notesOptions struct {
	root, version, from, to, out string
	// manifest is the release directory's release-manifest.json, whose
	// image and chart digests the verification steps name and beside which
	// the OpenSSF Scorecard result lies; empty lists the artifacts without
	// digests and no result.
	manifest string
}

// commit is one commit of the release range.
type commit struct {
	Hash, Subject, Body string
}

// logCommits lists the non-merge commits from..to, oldest first; from ""
// starts at the root.
func logCommits(ctx context.Context, git gitRunner, dir, from, to string) ([]commit, error) {
	rng := to
	if from != "" {
		rng = from + ".." + to
	}
	out, err := git(ctx, dir, "log", "--no-merges", "--reverse", "--format=%H%x1f%s%x1f%B%x1e", "--end-of-options", rng)
	if err != nil {
		return nil, err
	}
	var commits []commit
	for _, rec := range strings.Split(string(out), "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, "\x1f", 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("unexpected git log record %q", rec)
		}
		body := f[2]
		if _, rest, ok := strings.Cut(body, "\n"); ok {
			body = rest
		} else {
			body = ""
		}
		commits = append(commits, commit{Hash: f[0], Subject: f[1], Body: body})
	}
	return commits, nil
}

// title is a parsed Conventional Commits title.
type title struct {
	Type, Scope, Description string
	Breaking                 bool
}

// parseTitle parses "<type>(<scope>)!: <description>"; ok is false for any
// other subject.
func parseTitle(subject string) (title, bool) {
	m := regexp.MustCompile(`^([a-z]+)(?:\(([a-z0-9][a-z0-9-]*)\))?(!)?: (.+)$`).FindStringSubmatch(subject)
	if m == nil {
		return title{}, false
	}
	return title{Type: m[1], Scope: m[2], Breaking: m[3] == "!", Description: m[4]}, true
}

// footers returns the values of the footers named key in a commit body. A
// footer is a line "<token>: <value>" whose value runs on over the next
// lines until a blank line or another footer.
func footers(body string, keys ...string) []string {
	return footerValues(body, func(token string) bool { return slices.Contains(keys, token) })
}

// footersFold returns the values of the footers whose token is key in any
// case, as Conventional Commits reads every footer token but BREAKING
// CHANGE.
func footersFold(body, key string) []string {
	return footerValues(body, func(token string) bool { return strings.EqualFold(token, key) })
}

// footerValues returns the values of the footers whose token match
// accepts, in body order.
func footerValues(body string, match func(token string) bool) []string {
	token := regexp.MustCompile(`^(BREAKING CHANGE|[A-Za-z][A-Za-z0-9-]*): (.*)$`)
	var out []string
	var cur *strings.Builder
	flush := func() {
		if cur != nil {
			out = append(out, strings.TrimSpace(cur.String()))
			cur = nil
		}
	}
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), " \t\r")
		if m := token.FindStringSubmatch(line); m != nil {
			flush()
			if match(m[1]) {
				cur = &strings.Builder{}
				cur.WriteString(m[2])
			}
			continue
		}
		if line == "" {
			flush()
			continue
		}
		if cur != nil {
			cur.WriteString(" " + strings.TrimSpace(line))
		}
	}
	flush()
	return slices.DeleteFunc(out, func(s string) bool { return s == "" })
}

// noteItem is one line of a notes section.
type noteItem struct {
	Scope, Text, Hash string
}

// notesInput is everything the notes render.
type notesInput struct {
	Version, Commit, From string
	// Serving is the paragraph on the milestones and tracks that the release
	// serves (servingNote).
	Serving string
	Features, Fixes, Performance, Dependencies,
	Deprecations, Upgrades []noteItem
	Schema   []string
	Archives []artifact
	Files    []fileAsset
	Images   []imagePlan
	Chart    chartInfo
	// Scorecard is the OpenSSF Scorecard result, nil when the build
	// measured none.
	Scorecard *scorecardResult
	// PDKs are the Plugin PDKs the release's CLI pins, such as "Rust
	// `ruralz-pdk` 1.0.0".
	PDKs []string
	// GenAI is the line on the conventions of its AI spans, "" for a release
	// that serves no AI Route (genAINote).
	GenAI string
}

// classifyCommits sorts the commits of the range into the notes sections:
// features (feat), fixes (fix), performance (perf), dependency updates
// (build(deps)), deprecations (Deprecated footers) and upgrade notes
// (breaking titles, and BREAKING CHANGE and Upgrade footers). An Upgrade
// footer speaks to whoever upgrades, whatever its commit changed, so its note
// has no scope.
func classifyCommits(commits []commit, in *notesInput) {
	for _, c := range commits {
		t, ok := parseTitle(c.Subject)
		if ok {
			item := noteItem{Scope: t.Scope, Text: t.Description, Hash: c.Hash}
			switch {
			case t.Type == "feat":
				in.Features = append(in.Features, item)
			case t.Type == "fix":
				in.Fixes = append(in.Fixes, item)
			case t.Type == "perf":
				in.Performance = append(in.Performance, item)
			case t.Type == "build" && t.Scope == "deps":
				in.Dependencies = append(in.Dependencies, item)
			}
		}
		breaking := footers(c.Body, footerBreaking, footerBreakingH)
		for _, b := range breaking {
			in.Upgrades = append(in.Upgrades, noteItem{Scope: t.Scope, Text: b, Hash: c.Hash})
		}
		if ok && t.Breaking && len(breaking) == 0 {
			in.Upgrades = append(in.Upgrades, noteItem{Scope: t.Scope, Text: t.Description, Hash: c.Hash})
		}
		for _, u := range footers(c.Body, footerUpgrade) {
			in.Upgrades = append(in.Upgrades, noteItem{Text: u, Hash: c.Hash})
		}
		for _, d := range footers(c.Body, footerDeprecated) {
			in.Deprecations = append(in.Deprecations, noteItem{Scope: t.Scope, Text: d, Hash: c.Hash})
		}
	}
}

// escapeMarkdown escapes the characters that would let commit text add
// markup, links or HTML to the notes.
func escapeMarkdown(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune("\\`*_[]<>|~", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// codeSpan renders s as a Markdown code span, where backslash escapes do
// not apply: the fence is one backtick longer than the longest run of
// backticks in s, with a space inside it when s starts or ends with one.
func codeSpan(s string) string {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return fence + s + fence
}

// short is the 12-character form of a commit.
func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

// writeItems renders a section's items, or "None.".
func writeItems(b *strings.Builder, items []noteItem) {
	if len(items) == 0 {
		b.WriteString("None.\n")
		return
	}
	for _, it := range items {
		b.WriteString("- ")
		if it.Scope != "" {
			fmt.Fprintf(b, "**%s:** ", escapeMarkdown(it.Scope))
		}
		fmt.Fprintf(b, "%s ([`%s`](%s/commit/%s))\n", escapeMarkdown(it.Text), short(it.Hash), repoURL, it.Hash)
	}
}

// renderNotes renders the release notes in Markdown. The sections follow
// the Release notes row of
// docs/engineering/04-release-versioning-and-compatibility.md, "Release
// artifacts": what the release serves, the artifacts, features, fixes,
// performance changes, dependency updates, deprecations, upgrade notes,
// schema, ABI and Control Stream changes, the OpenSSF Scorecard, and
// verification steps.
func renderNotes(in notesInput) string {
	var b strings.Builder
	b.WriteString(notesTitle(in.Version) + "\n\n")
	kind := map[string]string{kindRelease: "Release", kindDev: "Development build"}[versionKind(in.Version)]
	from := "the first commit"
	if in.From != "" {
		from = codeSpan(in.From)
	}
	fmt.Fprintf(&b, "%s %s of Ruralz, built from commit [`%s`](%s/commit/%s); changes since %s.\n",
		kind, in.Version, short(in.Commit), repoURL, in.Commit, from)
	b.WriteString("\n" + in.Serving + "\n")

	b.WriteString("\n## Artifacts\n\n")
	b.WriteString("| Archive | Platform | Support |\n|---|---|---|\n")
	for _, a := range in.Archives {
		support := "Production"
		if a.Support == supportDevelopment {
			support = "Development only"
		}
		fmt.Fprintf(&b, "| `%s` | %s/%s | %s |\n", a.archiveName(in.Version), a.OS, a.Arch, support)
	}
	files := ""
	for _, f := range in.Files {
		files += fmt.Sprintf("%s, %s, ", codeSpan(f.Name), f.Title)
	}
	if in.Scorecard != nil {
		files += codeSpan(scorecardName) + ", the repository's OpenSSF Scorecard result, "
	}
	b.WriteString("\nEach archive holds the binary, `LICENSE`, `NOTICE`, `README.md` and its own `THIRD_PARTY_LICENSES`; " +
		"linux `ruralzd` and `ruralz-control` archives add their files of `deploy/systemd/`. Each archive's CycloneDX 1.7 SBOM is `<archive>.cdx.json`. " +
		"`SHA256SUMS`, signed as `" + signatureName + "`, covers every other file of the release: the archives and their SBOMs, the image SBOMs, " +
		"the Helm chart `" + in.Chart.Name + "`, " +
		"the JSON Schema files `ruralz-<apiVersion>-authoring.schema.json` and `ruralz-<apiVersion>-rendered.schema.json`, " +
		files + "`" + manifestName + "`, which lists every archive's members and digests and the digests of the images and the chart, and `" + notesName + "`.\n\n")
	for _, img := range in.Images {
		digest := ""
		if img.recorded() {
			digest = fmt.Sprintf(" The image index is %s; its SBOM is %s.", codeSpan(img.Repository+"@"+img.Digest), codeSpan(img.SBOM))
		}
		holds := " with " + joinAnd(quoted(img.Binaries))
		if len(img.Tags) == 0 {
			fmt.Fprintf(&b, "- Image `%s`%s: no tag is published for a development build.%s\n", img.Repository, holds, digest)
			continue
		}
		var tags []string
		for _, t := range img.Tags {
			tags = append(tags, "`"+img.Repository+":"+t+"`")
		}
		fmt.Fprintf(&b, "- Image %s%s for %s; deployments should pin it by digest.%s\n", joinAnd(tags), holds, joinAnd(img.Platforms), digest)
	}
	digest := ""
	if in.Chart.recorded() {
		digest = fmt.Sprintf(" The chart is %s.", codeSpan(in.Chart.Repository+"@"+in.Chart.Digest))
	}
	if len(in.Chart.Tags) == 0 {
		fmt.Fprintf(&b, "- Helm chart `oci://%s`, whose image tags default to %s: no tag is published for a development build.%s\n",
			in.Chart.Repository, codeSpan(in.Version), digest)
	} else {
		fmt.Fprintf(&b, "- Helm chart `oci://%s` at version %s, whose image tags default to the same version; deployments should pin it by digest.%s\n",
			in.Chart.Repository, joinAnd(quoted(in.Chart.Tags)), digest)
	}
	if len(in.PDKs) > 0 {
		fmt.Fprintf(&b, "\nPlugin PDKs, which `ruralz plugin init` of this release pins: %s.\n", joinAnd(in.PDKs))
	}
	if in.GenAI != "" {
		b.WriteString("\n" + in.GenAI + "\n")
	}

	for _, s := range []struct {
		heading string
		items   []noteItem
	}{
		{"Features", in.Features},
		{"Fixes", in.Fixes},
		{"Performance", in.Performance},
		{"Dependency updates", in.Dependencies},
		{"Deprecations", in.Deprecations},
		{"Upgrade notes", in.Upgrades},
	} {
		fmt.Fprintf(&b, "\n## %s\n\n", s.heading)
		writeItems(&b, s.items)
	}

	b.WriteString("\n## Schema, Plugin ABI and Control Stream\n\n")
	for _, line := range in.Schema {
		b.WriteString("- " + line + "\n")
	}

	b.WriteString("\n## OpenSSF Scorecard\n\n")
	writeScorecard(&b, in.Scorecard)

	b.WriteString("\n## Verification\n\n")
	writeVerification(&b, in)
	return b.String()
}

// signerWorkflow is the reusable workflow whose OIDC identity signs every
// artifact and attestation, as gh attestation verify names it.
const signerWorkflow = "ravindu-rev/ruralz/.github/workflows/release-build.yml"

// sbomPredicate is the predicate type of the CycloneDX SBOM attestations.
const sbomPredicate = "https://cyclonedx.org/bom"

// cosign2Flag is the flag cosign 2.x needs to read the Sigstore bundles
// cosign 3 writes, for SHA256SUMS and for the OCI referrers of the images
// and the chart: each cosign command of the Verification section is printed
// for cosign 3.x, then again with this flag as its 2.x variant.
const cosign2Flag = "--new-bundle-format"

// writeVerification renders how to verify the signatures, checksums,
// provenance and SBOM attestations, as commands to run verbatim in the
// directory of the downloaded files. cosign below 3.1.3 on 3.x, or 2.6.5
// on 2.x, has a verification bypass (GHSA-fx35-mq7g-6g98).
func writeVerification(b *strings.Builder, in notesInput) {
	archive := ""
	if len(in.Archives) > 0 {
		archive = in.Archives[0].archiveName(in.Version)
	}
	signer := fmt.Sprintf(" \\\n     --certificate-identity %s \\\n     --certificate-oidc-issuer %s\n", signerIdentity, oidcIssuer)
	attest := func(subject, predicate string) {
		fmt.Fprintf(b, "   gh attestation verify %s --repo ravindu-rev/ruralz \\\n     --signer-workflow %s", subject, signerWorkflow)
		if predicate != "" {
			fmt.Fprintf(b, " \\\n     --predicate-type %s", predicate)
		}
		b.WriteString("\n")
	}
	b.WriteString("Every artifact is signed keylessly with Sigstore by the reusable workflow `release-build.yml` of the release run on `refs/heads/main`" +
		" and logged in Rekor; the SLSA Build Level 3 provenance of the archives, the images and the Helm chart" +
		" and the CycloneDX SBOMs of the archives and the images are GitHub artifact attestations of the same workflow. " +
		"Verify with the GitHub CLI and cosign 3.1.3 or newer on 3.x, or 2.6.5 or newer on 2.x, which fix a verification bypass (GHSA-fx35-mq7g-6g98).\n\n")
	b.WriteString("1. Check the signature of `SHA256SUMS`, then the files you downloaded (on macOS, `shasum -a 256 --ignore-missing -c SHA256SUMS`):\n\n")
	b.WriteString("   ```sh\n")
	b.WriteString("   cosign verify-blob SHA256SUMS --bundle " + signatureName + signer)
	b.WriteString("   sha256sum --ignore-missing -c SHA256SUMS\n   ```\n\n")
	b.WriteString("   cosign 2.x reads the Sigstore bundle only with `" + cosign2Flag + "`:\n\n")
	b.WriteString("   ```sh\n")
	b.WriteString("   cosign verify-blob SHA256SUMS --bundle " + signatureName + " " + cosign2Flag + signer)
	b.WriteString("   ```\n\n")
	b.WriteString("2. Check an archive's provenance, then its SBOM attestation:\n\n")
	b.WriteString("   ```sh\n")
	attest(archive, "")
	attest(archive, sbomPredicate)
	b.WriteString("   ```\n\n")
	step := 3
	// ociStep renders the next step, the checks of an OCI artifact by its
	// digest: the signature and the attestations of the given predicate
	// types, the empty one being the provenance.
	ociStep := func(kind, repository, digest, checks string, predicates ...string) {
		ref := repository + "@" + digest
		fmt.Fprintf(b, "%d. Check the %s `%s` by digest: its signature, then its %s:\n\n", step, kind, repository, checks)
		step++
		b.WriteString("   ```sh\n")
		b.WriteString("   cosign verify " + ref + signer)
		for _, p := range predicates {
			attest("oci://"+ref, p)
		}
		b.WriteString("   ```\n\n")
		b.WriteString("   cosign 2.x reads the " + kind + "'s signature only with `" + cosign2Flag + "`:\n\n")
		b.WriteString("   ```sh\n")
		b.WriteString("   cosign verify " + ref + " " + cosign2Flag + signer)
		b.WriteString("   ```\n\n")
	}
	for _, img := range in.Images {
		if img.recorded() {
			ociStep("image", img.Repository, img.Digest, "provenance and SBOM attestations", "", sbomPredicate)
		}
	}
	if step == 3 {
		b.WriteString("3. This build recorded no images.\n\n")
		step++
	}
	if in.Chart.recorded() {
		ociStep("Helm chart", in.Chart.Repository, in.Chart.Digest, "provenance attestation", "")
		fmt.Fprintf(b, "   Install the checked chart by the same digest, `helm install <release> oci://%s@%s`. "+
			"The file `%s`, which `SHA256SUMS` covers, is the archive of that chart.\n\n", in.Chart.Repository, in.Chart.Digest, in.Chart.Name)
	}
	b.WriteString("macOS sets a quarantine flag on a file a browser downloads, which stops an unnotarized binary; " +
		"Sigstore signs the release instead of Apple notarization. After the checks above, clear the flag from the unpacked binary with " +
		"`xattr -d com.apple.quarantine ruralz` (or `ruralzd` or `ruralz-control`). A download with `curl` never carries the flag.\n")
}

// milestoneFile declares, as its constant Release, the newest milestone whose
// items a release serves.
const milestoneFile = "internal/milestone/milestone.go"

// servingAt returns what a release of the commit ref serves: the milestones up
// to the constant Release of its tree. A commit without the file is one from
// before anything of its tree could be planned, and serves all of it.
func servingAt(ctx context.Context, git gitRunner, dir, ref string) (milestone.Serving, error) {
	files, err := git(ctx, dir, "ls-tree", "--name-only", "--end-of-options", ref, milestoneFile)
	if err != nil {
		return milestone.Serving{}, err
	}
	if strings.TrimSpace(string(files)) == "" {
		return milestone.Serving{Release: milestone.Last}, nil
	}
	src, err := git(ctx, dir, "show", "--end-of-options", ref+":"+milestoneFile)
	if err != nil {
		return milestone.Serving{}, err
	}
	lit, err := constant(milestoneFile, "Release", token.INT, src)
	if err != nil {
		return milestone.Serving{}, fmt.Errorf("%s at %s: %w", milestoneFile, ref, err)
	}
	n, err := strconv.Atoi(lit)
	if err != nil {
		return milestone.Serving{}, fmt.Errorf("%s at %s: Release is %s: %w", milestoneFile, ref, lit, err)
	}
	return milestone.Serving{Release: n}, nil
}

// servedVersions returns the directories of api/schema/ruralz/ at the commit
// ref whose apiVersions a release of ref serves, sorted: a tree holds the
// schema of an apiVersion before the milestone that delivers it exits.
func servedVersions(ctx context.Context, git gitRunner, dir, ref string) ([]string, error) {
	out, err := git(ctx, dir, "ls-tree", "--name-only", "--end-of-options", ref, "api/schema/ruralz/")
	if err != nil {
		return nil, err
	}
	serving, err := servingAt(ctx, git, dir, ref)
	if err != nil {
		return nil, err
	}
	var vs []string
	for _, l := range strings.Fields(string(out)) {
		if v := path.Base(l); serving.Serves(convert.Planned("ruralz/" + v)) {
			vs = append(vs, v)
		}
	}
	slices.Sort(vs)
	return vs, nil
}

// schemaNotes summarizes the schema, Plugin ABI and Control Stream changes
// of the range from..to (from "" for the first release).
func schemaNotes(ctx context.Context, git gitRunner, dir, from, to string) ([]string, error) {
	show := func(ref, p string) ([]byte, error) {
		return git(ctx, dir, "show", "--end-of-options", ref+":"+p)
	}
	toVersions, err := servedVersions(ctx, git, dir, to)
	if err != nil {
		return nil, err
	}
	var fromVersions []string
	if from != "" {
		if fromVersions, err = servedVersions(ctx, git, dir, from); err != nil {
			return nil, err
		}
	}
	var out []string
	for _, v := range toVersions {
		p := "api/schema/ruralz/" + v + "/authoring.schema.json"
		newer, err := show(to, p)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(fromVersions, v) {
			doc, err := parseSchema(newer)
			if err != nil {
				return nil, fmt.Errorf("%s at %s: %w", p, to, err)
			}
			out = append(out, fmt.Sprintf("`ruralz/%s` is served for the first time, with the kinds %s.", v, strings.Join(quoted(schemaKinds(doc)), ", ")))
			continue
		}
		older, err := show(from, p)
		if err != nil {
			return nil, err
		}
		changes, err := schemaChanges(older, newer)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		if len(changes) == 0 {
			out = append(out, fmt.Sprintf("`ruralz/%s`: no schema changes.", v))
		}
		for _, c := range changes {
			out = append(out, fmt.Sprintf("`ruralz/%s`: %s.", v, c))
		}
	}
	for _, v := range fromVersions {
		if !slices.Contains(toVersions, v) {
			out = append(out, fmt.Sprintf("`ruralz/%s` is no longer served.", v))
		}
	}
	for _, s := range []struct{ name, dir string }{
		{"ruralz.plugin.v1", "api/proto/ruralz/plugin/v1/"},
		{"ruralz.control.v1", "api/proto/ruralz/control/v1/"},
	} {
		files, err := git(ctx, dir, "ls-tree", "-r", "--name-only", "--end-of-options", to, s.dir)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(files)) == "" {
			out = append(out, fmt.Sprintf("`%s`: not served by this release.", s.name))
			continue
		}
		changed := files
		if from != "" {
			if changed, err = git(ctx, dir, "diff", "--name-only", from, to, "--", s.dir); err != nil {
				return nil, err
			}
		}
		names := strings.Fields(string(changed))
		if len(names) == 0 {
			out = append(out, fmt.Sprintf("`%s`: no changes.", s.name))
			continue
		}
		out = append(out, fmt.Sprintf("`%s`: changed definitions in %s.", s.name, strings.Join(quoted(names), ", ")))
	}
	return out, nil
}

// joinAnd lists the strings in prose: "a", "a and b" or "a, b and c".
func joinAnd(ss []string) string {
	if len(ss) < 2 {
		return strings.Join(ss, "")
	}
	return strings.Join(ss[:len(ss)-1], ", ") + " and " + ss[len(ss)-1]
}

// quoted wraps each string in backticks.
func quoted(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = "`" + s + "`"
	}
	return out
}

// previousRelease names the release tag the notes start from when none is
// given: the previous release of the release commit, the highest vX.Y.Z
// tag it contains other than its own, as `releasekit next` reads it, or
// root when there is none.
func previousRelease(ctx context.Context, git gitRunner, dir, toCommit string) (string, error) {
	tags, err := readReleaseTags(ctx, git, dir, "", toCommit)
	if err != nil {
		return "", err
	}
	if prev, ok := tags.previous(); ok {
		return prev.Name, nil
	}
	return rootRef, nil
}

// runNotes writes the release notes of version for the range from..to; an
// empty from is the previous release.
func runNotes(ctx context.Context, o notesOptions, git gitRunner) error {
	if err := checkVersion(o.version); err != nil {
		return err
	}
	if o.out == "" {
		return fmt.Errorf("-out is required")
	}
	toCommit, err := resolveCommit(ctx, git, o.root, o.to)
	if err != nil {
		return err
	}
	if o.from == "" {
		if o.from, err = previousRelease(ctx, git, o.root, toCommit); err != nil {
			return err
		}
	}
	fromCommit := ""
	if o.from != rootRef {
		if fromCommit, err = resolveCommit(ctx, git, o.root, o.from); err != nil {
			return err
		}
	}
	commits, err := logCommits(ctx, git, o.root, fromCommit, toCommit)
	if err != nil {
		return err
	}
	in := notesInput{
		Version: o.version, Commit: toCommit, Serving: servingNote(milestone.Released(), toCommit),
		Archives: artifacts(), Files: fileAssets(), Images: images(o.version), Chart: chartPlan(o.version),
		GenAI: releasedGenAINote(),
	}
	if o.manifest != "" {
		m, err := readManifest(o.manifest)
		if err != nil {
			return err
		}
		if m.Version != o.version || m.Commit != toCommit {
			return fmt.Errorf("%s describes %s at %s, not %s at %s", o.manifest, m.Version, m.Commit, o.version, toCommit)
		}
		in.Images, in.Chart = m.Images, m.Chart
		if m.Scorecard != nil {
			if in.Scorecard, err = readScorecard(o.manifest); err != nil {
				return err
			}
		}
	}
	if fromCommit != "" {
		in.From = o.from
	}
	classifyCommits(commits, &in)
	if in.Schema, err = schemaNotes(ctx, git, o.root, fromCommit, toCommit); err != nil {
		return err
	}
	if in.PDKs, err = pdkNotes(ctx, git, o.root, toCommit); err != nil {
		return err
	}
	return os.WriteFile(o.out, []byte(renderNotes(in)), 0o600)
}
