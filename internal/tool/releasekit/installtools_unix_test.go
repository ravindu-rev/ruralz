// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// installFixture is a repository with the real scripts/install-tools.sh, which
// pins small packages in the place of its own, and a file server that stands in
// for the feeds of NuGet and for GitHub.
type installFixture struct {
	*compilerFixture
	// installed is the directory into which the script installs the packages.
	installed string
	// unreachable is a host that no connection reaches.
	unreachable string
	// workflow says that the script runs in a job of GitHub Actions.
	workflow bool

	server *httptest.Server
	// mu orders what the server and the test do with files, which are what the
	// server has by the address at which the script asks for it, and with asked,
	// the addresses it has asked.
	mu    sync.Mutex
	files map[string]string
	asked []string
}

// The addresses at which the script asks for the packages.
const (
	experimentalFiles = "https://pkgs.dev.azure.com/dnceng/public/_packaging/dotnet-experimental/nuget/v3/flat2/"
	nugetOrgFiles     = "https://api.nuget.org/v3-flatcontainer/"
	copyFiles         = "https://github.com/ravindu-rev/ruralz/releases/download/dotnet-compiler-9.8.7-rc.1/"
)

// newInstallFixture returns a fixture whose feeds and whose copy have every
// package.
func newInstallFixture(t *testing.T) *installFixture {
	t.Helper()
	for _, tool := range []string{"bash", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	f := &installFixture{compilerFixture: newCompilerFixture(t, sampleCompiler()...), files: map[string]string{}}
	f.installed = filepath.Join(f.o.root, "bin", "nuget-packages")
	for i := range f.pins {
		content := string(readBack(t, filepath.Join(f.o.packages, f.pins[i].fileName())))
		f.files[f.feed(i)], f.files[f.copy(i)] = content, content
	}
	const start, end = "  cat <<'PACKAGES'\n", "PACKAGES\n"
	before, rest, opened := strings.Cut(readRepo(t, packagesScript), start)
	_, after, closed := strings.Cut(rest, "\n"+end)
	if !opened || !closed {
		t.Fatalf("%s has no list of packages", packagesScript)
	}
	writeFile(t, filepath.Join(f.o.root, filepath.FromSlash(packagesScript)), before+start+f.list()+end+after)
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

// feed is the address of the i-th package on its feed.
func (f *installFixture) feed(i int) string {
	p := f.pins[i]
	base := experimentalFiles
	if p.Feed == "nuget.org" {
		base = nugetOrgFiles
	}
	return base + p.ID + "/" + p.Version + "/" + p.fileName()
}

// copy is the address of the i-th package in the copy of the compiler.
func (f *installFixture) copy(i int) string { return copyFiles + f.pins[i].fileName() }

// serve answers for every host. As GitHub does, it sends a download of a release
// on to another host.
func (f *installFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const assets = "release-assets.githubusercontent.com"
	address := "https://" + r.Host + r.URL.Path
	if r.Host == assets {
		address = "https://github.com" + r.URL.Path
	} else {
		f.asked = append(f.asked, address)
	}
	content, ok := f.files[address]
	switch {
	case !ok:
		http.NotFound(w, r)
	case r.Host == "github.com":
		http.Redirect(w, r, "https://"+assets+r.URL.Path, http.StatusFound) //nolint:gosec // G710: the host is a constant of the test.
	default:
		_, _ = w.Write([]byte(content))
	}
}

// install runs the script and returns what it said, without what curl said, the
// addresses it asked, and whether it succeeded. curl takes every connection to
// the server of the fixture; without the settings that say so it would take
// them to a proxy that is not there, and never to a feed.
func (f *installFixture) install() (output string, asked []string, ok bool) {
	f.t.Helper()
	at, err := url.Parse(f.server.URL)
	if err != nil {
		f.t.Fatal(err)
	}
	settings := "insecure\nnoproxy = \"*\"\n"
	if f.unreachable != "" {
		settings += fmt.Sprintf("connect-to = \"%s::127.0.0.1:9\"\n", f.unreachable)
	}
	settings += fmt.Sprintf("connect-to = \"::127.0.0.1:%s\"\n", at.Port())
	home := f.t.TempDir()
	writeFile(f.t, filepath.Join(home, ".curlrc"), settings)
	f.mu.Lock()
	f.asked = nil
	f.mu.Unlock()
	cmd := exec.CommandContext(f.t.Context(), "bash", filepath.Join(f.o.root, filepath.FromSlash(packagesScript)), "nuget-packages") //nolint:gosec // G204: the repository's own script.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CURL_HOME=" + home, "TMPDIR=" + f.t.TempDir(), "https_proxy=http://127.0.0.1:9"}
	if f.workflow {
		cmd.Env = append(cmd.Env, "GITHUB_ACTIONS=true")
	}
	out, err := cmd.CombinedOutput()
	lines := slices.DeleteFunc(slices.Collect(strings.Lines(string(out))), func(line string) bool { return strings.HasPrefix(line, "curl: ") })
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(lines, ""), f.asked, err == nil
}

// holds checks that the packages of the indexes and go.mod, which tells make
// that the packages are installed, are what the script has installed.
func (f *installFixture) holds(name string, goMod bool, packages ...int) {
	f.t.Helper()
	want := map[string]string{}
	for _, i := range packages {
		want[f.pins[i].fileName()] = string(readBack(f.t, filepath.Join(f.o.packages, f.pins[i].fileName())))
	}
	if goMod {
		want["go.mod"] = "module nuget-packages\n"
	}
	got := map[string]string{}
	for _, file := range filesBelow(f.t, f.installed) {
		got[file] = string(readBack(f.t, filepath.Join(f.installed, filepath.FromSlash(file))))
	}
	if !maps.Equal(got, want) {
		f.t.Errorf("%s: installed %q, want %q", name, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
}

// TestInstallNuGetPackages: scripts/install-tools.sh asks the feed of a package
// for it, and after that the copy of the compiler, whose release has the version
// of the compiler in its tag. It takes the pinned file alone: whoever gives
// another one, or none, is named, and the next is asked. At the end it says of
// each file that the copy gave where it is from, which GitHub shows as a warning. A
// package that none gives ends the script, and nothing of it is left.
func TestInstallNuGetPackages(t *testing.T) {
	const (
		compiler = "microsoft.dotnet.ilcompiler.llvm.9.8.7-rc.1.nupkg"
		linux    = "runtime.linux-x64.microsoft.dotnet.ilcompiler.llvm.9.8.7-rc.1.nupkg"
		windows  = "runtime.win-x64.microsoft.dotnet.ilcompiler.llvm.9.8.7-rc.1.nupkg"
		analyzer = "microsoft.net.illink.tasks.9.8.6.nupkg"

		installedCompiler = "installed microsoft.dotnet.ilcompiler.llvm 9.8.7-rc.1\n"
		installedLinux    = "installed runtime.linux-x64.microsoft.dotnet.ilcompiler.llvm 9.8.7-rc.1\n"
		installedWindows  = "installed runtime.win-x64.microsoft.dotnet.ilcompiler.llvm 9.8.7-rc.1\n"
		installedAnalyzer = "installed microsoft.net.illink.tasks 9.8.6\n"

		linuxOfFeed    = experimentalFiles + "runtime.linux-x64.microsoft.dotnet.ilcompiler.llvm/9.8.7-rc.1/" + linux
		analyzerOfFeed = nugetOrgFiles + "microsoft.net.illink.tasks/9.8.6/" + analyzer
	)
	for name, c := range map[string]struct {
		change func(f *installFixture)
		output string
		// copied are the packages that the script asks the copy for.
		copied []int
		// installed are the packages there are in the end.
		installed []int
		fails     bool
	}{
		"the feeds have every package": {
			change:    func(*installFixture) {},
			output:    installedCompiler + installedLinux + installedWindows + installedAnalyzer,
			installed: []int{0, 1, 2, 3},
		},
		"the feed of the compiler has lost one": {
			change: func(f *installFixture) { delete(f.files, f.feed(1)) },
			output: installedCompiler +
				"install-tools: no file from " + linuxOfFeed + "\n" +
				installedLinux + installedWindows + installedAnalyzer +
				"install-tools: " + linux + " is not from its feed but from " + copyFiles + linux + "\n",
			copied:    []int{1},
			installed: []int{0, 1, 2, 3},
		},
		"the feed of the compiler has lost one, on GitHub": {
			change: func(f *installFixture) { delete(f.files, f.feed(1)); f.workflow = true },
			output: installedCompiler +
				"install-tools: no file from " + linuxOfFeed + "\n" +
				installedLinux + installedWindows + installedAnalyzer +
				"::warning title=Package from the copy::install-tools: " + linux + " is not from its feed but from " + copyFiles + linux + "\n",
			copied:    []int{1},
			installed: []int{0, 1, 2, 3},
		},
		"the feed of the compiler gives another file": {
			change: func(f *installFixture) { f.files[f.feed(1)] = "other bytes" },
			output: installedCompiler +
				"install-tools: checksum mismatch for " + linuxOfFeed + ": got " + sha256Hex([]byte("other bytes")) + ", want PIN1\n" +
				installedLinux + installedWindows + installedAnalyzer +
				"install-tools: " + linux + " is not from its feed but from " + copyFiles + linux + "\n",
			copied:    []int{1},
			installed: []int{0, 1, 2, 3},
		},
		"nobody reaches the feed of the compiler": {
			change: func(f *installFixture) { f.unreachable = "pkgs.dev.azure.com" },
			output: "install-tools: no file from " + experimentalFiles + "microsoft.dotnet.ilcompiler.llvm/9.8.7-rc.1/" + compiler + "\n" + installedCompiler +
				"install-tools: no file from " + linuxOfFeed + "\n" + installedLinux +
				"install-tools: no file from " + experimentalFiles + "runtime.win-x64.microsoft.dotnet.ilcompiler.llvm/9.8.7-rc.1/" + windows + "\n" + installedWindows +
				installedAnalyzer +
				"install-tools: " + compiler + " is not from its feed but from " + copyFiles + compiler + "\n" +
				"install-tools: " + linux + " is not from its feed but from " + copyFiles + linux + "\n" +
				"install-tools: " + windows + " is not from its feed but from " + copyFiles + windows + "\n",
			copied:    []int{0, 1, 2},
			installed: []int{0, 1, 2, 3},
		},
		"nuget.org has lost the analyzer": {
			change: func(f *installFixture) { delete(f.files, f.feed(3)) },
			output: installedCompiler + installedLinux + installedWindows +
				"install-tools: no file from " + analyzerOfFeed + "\n" + installedAnalyzer +
				"install-tools: " + analyzer + " is not from its feed but from " + copyFiles + analyzer + "\n",
			copied:    []int{3},
			installed: []int{0, 1, 2, 3},
		},
		"the copy has it neither": {
			change: func(f *installFixture) { delete(f.files, f.feed(1)); delete(f.files, f.copy(1)) },
			output: installedCompiler +
				"install-tools: no file from " + linuxOfFeed + "\n" +
				"install-tools: no file from " + copyFiles + linux + "\n" +
				"install-tools: neither the feed nor the copy gives the pinned " + linux + "\n",
			copied:    []int{1},
			installed: []int{0},
			fails:     true,
		},
		"the copy gives another file": {
			change: func(f *installFixture) { delete(f.files, f.feed(1)); f.files[f.copy(1)] = "other bytes" },
			output: installedCompiler +
				"install-tools: no file from " + linuxOfFeed + "\n" +
				"install-tools: checksum mismatch for " + copyFiles + linux + ": got " + sha256Hex([]byte("other bytes")) + ", want PIN1\n" +
				"install-tools: neither the feed nor the copy gives the pinned " + linux + "\n",
			copied:    []int{1},
			installed: []int{0},
			fails:     true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t)
			c.change(f)
			output, asked, ok := f.install()
			if want := strings.ReplaceAll(c.output, "PIN1", f.pins[1].SHA256); output != want || ok == c.fails {
				t.Errorf("the script succeeds: %t, and says\n%swant %t and\n%s", ok, output, !c.fails, want)
			}
			var want []string
			for i := range f.pins {
				if f.unreachable == "" || f.pins[i].Feed != "experimental" {
					want = append(want, f.feed(i))
				}
				if slices.Contains(c.copied, i) {
					want = append(want, f.copy(i))
				}
				if c.fails && !slices.Contains(c.installed, i) {
					break
				}
			}
			if !slices.Equal(asked, want) {
				t.Errorf("the script asks for\n\t%s\nwant\n\t%s", strings.Join(asked, "\n\t"), strings.Join(want, "\n\t"))
			}
			f.holds(name, !c.fails, c.installed...)
		})
	}
}

// TestInstallNuGetPackagesAgain: the script asks for no package that it has
// installed already, takes a damaged one again, and leaves none that it does not
// pin. Where that fails, the other packages stay.
func TestInstallNuGetPackagesAgain(t *testing.T) {
	f := newInstallFixture(t)
	if output, _, ok := f.install(); !ok {
		t.Fatalf("the first run fails:\n%s", output)
	}
	writeFile(t, filepath.Join(f.installed, "other.1.0.0.nupkg"), "a package of an earlier list\n")
	if output, asked, ok := f.install(); !ok || output != "" || len(asked) != 0 {
		t.Errorf("with every package: succeeds %t, asks for %q and says %q", ok, asked, output)
	}
	f.holds("with every package", true, 0, 1, 2, 3)

	damage := func() { writeFile(t, filepath.Join(f.installed, f.pins[1].fileName()), "damaged") }
	damage()
	if output, asked, ok := f.install(); !ok || output != "installed "+f.pins[1].ID+" 9.8.7-rc.1\n" || !slices.Equal(asked, []string{f.feed(1)}) {
		t.Errorf("with a damaged package: succeeds %t, asks for %q and says %q", ok, asked, output)
	}
	f.holds("with a damaged package", true, 0, 1, 2, 3)

	damage()
	delete(f.files, f.feed(1))
	delete(f.files, f.copy(1))
	if output, _, ok := f.install(); ok || !strings.HasSuffix(output, "gives the pinned "+f.pins[1].fileName()+"\n") {
		t.Errorf("with a damaged package that none gives: succeeds %t and says %q", ok, output)
	}
	for _, i := range []int{0, 2, 3} {
		if got := readBack(t, filepath.Join(f.installed, f.pins[i].fileName())); sha256Hex(got) != f.pins[i].SHA256 {
			t.Errorf("%s does not stay", f.pins[i].fileName())
		}
	}
}
