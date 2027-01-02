// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// makeFixture is a small repository with the real Makefile, whose recipes
// run stand-ins for go, cargo, docker, cosign, syft, scorecard, node, npm, pnpm
// and dotnet that log their command lines. One whose command line holds the
// variable FAIL fails. The machine is a Linux one, or the one that the variable
// UNAME names.
type makeFixture struct {
	t *testing.T
	// root is the repository, at commit, and bin the stand-ins' directory;
	// path is the PATH of the recipes, that directory first.
	root, commit, bin, path string
}

// newMakeFixture creates the repository. The recipes find the stand-ins
// before the machine's tools.
func newMakeFixture(t *testing.T) *makeFixture {
	t.Helper()
	f := &makeFixture{t: t, root: filepath.Join(t.TempDir(), "repo"), bin: t.TempDir()}
	f.path = f.bin + string(os.PathListSeparator) + os.Getenv("PATH")
	for _, tool := range []string{"awk", "bash", "git", "make", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	for _, tool := range []string{"go", "cargo", "docker"} {
		f.standIn(tool)
	}
	uname := filepath.Join(f.bin, "uname")
	writeFile(t, uname, "#!/bin/sh\necho \"${UNAME:-Linux}\"\n")
	if err := os.Chmod(uname, 0o700); err != nil { //nolint:gosec // The stand-in must be executable.
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.root, "Makefile"), readRepo(t, "Makefile")+f.console())
	writeFile(t, filepath.Join(f.root, ".gitignore"), "/dist/\n/bin/\n/log\n/dotnet-env\n/sdk/typescript/dist/\n/sdk/dotnet/bin/\n")
	writeFile(t, filepath.Join(f.root, "LICENSE"), "license\n")
	writeFile(t, filepath.Join(f.root, "go.mod"), "module m\n")
	writeFile(t, filepath.Join(f.root, "go.sum"), "")
	writeFile(t, filepath.Join(f.root, "sdk", "go", "go.mod"), "module m\n")
	writeFile(t, filepath.Join(f.root, "sdk", "rust", "Cargo.toml"), "[package]\n")
	writeFile(t, filepath.Join(f.root, "sdk", "typescript", "package.json"), "{}\n")
	writeFile(t, filepath.Join(f.root, "sdk", "typescript", "engine", "wasi-sdk-version"), "35.0\n")
	writeFile(t, filepath.Join(f.root, "sdk", "dotnet", "global.json"), "{}\n")
	writeFile(t, filepath.Join(f.root, "sdk", "dotnet", "build", "Ruralz.Pdk.targets"), "<Project />\n")
	writeFile(t, filepath.Join(f.root, filepath.FromSlash(filtersDir), "Cargo.toml"), "[workspace]\n")
	// deploy/grafana, and its committed copy in the Helm chart.
	for _, dir := range []string{"deploy/grafana", chartSource + "/files/grafana"} {
		writeFile(t, filepath.Join(f.root, filepath.FromSlash(dir), "dashboards", "nodes.json"), "{}\n")
		writeFile(t, filepath.Join(f.root, filepath.FromSlash(dir), "rules", "nodes.rules.yaml"), "groups: []\n")
	}
	// make installs the pinned tools of bin/ through this script, npm with
	// node.
	writeFile(t, filepath.Join(f.root, "scripts", "install-tools.sh"), `mkdir -p bin
for tool; do
	case "$tool" in
	node) names="node npm" ;;
	wasi-sdk) names="wasi-sdk/bin/clang" ;;
	nuget-packages | dotnet-wasi-sdk) names="$tool/go.mod" ;;
	*) names=$tool ;;
	esac
	for name in $names; do mkdir -p "$(dirname "bin/$name")"; cp "`+filepath.Join(f.bin, "go")+`" "bin/$name"; done
done
`)
	writeFile(t, filepath.Join(f.root, "internal", "console", "dist", "index.html"), "placeholder\n")
	gitIn(t, f.root, "init", "--quiet")
	f.commitAll()
	return f
}

// console is a make console that stands in for the build of Ruralz
// Console, after which it fails when FAIL says so: the last recipe of a
// target is the one make runs, with the prerequisites of all.
func (*makeFixture) console() string {
	return "\n.PHONY: console\nconsole:\n\techo 'make console' >>log\n\techo built >internal/console/dist/index.html\n\t[[ \"$${FAIL:-}\" != 'make console' ]]\n"
}

// commitAll commits the repository's files.
func (f *makeFixture) commitAll() {
	f.t.Helper()
	gitIn(f.t, f.root, "add", "-A")
	gitIn(f.t, f.root, "commit", "--quiet", "-m", "feat: fixture")
	f.commit = strings.TrimSpace(gitIn(f.t, f.root, "rev-parse", "HEAD"))
}

// standIn writes a tool that logs its command line, except go run's own
// directory, and writes what the recipes read from the real one.
func (f *makeFixture) standIn(tool string) {
	f.t.Helper()
	path := filepath.Join(f.bin, tool)
	writeFile(f.t, path, `#!/usr/bin/env bash
set -eu
tool=$(basename "$0")
line="$tool $*"
line=${line//$ROOT\//}
last=; dir=; out=; target=; notices=; pack=
args=("$@")
for ((i = 0; i < $#; i++)); do
	case "${args[i]}" in
	-notices) notices=${args[i + 1]} ;;
	-dir) dir=${args[i + 1]} ;;
	-o | -out | --output) out=${args[i + 1]} ;;
	--target-dir) target=${args[i + 1]} ;;
	--pack-destination) pack=${args[i + 1]} ;;
	cyclonedx-json@1.7=*) last=${args[i]#*=} ;;
	esac
done
case "$line" in
"docker info"* | "docker buildx version"* | "docker buildx inspect"*) exit "${NO_DOCKER:-0}" ;;
"go build -C "*) cp "${args[2]}/go.mod" "$out" ;;
"go list "*)
	some=some_test.go
	[[ "$line" != *" integration,"* ]] || { some="$some some_integration_test.go"; echo "m/only [] [only_test.go]"; echo "m/test/integration/suite [suite_test.go] []"; }
	echo "m/some [$some] []"; echo "m/none [none_test.go] []"
	[[ -z "${FAIL:-}" || "$line" != *"$FAIL"* ]]
	exit ;;
"go test "*) [[ -z "${RURALZ_TEST_RELEASED_DIR:-}" ]] || line="$line with ${RURALZ_TEST_RELEASED_DIR#"$ROOT"/}" ;;
"go build "*) mkdir -p "$(dirname "$out")"; echo "$(git status --porcelain)" >"$out"; line="go build ${GOOS:-}/${GOARCH:-} ${args[$# - 1]} -o ${out#"$ROOT"/}" ;;
"go run ./internal/tool/releasekit image "*) echo "sha256:$(basename "$dir")" ;;
"go run ./internal/tool/releasekit chart "*) mkdir -p "$out"; echo layout >"$out/index.json"; echo sha256:chart ;;
"go run ./internal/tool/releasekit push-chart "*) echo ghcr.io/ravindu-rev/charts/ruralz@sha256:chart ;;
"go run ./internal/tool/releasekit package "*) mkdir -p "$out"; echo a >"$out/a.tar.gz"; echo z >"$out/z.zip" ;;
"go run ./internal/tool/releasekit checksums "*) cd "$dir" && sha256sum a.tar.gz z.zip >SHA256SUMS ;;
"go run ./internal/tool/releasekit compiler-copy "*) mkdir -p "$out"; echo sums >"$out/SHA256SUMS" ;;
"go run ./internal/tool/releasekit pack-nuget "*) mkdir -p "$out"; echo p >"$out/Ruralz.Pdk.0.1.0.nupkg" ;;
"go run ./internal/tool/releasekit pdk-package "*) mkdir -p "$out"; echo c >"$out/ruralz-pdk-1.0.0.crate"; echo n >"$out/ruralz-pdk-1.0.0.tgz"; echo p >"$out/Ruralz.Pdk.0.1.0.nupkg" ;;
"scorecard "*) [[ -n "${NO_RESULT:-}" ]] || echo '{}' >"$out" ;;
"cargo metadata "*) echo '{}' ;;
"go run ./internal/tool/depgate "*)
	[[ "$line" != *" -cargo - "* ]] || cat >/dev/null
	[[ -z "$notices" ]] || { mkdir -p "$notices"; echo notice >"$notices/NOTICE"; echo texts >"$notices/THIRD_PARTY_LICENSES"; } ;;
"cargo package "*) mkdir -p "$target/package"; echo c >"$target/package/ruralz-pdk-1.0.0.crate" ;;
"cargo fetch "*) line="$line in ${PWD#"$ROOT"/}" ;;
"cargo clippy "* | "cargo build "*)
	line="$line in ${PWD#"$ROOT"/}"
	[[ -z "${CC_wasm32_unknown_unknown:-}" ]] || line="$line by ${CC_wasm32_unknown_unknown#"$ROOT"/} and ${AR_wasm32_unknown_unknown#"$ROOT"/}"
	release="$target/wasm32-unknown-unknown/release"; mkdir -p "$release"; echo engine >"$release/engine.wasm"; chmod 755 "$release/engine.wasm" ;;
"pnpm --dir sdk/typescript exec tsc") mkdir -p "$ROOT/sdk/typescript/dist"; echo js >"$ROOT/sdk/typescript/dist/index.js" ;;
"npm pack "*) echo n >"$pack/ruralz-pdk-1.0.0.tgz"; line="$line in ${PWD#"$ROOT"/}" ;;
"node --test") line="$line in ${PWD#"$ROOT"/}" ;;
"dotnet "*)
	line="$line in ${PWD#"$ROOT"/}"
	[[ "$line" != "dotnet publish "* ]] || { mkdir -p bin; echo module >bin/package-test.wasm; }
	env | grep -E '^(DOTNET|NUGET|WASI)_' | sort >>"$ROOT/dotnet-env" ;;
"pnpm "*) echo '{}' ;;
esac
[[ -z "$last" ]] || echo '{}' >"$last"
echo "$line" >>"$ROOT/log"
[[ -z "${FAIL:-}" || "$line" != *"$FAIL"* ]]
`)
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // The stand-in must be executable.
		f.t.Fatal(err)
	}
}

// make runs make with the inputs of release-build.yml in its environment
// and returns the commands the recipes ran and the output.
func (f *makeFixture) make(ok bool, env []string, args ...string) (commands []string, output string) {
	f.t.Helper()
	log := filepath.Join(f.root, "log")
	if err := os.RemoveAll(log); err != nil {
		f.t.Fatal(err)
	}
	cmd := exec.CommandContext(f.t.Context(), "make", args...) //nolint:gosec // The system's make on the repository's Makefile.
	cmd.Dir = f.root
	cmd.Env = append([]string{"PATH=" + f.path, "HOME=" + f.t.TempDir(), "TMPDIR=" + f.t.TempDir(), "ROOT=" + f.root, "VERSION=0.2.0", "COMMIT=" + f.commit}, env...)
	out, err := cmd.CombinedOutput()
	if ok != (err == nil) {
		f.t.Fatalf("make %q: %v\n%s", args, err, out)
	}
	if _, err := os.Stat(log); err == nil {
		commands = strings.Split(strings.TrimSpace(string(readBack(f.t, log))), "\n")
	}
	return commands, string(out)
}

// notBuilds returns the commands without the builds of the Go binaries.
func notBuilds(commands []string) []string {
	return slices.DeleteFunc(slices.Clone(commands), func(c string) bool { return strings.HasPrefix(c, "go build ") })
}

// wantCommands compares the commands of a recipe, in order.
func wantCommands(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("commands\n\t%s\nwant\n\t%s", strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

// TestMakefileNamesTheArtifacts holds the Makefile's images, platforms,
// chart, PDKs and measured repository to the artifact tables.
func TestMakefileNamesTheArtifacts(t *testing.T) {
	makefile := readRepo(t, "Makefile")
	var images []string
	for _, s := range imageSpecs() {
		images = append(images, s.Name)
	}
	for name, want := range map[string]string{
		"IMAGES": strings.Join(images, " "), "IMAGE_REGISTRY": imageRegistry, "IMAGE_PLATFORMS": strings.Join(imagePlatforms(), " "),
		"CHART": chartSource, "GO_PDK": goPDKDir, "RUST_PDK": rustPDKDir, "TS_PDK": typeScriptPDKDir, "CS_PDK": csharpPDKDir, "SCORECARD_REPO": strings.TrimPrefix(repoURL, "https://"),
	} {
		m := regexp.MustCompile(`(?m)^` + name + ` := (.*)$`).FindStringSubmatch(makefile)
		if m == nil || m[1] != want {
			t.Errorf("Makefile: %s is %q, want %q", name, m, want)
		}
	}
	if repoURL != "https://"+scorecardRepo {
		t.Errorf("the OpenSSF Scorecard measures %s, but the notes link to %s", scorecardRepo, repoURL)
	}
}

// TestMakeReleaseImage: the image part builds the binary of every artifact,
// those that only an image carries included, writes the notices once the
// gates pass and builds each image into its layout, without BuildKit's
// cache, whose layers keep the time of an earlier commit's build. A release
// also pushes each by digest, reads it back and signs it, once every image
// is pushed; without Docker a dry run records no image and a release fails.
func TestMakeReleaseImage(t *testing.T) {
	f := newMakeFixture(t)
	epoch := strings.TrimSpace(gitIn(t, f.root, "log", "-1", "--format=%ct"))
	build := func(image, more string) string {
		return "docker buildx build --no-cache --file deploy/container/Dockerfile --target " + image + " --platform linux/amd64,linux/arm64 --provenance=false --sbom=false" +
			" --build-arg SOURCE_DATE_EPOCH=" + epoch + " --build-arg VERSION=0.2.0 --build-arg COMMIT=" + f.commit +
			" --metadata-file dist/image-metadata/" + image + ".json --output type=oci,dest=dist/image/" + image + ",tar=false,rewrite-timestamp=true" + more + " ."
	}
	push := func(image string) string {
		return " --output type=image,name=ghcr.io/ravindu-rev/" + image + ",push-by-digest=true,name-canonical=true,push=true,oci-mediatypes=true,rewrite-timestamp=true"
	}
	const notices = "go run ./internal/tool/depgate -notices dist/notices"
	t.Run("dry run", func(t *testing.T) {
		got, out := f.make(true, nil, "release-dry-run", "RELEASE_PART=image")
		wantCommands(t, notBuilds(got), []string{
			notices,
			build("ruralzd", ""), "go run ./internal/tool/releasekit image -dir dist/image/ruralzd",
			build("ruralz-control", ""), "go run ./internal/tool/releasekit image -dir dist/image/ruralz-control",
		})
		if !strings.Contains(out, "image: built ghcr.io/ravindu-rev/ruralz-control@sha256:ruralz-control\n") {
			t.Errorf("output %s", out)
		}
		var built, want []string
		for _, c := range got {
			if strings.HasPrefix(c, "go build ") {
				built = append(built, strings.TrimPrefix(c, "go build "))
			}
		}
		for _, a := range slices.Concat(artifacts(), imageArtifacts()) {
			want = append(want, a.OS+"/"+a.Arch+" ./cmd/"+a.Binary+" -o dist/"+a.distDir()+"/"+a.executable())
		}
		slices.Sort(built)
		slices.Sort(want)
		wantCommands(t, built, want)
	})
	t.Run("release", func(t *testing.T) {
		got, _ := f.make(true, nil, "release", "RELEASE_PART=image")
		image := func(name string) []string {
			return []string{
				build(name, push(name)),
				"go run ./internal/tool/releasekit image -dir dist/image/" + name + " -metadata dist/image-metadata/" + name + ".json",
				"docker buildx imagetools inspect ghcr.io/ravindu-rev/" + name + "@sha256:" + name,
			}
		}
		wantCommands(t, notBuilds(got), slices.Concat([]string{notices}, image("ruralzd"), image("ruralz-control"), []string{
			"cosign sign --yes ghcr.io/ravindu-rev/ruralzd@sha256:ruralzd",
			"cosign sign --yes ghcr.io/ravindu-rev/ruralz-control@sha256:ruralz-control",
		}))
	})
	t.Run("without Docker", func(t *testing.T) {
		got, out := f.make(true, []string{"NO_DOCKER=1"}, "release-dry-run", "RELEASE_PART=image")
		wantCommands(t, notBuilds(got), []string{notices})
		if _, err := os.Stat(filepath.Join(f.root, "dist", "image")); err == nil || !strings.Contains(out, "release-dry-run: skip the images") {
			t.Errorf("a dry run without Docker leaves dist/image, or does not say it skips: %s", out)
		}
		if _, out := f.make(false, []string{"NO_DOCKER=1"}, "release", "RELEASE_PART=image"); !strings.Contains(out, "release: no Docker daemon or buildx") {
			t.Errorf("a release without Docker: %s", out)
		}
	})
}

// TestMakeReleaseConsole: once Ruralz Console exists, the release builds it
// before ruralz-control and gives depgate the packages the pinned pnpm of
// bin/ reports. It fails before the binaries when the Console does not
// build or pnpm cannot list its packages. The build Ruralz Console leaves
// in the checkout does not mark the binaries as modified, while any other
// change does, and the placeholder is back afterwards.
func TestMakeReleaseConsole(t *testing.T) {
	f := newMakeFixture(t)
	index := filepath.Join(f.root, "internal", "console", "dist", "index.html")
	image := []string{"release-dry-run", "RELEASE_PART=image"}
	docker := []string{"NO_DOCKER=1"}
	if got, _ := f.make(true, docker, image...); slices.Contains(got, "make console") {
		t.Errorf("without console/: %q", got)
	}
	writeFile(t, filepath.Join(f.root, "console", "package.json"), "{}\n")
	f.commitAll()

	got, _ := f.make(true, docker, image...)
	wantCommands(t, notBuilds(got), []string{
		"make console", "pnpm --dir console licenses list --prod --json",
		"go run ./internal/tool/depgate -notices dist/notices -pnpm dist/console-licenses.json",
	})
	if len(got) < 3 || !strings.HasPrefix(got[2], "go build ") {
		t.Errorf("the binaries are not built right after Ruralz Console: %q", got)
	}
	built := filepath.Join(f.root, "dist", "linux_amd64", "ruralz-control")
	if status := strings.TrimSpace(string(readBack(t, built))); status != "" {
		t.Errorf("the build sees a modified checkout: %s", status)
	}
	if text := string(readBack(t, index)); text != "placeholder\n" {
		t.Errorf("index.html is %q after the build", text)
	}
	if status := gitIn(t, f.root, "status", "--porcelain"); status != "" {
		t.Errorf("the release leaves the checkout modified: %s", status)
	}

	writeFile(t, filepath.Join(f.root, "sdk", "rust", "Cargo.toml"), "[package]\n# Changed.\n")
	f.make(true, docker, image...)
	if status := strings.TrimSpace(string(readBack(t, built))); status != "M sdk/rust/Cargo.toml" {
		t.Errorf("the build sees %q, want the changed file alone", status)
	}

	for _, tt := range []struct {
		name, fail string
		want       []string
	}{
		{"a Console that does not build", "make console", []string{"make console"}},
		{"packages pnpm cannot list", "pnpm", []string{"make console", "pnpm --dir console licenses list --prod --json"}},
	} {
		got, _ := f.make(false, append([]string{"FAIL=" + tt.fail}, docker...), image...)
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: commands %q, want %q", tt.name, got, tt.want)
		}
		if text := string(readBack(t, index)); text != "placeholder\n" {
			t.Errorf("%s: index.html is %q afterwards", tt.name, text)
		}
	}
}

// TestMakeReleaseChart: the chart part packages the chart into its layout. A
// release also pushes it by digest and signs that digest, which it does not
// when the push fails.
func TestMakeReleaseChart(t *testing.T) {
	f := newMakeFixture(t)
	pack := "go run ./internal/tool/releasekit chart -version 0.2.0 -commit " + f.commit + " -out dist/chart"
	const push = "go run ./internal/tool/releasekit push-chart -chart dist/chart"
	stale := filepath.Join(f.root, "dist", "chart", "stale")
	writeFile(t, stale, "an earlier build\n")
	got, out := f.make(true, nil, "release-dry-run", "RELEASE_PART=chart")
	wantCommands(t, got, []string{pack})
	if !strings.Contains(out, "chart: packaged deploy/helm 0.2.0 as sha256:chart\n") {
		t.Errorf("output %s", out)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("the chart is packaged into the layout of an earlier build")
	}
	got, out = f.make(true, nil, "release", "RELEASE_PART=chart")
	wantCommands(t, got, []string{pack, push, "cosign sign --yes ghcr.io/ravindu-rev/charts/ruralz@sha256:chart"})
	if !strings.Contains(out, "chart: pushed ghcr.io/ravindu-rev/charts/ruralz@sha256:chart untagged\n") {
		t.Errorf("output %s", out)
	}
	got, _ = f.make(false, []string{"FAIL=push-chart"}, "release", "RELEASE_PART=chart")
	wantCommands(t, got, []string{pack, push})
	got, _ = f.make(false, []string{"FAIL=releasekit chart"}, "release", "RELEASE_PART=chart")
	wantCommands(t, got, []string{pack})
}

// TestMakeReleaseScorecard: with a token the scorecard part runs every check
// of the pinned Scorecard on the repository and lets releasekit judge what it
// wrote, whatever its exit status: a single check without a result fails it.
// The result of an earlier build never stands in for one that Scorecard did
// not write. Without a token a dry run skips the part and a release fails.
func TestMakeReleaseScorecard(t *testing.T) {
	f := newMakeFixture(t)
	const (
		measure = "scorecard --repo=github.com/ravindu-rev/ruralz --format=json --show-details --output dist/scorecard/scorecard.json"
		judge   = "go run ./internal/tool/releasekit scorecard -result dist/scorecard/scorecard.json"
		part    = "RELEASE_PART=scorecard"
	)
	result := filepath.Join(f.root, "dist", "scorecard", scorecardName)
	for _, target := range []string{"release-dry-run", "release"} {
		for _, token := range []string{"GH_TOKEN=t", "GITHUB_TOKEN=t"} {
			got, _ := f.make(true, []string{token}, target, part)
			wantCommands(t, got, []string{measure, judge})
			if _, err := os.Stat(result); err != nil {
				t.Errorf("%s with %s: %v", target, token, err)
			}
		}
	}
	got, out := f.make(true, []string{"GH_TOKEN=t", "FAIL=scorecard --repo"}, "release", part)
	wantCommands(t, got, []string{measure, judge})
	if !strings.Contains(out, "scorecard: exit status 1\n") {
		t.Errorf("a failure of Scorecard goes unsaid: %s", out)
	}
	got, _ = f.make(false, []string{"GH_TOKEN=t", "FAIL=releasekit scorecard"}, "release", part)
	wantCommands(t, got, []string{measure, judge})

	f.make(true, []string{"GH_TOKEN=t", "NO_RESULT=1"}, "release", part)
	if _, err := os.Stat(result); !os.IsNotExist(err) {
		t.Errorf("releasekit judged the result of an earlier build: %v", err)
	}
	f.make(true, []string{"GH_TOKEN=t"}, "release-dry-run", part)
	if got, out := f.make(true, nil, "release-dry-run", part); len(got) != 0 || !strings.Contains(out, "release-dry-run: skip the OpenSSF Scorecard: no GH_TOKEN") {
		t.Errorf("a dry run without a token ran %q: %s", got, out)
	}
	if _, err := os.Stat(result); !os.IsNotExist(err) {
		t.Errorf("a dry run that measured nothing leaves the result of an earlier one: %v", err)
	}
	if got, out := f.make(false, nil, "release", part); len(got) != 0 || !strings.Contains(out, "release: no GH_TOKEN: the release measures its repository") {
		t.Errorf("a release without a token ran %q: %s", got, out)
	}
}

// TestMakeReleaseParts: without a part every one runs, in the order in
// which each finds what the others wrote.
func TestMakeReleaseParts(t *testing.T) {
	f := newMakeFixture(t)
	got, _ := f.make(true, []string{"NO_DOCKER=1", "GH_TOKEN=t"}, "release-dry-run")
	var steps []string
	for _, c := range got {
		if command, ok := strings.CutPrefix(c, "go run ./internal/tool/"); ok && !regexp.MustCompile(`depgate -(gomod|cargo|nuget)`).MatchString(c) {
			steps = append(steps, strings.Join(strings.Fields(command)[:2], " "))
		}
	}
	wantCommands(t, steps, []string{
		"depgate -notices", "releasekit chart", "releasekit scorecard", "releasekit package", "releasekit notes", "releasekit checksums", "releasekit verify",
		"releasekit pack-nuget", "releasekit pdk-package",
	})
}

// TestMakeReleasePackage: the package part packages, scans every archive
// and each platform of every image, writes the notes and checksums and
// audits with the pinned Helm; a release signs SHA256SUMS and audits again.
// Without image layouts nothing is said of images, and without an OpenSSF
// Scorecard result nothing of one.
func TestMakeReleasePackage(t *testing.T) {
	f := newMakeFixture(t)
	const (
		kit      = "go run ./internal/tool/releasekit "
		manifest = "dist/release/release-manifest.json"
	)
	pack := kit + "package -dist dist -notices dist/notices -chart dist/chart -out dist/release -version 0.2.0 -commit " + f.commit
	archives := []string{
		"syft scan file:dist/release/a.tar.gz -q -o cyclonedx-json@1.7=dist/release/a.tar.gz.cdx.json",
		"syft scan file:dist/release/z.zip -q -o cyclonedx-json@1.7=dist/release/z.zip.cdx.json",
	}
	rest := []string{
		kit + "notes -version 0.2.0 -from v0.1.0 -to v0.2.0 -manifest " + manifest + " -out dist/release/NOTES.md",
		kit + "checksums -dir dist/release",
	}
	const audit = kit + "verify -manifest " + manifest + " -dist dist -notices dist/notices -helm bin/helm"
	env := []string{"NOTES_FROM=v0.1.0", "NOTES_TO=v0.2.0"}
	got, _ := f.make(true, env, "release-dry-run", "RELEASE_PART=package")
	wantCommands(t, got, slices.Concat([]string{pack}, archives, rest, []string{audit}))
	if _, err := os.Stat(filepath.Join(f.root, "bin", "helm")); err != nil {
		t.Errorf("the audit runs before its Helm is installed: %v", err)
	}

	var scans []string
	for _, image := range []string{"ruralzd", "ruralz-control"} {
		if err := os.MkdirAll(filepath.Join(f.root, "dist", "image", image), 0o750); err != nil {
			t.Fatal(err)
		}
		for _, arch := range []string{"amd64", "arm64"} {
			scans = append(scans, "syft scan oci-dir:dist/image/"+image+" --platform linux/"+arch+" -q -o cyclonedx-json@1.7=dist/sbom/"+image+"/linux_"+arch+".cdx.json")
		}
	}
	const verify = audit + " -image dist/image"
	writeFile(t, filepath.Join(f.root, "dist", "scorecard", scorecardName), "{}\n")
	got, _ = f.make(true, env, "release", "RELEASE_PART=package")
	wantCommands(t, got, slices.Concat([]string{pack + " -image dist/image -scorecard dist/scorecard/scorecard.json"}, archives, scans,
		[]string{kit + "sbom -manifest " + manifest + " -scans dist/sbom"}, rest, []string{
			verify, "cosign sign-blob --yes --bundle dist/release/SHA256SUMS.sigstore.json dist/release/SHA256SUMS", verify,
		}))
}

// pdkMetadata is the cargo command that lists what the Rust PDK ships, and
// engineMetadata the one that lists what the engine of the TypeScript PDK
// does.
const (
	pdkMetadata    = "cargo metadata --locked --format-version 1 --all-features --filter-platform wasm32-unknown-unknown --filter-platform wasm32v1-none"
	engineMetadata = "cargo metadata --locked --format-version 1 --filter-platform wasm32-unknown-unknown"
)

// inPipeOrder puts each cargo command that writes a pipe before the depgate
// that reads it, as the two log in either order.
func inPipeOrder(commands []string) []string {
	for i := 1; i < len(commands); i++ {
		reader := commands[i-1]
		if !strings.Contains(reader, "depgate -cargo -") {
			continue
		}
		if ofEngine := strings.Contains(reader, " -npm "); commands[i] == pdkMetadata && !ofEngine || commands[i] == engineMetadata && ofEngine {
			commands[i-1], commands[i] = commands[i], reader
		}
	}
	return commands
}

// buildPDKTypeScript are the commands of make pdk-typescript.
func buildPDKTypeScript() []string {
	const by = " in sdk/typescript/engine by bin/wasi-sdk/bin/clang and bin/wasi-sdk/bin/llvm-ar"
	return []string{
		"pnpm --dir sdk/typescript install --frozen-lockfile",
		"pnpm --dir sdk/typescript exec prettier --config .prettierrc.json --check . ../../test/conformance/plugin/testdata/typescript ../../internal/cli/plugin/typescript/bundle.mjs",
		"cargo clippy --locked --release --target-dir dist/engine -- -D warnings" + by,
		"cargo build --locked --release --target-dir dist/engine" + by,
		"pnpm --dir sdk/typescript exec tsc",
		"node --test in sdk/typescript",
	}
}

// buildPDKDotnet are the commands of make pdk-dotnet.
func buildPDKDotnet() []string {
	const (
		white   = " --folder --verify-no-changes --exclude bin in sdk/dotnet"
		release = " --configuration Release --disable-build-servers"
	)
	return []string{
		"dotnet format whitespace ." + white,
		"dotnet format whitespace ../../test/conformance/plugin/testdata/csharp" + white,
		"dotnet build src/Ruralz.Pdk" + release + " in sdk/dotnet",
		"dotnet build test" + release + " in sdk/dotnet",
		"dotnet bin/out/Ruralz.Pdk.Tests/Release/net10.0/Ruralz.Pdk.Tests.dll in sdk/dotnet",
		"go run ./internal/tool/releasekit pack-nuget -out sdk/dotnet/bin/package",
		"dotnet publish package-test" + release + " -p:RuralzModulePath=sdk/dotnet/bin/package-test.wasm in sdk/dotnet",
	}
}

// filtersDir holds the filters of the proxy-wasm corpus.
const filtersDir = "test/conformance/plugin/proxywasm/testdata/filters"

// buildFilters are the commands of make filters.
func buildFilters() []string {
	const in = " in " + filtersDir
	return []string{
		"cargo fetch --locked --target wasm32-unknown-unknown --target wasm32-wasip1" + in,
		"cargo clippy --locked --offline --release --target wasm32-unknown-unknown --target-dir dist/filters -- -D warnings" + in,
		"cargo clippy --locked --offline --release --target wasm32-wasip1 --target-dir dist/filters -- -D warnings" + in,
	}
}

// beforeIntegration are the commands that make integration runs before anything of its
// own: what the integration tests need.
func beforeIntegration() []string {
	return slices.Concat(buildPDKTypeScript(), buildPDKDotnet(), buildFilters())
}

// TestMakeFilters: make filters fetches the crates of the proxy-wasm corpus and lints its
// filters for each target. The integration tests, which build them offline, run after it
// and not when it fails.
func TestMakeFilters(t *testing.T) {
	f := newMakeFixture(t)
	got, _ := f.make(true, nil, "filters")
	wantCommands(t, got, buildFilters())
	got, _ = f.make(false, []string{"FAIL=cargo fetch"}, "integration")
	wantCommands(t, got, beforeIntegration()[:len(buildPDKTypeScript())+len(buildPDKDotnet())+1])
}

// TestMakePDKTypeScript: make pdk-typescript builds the TypeScript PDK with
// the pinned tools into a dist/ that holds nothing of an earlier build, and
// tests what it built. The integration tests, some of which skip without it,
// run after it and not when it fails.
func TestMakePDKTypeScript(t *testing.T) {
	f := newMakeFixture(t)
	dist := filepath.Join(f.root, "sdk", "typescript", "dist")
	writeFile(t, filepath.Join(dist, "old.js"), "an earlier build\n")
	got, out := f.make(true, nil, "pdk-typescript")
	wantCommands(t, got, buildPDKTypeScript())
	if !strings.Contains(out, "pdk-typescript: the engine is 7 bytes\n") {
		t.Errorf("the size of the engine goes unsaid: %s", out)
	}
	if got, want := filesBelow(t, dist), []string{"engine.wasm", "index.js"}; !slices.Equal(got, want) {
		t.Errorf("dist/ holds %q, want %q", got, want)
	}
	if info, err := os.Stat(filepath.Join(dist, "engine.wasm")); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("engine.wasm: %v, %v; want the mode of a file no program runs", info, err)
	}

	got, _ = f.make(true, nil, "integration")
	wantCommands(t, got, append(beforeIntegration(), integrationTests("", "")...))
	got, _ = f.make(false, []string{"FAIL=cargo clippy"}, "integration")
	wantCommands(t, got, buildPDKTypeScript()[:3])
}

// TestMakePDKDotnet: make pdk-dotnet builds, tests and packages the C# PDK with
// the pinned tools, takes nothing of an earlier build but the packages of others
// that it unpacked, and builds a Plugin from the package. Every dotnet keeps its
// home and its packages in the output, sends no telemetry, asks no feed for the
// manifests of workloads, and changes neither the PATH nor the certificates of
// the user. On macOS, where the compiler does not run, there is no Plugin. The
// integration tests do not run when a step fails.
func TestMakePDKDotnet(t *testing.T) {
	f := newMakeFixture(t)
	bin := filepath.Join(f.root, "sdk", "dotnet", "bin")
	for _, name := range []string{"obj/old", "out/old", "package/Ruralz.Pdk.0.0.9.nupkg", "packages/ruralz.pdk/0.1.0/old", "packages/other/1.0.0/kept"} {
		writeFile(t, filepath.Join(bin, filepath.FromSlash(name)), "an earlier build\n")
	}
	got, out := f.make(true, nil, "pdk-dotnet")
	wantCommands(t, got, buildPDKDotnet())
	if !strings.Contains(out, "pdk-dotnet: a Plugin is 7 bytes before ruralz plugin build links it\n") {
		t.Errorf("the size of a Plugin goes unsaid: %s", out)
	}
	if got, want := filesBelow(t, bin), []string{"package/Ruralz.Pdk.0.1.0.nupkg", "package-test.wasm", "packages/other/1.0.0/kept"}; !slices.Equal(got, want) {
		t.Errorf("bin/ holds %q, want %q", got, want)
	}
	environment := strings.Fields(strings.ReplaceAll(string(readBack(t, filepath.Join(f.root, "dotnet-env"))), f.root+"/", ""))
	slices.Sort(environment)
	if want := []string{
		"DOTNET_ADD_GLOBAL_TOOLS_TO_PATH=false", "DOTNET_CLI_HOME=sdk/dotnet/bin/home", "DOTNET_CLI_TELEMETRY_OPTOUT=1",
		"DOTNET_CLI_WORKLOAD_UPDATE_NOTIFY_DISABLE=true", "DOTNET_GENERATE_ASPNET_CERTIFICATE=false", "DOTNET_NOLOGO=1",
		"NUGET_PACKAGES=sdk/dotnet/bin/packages", "WASI_SDK_PATH=bin/dotnet-wasi-sdk",
	}; !slices.Equal(slices.Compact(environment), want) {
		t.Errorf("dotnet runs with %q, want %q", slices.Compact(environment), want)
	}

	got, out = f.make(true, []string{"UNAME=Darwin"}, "pdk-dotnet")
	wantCommands(t, got, buildPDKDotnet()[:6])
	if !strings.Contains(out, "pdk-dotnet: skip the Plugin: its compiler does not run on macOS\n") {
		t.Errorf("a Plugin that is left out gives no reason: %s", out)
	}
	got, _ = f.make(false, []string{"FAIL=Ruralz.Pdk.Tests.dll"}, "integration")
	wantCommands(t, got, append(buildPDKTypeScript(), buildPDKDotnet()[:5]...))
}

// TestMakeDotnetCompilerCopy: make dotnet-compiler-copy installs the pinned
// packages and has releasekit write the copy of them into a directory that holds
// nothing of an earlier one. It uploads nothing: the release of the copy is an
// owner's to make.
func TestMakeDotnetCompilerCopy(t *testing.T) {
	f := newMakeFixture(t)
	f.standIn("gh")
	copied := filepath.Join(f.root, "dist", "dotnet-compiler")
	writeFile(t, filepath.Join(copied, "old.nupkg"), "an earlier copy\n")
	got, _ := f.make(true, nil, "dotnet-compiler-copy")
	wantCommands(t, got, []string{"go run ./internal/tool/releasekit compiler-copy -packages bin/nuget-packages -out dist/dotnet-compiler"})
	if got, want := filesBelow(t, copied), []string{"SHA256SUMS"}; !slices.Equal(got, want) {
		t.Errorf("dist/dotnet-compiler/ holds %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(f.root, "bin", "nuget-packages", "go.mod")); err != nil {
		t.Errorf("the packages are not installed: %v", err)
	}
	f.make(false, []string{"FAIL=compiler-copy"}, "dotnet-compiler-copy")
}

// TestMakeVersion: what make builds without a VERSION has the version that git
// describes by the last release tag, and never by that of a copy of the
// compiler, also where this is the newest tag.
func TestMakeVersion(t *testing.T) {
	f := newMakeFixture(t)
	writeFile(t, filepath.Join(f.root, "Makefile"), string(readBack(t, filepath.Join(f.root, "Makefile")))+"\nprint-version:\n\t@echo '$(VERSION)'\n")
	wantVersion := func(want string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "make", "print-version")
		cmd.Dir = f.root
		cmd.Env = []string{"PATH=" + f.path, "HOME=" + t.TempDir()}
		if out, err := cmd.Output(); err != nil || string(out) != want+"\n" {
			t.Errorf("the version is %q, %v; want %q", out, err, want)
		}
	}
	f.commitAll()
	gitIn(t, f.root, "tag", "dotnet-compiler-9.0.0")
	wantVersion("0.0.0-dev")
	gitIn(t, f.root, "tag", "-a", "-m", "Ruralz 0.1.0", "v0.1.0")
	wantVersion("0.1.0")
	writeFile(t, filepath.Join(f.root, "LICENSE"), "another license\n")
	f.commitAll()
	gitIn(t, f.root, "tag", "-a", "-m", "Copy of the C# compiler 10.0.0", "dotnet-compiler-10.0.0")
	wantVersion("0.1.0-1-g" + gitIn(t, f.root, "rev-parse", "--short", "HEAD"))
}

// TestMakeTest: each half of the unit tests runs alone, as the jobs of the PR
// pipeline run it, and make test runs both.
func TestMakeTest(t *testing.T) {
	f := newMakeFixture(t)
	race := []string{"go test -race -shuffle=on -tags netgo,osusergo -timeout 30m ./...", "go test -race -shuffle=on ./..."}
	nocgo := []string{"go test -cpu 2 -shuffle=on -cover -timeout 30m ./...", "go test -shuffle=on ./...", "cargo test --locked --all-features"}
	for target, want := range map[string][]string{"test-race": race, "test-nocgo": nocgo, "test": slices.Concat(race, nocgo)} {
		got, _ := f.make(true, nil, target)
		wantCommands(t, got, want)
	}
}

// integrationTests are the test commands of the two halves of make integration in a
// fixture, with more flags and what the log adds: the suites of test/integration, then
// the other packages. The stand-in of go lists one package besides, m/none, which has
// the same files with the integration tag and without it.
func integrationTests(more, added string) []string {
	const test = "go test -race -shuffle=on -tags integration,netgo,osusergo -timeout 45m "
	return []string{test + more + "m/test/integration/suite" + added, test + more + "m/only m/some" + added}
}

// TestMakeIntegration: make integration tests the packages with a file that
// the integration tag adds, whose race tests differ from those of make
// test-race, and no other. Without the list of packages it tests nothing. The
// API servers of Kubernetes come only with a run that asks for them. Each half
// runs alone, as the jobs of the PR pipeline run it, with what its own tests
// need, and not when that fails.
func TestMakeIntegration(t *testing.T) {
	f := newMakeFixture(t)
	suites, packages := integrationTests("", "")[0], integrationTests("", "")[1]
	got, out := f.make(true, nil, "integration-suites")
	wantCommands(t, got, append(buildFilters(), suites))
	if !strings.Contains(out, "released: ") {
		t.Errorf("the suites do not ask for the previous release: %s", out)
	}
	got, _ = f.make(true, nil, "integration-packages")
	wantCommands(t, got, append(beforeIntegration(), packages))
	for target, before := range map[string][]string{"integration-suites": nil, "integration-packages": slices.Concat(buildPDKTypeScript(), buildPDKDotnet())} {
		got, _ := f.make(false, []string{"FAIL=cargo fetch"}, target)
		wantCommands(t, got, append(before, buildFilters()[0]))
	}
	got, _ = f.make(true, nil, "integration")
	wantCommands(t, got, append(beforeIntegration(), integrationTests("", "")...))
	got, _ = f.make(true, nil, "integration", "TEST_FLAGS=-run X")
	wantCommands(t, got, append(beforeIntegration(), integrationTests("-run X ", "")...))
	for _, tags := range []string{"-tags netgo,osusergo -f", "-tags integration,netgo,osusergo -f"} {
		got, _ := f.make(false, []string{"FAIL=go list " + tags}, "integration")
		wantCommands(t, got, beforeIntegration())
	}
	servers := filepath.Join(f.root, "bin", "kubernetes")
	if _, err := os.Stat(servers); err == nil {
		t.Error("make integration installs the API servers of Kubernetes unasked")
	}
	got, _ = f.make(true, []string{"RURALZ_TEST_KUBERNETES=apiserver"}, "integration")
	wantCommands(t, got, append(beforeIntegration(), integrationTests("", "")...))
	if _, err := os.Stat(servers); err != nil {
		t.Errorf("make integration with RURALZ_TEST_KUBERNETES: %v", err)
	}
}

// TestMakeReleased: make released builds the programs of the previous
// release, the highest release tag besides the commit's own, from the files
// of that tag and with its version, the servers on the controllable clock,
// keeps its chart, the values files of its tests and the document that says how
// to install it, and the integration tests get them. The tags of a candidate and
// of a copy of the compiler are no release tags. A clone without such a tag has
// no previous release, which fails in CI.
func TestMakeReleased(t *testing.T) {
	f := newMakeFixture(t)
	const no = "this clone has no release tag before its commit"
	released := filepath.Join(f.root, "dist", "released")
	writeFile(t, filepath.Join(released, "ruralzd"), "an earlier build\n")
	got, out := f.make(true, nil, "integration")
	wantCommands(t, got, append(beforeIntegration(), integrationTests("", "")...))
	if _, err := os.Stat(released); !os.IsNotExist(err) || !strings.Contains(out, "released: skip: "+no) {
		t.Errorf("without a release: %v, %s", err, out)
	}
	if got, out := f.make(false, []string{"CI=true"}, "released"); len(got) != 0 || !strings.Contains(out, "released: "+no) {
		t.Errorf("in CI without a release: ran %q: %s", got, out)
	}

	commits := map[string]string{}
	const compilerCopy = "dotnet-compiler-10.0.0-rc.1.26357.1"
	for _, tag := range []string{"v0.9.0", "v0.10.0", "v0.10.1", compilerCopy, "v0.11.0-rc.1", "v0.11"} {
		for _, name := range []string{
			"go.mod", chartSource + "/Chart.yaml", "test/integration/chart/testdata/values/defaults.yaml", "deploy/crds/ruralz-crds.yaml",
			"docs/operations/01-deployment-topologies.md",
		} {
			writeFile(t, filepath.Join(f.root, filepath.FromSlash(name)), "module "+tag+"\n")
		}
		f.commitAll()
		commits[tag] = f.commit
		gitIn(t, f.root, "tag", "-a", "-m", tag, tag)
	}
	gitIn(t, f.root, "checkout", "--quiet", "-b", "other", "v0.9.0")
	writeFile(t, filepath.Join(f.root, "go.mod"), "module elsewhere\n")
	f.commitAll()
	gitIn(t, f.root, "tag", "v0.12.0") // of a commit that the one under test does not contain
	build := func(tag, bin, tags string) string {
		const bi = " -X github.com/ravindu-rev/ruralz/internal/buildinfo."
		return "go build -C dist/released/src -trimpath -tags " + tags + " -ldflags -s -w" + bi + "version=" + strings.TrimPrefix(tag, "v") + bi + "commit=" + commits[tag] + bi + "flavor=default" +
			" -o dist/released/" + bin + " ./cmd/" + bin
	}
	for at, want := range map[string]string{"v0.11": "v0.10.1", compilerCopy: "v0.10.1", "v0.10.1": "v0.10.0", "v0.10.0": "v0.9.0"} {
		gitIn(t, f.root, "checkout", "--quiet", "--detach", at)
		got, _ := f.make(true, []string{"CI=true"}, "integration")
		builds := []string{
			build(want, "ruralzd", "ruralz_testclock"), build(want, "ruralz-control", "ruralz_testclock"),
			build(want, "ruralz-control-kube", ""), build(want, "ruralz", ""),
		}
		wantCommands(t, got, slices.Concat(beforeIntegration(), builds, integrationTests("", " with dist/released")))
		if got, want := filesBelow(t, released), []string{
			"chart/Chart.yaml", "chart/files/grafana/dashboards/nodes.json", "chart/files/grafana/rules/nodes.rules.yaml",
			"crds.yaml", "ruralz", "ruralz-control", "ruralz-control-kube", "ruralzd", "topologies.md", "values/defaults.yaml",
		}; !slices.Equal(got, want) {
			t.Errorf("at %s: make released leaves %q, want %q", at, got, want)
		}
		for _, name := range []string{"ruralzd", "chart/Chart.yaml", "crds.yaml", "topologies.md", "values/defaults.yaml"} {
			if text := string(readBack(t, filepath.Join(released, filepath.FromSlash(name)))); text != "module "+want+"\n" {
				t.Errorf("at %s: %s is of the files of %q, want those of %s", at, name, text, want)
			}
		}
	}
	if got, _ := f.make(false, []string{"FAIL=ruralz-control"}, "integration"); slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "go test ") }) {
		t.Errorf("the integration tests run without the programs: %q", got)
	}
}

// TestMakeSupplyChain: the gates of the module come first, then what each
// Plugin PDK ships against its committed legal files, then the PDK
// versions, which only a contributor's shallow clone skips.
func TestMakeSupplyChain(t *testing.T) {
	f := newMakeFixture(t)
	gates := []string{
		"go mod verify", "govulncheck ./...", "go run ./internal/tool/depgate", "go mod verify", "govulncheck ./...",
		"go run ./internal/tool/depgate -gomod sdk/go -check sdk/go",
		pdkMetadata, "go run ./internal/tool/depgate -cargo - -check sdk/rust",
		engineMetadata, "go run ./internal/tool/depgate -cargo - -npm sdk/typescript -check sdk/typescript",
		"go run ./internal/tool/depgate -nuget sdk/dotnet -check sdk/dotnet",
	}
	const next = "go run ./internal/tool/releasekit pdk-next"
	got, _ := f.make(true, nil, "supply-chain")
	wantCommands(t, inPipeOrder(got), append(slices.Clone(gates), next))

	writeFile(t, filepath.Join(f.root, ".git", "shallow"), f.commit+"\n")
	got, out := f.make(true, nil, "supply-chain")
	wantCommands(t, inPipeOrder(got), gates)
	if !strings.Contains(out, "supply-chain: skip releasekit pdk-next: a shallow clone lacks the release tags") {
		t.Errorf("a skipped check gives no reason: %s", out)
	}
	got, _ = f.make(true, []string{"CI=true"}, "supply-chain")
	wantCommands(t, inPipeOrder(got), append(slices.Clone(gates), next))
}

// TestMakeGenerate: make generate writes the legal files each Plugin PDK
// publishes and the Helm chart's copy of deploy/grafana, and fails until
// they are committed.
func TestMakeGenerate(t *testing.T) {
	f := newMakeFixture(t)
	if _, out := f.make(false, nil, "generate"); !strings.Contains(out, "untracked generated files: sdk/dotnet/LICENSE") {
		t.Errorf("new legal files pass uncommitted: %s", out)
	}
	for _, dir := range []string{goPDKDir, rustPDKDir, typeScriptPDKDir, csharpPDKDir} {
		for name, want := range map[string]string{licenseMember: "license\n", noticeMember: "notice\n", thirdPartyMember: "texts\n"} {
			if got := string(readBack(t, filepath.Join(f.root, dir, name))); got != want {
				t.Errorf("%s/%s is %q, want %q", dir, name, got, want)
			}
		}
	}
	f.commitAll()
	got, _ := f.make(true, nil, "generate")
	if want := []string{
		"go run ./internal/tool/depgate -gomod sdk/go -notices dist/pdk-notices/go",
		pdkMetadata, "go run ./internal/tool/depgate -cargo - -notices dist/pdk-notices/rust",
		engineMetadata, "go run ./internal/tool/depgate -cargo - -npm sdk/typescript -notices dist/pdk-notices/typescript",
		"go run ./internal/tool/depgate -nuget sdk/dotnet -notices dist/pdk-notices/dotnet",
	}; len(got) < len(want) || !slices.Equal(inPipeOrder(got)[len(got)-len(want):], want) {
		t.Errorf("commands %q do not end with %q", got, want)
	}
	writeFile(t, filepath.Join(f.root, rustPDKDir, noticeMember), "stale\n")
	f.commitAll()
	if _, out := f.make(false, nil, "generate"); !strings.Contains(out, "generated files are stale") {
		t.Errorf("a stale NOTICE passes: %s", out)
	}
	f.commitAll()

	// The copy follows deploy/grafana, a file it loses included.
	grafana := filepath.Join(f.root, "deploy", "grafana")
	writeFile(t, filepath.Join(grafana, "dashboards", "plugins.json"), "{}\n")
	if err := os.Remove(filepath.Join(grafana, "rules", "nodes.rules.yaml")); err != nil {
		t.Fatal(err)
	}
	f.commitAll()
	if _, out := f.make(false, nil, "generate"); !strings.Contains(out, "generated files are stale") {
		t.Errorf("a chart without the current deploy/grafana passes: %s", out)
	}
	got, want := filesBelow(t, filepath.Join(f.root, filepath.FromSlash(chartSource), "files", "grafana")), []string{"dashboards/nodes.json", "dashboards/plugins.json"}
	if !slices.Equal(got, want) {
		t.Errorf("the chart holds %v of deploy/grafana, want %v", got, want)
	}
	f.commitAll()
	f.make(true, nil, "generate")
}

// TestMakeReleasePDK: the pdk part gates what each PDK ships against its
// committed legal files, lets cargo build the crate from its package, builds
// the TypeScript PDK anew and lets npm pack it, builds and packages the C# PDK
// anew, and audits the four packages. A release packages committed files only
// and asks crates.io about the crate, npm about the npm package and nuget.org
// about the NuGet package; neither publishes. An unknown part is refused.
func TestMakeReleasePDK(t *testing.T) {
	f := newMakeFixture(t)
	steps := func(dirty string) []string {
		return slices.Concat([]string{
			"go run ./internal/tool/depgate -gomod sdk/go -check sdk/go",
			pdkMetadata, "go run ./internal/tool/depgate -cargo - -check sdk/rust",
			engineMetadata, "go run ./internal/tool/depgate -cargo - -npm sdk/typescript -check sdk/typescript",
			"go run ./internal/tool/depgate -nuget sdk/dotnet -check sdk/dotnet",
			"cargo package --locked " + dirty + "--all-features --target wasm32-unknown-unknown --target-dir dist/crate",
		}, buildPDKTypeScript(), []string{
			"npm pack --ignore-scripts --no-update-notifier --pack-destination dist/npm in sdk/typescript",
		}, buildPDKDotnet(), []string{
			"go run ./internal/tool/releasekit pdk-package -version 0.2.0 -commit " + f.commit + " -crate dist/crate/package/ruralz-pdk-1.0.0.crate -npm dist/npm/ruralz-pdk-1.0.0.tgz" +
				" -nuget sdk/dotnet/bin/package/Ruralz.Pdk.0.1.0.nupkg -out dist/pdk",
		})
	}
	// An earlier build's package of another version is never taken for this
	// one's.
	writeFile(t, filepath.Join(f.root, "dist", "npm", "ruralz-pdk-0.9.0.tgz"), "old\n")
	got, _ := f.make(true, nil, "release-dry-run", "RELEASE_PART=pdk")
	wantCommands(t, inPipeOrder(got), steps("--allow-dirty "))
	got, _ = f.make(true, nil, "release", "RELEASE_PART=pdk")
	wantCommands(t, inPipeOrder(got), append(steps(""),
		"go run ./internal/tool/releasekit publish-crate -check -crate dist/pdk/ruralz-pdk-1.0.0.crate",
		"go run ./internal/tool/releasekit publish-npm -check -package dist/pdk/ruralz-pdk-1.0.0.tgz",
		"go run ./internal/tool/releasekit publish-nuget -check -package dist/pdk/Ruralz.Pdk.0.1.0.nupkg",
	))

	for _, target := range []string{"release", "release-dry-run"} {
		if got, out := f.make(false, nil, target, "RELEASE_PART=crate"); len(got) != 0 || !strings.Contains(out, "RELEASE_PART=crate is not image, chart, scorecard, package or pdk") {
			t.Errorf("%s with an unknown part ran %q: %s", target, got, out)
		}
	}
}

// TestMakeClean: make clean removes what the builds of the PDKs and of Ruralz
// Console wrote, puts the placeholder page back, and leaves the installed tools.
func TestMakeClean(t *testing.T) {
	f := newMakeFixture(t)
	f.make(true, nil, "pdk-typescript", "pdk-dotnet", "console")
	f.make(true, nil, "clean")
	if got, want := strings.Fields(strings.ReplaceAll(gitIn(t, f.root, "status", "--porcelain", "--ignored"), "!! ", "")), []string{"bin/", "dotnet-env"}; !slices.Equal(got, want) {
		t.Errorf("make clean leaves %q, want %q", got, want)
	}
}
