// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

func TestParseTitle(t *testing.T) {
	cases := map[string]title{
		"feat(cli): add the version command": {Type: "feat", Scope: "cli", Description: "add the version command"},
		"fix: handle empty bodies":           {Type: "fix", Description: "handle empty bodies"},
		"feat(config)!: drop the old field":  {Type: "feat", Scope: "config", Breaking: true, Description: "drop the old field"},
		"build(deps): raise x to v1.2.0":     {Type: "build", Scope: "deps", Description: "raise x to v1.2.0"},
	}
	for subject, want := range cases {
		got, ok := parseTitle(subject)
		if !ok || got != want {
			t.Errorf("parseTitle(%q) = %+v %v, want %+v", subject, got, ok, want)
		}
	}
	for _, subject := range []string{"Merge pull request #1", "feat(CLI): x", "feat:no space", "fix(cli) : x"} {
		if _, ok := parseTitle(subject); ok {
			t.Errorf("parseTitle(%q) accepted", subject)
		}
	}
}

// TestFooters: Conventional Commits footers, values continuing over the
// following lines until a blank line or the next footer.
func TestFooters(t *testing.T) {
	body := "Some body text.\n\n" +
		"* feat: squashed commit\n\n" +
		"BREAKING CHANGE: the --old flag is now --new\n" +
		"and scripts must change.\n" +
		"Refs: OQ-release-versioning-and-compatibility-6\n" +
		"BREAKING-CHANGE: second one\n" +
		"Deprecated: --legacy-output; removed in 0.4.0\n" +
		"Signed-off-by: A <a@example.com>\n\n" +
		"Deprecated: \n"
	if got, want := footers(body, footerBreaking, footerBreakingH), []string{
		"the --old flag is now --new and scripts must change.", "second one",
	}; !slices.Equal(got, want) {
		t.Errorf("breaking footers = %q, want %q", got, want)
	}
	if got, want := footers(body, footerDeprecated), []string{"--legacy-output; removed in 0.4.0"}; !slices.Equal(got, want) {
		t.Errorf("deprecated footers = %q, want %q", got, want)
	}
	if got := footers("BREAKING CHANGES: not a token match\n", footerBreaking); len(got) != 0 {
		t.Errorf("footers matched another token: %q", got)
	}
	// Release-As is read in any case, as Conventional Commits reads every
	// footer token but BREAKING CHANGE; footers matches its keys exactly.
	cased := "Release-As: 1.0.0\nrelease-as: 1.1.0\nRELEASE-AS: 1.2.0\nRelease-Ass: 9.0.0\n"
	if got, want := footersFold(cased, footerReleaseAs), []string{"1.0.0", "1.1.0", "1.2.0"}; !slices.Equal(got, want) {
		t.Errorf("footersFold = %q, want %q", got, want)
	}
	if got, want := footers(cased, footerReleaseAs), []string{"1.0.0"}; !slices.Equal(got, want) {
		t.Errorf("footers = %q, want %q", got, want)
	}
}

// TestClassifyCommits sorts commits into the notes sections.
func TestClassifyCommits(t *testing.T) {
	commits := []commit{
		{Hash: "a1", Subject: "feat(cli): add the version command"},
		{Hash: "a2", Subject: "fix(gateway): keep the Host header"},
		{Hash: "a3", Subject: "perf(gateway): cut an allocation"},
		{Hash: "a4", Subject: "build(deps): raise example.com/m to v1.2.0"},
		{Hash: "a5", Subject: "docs(data-plane): explain the Drain"},
		{Hash: "a6", Subject: "build(tools): add releasekit"},
		{Hash: "a7", Subject: "feat(config)!: drop the old field"},
		{Hash: "a8", Subject: "refactor(cli): split a file", Body: "BREAKING CHANGE: the CLI exit code 4 is gone\n\nDeprecated: the --flat flag of ruralz bundle render; removed in 0.4.0\n"},
		{Hash: "a9", Subject: "Merge branch 'x'"},
		{Hash: "b1", Subject: "feat(control)!: move the port", Body: "BREAKING CHANGE: the port is 8099\nUpgrade: open 8099 first,\nthen upgrade the replicas\n"},
		{Hash: "b2", Subject: "fix(control): read both versions", Body: "Upgrade: upgrade the replicas first\n\nUpgrades: no such footer\n"},
	}
	var in notesInput
	classifyCommits(commits, &in)
	hashes := func(items []noteItem) []string {
		var out []string
		for _, it := range items {
			out = append(out, it.Hash)
		}
		return out
	}
	for name, c := range map[string]struct{ got, want []string }{
		"features":     {hashes(in.Features), []string{"a1", "a7", "b1"}},
		"fixes":        {hashes(in.Fixes), []string{"a2", "b2"}},
		"performance":  {hashes(in.Performance), []string{"a3"}},
		"dependencies": {hashes(in.Dependencies), []string{"a4"}},
		"deprecations": {hashes(in.Deprecations), []string{"a8"}},
		"upgrades":     {hashes(in.Upgrades), []string{"a7", "a8", "b1", "b1", "b2"}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s = %v, want %v", name, c.got, c.want)
		}
	}
	for i, want := range []noteItem{
		{Scope: "config", Text: "drop the old field"},
		{Scope: "cli", Text: "the CLI exit code 4 is gone"},
		{Scope: "control", Text: "the port is 8099"},
		{Text: "open 8099 first, then upgrade the replicas"},
		{Text: "upgrade the replicas first"},
	} {
		if got := in.Upgrades[i]; got.Scope != want.Scope || got.Text != want.Text {
			t.Errorf("upgrade note %d = %+v, want %+v", i, got, want)
		}
	}
	if in.Deprecations[0].Text != "the --flat flag of ruralz bundle render; removed in 0.4.0" {
		t.Errorf("deprecations = %+v", in.Deprecations)
	}
}

// TestCodeSpan: a code span keeps its text verbatim, backslashes and
// underscores included, and a fence longer than any backtick run inside.
func TestCodeSpan(t *testing.T) {
	for in, want := range map[string]string{
		"ruralzd_0.1.0_image.cdx.json": "`ruralzd_0.1.0_image.cdx.json`",
		`a\b`:                          "`a\\b`",
		"a`b":                          "``a`b``",
		"`edge":                        "`` `edge ``",
	} {
		if got := codeSpan(in); got != want {
			t.Errorf("codeSpan(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEscapeMarkdown(t *testing.T) {
	if got, want := escapeMarkdown("keep <script> *bold* [x](y) a|b `c` ~d_e\\"), `keep \<script\> \*bold\* \[x\](y) a\|b \`+"`"+`c\`+"`"+` \~d\_e\\`; got != want {
		t.Errorf("escapeMarkdown = %q, want %q", got, want)
	}
}

// sampleIndex and sampleControlIndex are the index digests of the sample
// notes' images, and sampleChartDigest the digest of their chart.
const (
	sampleIndex        = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sampleControlIndex = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	sampleChartDigest  = "sha256:9999999999999999999999999999999999999999999999999999999999999999"
)

func sampleChart(version string) chartInfo {
	c := chartPlan(version)
	c.Digest = sampleChartDigest
	return c
}

func sampleImages(version string) []imagePlan {
	plans := images(version)
	for i, digests := range [][3]string{
		{sampleIndex, "b", "c"}, {sampleControlIndex, "e", "f"},
	} {
		plans[i] = plans[i].withDigests(digests[0], []platformManifest{
			{Platform: "linux/amd64", Digest: "sha256:" + strings.Repeat(digests[1], 64)},
			{Platform: "linux/arm64", Digest: "sha256:" + strings.Repeat(digests[2], 64)},
		})
	}
	return plans
}

func sampleNotes(version string) notesInput {
	return notesInput{
		Version: version, Commit: fixtureCommit, From: "v0.0.9",
		Serving:  servingNote(milestone.Serving{Release: 2, Exited: []milestone.Track{milestone.AI}}, fixtureCommit),
		Archives: artifacts(), Files: fileAssets(), Images: sampleImages(version), Chart: sampleChart(version),
		PDKs:     []string{"Go `github.com/ravindu-rev/ruralz/sdk/go` v1.2.0", "Rust `ruralz-pdk` 1.1.0"},
		Features: []noteItem{{Scope: "cli", Text: "add the version command", Hash: fixtureCommit}},
		Schema:   []string{"`ruralz/v1alpha1`: no schema changes."},
	}
}

// TestRenderNotes: every section of the Release notes row, in order and
// nothing after the verification steps, which name the signer, the release
// run on main, and the oldest cosign releases it accepts.
func TestRenderNotes(t *testing.T) {
	in := sampleNotes("0.1.0")
	card, findings := parseScorecard([]byte(fixtureScorecard(t)))
	if len(findings) > 0 {
		t.Fatal(findings)
	}
	in.Scorecard = &card
	got := renderNotes(in)
	headings := []string{
		"# Ruralz 0.1.0\n", "## Artifacts", "## Features", "## Fixes", "## Performance", "## Dependency updates",
		"## Deprecations", "## Upgrade notes", "## Schema, Plugin ABI and Control Stream", "## OpenSSF Scorecard", "## Verification",
	}
	last := -1
	for _, h := range headings {
		i := strings.Index(got, h)
		if i <= last {
			t.Errorf("heading %q missing or out of order", h)
		}
		last = i
	}
	if n := strings.Count(got, "\n## "); n != len(headings)-1 {
		t.Errorf("the notes have %d sections, want %d:\n%s", n, len(headings)-1, got)
	}
	for _, want := range []string{
		"Release 0.1.0 of Ruralz, built from commit [`0123456789ab`]",
		"changes since `v0.0.9`.\n\nThis release serves the milestones of the [roadmap](",
		"not served yet: a Bundle or a command that needs it is refused.\n\n## Artifacts\n",
		"| `ruralzd_0.1.0_darwin_arm64.tar.gz` | darwin/arm64 | Development only |",
		"| `ruralz-control_0.1.0_linux_arm64.tar.gz` | linux/arm64 | Production |",
		"| `ruralz-control_0.1.0_darwin_amd64.tar.gz` | darwin/amd64 | Development only |",
		"| `ruralz_0.1.0_windows_amd64.zip` | windows/amd64 | Production |",
		"- Image `ghcr.io/ravindu-rev/ruralzd:0.1.0` and `ghcr.io/ravindu-rev/ruralzd:0.1` with `ruralzd` for linux/amd64 and linux/arm64; deployments should pin it by digest.",
		"- Image `ghcr.io/ravindu-rev/ruralz-control:0.1.0` and `ghcr.io/ravindu-rev/ruralz-control:0.1` with `ruralz-control`, `ruralz` and `ruralz-control-kube`" +
			" for linux/amd64 and linux/arm64; deployments should pin it by digest.",
		"- Helm chart `oci://ghcr.io/ravindu-rev/charts/ruralz` at version `0.1.0`, whose image tags default to the same version; deployments should pin it by digest." +
			" The chart is `ghcr.io/ravindu-rev/charts/ruralz@" + sampleChartDigest + "`.\n",
		"the image SBOMs, the Helm chart `ruralz-0.1.0.tgz`, the JSON Schema files",
		"`ruralz-control-v1.openapi.yaml`, the OpenAPI 3.1 description of `/api/v1/`," +
			" `ruralz-crds.yaml`, the Kubernetes CustomResourceDefinitions of `ruralz.io`," +
			" `scorecard.json`, the repository's OpenSSF Scorecard result, `release-manifest.json`",
		"\nPlugin PDKs, which `ruralz plugin init` of this release pins: Go `github.com/ravindu-rev/ruralz/sdk/go` v1.2.0 and Rust `ruralz-pdk` 1.1.0.\n",
		"- **cli:** add the version command ([`0123456789ab`](https://github.com/ravindu-rev/ruralz/commit/" + fixtureCommit + "))",
		"## Fixes\n\nNone.\n",
		"- `ruralz/v1alpha1`: no schema changes.",
		"\n## OpenSSF Scorecard\n\nThe [OpenSSF Scorecard](https://github.com/ossf/scorecard) rates how the repository is developed, protected and released: **8.3 of 10**, ",
		"/docs/checks.md#signed-releases) | 10 | 1 out of the last 1 releases have a total of 1 signed artifacts. |\n",
		"cosign 3.1.3 or newer on 3.x, or 2.6.5 or newer on 2.x",
		"GHSA-fx35-mq7g-6g98",
		"by the reusable workflow `release-build.yml` of the release run on `refs/heads/main`",
		"--certificate-identity https://github.com/ravindu-rev/ruralz/.github/workflows/release-build.yml@refs/heads/main \\\n",
		"--certificate-oidc-issuer https://token.actions.githubusercontent.com",
		"sha256sum --ignore-missing -c SHA256SUMS",
		"`release-manifest.json`, which lists every archive's members and digests and the digests of the images and the chart, and `NOTES.md`.",
		"The image index is `ghcr.io/ravindu-rev/ruralzd@" + sampleIndex + "`; its SBOM is `ruralzd_0.1.0_image.cdx.json`.",
		"The image index is `ghcr.io/ravindu-rev/ruralz-control@" + sampleControlIndex + "`; its SBOM is `ruralz-control_0.1.0_image.cdx.json`.",
		"\n3. Check the image `ghcr.io/ravindu-rev/ruralzd` by digest: its signature, then its provenance and SBOM attestations:\n",
		"\n4. Check the image `ghcr.io/ravindu-rev/ruralz-control` by digest: its signature, then its provenance and SBOM attestations:\n",
		"cosign verify-blob SHA256SUMS --bundle SHA256SUMS.sigstore.json --new-bundle-format \\\n",
		"gh attestation verify ruralzd_0.1.0_linux_amd64.tar.gz --repo ravindu-rev/ruralz \\\n     --signer-workflow ravindu-rev/ruralz/.github/workflows/release-build.yml\n",
		"--signer-workflow ravindu-rev/ruralz/.github/workflows/release-build.yml \\\n     --predicate-type https://cyclonedx.org/bom\n",
		"cosign verify ghcr.io/ravindu-rev/ruralzd@" + sampleIndex + " \\\n",
		"cosign verify ghcr.io/ravindu-rev/ruralzd@" + sampleIndex + " --new-bundle-format \\\n",
		"gh attestation verify oci://ghcr.io/ravindu-rev/ruralzd@" + sampleIndex + " --repo ravindu-rev/ruralz",
		"cosign verify ghcr.io/ravindu-rev/ruralz-control@" + sampleControlIndex + " \\\n",
		"cosign verify ghcr.io/ravindu-rev/ruralz-control@" + sampleControlIndex + " --new-bundle-format \\\n",
		"gh attestation verify oci://ghcr.io/ravindu-rev/ruralz-control@" + sampleControlIndex + " --repo ravindu-rev/ruralz",
		"the SLSA Build Level 3 provenance of the archives, the images and the Helm chart and the CycloneDX SBOMs of the archives and the images are GitHub artifact attestations",
		"\n5. Check the Helm chart `ghcr.io/ravindu-rev/charts/ruralz` by digest: its signature, then its provenance attestation:\n",
		"cosign verify ghcr.io/ravindu-rev/charts/ruralz@" + sampleChartDigest + " \\\n",
		"cosign verify ghcr.io/ravindu-rev/charts/ruralz@" + sampleChartDigest + " --new-bundle-format \\\n",
		"cosign 2.x reads the Helm chart's signature only with `--new-bundle-format`:",
		"gh attestation verify oci://ghcr.io/ravindu-rev/charts/ruralz@" + sampleChartDigest + " --repo ravindu-rev/ruralz \\\n" +
			"     --signer-workflow ravindu-rev/ruralz/.github/workflows/release-build.yml\n   ```\n",
		"Install the checked chart by the same digest, `helm install <release> oci://ghcr.io/ravindu-rev/charts/ruralz@" + sampleChartDigest + "`." +
			" The file `ruralz-0.1.0.tgz`, which `SHA256SUMS` covers, is the archive of that chart.",
		"`xattr -d com.apple.quarantine ruralz` (or `ruralzd` or `ruralz-control`)",
		"A download with `curl` never carries the flag.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("notes lack %q", want)
		}
	}
	for _, absent := range []string{"refs/tags/", "bench", "Budget", "skipped", "release gate", "candidate"} {
		if strings.Contains(got, absent) {
			t.Errorf("notes name %q", absent)
		}
	}
}

// TestRenderNotesKinds: the first release lists the changes since the
// first commit; a development build, a pre-release included, publishes no
// tag of an image or the chart.
func TestRenderNotesKinds(t *testing.T) {
	first := sampleNotes("0.1.0")
	first.From = ""
	if got := renderNotes(first); !strings.Contains(got, "Release 0.1.0 of Ruralz") || !strings.Contains(got, "changes since the first commit.") {
		t.Errorf("first-release notes:\n%s", got)
	}
	for _, version := range []string{"0.0.0-dev", "0.1.0-rc.1"} {
		dev := renderNotes(sampleNotes(version))
		for _, want := range []string{
			"Development build " + version + " of Ruralz",
			"- Image `ghcr.io/ravindu-rev/ruralz-control` with `ruralz-control`, `ruralz` and `ruralz-control-kube`: no tag is published for a development build.",
			"- Helm chart `oci://ghcr.io/ravindu-rev/charts/ruralz`, whose image tags default to `" + version + "`: no tag is published for a development build." +
				" The chart is `ghcr.io/ravindu-rev/charts/ruralz@" + sampleChartDigest + "`.",
		} {
			if !strings.Contains(dev, want) {
				t.Errorf("development notes of %s lack %q:\n%s", version, want, dev)
			}
		}
	}
	// A dry run without Docker records no images, so the notes give no
	// image digest to verify; the chart needs no Docker. Notes without a
	// manifest know neither.
	bare := sampleNotes("0.0.0-dev")
	bare.Images = images("0.0.0-dev")
	bare.PDKs = nil
	if got := renderNotes(bare); !strings.Contains(got, "3. This build recorded no images.") || strings.Contains(got, "cosign verify ghcr.io/ravindu-rev/ruralz") || strings.Contains(got, "PDK") {
		t.Errorf("notes without images and PDKs:\n%s", got)
	} else if !strings.Contains(got, "\n4. Check the Helm chart `ghcr.io/ravindu-rev/charts/ruralz` by digest") {
		t.Errorf("notes without images check no chart:\n%s", got)
	}
	if got := renderNotes(bare); !strings.Contains(got, "\n## OpenSSF Scorecard\n\nThis build measured no OpenSSF Scorecard.\n\n## Verification\n") || strings.Contains(got, scorecardName) {
		t.Errorf("notes of a build that measured nothing:\n%s", got)
	}
	bare.Chart = chartPlan("0.0.0-dev")
	if got := renderNotes(bare); strings.Contains(got, "\n4. ") || strings.Contains(got, "The chart is") ||
		!strings.Contains(got, "- Helm chart `oci://ghcr.io/ravindu-rev/charts/ruralz`") {
		t.Errorf("notes without a manifest:\n%s", got)
	}
}

// TestServingNote: the notes say which milestones a release serves and which
// tracks of the one in progress, in the order in which the tracks exit, and
// that it refuses what else the lists of the notes name of it.
func TestServingNote(t *testing.T) {
	const (
		serves  = "This release serves the milestones of the [roadmap](https://github.com/ravindu-rev/ruralz/blob/" + fixtureCommit + "/docs/roadmap/01-roadmap-and-milestones.md) up to "
		refuses = " is in the code and not served yet: a Bundle or a command that needs it is refused."
	)
	for _, c := range []struct {
		name    string
		serving milestone.Serving
		want    string
	}{
		{"no track has exited", milestone.Serving{Release: 2}, serves + "M2. What the lists below name of M3" + refuses},
		{
			"one track has exited",
			milestone.Serving{Release: 2, Exited: []milestone.Track{milestone.AI}},
			serves + "M2 and, of M3, the track AI gateway. What the lists below name of the rest of M3" + refuses,
		},
		{
			"three tracks have exited",
			milestone.Serving{Release: 2, Exited: []milestone.Track{milestone.WebSocketSSE, milestone.AI, milestone.GRPCGraphQL}},
			serves + "M2 and, of M3, these tracks: AI gateway; gRPC and GraphQL; WebSocket and SSE. What the lists below name of the rest of M3" + refuses,
		},
		{"the milestone has exited", milestone.Serving{Release: 3}, serves + "M3. What the lists below name of M4" + refuses},
		{"the last milestone has exited", milestone.Serving{Release: milestone.Last}, serves + "M5."},
	} {
		if got := servingNote(c.serving, fixtureCommit); got != c.want {
			t.Errorf("%s:\n%s\nwant\n%s", c.name, got, c.want)
		}
	}
	if _, err := os.Stat(filepath.Join("..", "..", "..", filepath.FromSlash(roadmapFile))); err != nil {
		t.Errorf("the notes link to %s: %v", roadmapFile, err)
	}
}

// TestJoinAnd: a list in prose.
func TestJoinAnd(t *testing.T) {
	for want, in := range map[string][]string{"": nil, "a": {"a"}, "a and b": {"a", "b"}, "a, b and c": {"a", "b", "c"}} {
		if got := joinAnd(in); got != want {
			t.Errorf("joinAnd(%q) = %q, want %q", in, got, want)
		}
	}
}

func schemaDoc(kinds, defs string) string {
	return `{"properties":{"kind":{"enum":[` + kinds + `]}},"$defs":{` + defs + `}}`
}

// TestSchemaChanges lists kinds, definitions, properties, enum values,
// defaults, schema levels and required members.
func TestSchemaChanges(t *testing.T) {
	from := schemaDoc(`"Gateway","Route"`,
		`"Mode":{"enum":["a","b"]},`+
			`"Old":{"properties":{}},`+
			`"RouteSpec":{"properties":{"timeout":{"type":"string"},"gone":{},"retries":{"default":2},"mode":{"enum":["x"]},"level":{"x-ruralz-since":1}},"required":["timeout"]}`)
	to := schemaDoc(`"Gateway","Route","Upstream"`,
		`"Mode":{"enum":["a","c"]},`+
			`"New":{"x-ruralz-since":2},`+
			`"RouteSpec":{"properties":{"timeout":{"type":"string"},"retries":{"default":3},"mode":{"enum":["x","y"]},"level":{"x-ruralz-since":2},"added":{"x-ruralz-since":2}},"required":["added"]}`)
	got, err := schemaChanges([]byte(from), []byte(to))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Kind `Upstream` added",
		"`Mode`: value \"c\" added",
		"`Mode`: value \"b\" removed",
		"Definition `New` added at schema level 2",
		"Definition `Old` removed",
		"`RouteSpec.added` added at schema level 2",
		"`RouteSpec.gone` removed",
		"`RouteSpec.level`: schema level changed from 1 to 2",
		"`RouteSpec.mode`: value \"y\" added",
		"`RouteSpec.retries`: default changed from 2 to 3",
		"`RouteSpec`: \"added\" is now required",
		"`RouteSpec`: \"timeout\" is no longer required",
	}
	if !slices.Equal(got, want) {
		t.Errorf("schemaChanges =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if same, _ := schemaChanges([]byte(from), []byte(from)); len(same) != 0 {
		t.Errorf("identical schemas: %q", same)
	}
	if _, err := schemaChanges([]byte("{"), []byte(to)); err == nil {
		t.Error("bad JSON accepted")
	}
}

func TestCheckRef(t *testing.T) {
	for _, ref := range []string{"v0.1.0", "HEAD", "origin/main", "HEAD^", fixtureCommit} {
		if err := checkRef(ref); err != nil {
			t.Errorf("checkRef(%q) = %v", ref, err)
		}
	}
	for _, ref := range []string{"", "-x", "--output=x", "a b"} {
		if err := checkRef(ref); err == nil {
			t.Errorf("checkRef(%q) = nil", ref)
		}
	}
}

// gitIn runs git in dir with a fixed identity and dates.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{
		"-C", dir, "-c", "user.name=Release", "-c", "user.email=release@example.com",
		"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "core.autocrlf=false",
	}, args...)
	cmd := exec.CommandContext(t.Context(), "git", full...) //nolint:gosec // Test runs git with fixed arguments in a temporary repository.
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE=2026-10-01T12:00:00Z", "GIT_COMMITTER_DATE=2026-10-01T12:00:00Z")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestRunNotesOnRepository renders the notes of a real Git range: by
// default the commits after the previous release tag, with schema changes
// against it, whatever the release commit's own tag, which the release run
// creates before the notes, and a tag that is no release tag, such as a
// Go PDK's; and the first release from the root.
func TestRunNotesOnRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "--quiet", "--initial-branch=main")
	schemaPath := filepath.Join(dir, "api", "schema", "ruralz", "v1alpha1", "authoring.schema.json")
	writeFile(t, schemaPath, schemaDoc(`"Gateway","Route"`, `"RouteSpec":{"properties":{"timeout":{}}}`))
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "--quiet", "-m", "feat(config): add the schema")
	gitIn(t, dir, "tag", "-a", "-m", "Ruralz 0.1.0", "v0.1.0")
	for _, msg := range []string{
		"fix(gateway): handle <script> in hosts",
		"perf(gateway): cut an allocation",
		"build(deps): raise example.com/m to v1.2.0",
		"docs(data-plane): explain the Drain",
	} {
		gitIn(t, dir, "commit", "--quiet", "--allow-empty", "-m", msg)
		if strings.HasPrefix(msg, "perf") {
			gitIn(t, dir, "tag", "sdk/go/v0.3.0")
		}
	}
	writeFile(t, schemaPath, schemaDoc(`"Gateway","Route","Upstream"`, `"RouteSpec":{"properties":{"timeout":{},"retries":{}}}`))
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "--quiet", "-m", "feat(cli)!: rename the output flag\n\nBREAKING CHANGE: --old is now --new\nand scripts must change.\n\nDeprecated: --legacy-output; removed in 0.4.0")
	gitIn(t, dir, "tag", "-a", "-m", "Ruralz 0.2.0", "v0.2.0")

	out := filepath.Join(t.TempDir(), "NOTES.md")
	o := notesOptions{root: dir, version: "0.2.0", from: "", to: "HEAD", out: out}
	if err := runNotes(t.Context(), o, runGit); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out) //nolint:gosec // The test's own output.
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{
		"# Ruralz 0.2.0", "changes since `v0.1.0`",
		"\n\n" + servingNote(milestone.Released(), gitIn(t, dir, "rev-parse", "HEAD")) + "\n\n",
		"**gateway:** handle \\<script\\> in hosts", "**gateway:** cut an allocation", "**deps:** raise example.com/m to v1.2.0",
		"**cli:** rename the output flag", "**cli:** --old is now --new and scripts must change.",
		"**cli:** --legacy-output; removed in 0.4.0",
		"`ruralz/v1alpha1`: Kind `Upstream` added.", "`ruralz/v1alpha1`: `RouteSpec.retries` added.",
		"`ruralz.plugin.v1`: not served by this release.", "`ruralz.control.v1`: not served by this release.",
		"- Helm chart `oci://ghcr.io/ravindu-rev/charts/ruralz` at version `0.2.0`",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("notes lack %q:\n%s", want, got)
		}
	}
	for _, absent := range []string{"explain the Drain", "add the schema"} {
		if strings.Contains(got, absent) {
			t.Errorf("notes include %q", absent)
		}
	}

	o.from, o.version = rootRef, "0.1.0"
	if err := runNotes(t.Context(), o, runGit); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(out) //nolint:gosec // The test's own output.
	if first := string(data); !strings.Contains(first, "`ruralz/v1alpha1` is served for the first time, with the kinds `Gateway`, `Route`, `Upstream`.") ||
		!strings.Contains(first, "add the schema") || !strings.Contains(first, "changes since the first commit.") {
		t.Errorf("first-release notes:\n%s", first)
	}

	// Without a previous release tag the default range starts at the root.
	o.from, o.to = "", "v0.1.0"
	if err := runNotes(t.Context(), o, runGit); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(out) //nolint:gosec // The test's own output.
	if first := string(data); !strings.Contains(first, "changes since the first commit.") || !strings.Contains(first, "add the schema") {
		t.Errorf("default range of the first release:\n%s", first)
	}
}

// TestSchemaNotesOfAPlannedVersion: the schema of an apiVersion lies in the
// repository before the milestone that delivers it exits. The notes of the
// releases before name it nowhere, those of the first release that serves it
// say so, and later ones list its changes. A commit without the milestone
// file, as those of the first releases are, serves all it holds.
func TestSchemaNotesOfAPlannedVersion(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "--quiet", "--initial-branch=main")
	schemaFile := func(version string) string {
		return filepath.Join(dir, "api", "schema", "ruralz", version, "authoring.schema.json")
	}
	release := func(tag, milestones string) {
		if milestones != "" {
			writeFile(t, filepath.Join(dir, filepath.FromSlash(milestoneFile)), "package milestone\n\n// Release is the newest milestone this release serves.\nconst Release = "+milestones+"\n\nconst Last = 5\n")
		}
		gitIn(t, dir, "add", ".")
		gitIn(t, dir, "commit", "--quiet", "--allow-empty", "-m", "feat(config): "+tag)
		gitIn(t, dir, "tag", tag)
	}
	writeFile(t, schemaFile("v1alpha1"), schemaDoc(`"Gateway"`, `"RouteSpec":{"properties":{}}`))
	release("v0.2.0", "")
	writeFile(t, schemaFile("v1beta1"), schemaDoc(`"Gateway","Route"`, `"RouteSpec":{"properties":{}}`))
	release("v0.3.0", "2")
	release("v0.4.0", "2")
	release("v0.5.0", "3")
	for _, v := range []string{"v1alpha1", "v1beta1"} {
		writeFile(t, schemaFile(v), schemaDoc(`"Gateway","Route"`, `"RouteSpec":{"properties":{"retries":{}}}`))
	}
	release("v0.6.0", "3")
	release("v0.7.0", `"three"`)

	for _, c := range []struct {
		from, to string
		want     []string
	}{
		{"", "v0.2.0", []string{"`ruralz/v1alpha1` is served for the first time, with the kinds `Gateway`."}},
		{"v0.2.0", "v0.3.0", []string{"`ruralz/v1alpha1`: no schema changes."}},
		{"", "v0.3.0", []string{"`ruralz/v1alpha1` is served for the first time, with the kinds `Gateway`."}},
		{"v0.3.0", "v0.4.0", []string{"`ruralz/v1alpha1`: no schema changes."}},
		{"v0.4.0", "v0.5.0", []string{"`ruralz/v1alpha1`: no schema changes.", "`ruralz/v1beta1` is served for the first time, with the kinds `Gateway`, `Route`."}},
		{"v0.5.0", "v0.6.0", []string{
			"`ruralz/v1alpha1`: Kind `Route` added.", "`ruralz/v1alpha1`: `RouteSpec.retries` added.", "`ruralz/v1beta1`: `RouteSpec.retries` added.",
		}},
	} {
		got, err := schemaNotes(t.Context(), runGit, dir, c.from, c.to)
		if err != nil {
			t.Fatal(err)
		}
		got = slices.DeleteFunc(got, func(s string) bool { return !strings.HasPrefix(s, "`ruralz/") })
		if !slices.Equal(got, c.want) {
			t.Errorf("the notes from %q to %s are\n%s\nwant\n%s", c.from, c.to, strings.Join(got, "\n"), strings.Join(c.want, "\n"))
		}
	}
	if _, err := schemaNotes(t.Context(), runGit, dir, "v0.6.0", "v0.7.0"); err == nil || !strings.Contains(err.Error(), milestoneFile+" declares no int constant Release") {
		t.Errorf("a milestone file without a number: %v", err)
	}
}

// TestRunNotesErrors: bad flags and failing git are errors.
func TestRunNotesErrors(t *testing.T) {
	// The stub resolves any ref and fails every other git command.
	failing := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "rev-parse" {
			return []byte(fixtureCommit), nil
		}
		return nil, errors.New("git failed")
	}
	base := notesOptions{root: ".", version: "0.1.0", from: rootRef, to: "HEAD", out: filepath.Join(t.TempDir(), "n.md")}
	cases := map[string]func(*notesOptions){
		"version": func(o *notesOptions) { o.version = "0.1" },
		"to":      func(o *notesOptions) { o.to = "--all" },
		"from":    func(o *notesOptions) { o.from = "-x" },
		"git":     func(*notesOptions) {},
		// The default range reads the release tags, which fails too.
		"previous release": func(o *notesOptions) { o.from = "" },
	}
	for name, change := range cases {
		o := base
		change(&o)
		if err := runNotes(t.Context(), o, failing); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestRunNotesManifest: with -manifest the notes name the image and chart
// digests the manifest records and give the OpenSSF Scorecard result beside
// it, when it records one, which has to be there; a manifest of another
// version or commit is an error.
func TestRunNotesManifest(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "--quiet", "--initial-branch=main")
	writeFile(t, filepath.Join(dir, "api", "schema", "ruralz", "v1alpha1", "authoring.schema.json"), schemaDoc(`"Gateway"`, `"GatewaySpec":{}`))
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "--quiet", "-m", "feat(config): add the schema")
	head := gitIn(t, dir, "rev-parse", "HEAD")
	m := &manifest{Format: manifestFormat, Version: "0.2.0", Commit: head, Images: sampleImages("0.2.0"), Chart: sampleChart("0.2.0")}
	data, err := encodeManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(t.TempDir(), manifestName)
	writeFile(t, manifestPath, string(data))
	out := filepath.Join(t.TempDir(), notesName)
	o := notesOptions{root: dir, version: "0.2.0", from: rootRef, to: "HEAD", manifest: manifestPath, out: out}
	if err := runNotes(t.Context(), o, runGit); err != nil {
		t.Fatal(err)
	}
	got := string(readBack(t, out))
	for _, want := range []string{
		"cosign verify ghcr.io/ravindu-rev/ruralzd@" + sampleIndex,
		"cosign verify ghcr.io/ravindu-rev/ruralz-control@" + sampleControlIndex,
		"The image index is `ghcr.io/ravindu-rev/ruralzd@" + sampleIndex + "`",
		"Image `ghcr.io/ravindu-rev/ruralzd:0.2.0` and `ghcr.io/ravindu-rev/ruralzd:0.2` with `ruralzd` for",
		"cosign verify ghcr.io/ravindu-rev/charts/ruralz@" + sampleChartDigest,
		"The chart is `ghcr.io/ravindu-rev/charts/ruralz@" + sampleChartDigest + "`",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("notes lack %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "\nThis build measured no OpenSSF Scorecard.\n") {
		t.Errorf("the notes give a result the manifest does not record:\n%s", got)
	}
	m.Scorecard = &scorecardInfo{Name: scorecardName}
	if data, err = encodeManifest(m); err != nil {
		t.Fatal(err)
	}
	writeFile(t, manifestPath, string(data))
	if err := runNotes(t.Context(), o, runGit); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a recorded result that is not there: %v, want an error", err)
	}
	result := filepath.Join(filepath.Dir(manifestPath), scorecardName)
	writeFile(t, result, "{}")
	if err := runNotes(t.Context(), o, runGit); err == nil || !strings.Contains(err.Error(), "scorecard.json measures the repository") {
		t.Errorf("a result of no repository: %v, want an error", err)
	}
	writeFile(t, result, fixtureScorecard(t))
	if err := runNotes(t.Context(), o, runGit); err != nil {
		t.Fatal(err)
	}
	if got := string(readBack(t, out)); !strings.Contains(got, "**8.3 of 10**, measured by Scorecard v5.7.0 on 2026-10-01 at commit") {
		t.Errorf("the notes lack the recorded result:\n%s", got)
	}
	for name, change := range map[string]func(*manifest){
		"version": func(m *manifest) { m.Version = "0.2.1" },
		"commit":  func(m *manifest) { m.Commit = strings.Repeat("a", 40) },
	} {
		other := *m
		change(&other)
		data, err := encodeManifest(&other)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, manifestPath, string(data))
		if err := runNotes(t.Context(), o, runGit); err == nil || !strings.Contains(err.Error(), "describes") {
			t.Errorf("a manifest of another %s: %v, want an error", name, err)
		}
	}
}
