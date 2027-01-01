// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The messages of a finding about a goroutine.
const (
	unguarded = "starts a goroutine that recovers no panic"
	handedOn  = "passes on Go of a sync.WaitGroup, whose goroutines recover no panic"
	unknownGo = "calls a Go of a type that this check does not know, which may be a sync.WaitGroup"
)

// goroutinesOf returns what checkGoroutines finds in the files given, by their paths in the
// repository, beside the real internal/goroutine. cmd/app links internal/work.
func goroutinesOf(t *testing.T, allow *startAllowlist, files map[string]string) []string {
	t.Helper()
	files = maps.Clone(files)
	files["cmd/app/main.go"] = "package main\n\nimport \"" + modulePath + "/internal/work\"\n\nfunc main() { work.Run() }\n"
	dir := os.DirFS(filepath.Join("..", "..", "goroutine"))
	sources, err := fs.Glob(dir, "*.go")
	if err != nil || len(sources) == 0 {
		t.Fatalf("internal/goroutine has the files %q, %v", sources, err)
	}
	for _, name := range sources {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := fs.ReadFile(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		files["internal/goroutine/"+name] = string(src)
	}
	fset, packages := token.NewFileSet(), map[string][]*ast.File{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f, err := parser.ParseFile(fset, name, files[name], parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		importPath := path.Join(modulePath, path.Dir(name))
		packages[importPath] = append(packages[importPath], f)
	}
	var out []string
	for _, f := range checkGoroutines(fset, packages, allow) {
		out = append(out, f.String())
	}
	return out
}

// otherSource is the package internal/other, which internal/work imports.
const otherSource = `package other

import "` + modulePath + `/internal/goroutine"

type Conn struct{ done chan struct{} }

func (c *Conn) Serve() {
	defer close(c.done)
	defer c.contain()
	c.read()
}

func (c *Conn) contain() {
	if v := recover(); v != nil {
		c.read()
	}
}

func (c *Conn) read() {}

func (c *Conn) Take(n int64) { defer c.contain() }

// Go starts f on a goroutine that recovers.
func (c *Conn) Go(f func()) { goroutine.Go(f, func(goroutine.Fault) {}) }

type Box[T any] struct{ of T }

func (b *Box[T]) Run() {
	defer goroutine.Catch(func(goroutine.Fault) {})
	_ = b.of
}
`

// workSource is the package internal/work, whose Run has the body of a test case.
const workSource = `package work

import (
	"net/http"
	"sync"

	"golang.org/x/sync/errgroup"

	"` + modulePath + `/internal/goroutine"
	"` + modulePath + `/internal/other"
)

type server struct {
	sync.WaitGroup
	held  int
	tasks sync.WaitGroup
}

type runner interface{ Serve() }

var (
	s       *server
	c       *other.Conn
	box     *other.Box[int]
	wg      sync.WaitGroup
	library errgroup.Group
	group   goroutine.Group
	done    chan struct{}
	errs    chan error
	err     error
	all     []error
	n       int
	value   func()
	anyone  runner
)

func bare() {}

func next() int { return 0 }

func fails(goroutine.Fault) {}

func guarded() {
	defer goroutine.Catch(fails)
	bare()
}

func endless() { endless() }

func each(start func(func())) { start(bare) }

func Run() {
	BODY
}
`

// TestGoroutines checks what the check takes for a goroutine whose panic someone takes.
func TestGoroutines(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		// want is what the finding says, and "" for none.
		want string
	}{
		{"a literal that begins with Catch", `go func() { defer goroutine.Catch(fails); bare() }()`, ""},
		{"a literal that begins with a deferred literal that recovers", `go func() { defer func() { _ = recover() }(); bare() }()`, ""},
		{"a function that begins with Catch", `go guarded()`, ""},
		{"a method of another package that recovers in a function of its own", `go c.Serve()`, ""},
		{"a method of a generic type", `go box.Run()`, ""},
		{"Catch behind other deferred functions and names", `go func() { defer close(done); held := s.held; var m int; defer goroutine.Catch(fails); n = held + m }()`, ""},
		{"a literal that only calls such a function", `go func() { c.Serve() }()`, ""},
		{"a literal that gives it names and conversions", `go func() { k := s.held; c.Take(int64(k)) }()`, ""},
		{"a literal that sends what Try returns", `go func() { errs <- goroutine.Try(func() error { bare(); return nil }) }()`, ""},
		{"a literal that assigns what Try returns", `go func() { err = goroutine.Try(func() error { return nil }) }()`, ""},
		{"goroutine.Go", `goroutine.Go(bare, fails)`, ""},
		{"Go of a goroutine.Group", `group.Go(bare)`, ""},
		{"Go of a type of the module", `c.Go(bare)`, ""},
		{"Go of a sync.WaitGroup with a function that recovers", `wg.Go(guarded)`, ""},
		{"and with such a literal", `s.tasks.Go(func() { c.Serve() })`, ""},

		{"a function", `go bare()`, unguarded},
		{"a literal", `go func() { bare() }()`, unguarded},
		{"Catch behind a call", `go func() { bare(); defer goroutine.Catch(fails) }()`, unguarded},
		{"Catch behind a name that takes the result of a call", `go func() { m := next(); defer goroutine.Catch(fails); n = m }()`, unguarded},
		{"Catch that is called and not deferred", `go func() { goroutine.Catch(fails); bare() }()`, unguarded},
		{"a recover that the deferred function does not call itself", `go func() { defer func() { func() { _ = recover() }() }(); bare() }()`, unguarded},
		{"Wait of a Group, which raises the panic again", `go func() { defer group.Wait(); bare() }()`, unguarded},
		{"a function value", `go value()`, unguarded},
		{"a method of an interface", `go anyone.Serve()`, unguarded},
		{"a function of a library", `go http.ListenAndServe("", nil)`, unguarded},
		{"a function that calls itself", `go endless()`, unguarded},
		{"two calls", `go func() { guarded(); guarded() }()`, unguarded},
		{"a call among the arguments", `go func() { c.Take(int64(next())) }()`, unguarded},
		{"an index that the result goes to", `go func() { all[n] = goroutine.Try(func() error { return nil }) }()`, unguarded},
		{"Go of a sync.WaitGroup", `wg.Go(bare)`, unguarded},
		{"Go of one in a field", `s.tasks.Go(func() { bare() })`, unguarded},
		{"Go of an embedded one", `s.Go(bare)`, unguarded},
		{"Go of a pointer to one", `(&wg).Go(bare)`, unguarded},
		{"Go of one as a value", `each(wg.Go)`, handedOn},
		{"Go of a type of a library", `library.Go(func() error { return nil })`, unknownGo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := goroutinesOf(t, &startAllowlist{}, map[string]string{
				"internal/other/other.go": otherSource,
				"internal/work/work.go":   strings.Replace(workSource, "BODY", tc.body, 1),
			})
			if tc.want == "" {
				if len(got) > 0 {
					t.Errorf("findings = %q, want none", got)
				}
				return
			}
			before, _, _ := strings.Cut(workSource, "BODY")
			want := fmt.Sprintf("internal/work/work.go:%d: %s: ", strings.Count(before, "\n")+1, tc.want)
			if len(got) != 1 || !strings.HasPrefix(got[0], want) {
				t.Errorf("findings = %q, want one that begins with %q", got, want)
			}
		})
	}
}

// TestGoroutinesOfPlatforms checks a function that the files of two platforms declare: it
// has to recover on both.
func TestGoroutinesOfPlatforms(t *testing.T) {
	const (
		recovers = "func serve() {\n\tdefer func() { _ = recover() }()\n}\n"
		not      = "func serve() {}\n"
		start    = "package work\n\nfunc Run() { go serve() }\n"
	)
	for _, tc := range []struct {
		name, unix, other string
		want              int
	}{
		{"on both", recovers, recovers, 0},
		{"on the first alone", recovers, not, 1},
		{"on the second alone", not, recovers, 1},
		{"on none", not, not, 1},
	} {
		got := goroutinesOf(t, &startAllowlist{}, map[string]string{
			"internal/work/work.go":       start,
			"internal/work/work_other.go": "//go:build !unix\n\npackage work\n\n" + tc.other,
			"internal/work/work_unix.go":  "//go:build unix\n\npackage work\n\n" + tc.unix,
		})
		if len(got) != tc.want {
			t.Errorf("%s: findings = %q, want %d", tc.name, got, tc.want)
		}
	}
}

// TestGoroutineAllowlist checks which goroutines an entry excuses, and that one that excuses
// none is a finding.
func TestGoroutineAllowlist(t *testing.T) {
	const source = `package work

type conn struct{}

func (c *conn) serve() { go bare() }

func serve() {
	go bare()
	go bare()
}

func bare() {}

func Run() {}
`
	const unused = "starts no goroutine without a recover: remove the entry"
	for _, tc := range []struct {
		name, entry string
		want        []string
	}{
		{"a function, for each of its goroutines", "internal/work/work.go serve", []string{"internal/work/work.go:5: " + unguarded}},
		{"a method", "internal/work/work.go conn.serve", []string{"internal/work/work.go:8: " + unguarded, "internal/work/work.go:9: " + unguarded}},
		{"a function that starts none", "internal/work/work.go Run", []string{
			"internal/work/work.go:5: " + unguarded, "internal/work/work.go:8: " + unguarded, "internal/work/work.go:9: " + unguarded,
			"starts.allow:3: Run of internal/work/work.go " + unused,
		}},
		{"a function of another file", "internal/work/conn.go serve", []string{
			"internal/work/work.go:5: " + unguarded, "internal/work/work.go:8: " + unguarded, "internal/work/work.go:9: " + unguarded,
			"starts.allow:3: serve of internal/work/conn.go " + unused,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "starts.allow"), []byte("# a comment\n\n"+tc.entry+" # a reason\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			allow, err := loadStartAllowlist(&repo{root: root}, "starts.allow")
			if err != nil {
				t.Fatal(err)
			}
			got := goroutinesOf(t, allow, map[string]string{"internal/work/work.go": source})
			if len(got) != len(tc.want) {
				t.Fatalf("findings = %q, want %d", got, len(tc.want))
			}
			for i, want := range tc.want {
				if !strings.HasPrefix(got[i], want) {
					t.Errorf("finding %d = %q, want %q", i, got[i], want)
				}
			}
		})
	}
}

// TestGoroutineAllowlistFormat checks the lines that are no entry, and that a repository
// without the file excuses nothing.
func TestGoroutineAllowlistFormat(t *testing.T) {
	r := &repo{root: t.TempDir()}
	for _, bad := range []string{
		"internal/work/work.go serve",             // no reason
		"internal/work/work.go serve #",           // empty reason
		"internal/work/work.go # reason",          // no function
		"internal/work/ serve # reason",           // a directory
		"internal/work/work.go serve twice # why", // too many fields
	} {
		if err := os.WriteFile(filepath.Join(r.root, "starts.allow"), []byte(bad+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadStartAllowlist(r, "starts.allow"); err == nil || !strings.HasPrefix(err.Error(), "starts.allow:1: ") {
			t.Errorf("%q: %v, want an error about line 1", bad, err)
		}
	}
	if a, err := loadStartAllowlist(r, "missing"); err != nil || len(a.entries) != 0 {
		t.Errorf("missing allowlist: %v, %v", a, err)
	}
}
