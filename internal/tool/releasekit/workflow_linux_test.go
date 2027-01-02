// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The steps below run on the release workflow's Linux runners alone, and
// only while a release runs, so their scripts are tested here as they are.

// workflowStep returns the script of a workflow's step, by the step's name,
// which follows its id when it has one.
func workflowStep(t *testing.T, file, name string) string {
	t.Helper()
	_, text, ok := strings.Cut(readRepo(t, file), " name: "+name+"\n")
	_, text, script := strings.Cut(text, "        run: |\n")
	if !ok || !script {
		t.Fatalf("%s has no step %q with a script", file, name)
	}
	var b strings.Builder
	for line := range strings.Lines(text) {
		body, ok := strings.CutPrefix(line, "          ")
		if !ok && strings.TrimSpace(line) != "" {
			break
		}
		b.WriteString(body)
	}
	return b.String()
}

// runStep runs a step's script in dir as the workflow file does, with env
// besides the machine's PATH, and returns its output and success. GitHub
// starts bash -e, and with pipefail too where the workflow names bash.
func runStep(t *testing.T, file, dir, script string, env ...string) (output string, ok bool) {
	t.Helper()
	options := []string{"-e", "-c", script}
	if strings.Contains(readRepo(t, file), workflowShell) {
		options = append([]string{"--noprofile", "--norc", "-o", "pipefail"}, options...)
	}
	cmd := exec.CommandContext(t.Context(), "bash", options...) //nolint:gosec // G204: a step of the repository's own workflow.
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1"}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

// standIn puts a program named name before the others of PATH for the rest of
// the test: a bash script.
func standIn(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, name)
	writeFile(t, file, "#!/usr/bin/env bash\n"+script)
	if err := os.Chmod(file, 0o700); err != nil { //nolint:gosec // The stand-in must be executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestVersionStep: the version job writes its decision to the run summary
// and passes, also when nothing is released, and it fails when releasekit
// refuses the version, so no release is left out unnoticed.
func TestVersionStep(t *testing.T) {
	script := workflowStep(t, releaseWorkflow, "The version due, or none")
	standIn(t, "go", `echo "$*" >>"$RUNNER_TEMP/log"
echo "releasekit: a decision"
exit "$CODE"
`)
	for code, passes := range map[string]bool{"0": true, "1": false, "2": false} {
		temp := t.TempDir()
		summary := filepath.Join(temp, "summary")
		writeFile(t, summary, "")
		out, ok := runStep(t, releaseWorkflow, temp, script, "SHA=abc", "CODE="+code, "RUNNER_TEMP="+temp, "GITHUB_OUTPUT="+filepath.Join(temp, "output"), "GITHUB_STEP_SUMMARY="+summary)
		if ok != passes {
			t.Errorf("releasekit exits %s: the step passes: %v, want %v:\n%s", code, ok, passes, out)
		}
		if got := string(readBack(t, summary)); got != "releasekit: a decision\n" {
			t.Errorf("releasekit exits %s: the summary says %q", code, got)
		}
		if got, want := string(readBack(t, filepath.Join(temp, "log"))), "run ./internal/tool/releasekit next -to abc -outputs "+filepath.Join(temp, "output")+"\n"; got != want {
			t.Errorf("go ran %q, want %q", got, want)
		}
	}
}

// TestVersionStepBesideCompilerCopy: the version job decides a push from the
// release tags, also when the tag of a copy of the compiler is the newest one
// and names the pushed commit.
func TestVersionStepBesideCompilerCopy(t *testing.T) {
	root, err := filepath.Abs(repoRoot())
	if err != nil {
		t.Fatal(err)
	}
	r, temp := newRepo(t), t.TempDir()
	goIn(t, root, nil, "build", "-o", filepath.Join(temp, "releasekit"), "./internal/tool/releasekit")
	standIn(t, "go", `[[ "$1 $2" == "run ./internal/tool/releasekit" ]]
shift 2
exec "$RUNNER_TEMP/releasekit" "$@"
`)
	r.commit("feat(cli): add the version command")
	r.git("tag", "-a", "-m", "Ruralz 0.1.0", "v0.1.0")
	sha := r.commit("fix(gateway): keep the Host header")
	r.git("tag", "dotnet-compiler-10.0.0-rc.1.26357.1")
	output, summary := filepath.Join(temp, "output"), filepath.Join(temp, "summary")
	out, ok := runStep(t, releaseWorkflow, r.dir, workflowStep(t, releaseWorkflow, "The version due, or none"),
		"SHA="+sha, "RUNNER_TEMP="+temp, "GITHUB_OUTPUT="+output, "GITHUB_STEP_SUMMARY="+summary)
	if !ok {
		t.Fatalf("the step fails:\n%s", out)
	}
	if got, want := string(readBack(t, output)), "version=0.1.1\ntag=v0.1.1\nprevious=v0.1.0\ntagged=false\n"; got != want {
		t.Errorf("the job has the outputs %q, want %q", got, want)
	}
	if got := string(readBack(t, summary)); !strings.Contains(got, "release 0.1.1: a fix, performance or dependency change since v0.1.0") {
		t.Errorf("the summary says %q", got)
	}
}

// TestRequiredCheckStep: the one required check passes only when every job
// before it passed.
func TestRequiredCheckStep(t *testing.T) {
	script := workflowStep(t, prWorkflow, "ci, unit, console and integration passed")
	for results, passes := range map[string]bool{
		"success success success success": true,
		"success success success failure": false,
		"failure skipped skipped skipped": false,
		"success skipped skipped skipped": false,
	} {
		if out, ok := runStep(t, prWorkflow, t.TempDir(), script, "RESULTS="+results); ok != passes {
			t.Errorf("after %q the check passes: %v, want %v:\n%s", results, ok, passes, out)
		}
	}
}

// TestTagStep: the tag job pushes the annotated tags of the product and of
// a due Go PDK on the released commit, a later attempt only what is
// missing, and none once the decision of the version job no longer holds.
func TestTagStep(t *testing.T) {
	script := workflowStep(t, releaseWorkflow, "The annotated tags as GitHub Actions, unless an earlier attempt pushed them")
	for name, c := range map[string]struct {
		now, tagged, goTag string
		want               []string
		ok                 bool
		says               string
	}{
		"a release with a due Go PDK":         {"0.2.0", "false", "sdk/go/v1.0.0", []string{"sdk/go/v1.0.0 Ruralz Go PDK 1.0.0", "v0.2.0 Ruralz 0.2.0"}, true, "created sdk/go/v1.0.0 on "},
		"a release without one":               {"0.2.0", "false", "", []string{"v0.2.0 Ruralz 0.2.0"}, true, "the version of the Go PDK is published already"},
		"a rerun that lacks the Go PDK's":     {"0.2.0", "true", "sdk/go/v1.0.0", []string{"sdk/go/v1.0.0 Ruralz Go PDK 1.0.0"}, true, "v0.2.0 already names "},
		"a rerun after both":                  {"0.2.0", "true", "", nil, true, "v0.2.0 already names "},
		"a later release contains the commit": {"", "false", "sdk/go/v1.0.0", nil, false, "::error title=Release changed::the version job decided 0.2.0, but the tags now give ''"},
	} {
		t.Run(name, func(t *testing.T) {
			origin, clone := filepath.Join(t.TempDir(), "origin.git"), filepath.Join(t.TempDir(), "clone")
			for _, dir := range []string{origin, clone} {
				if err := os.MkdirAll(dir, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			gitIn(t, origin, "init", "--quiet", "--bare")
			gitIn(t, clone, "init", "--quiet")
			gitIn(t, clone, "remote", "add", "origin", origin)
			writeFile(t, filepath.Join(clone, "f"), "")
			gitIn(t, clone, "add", "f")
			gitIn(t, clone, "commit", "--quiet", "-m", "feat: x")
			sha := strings.TrimSpace(gitIn(t, clone, "rev-parse", "HEAD"))
			out, ok := runStep(t, releaseWorkflow, clone, script, "SHA="+sha, "VERSION=0.2.0", "TAG=v0.2.0", "NOW="+c.now, "TAGGED="+c.tagged, "GO_PDK_TAG="+c.goTag, "GH_TOKEN=secret")
			if ok != c.ok || !strings.Contains(out, c.says) {
				t.Errorf("succeeds %v, want %v with %q:\n%s", ok, c.ok, c.says, out)
			}
			if strings.Contains(out, "secret") {
				t.Errorf("the output holds the token:\n%s", out)
			}
			var got []string
			for _, line := range strings.Split(strings.TrimSpace(gitIn(t, origin, "for-each-ref", "--format=%(objecttype) %(*objectname) %(taggername) %(refname:strip=2) %(contents:subject)", "refs/tags")), "\n") {
				if line != "" {
					got = append(got, strings.TrimPrefix(line, "tag "+sha+" github-actions[bot] "))
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("origin has the tags %q, want %q, annotated by GitHub Actions on the commit", got, c.want)
			}
		})
	}
}

// TestArtifactsStep: the package job hands the attest jobs every archive,
// each image with its digest and SBOM, and the chart with its archive and
// digest, as release-manifest.json records them.
func TestArtifactsStep(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	fx := newFixture(t, "0.2.0")
	m := fx.release(t)
	dir, output := t.TempDir(), filepath.Join(t.TempDir(), "output")
	writeFile(t, filepath.Join(dir, "dist", "release", manifestName), string(readBack(t, filepath.Join(fx.out, manifestName))))
	writeFile(t, output, "")
	if out, ok := runStep(t, releaseBuildWorkflow, dir, workflowStep(t, releaseBuildWorkflow, "The archives, the images and the chart to attest"), "GITHUB_OUTPUT="+output); !ok {
		t.Fatalf("the step fails:\n%s", out)
	}
	type subject struct {
		Name       string `json:"name,omitempty"`
		Repository string `json:"repository"`
		Digest     string `json:"digest"`
		SBOM       string `json:"sbom,omitempty"`
	}
	var archives []string
	for _, a := range m.Archives {
		archives = append(archives, a.Name)
	}
	var images []subject
	for _, img := range m.Images {
		images = append(images, subject{Repository: img.Repository, Digest: img.Digest, SBOM: img.SBOM})
	}
	want := "archives=" + string(mustJSON(t, archives)) + "\nimages=" + string(mustJSON(t, images)) +
		"\nchart=" + string(mustJSON(t, subject{Name: "ruralz-0.2.0.tgz", Repository: chartRepository, Digest: m.Chart.Digest})) + "\n"
	if got := string(readBack(t, output)); got != want {
		t.Errorf("outputs\n%swant\n%s", got, want)
	}
}

// TestDraftStep: the publish job drafts the release with every file, starts
// a failed attempt's draft again, and leaves a published release alone,
// provided this run built the images and the chart it records.
func TestDraftStep(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	script := workflowStep(t, releaseWorkflow, "Draft release with every file of the release directory")
	manifest := func(digests ...string) string {
		var images []string
		for i, name := range []string{"ruralzd", "ruralz-control", "charts/ruralz"} {
			images = append(images, `{"repository":"ghcr.io/ravindu-rev/`+name+`","digest":"`+digests[i]+`","tags":[]}`)
		}
		return `{"images":[` + strings.Join(images[:2], ",") + `],"chart":` + images[2] + "}\n"
	}
	create := []string{
		"release create v0.2.0 --draft --verify-tag --latest=false --title Ruralz 0.2.0 --notes-file RELEASE/NOTES.md",
		"release upload v0.2.0 RELEASE/NOTES.md RELEASE/release-manifest.json",
	}
	const view = "release view v0.2.0 --json isDraft --jq if .isDraft then \"draft\" else \"published\" end"
	for name, c := range map[string]struct {
		state, published string
		want             []string
		ok, done         bool
		says             string
	}{
		"no release": {"", "", append([]string{view}, create...), true, false, ""},
		"a draft":    {"draft", "", append([]string{view, "release delete v0.2.0 --yes"}, create...), true, false, ""},
		"published": {
			"published", manifest("sha256:a", "sha256:b", "sha256:d"),
			[]string{view, "release download v0.2.0 --pattern release-manifest.json --dir PUBLISHED"},
			true, true, "v0.2.0 is published already: a re-run only tags the images and the chart",
		},
		"published with another image": {
			"published", manifest("sha256:a", "sha256:c", "sha256:d"),
			[]string{view, "release download v0.2.0 --pattern release-manifest.json --dir PUBLISHED"},
			false, false, "::error title=Artifacts differ::v0.2.0 is published with ",
		},
		"published with another chart": {
			"published", manifest("sha256:a", "sha256:b", "sha256:c"),
			[]string{view, "release download v0.2.0 --pattern release-manifest.json --dir PUBLISHED"},
			false, false, `{"repository":"ghcr.io/ravindu-rev/charts/ruralz","digest":"sha256:c"}] in the registry, but this run built `,
		},
	} {
		t.Run(name, func(t *testing.T) {
			temp := t.TempDir()
			writeFile(t, filepath.Join(temp, "release", "release-manifest.json"), manifest("sha256:a", "sha256:b", "sha256:d"))
			writeFile(t, filepath.Join(temp, "release", "NOTES.md"), "notes\n")
			standIn(t, "gh", `line=${*//$RUNNER_TEMP\/release/RELEASE}
echo "${line//$RUNNER_TEMP\/published/PUBLISHED}" >>"$RUNNER_TEMP/log"
case "$2" in
view) [[ -n "$STATE" ]] && echo "$STATE" ;;
download) mkdir -p "${*: -1}" && printf '%s' "$PUBLISHED_MANIFEST" >"${*: -1}/release-manifest.json" ;;
esac
`)
			env := filepath.Join(temp, "env")
			writeFile(t, env, "")
			out, ok := runStep(t, releaseWorkflow, temp, script, "TAG=v0.2.0", "VERSION=0.2.0", "RUNNER_TEMP="+temp, "GITHUB_ENV="+env, "STATE="+c.state, "PUBLISHED_MANIFEST="+c.published)
			if ok != c.ok || !strings.Contains(out, c.says) {
				t.Errorf("succeeds %v, want %v with %q:\n%s", ok, c.ok, c.says, out)
			}
			if got := strings.Split(strings.TrimSpace(string(readBack(t, filepath.Join(temp, "log")))), "\n"); !slices.Equal(got, c.want) {
				t.Errorf("gh ran\n\t%s\nwant\n\t%s", strings.Join(got, "\n\t"), strings.Join(c.want, "\n\t"))
			}
			if done := string(readBack(t, env)) == "PUBLISHED=true\n"; done != c.done {
				t.Errorf("the run goes on as published: %v, want %v", done, c.done)
			}
		})
	}
}
