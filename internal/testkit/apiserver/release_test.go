// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package apiserver

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// TestSelected: an unset variable selects nothing and needs no program, and one
// that asks for the official servers gets every pinned release or an error,
// never a part of them.
func TestSelected(t *testing.T) {
	first, second, empty := t.TempDir(), t.TempDir(), t.TempDir()
	install := func(dir, version string) Release {
		r := Release{Version: version, dir: filepath.Join(dir, "kubernetes-"+version)}
		if err := os.MkdirAll(r.dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.dir, "kube-apiserver"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return r
	}
	old, newest := install(first, "1.30.0"), install(second, "1.38.0")
	path := strings.Join([]string{empty, first, second}, string(os.PathListSeparator))
	broken := errors.New("no versions")
	pinned := func(versions ...string) func() ([]string, error) {
		return func() ([]string, error) { return versions, nil }
	}
	for _, tt := range []struct {
		name, value, path string
		pinned            func() ([]string, error)
		want              []Release
		err               string
	}{
		{name: "unset", path: empty, pinned: pinned("1.30.0")},
		{name: "every pinned release", value: "apiserver", path: path, pinned: pinned("1.30.0", "1.38.0"), want: []Release{old, newest}},
		{name: "one is not installed", value: "apiserver", path: first, pinned: pinned("1.30.0", "1.38.0"), err: "no directory of PATH holds kubernetes-1.38.0 (make kubernetes installs it"},
		{name: "another value", value: "1.38.0", path: path, pinned: pinned("1.38.0"), err: `RURALZ_TEST_KUBERNETES="1.38.0", want apiserver`},
		{name: "no pins", value: "apiserver", path: path, pinned: func() ([]string, error) { return nil, broken }, err: "no versions"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selected(tt.value, tt.path, tt.pinned)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("selected %v, want %v", got, tt.want)
			}
			if (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) {
				t.Errorf("error %v, want %q", err, tt.err)
			}
		})
	}
}

// TestPinned holds the installer to one digest for each pinned release and
// platform, and to the order by which the suites name the oldest one.
func TestPinned(t *testing.T) {
	versions, err := Pinned()
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) < 2 {
		t.Fatalf("pinned %v, want the oldest and the newest release", versions)
	}
	number := func(version string) []int {
		var out []int
		for part := range strings.SplitSeq(version, ".") {
			n, err := strconv.Atoi(part)
			if err != nil {
				t.Fatalf("version %q: %v", version, err)
			}
			out = append(out, n)
		}
		return out
	}
	if !slices.IsSortedFunc(versions, func(a, b string) int { return slices.CompareFunc(number(a), number(b), cmp.Compare[int]) }) {
		t.Errorf("pinned %v, want the oldest first", versions)
	}
	root, err := binaries.RepoRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join(root, "scripts", "install-tools.sh")) //nolint:gosec // G304: the repository's own script.
	if err != nil {
		t.Fatal(err)
	}
	var got, want []string
	digests := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^    "kubernetes-(\S+ \S+)"\) echo ([0-9a-f]{64}) ;;$`).FindAllSubmatch(script, -1) {
		got = append(got, string(m[1]))
		digests[string(m[2])] = true
	}
	for _, v := range versions {
		for _, platform := range []string{"linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64"} {
			want = append(want, v+" "+platform)
		}
	}
	if !slices.Equal(got, want) || len(digests) != len(want) {
		t.Errorf("scripts/install-tools.sh pins %d digests for %q, want one each for %q", len(digests), got, want)
	}
}
