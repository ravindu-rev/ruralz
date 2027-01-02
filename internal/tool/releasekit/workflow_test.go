// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The release workflows, and the PR pipeline.
const (
	releaseWorkflow      = ".github/workflows/release.yml"
	releaseBuildWorkflow = ".github/workflows/release-build.yml"
	prWorkflow           = ".github/workflows/pr.yml"
)

// workflowJobs returns the text of each job of a workflow by job ID.
func workflowJobs(t *testing.T, file string) map[string]string {
	t.Helper()
	_, text, ok := strings.Cut(readRepo(t, file), "\njobs:\n")
	if !ok {
		t.Fatalf("%s has no jobs", file)
	}
	jobs := map[string]string{}
	at := regexp.MustCompile(`(?m)^  ([a-z-]+):$`).FindAllStringSubmatchIndex(text, -1)
	for i, m := range at {
		end := len(text)
		if i+1 < len(at) {
			end = at[i+1][0]
		}
		jobs[text[m[2]:m[3]]] = text[m[1]:end]
	}
	return jobs
}

// TestReleaseWorkflowJobs: the jobs of the release run in the documented
// order, and each holds only the permissions its work needs: one that names
// none has the workflow's contents: read, as the one that measures the
// OpenSSF Scorecard, and the one that decides the version also reads the runs
// of the PR pipeline. A PDK is published by the release workflow alone, whose
// file crates.io, npm and nuget.org trust, before the release that pins it, and
// no job reads a stored secret. Only the jobs that ask nuget.org for the C# PDK
// and publish it there know whose trusted publishing policy takes it.
func TestReleaseWorkflowJobs(t *testing.T) {
	type job struct{ needs, permissions string }
	for file, want := range map[string]map[string]job{
		releaseWorkflow: {
			"version": {"", "actions: read, contents: read"},
			"pr":      {"version", "contents: read"},
			"build":   {"[version, pr]", "contents: read, id-token: write, attestations: write, packages: write"},
			"tag":     {"[version, build]", "contents: write"},
			"crate":   {"[version, build, tag]", "contents: read, id-token: write"},
			"npm":     {"[version, build, tag]", "contents: read, id-token: write"},
			"nuget":   {"[version, build, tag]", "contents: read, id-token: write"},
			"publish": {"[version, build, tag, crate, npm, nuget]", "contents: write, packages: write"},
		},
		releaseBuildWorkflow: {
			"image":           {"", "contents: read, id-token: write, packages: write"},
			"chart":           {"", "contents: read, id-token: write, packages: write"},
			"scorecard":       {},
			"package":         {"[image, chart, scorecard]", "contents: read, id-token: write"},
			"attest-archives": {"package", "contents: read, id-token: write, attestations: write"},
			"attest-images":   {"package", "contents: read, id-token: write, attestations: write, packages: write"},
			"attest-chart":    {"package", "contents: read, id-token: write, attestations: write, packages: write"},
			"pdk":             {},
		},
	} {
		jobs := workflowJobs(t, file)
		if got, names := slices.Sorted(maps.Keys(jobs)), slices.Sorted(maps.Keys(want)); !slices.Equal(got, names) {
			t.Errorf("%s: jobs %q, want %q", file, got, names)
		}
		for name, text := range jobs {
			var got job
			if m := regexp.MustCompile(`(?m)^    needs: (.*)$`).FindStringSubmatch(text); m != nil {
				got.needs = m[1]
			}
			if m := regexp.MustCompile(`(?m)^    permissions:\n((?:      .*\n)+)`).FindStringSubmatch(text); m != nil {
				got.permissions = strings.Join(strings.FieldsFunc(m[1], func(r rune) bool { return r == '\n' }), ",")
				got.permissions = strings.TrimSpace(regexp.MustCompile(`,\s+`).ReplaceAllString(got.permissions, ", "))
			}
			if got != want[name] {
				t.Errorf("%s: job %s has %+v, want %+v", file, name, got, want[name])
			}
			for command, publisher := range map[string]string{"publish-crate": "crate", "publish-npm": "npm", "publish-nuget": "nuget"} {
				if publishes := strings.Contains(text, command); publishes != (name == publisher) {
					t.Errorf("%s: job %s runs %s: %v", file, name, command, publishes)
				}
			}
			if knows := strings.Contains(text, "\n      "+nugetUser+": ${{ vars."+nugetUser+" }}\n"); knows != (name == "nuget" || name == "pdk") {
				t.Errorf("%s: job %s has %s: %v", file, name, nugetUser, knows)
			}
			if pushes := strings.Contains(text, "push_tag "); pushes != (name == "tag") {
				t.Errorf("%s: job %s pushes tags: %v", file, name, pushes)
			}
		}
		workflow := readRepo(t, file)
		if !strings.Contains(workflow, "\npermissions:\n  contents: read\n\n") {
			t.Errorf("%s: the workflow's own permissions are not contents: read", file)
		}
		for _, secret := range []string{"secrets.", "CARGO_REGISTRY_TOKEN", "NODE_AUTH_TOKEN", "NPM_TOKEN", "NUGET_TOKEN", "NUGET_API_KEY"} {
			if strings.Contains(workflow, secret) {
				t.Errorf("%s names %s: a release uses the run's own identity alone", file, secret)
			}
		}
	}
}

// TestNoJobOfAReleaseIsSkipped: once a version is due, no job of the release
// has a condition that could skip it. GitHub skips a job when one far before
// it was skipped, also where every job between them passed, and the run passes
// all the same, so the release would be missing without a word.
func TestNoJobOfAReleaseIsSkipped(t *testing.T) {
	conditions := map[string]string{}
	for _, file := range []string{releaseWorkflow, releaseBuildWorkflow, prWorkflow} {
		for name, text := range workflowJobs(t, file) {
			if m := regexp.MustCompile(`(?m)^    if: (.*)$`).FindStringSubmatch(text); m != nil {
				conditions[path.Base(file)+" "+name] = m[1]
			}
		}
	}
	want := map[string]string{
		"release.yml pr": "needs.version.outputs.version != ''", // Without a version the run ends there.
		"pr.yml pr":      "always()",
	}
	if !maps.Equal(conditions, want) {
		t.Errorf("the jobs with a condition are %q, want %q", conditions, want)
	}
}

// workflowShell is the shell of every workflow's steps: with it, a step fails
// when any command of a pipe does. GitHub's own default looks at the last one
// alone, so a version that releasekit next refuses, piped into the run
// summary, would release nothing in a run that passes.
const workflowShell = "\ndefaults:\n  run:\n    shell: bash\n\n"

// TestWorkflowShell: every workflow runs all its steps in that shell.
func TestWorkflowShell(t *testing.T) {
	for _, file := range []string{prWorkflow, releaseWorkflow, releaseBuildWorkflow} {
		text := readRepo(t, file)
		if shells := strings.Count(text, " shell: "); !strings.Contains(text, workflowShell) || shells != 1 {
			t.Errorf("%s names a shell %d times, want bash as the default of its steps and no other", file, shells)
		}
	}
}

// TestPRWorkflowJobs: the jobs of the PR pipeline run in the documented
// order (docs/engineering/02-repository-layout-and-conventions.md, "CI
// stages"), and pr, the one required check, needs each of them. Together the
// two jobs of unit run what make test does, and those of integration what make
// integration does, whatever becomes of the other one. Integration has the
// release tags, without which make released fails there. When a release takes
// over the tests of its pull request, unit, console and integration leave out
// each of their steps.
func TestPRWorkflowJobs(t *testing.T) {
	jobs := workflowJobs(t, prWorkflow)
	needs := map[string]string{}
	for name, text := range jobs {
		if m := regexp.MustCompile(`(?m)^    needs: (.*)$`).FindStringSubmatch(text); m != nil {
			needs[name] = m[1]
		}
	}
	want := map[string]string{"unit": "ci", "console": "ci", "integration": "unit", "pr": "[ci, unit, console, integration]"}
	if len(jobs) != 5 || !maps.Equal(needs, want) {
		t.Errorf("the jobs are %q and need %q, want ci and %q", slices.Sorted(maps.Keys(jobs)), needs, want)
	}
	if !strings.Contains(jobs["pr"], "\n    if: always()\n") || !strings.Contains(jobs["pr"], "${{ join(needs.*.result, ' ') }}") {
		t.Error("pr does not judge the result of every job")
	}

	for name, text := range jobs {
		steps, want := strings.Count(text, "\n      - "), 0
		if name != "ci" && name != "pr" {
			want = steps
		}
		if left := strings.Count(text, "\n        if: ${{ !inputs.tested }}\n"); steps == 0 || left != want {
			t.Errorf("job %s leaves out %d of its %d steps in the release of a tested pull request, want %d", name, left, steps, want)
		}
	}
	if prWorkflow != ".github/workflows/"+prPipeline || !strings.Contains(workflowJobs(t, releaseWorkflow)["pr"],
		"\n    uses: ./"+prWorkflow+"\n    with:\n      tested: ${{ needs.version.outputs.tested == 'true' }}\n") {
		t.Errorf("the release does not tell %s what releasekit tested found in the runs of %s", prWorkflow, prPipeline)
	}

	for job, target := range map[string]string{"unit": "test", "integration": "integration"} {
		matrix := regexp.MustCompile(`\n      fail-fast: false\n      matrix:\n        tests: \[(.*)\]\n`).FindStringSubmatch(jobs[job])
		whole := regexp.MustCompile(`(?m)^` + target + `: (.*) ## `).FindStringSubmatch(readRepo(t, "Makefile"))
		if matrix == nil || whole == nil || !strings.Contains(jobs[job], "\n      - run: make "+target+"-${{ matrix.tests }}\n") {
			t.Fatalf("%s runs %q of make %s's %q", job, matrix, target, whole)
		}
		var run []string
		for _, half := range strings.Split(matrix[1], ", ") {
			run = append(run, target+"-"+half)
		}
		halves := slices.DeleteFunc(strings.Fields(whole[1]), func(name string) bool { return !strings.HasPrefix(name, target+"-") })
		if len(halves) != 2 || !slices.Equal(run, halves) {
			t.Errorf("%s runs make %q, want the halves of make %s, %q", job, run, target, halves)
		}
	}
	if !strings.Contains(jobs["integration"], "\n          fetch-depth: 0\n") {
		t.Error("integration checks out without the release tags")
	}
}

// TestWorkflowsInstallTheRustToolchain: the workflows install the toolchain
// of the Rust PDK once, so every other directory cargo runs in pins the same
// release and nothing that this one lacks, but for the WASI target of the
// filters of the proxy-wasm corpus, which rustup adds where cargo runs on them.
func TestWorkflowsInstallTheRustToolchain(t *testing.T) {
	for _, file := range []string{prWorkflow, releaseWorkflow, releaseBuildWorkflow} {
		for name, text := range workflowJobs(t, file) {
			if installs := strings.Count(text, "rustup toolchain install"); installs != strings.Count(text, "        working-directory: "+rustPDKDir+"\n        run: rustup toolchain install\n") {
				t.Errorf("%s: job %s installs another toolchain than that of %s", file, name, rustPDKDir)
			}
		}
	}
	pins := func(dir string) (channel string, items []string) {
		text := readRepo(t, dir+"/rust-toolchain.toml")
		m := regexp.MustCompile(`(?m)^channel = "([^"]+)"$`).FindStringSubmatch(text)
		if m == nil {
			t.Fatalf("%s/rust-toolchain.toml pins no channel", dir)
		}
		for _, list := range regexp.MustCompile(`(?m)^(?:targets|components) = \[(.*)\]$`).FindAllStringSubmatch(text, -1) {
			items = append(items, strings.Split(list[1], ", ")...)
		}
		return m[1], items
	}
	channel, installed := pins(rustPDKDir)
	makefile := readRepo(t, "Makefile")
	dirs := regexp.MustCompile(`(?m)^RUST_WORKSPACES := \$\(RUST_PDK\) (.+)$`).FindStringSubmatch(makefile)
	filters := regexp.MustCompile(`(?m)^FILTERS := (.+)$`).FindStringSubmatch(makefile)
	if dirs == nil || filters == nil || !strings.Contains(makefile, "\nTS_ENGINE := $(TS_PDK)/engine\n") {
		t.Fatal("the Makefile names no Rust workspaces")
	}
	for _, dir := range append(strings.Fields(dirs[1]), typeScriptPDKDir+"/engine", filters[1]) {
		c, items := pins(dir)
		if c != channel {
			t.Errorf("%s pins Rust %s, %s pins %s", dir, c, rustPDKDir, channel)
		}
		for _, item := range items {
			if !slices.Contains(installed, item) && (dir != filters[1] || item != `"wasm32-wasip1"`) {
				t.Errorf("%s pins %s, which the toolchain of %s lacks", dir, item, rustPDKDir)
			}
		}
	}
}

// TestReleasekitInvocations: every call of releasekit in the Makefile and
// the workflows names a subcommand and flags it has, and every flag it
// requires, so a renamed flag cannot wait for the next release to fail.
func TestReleasekitInvocations(t *testing.T) {
	flags := func(command string) (known map[string]bool) {
		var help bytes.Buffer
		if code := run(t.Context(), []string{command, "-h"}, &help, &help, testEnv(nil, nil)); code != 2 || strings.Contains(help.String(), "unknown command") {
			return nil
		}
		known = map[string]bool{}
		for _, m := range regexp.MustCompile(`(?m)^  -([a-zA-Z-]+).*\n\s+(.*)$`).FindAllStringSubmatch(help.String(), -1) {
			known[m[1]] = strings.HasSuffix(m[2], "(required)")
		}
		return known
	}
	seen := map[string]bool{}
	for _, file := range []string{"Makefile", releaseWorkflow, releaseBuildWorkflow} {
		// A command ends at its line, its pipe or its $(...), so joined
		// lines and variables hide no flag.
		text := strings.ReplaceAll(readRepo(t, file), "\\\n", " ")
		text = regexp.MustCompile(`\$\(([A-Z_]+)\)`).ReplaceAllString(text, "$1")
		for _, m := range regexp.MustCompile(`go run \./internal/tool/releasekit ([a-z-]+)([^\n|;)]*)`).FindAllStringSubmatch(text, -1) {
			known := flags(m[1])
			if known == nil {
				t.Errorf("%s: %q is no subcommand", file, m[0])
				continue
			}
			seen[m[1]] = true
			given := map[string]bool{}
			for _, f := range regexp.MustCompile(`[\s+]-([a-zA-Z][a-zA-Z-]*)`).FindAllStringSubmatch(m[2], -1) {
				given[f[1]] = true
				if _, ok := known[f[1]]; !ok {
					t.Errorf("%s: %q: releasekit %s has no flag -%s", file, strings.TrimSpace(m[0]), m[1], f[1])
				}
			}
			for name, required := range known {
				if required && !given[name] {
					t.Errorf("%s: %q lacks the required -%s", file, strings.TrimSpace(m[0]), name)
				}
			}
		}
	}
	for _, command := range strings.Split(strings.Fields(usage)[2], "|") {
		if !seen[command] {
			t.Errorf("nothing runs releasekit %s", command)
		}
	}
}
