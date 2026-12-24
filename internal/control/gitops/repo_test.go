// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/gitsig"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
)

// options are the credentials most tests serve repositories with.
func options() gitserver.Options {
	return gitserver.Options{User: "ci", Token: "s3cret-token", Bearer: "b3arer-token"}
}

// overHTTPS returns the settings that reach the repository name of s.
func overHTTPS(t *testing.T, s *gitserver.Server, name string) config.Repository {
	t.Helper()
	return config.Repository{URL: s.URL(name), Branch: "main", CredentialsFile: s.CredentialsFile(t), CAFile: s.CAFile(t)}
}

// overSSH is overHTTPS for the SSH server.
func overSSH(t *testing.T, s *gitserver.Server, name string) config.Repository {
	t.Helper()
	return config.Repository{URL: s.SSHURL(name), Branch: "main", CredentialsFile: s.KeyFile(), KnownHostsFile: s.KnownHostsFile(t)}
}

// commitText writes a commit of files to main.
func commitText(t *testing.T, r *gitserver.Repo, message string, files map[string]string) string {
	t.Helper()
	return r.Commit(t, "main", gitserver.Commit{Files: gitserver.Text(files), Message: message})
}

// codeOf returns the RZ code of err.
func codeOf(err error) string {
	c, _ := errcode.CodeOf(err)
	return c
}

// TestFetch fetches a branch over both transports: the tip alone, nothing
// while the branch stands still, and only what is new when it moves.
func TestFetch(t *testing.T) {
	for name, settings := range map[string]func(*testing.T, *gitserver.Server, string) config.Repository{"https": overHTTPS, "ssh": overSSH} {
		t.Run(name, func(t *testing.T) {
			s := gitserver.Start(t, options())
			origin := s.Create("team/shop.git")
			commitText(t, origin, "first", map[string]string{"bundle/ruralz.yaml": "one", "README.md": "shop"})
			second := commitText(t, origin, "second", map[string]string{"bundle/ruralz.yaml": "two"})
			dir := t.TempDir()
			r := NewRepo(dir, settings(t, s, "team/shop.git"), nil)
			for range 2 {
				if tip, err := r.Fetch(t.Context(), nil); err != nil || tip != second {
					t.Fatalf("Fetch = %s, %v, want %s", tip, err, second)
				}
			}
			if reqs := origin.Requests(); len(reqs) != 1 || reqs[0].Depth != 1 || len(reqs[0].Haves) != 0 {
				t.Errorf("requests %+v, want one of depth 1", reqs)
			}
			c, err := r.Commit(second)
			if err != nil || c.Message != "second\n" || len(c.Parents) != 1 {
				t.Errorf("Commit = %+v, %v", c, err)
			}
			if _, err := r.Commit(c.Parents[0]); !errors.Is(err, errMissing) {
				t.Errorf("the parent of a shallow fetch = %v, want errMissing", err)
			}
			third := commitText(t, origin, "third", map[string]string{"bundle/ruralz.yaml": "three"})
			// A new process finds the repository the last one left.
			r = NewRepo(dir, settings(t, s, "team/shop.git"), nil)
			if tip, err := r.Fetch(t.Context(), nil); err != nil || tip != third {
				t.Fatalf("Fetch = %s, %v, want %s", tip, err, third)
			}
			last := origin.Requests()[1]
			if !slices.Equal(last.Haves, []string{second}) || !slices.Equal(last.Shallows, []string{second}) || last.Objects != 4 {
				t.Errorf("the second request %+v, want the commit, its two trees and its file beside %s", last, second)
			}
		})
	}
}

// TestFetchCredentials reads every form of the HTTPS credentials file for
// each connection.
func TestFetchCredentials(t *testing.T) {
	o := gitserver.Options{User: "git", Token: "s3cret-token", Bearer: "b3arer-token"}
	s := gitserver.Start(t, o)
	origin := s.Create("shop")
	tip := commitText(t, origin, "first", map[string]string{"bundle/ruralz.yaml": "one"})
	settings := overHTTPS(t, s, "shop")
	settings.CredentialsFile = filepath.Join(t.TempDir(), "credentials")
	r := NewRepo(t.TempDir(), settings, nil)
	for _, tt := range []struct{ name, file, wantErr string }{
		{"a token", "s3cret-token\n", ""},
		{"a user and a token", "git:s3cret-token", ""},
		{"a bearer token", "Bearer b3arer-token\n", ""},
		{"a wrong token", "other", "authentication required"},
		{"an empty file", "\n", "is empty"},
		{"two lines", "a\nb", "more than one line"},
	} {
		if err := os.WriteFile(settings.CredentialsFile, []byte(tt.file), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := r.Fetch(t.Context(), nil)
		if tt.wantErr == "" && (err != nil || got != tip) {
			t.Errorf("%s: Fetch = %q, %v", tt.name, got, err)
		}
		if tt.wantErr != "" && (codeOf(err) != CodeFetch || !strings.Contains(err.Error(), tt.wantErr) || strings.Contains(err.Error(), "s3cret")) {
			t.Errorf("%s: Fetch = %v, want RZ-CP-011 with %q", tt.name, err, tt.wantErr)
		}
	}
}

// TestFetchRefuses fails every fetch that is not proven to reach the
// configured server, or passes a bound, as RZ-CP-011.
func TestFetchRefuses(t *testing.T) {
	s := gitserver.Start(t, options())
	origin := s.Create("shop")
	commitText(t, origin, "first", map[string]string{"bundle/ruralz.yaml": strings.Repeat("one ", 500)})
	origin.Commit(t, "odd", gitserver.Commit{Message: "two authors", Committer: "Dev <dev@example.com> 1 +0000\nauthor Mallory <mallory@example.com>"})
	other := gitserver.Start(t, gitserver.Options{})
	other.Create("shop").Commit(t, "main", gitserver.Commit{Files: gitserver.Text(map[string]string{"a": "b"}), Message: "other"})
	write := func(name, text string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	host, port, err := net.SplitHostPort(s.SSHAddress())
	if err != nil {
		t.Fatal(err)
	}
	stranger := gitserver.NewSigningKey(t).Public()
	for _, tt := range []struct {
		name    string
		repo    func(*config.Repository)
		ssh     bool
		limits  func(*packLimits)
		handler func(http.ResponseWriter, *http.Request) bool
		want    string
	}{
		{name: "an unknown authority", repo: func(r *config.Repository) { r.CAFile = "" }, want: "certificate"},
		{name: "a file without certificates", repo: func(r *config.Repository) { r.CAFile = write("ca.pem", "no") }, want: "holds no PEM certificate"},
		{name: "a branch the repository lacks", repo: func(r *config.Repository) { r.Branch = "release" }, want: "no branch release"},
		{name: "a repository the server lacks", repo: func(r *config.Repository) { r.URL += "-gone" }, want: "repository not found"},
		{name: "a commit that Git does not write", repo: func(r *config.Repository) { r.Branch = "odd" }, want: "author: the header is repeated"},
		{name: "a redirect to another host", handler: func(w http.ResponseWriter, r *http.Request) bool {
			http.Redirect(w, r, other.URL("shop")+"/info/refs?service=git-upload-pack", http.StatusFound)
			return true
		}, want: "only on the URL's own host"},
		{name: "an answer in another protocol", handler: func(w http.ResponseWriter, _ *http.Request) bool {
			_, _ = w.Write([]byte("<html>sign in</html>"))
			return true
		}, want: "invalid pkt-len"},
		{name: "a refusal", handler: func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("\x1b[31mno access\nto this " + strings.Repeat("repository ", 1000)))
			return true
		}, want: "authorization failed: [31mno access to this repository"},
		{name: "a pack over the size limit", limits: func(l *packLimits) { l.bytes = 100 }, want: "limits of a fetch"},
		{name: "a pack over the object limit", limits: func(l *packLimits) { l.objects = 3 }, want: "holds 4 objects"},
		{name: "an object over the size limit", limits: func(l *packLimits) { l.object = 1999 }, want: "an object of 2000 bytes"},
		{name: "objects over their limit", limits: func(l *packLimits) { l.unpacked = 2000 }, want: "more than 2000 bytes"},
		{name: "another host key", ssh: true, repo: func(r *config.Repository) {
			r.KnownHostsFile = write("known", fmt.Sprintf("[%s]:%s %s\n", host, port, stranger))
		}, want: "host key is unknown"},
		{name: "a host key of another port", ssh: true, repo: func(r *config.Repository) {
			r.KnownHostsFile = write("known", host+" "+stranger+"\n")
		}, want: "lists no key of " + s.SSHAddress()},
		{name: "a known hosts file that is none", ssh: true, repo: func(r *config.Repository) { r.KnownHostsFile = write("known", "what is this\n") }, want: "knownHostsFile"},
		{name: "a file that is no key", ssh: true, repo: func(r *config.Repository) { r.CredentialsFile = write("key", "s3cret") }, want: "not an SSH private key"},
		{name: "a repository the SSH server lacks", ssh: true, repo: func(r *config.Repository) { r.URL += "-gone" }, want: "repository not found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			settings := overHTTPS(t, s, "shop")
			if tt.ssh {
				settings = overSSH(t, s, "shop")
			}
			if tt.repo != nil {
				tt.repo(&settings)
			}
			r := NewRepo(t.TempDir(), settings, nil)
			if tt.limits != nil {
				tt.limits(&r.limits)
			}
			s.Intercept(tt.handler)
			defer s.Intercept(nil)
			_, err := r.Fetch(t.Context(), nil)
			if codeOf(err) != CodeFetch || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Fetch = %v, want RZ-CP-011 with %q", err, tt.want)
			}
			if err != nil && (strings.Contains(err.Error(), "s3cret") || strings.ContainsAny(err.Error(), "\n\x1b")) {
				t.Errorf("the error %q holds a credential or a control character", err)
			}
		})
	}
	t.Run("an SSH server that never answers", func(t *testing.T) {
		var lc net.ListenConfig
		silent, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = silent.Close() }()
		settings := overSSH(t, s, "shop")
		settings.URL = "ssh://git@" + silent.Addr().String() + "/shop"
		host, port, err := net.SplitHostPort(silent.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		settings.KnownHostsFile = write("known", fmt.Sprintf("[%s]:%s %s\n", host, port, stranger))
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			conn, err := silent.Accept()
			if err != nil {
				return
			}
			// The client is in its handshake, which only the relay can end.
			cancel()
			_, _ = conn.Read(make([]byte, 1))
			_ = conn.Close()
		}()
		if _, err := NewRepo(t.TempDir(), settings, nil).Fetch(ctx, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("Fetch = %v, want the canceled context", err)
		}
	})
}

// TestFetchHistory deepens a fetch until it holds the commits recorded
// before, and asks for the full depth once per tip when one is gone.
func TestFetchHistory(t *testing.T) {
	for _, shallow := range []bool{true, false} {
		t.Run(fmt.Sprintf("shallow %v", shallow), func(t *testing.T) {
			s := gitserver.Start(t, gitserver.Options{NoShallow: !shallow})
			origin := s.Create("shop")
			var ids []string
			for i := range 120 {
				ids = append(ids, commitText(t, origin, fmt.Sprintf("commit %d", i), map[string]string{"n": fmt.Sprint(i)}))
			}
			r := NewRepo(t.TempDir(), config.Repository{URL: s.URL("shop"), Branch: "main", CAFile: s.CAFile(t)}, nil)
			tip, err := r.Fetch(t.Context(), []string{ids[110]})
			if err != nil {
				t.Fatal(err)
			}
			span, err := r.Since(t.Context(), tip, ids[110])
			if err != nil || !span.Complete || len(span.Commits) != 9 || span.Commits[0].ID != ids[119] || span.Commits[8].ID != ids[111] {
				t.Errorf("Since = %+v, %v", span, err)
			}
			if _, err := r.Fetch(t.Context(), []string{ids[10], ids[110]}); err != nil {
				t.Fatal(err)
			}
			if span, err := r.Since(t.Context(), tip, ids[10]); err != nil || !span.Complete || len(span.Commits) != 109 {
				t.Errorf("Since of a deep commit = %d commits, complete %v, %v", len(span.Commits), span.Complete, err)
			}
			gone := strings.Repeat("1", 40)
			for range 3 {
				if _, err := r.Fetch(t.Context(), []string{gone}); err != nil {
					t.Fatal(err)
				}
			}
			if span, err := r.Since(t.Context(), tip, gone); err != nil || span.Complete {
				t.Errorf("Since of an unknown commit = %+v, %v", span, err)
			}
			var depths []int
			for _, q := range origin.Requests() {
				depths = append(depths, q.Depth)
			}
			want := []int{firstHistory, MaxHistory}
			if !shallow {
				want = []int{0}
			}
			if !slices.Equal(depths, want) {
				t.Errorf("fetched at depths %v, want %v", depths, want)
			}
		})
	}
}

// TestFetchLargeHistory keeps the tip when the history below it passes the
// limits.
func TestFetchLargeHistory(t *testing.T) {
	s := gitserver.Start(t, gitserver.Options{})
	origin := s.Create("shop")
	var ids []string
	for i := range 20 {
		ids = append(ids, commitText(t, origin, "large", map[string]string{"n": strings.Repeat(fmt.Sprint(i), 1000)}))
	}
	r := NewRepo(t.TempDir(), config.Repository{URL: s.URL("shop"), Branch: "main", CAFile: s.CAFile(t)}, nil)
	r.limits.objects = 10
	tip, err := r.Fetch(t.Context(), ids[:1])
	if err != nil || tip != ids[19] {
		t.Fatalf("Fetch = %s, %v", tip, err)
	}
	if _, err := r.Tree(tip, "."); err != nil {
		t.Errorf("the tip's tree: %v", err)
	}
	if span, err := r.Since(t.Context(), tip, ids[0]); err != nil || span.Complete {
		t.Errorf("Since = %+v, %v, want an incomplete span", span, err)
	}
}

// TestRepositoryBounds fetches a repository anew once its packs outgrow
// their bound, and when the directory on disk is damaged.
func TestRepositoryBounds(t *testing.T) {
	s := gitserver.Start(t, gitserver.Options{})
	origin := s.Create("shop")
	r := NewRepo(t.TempDir(), config.Repository{URL: s.URL("shop"), Branch: "main", CAFile: s.CAFile(t)}, nil)
	r.limits.bytes = 3000
	packs := func() int {
		m, err := filepath.Glob(filepath.Join(r.dir, "objects", "pack", "*.pack"))
		if err != nil {
			t.Fatal(err)
		}
		return len(m)
	}
	most, dropped := 0, false
	for i := range 40 {
		tip := commitText(t, origin, "more", map[string]string{"n": fmt.Sprint(i)})
		if got, err := r.Fetch(t.Context(), nil); err != nil || got != tip {
			t.Fatalf("Fetch = %s, %v, want %s", got, err, tip)
		}
		if _, err := r.Commit(tip); err != nil {
			t.Fatal(err)
		}
		n := packs()
		dropped = dropped || n < most
		most = max(most, n)
	}
	if !dropped {
		t.Errorf("%d packs were never replaced", most)
	}
	if err := os.WriteFile(filepath.Join(r.dir, "config"), []byte("[core\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tip := commitText(t, origin, "after the damage", map[string]string{"n": "x"})
	r = NewRepo(filepath.Dir(r.dir), r.r, nil)
	if got, err := r.Fetch(t.Context(), nil); err != nil || got != tip {
		t.Errorf("Fetch over a damaged repository = %s, %v", got, err)
	}
	crashed := r.dir + incoming + "1"
	if err := os.WriteFile(crashed, []byte("PACK"), 0o600); err != nil {
		t.Fatal(err)
	}
	commitText(t, origin, "after a crash", map[string]string{"n": "y"})
	if _, err := r.Fetch(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if left, err := filepath.Glob(r.dir + incoming + "*"); err != nil || len(left) != 0 {
		t.Errorf("spooled packs left behind: %v, %v", left, err)
	}
	if err := Sweep(filepath.Dir(r.dir), []config.Repository{r.r}); err != nil || packs() == 0 {
		t.Errorf("Sweep of a configured repository: %v, %d packs", err, packs())
	}
	if err := Sweep(filepath.Dir(r.dir), nil); err != nil || packs() != 0 {
		t.Errorf("Sweep of a repository no source names: %v, %d packs", err, packs())
	}
}

// TestSince lists what a branch gained: across a merge, and incomplete
// after a rewrite or past the fetched history.
func TestSince(t *testing.T) {
	s := gitserver.Start(t, gitserver.Options{})
	origin := s.Create("shop")
	commit := func(branch, message string, parents ...string) string {
		return origin.Commit(t, branch, gitserver.Commit{Files: gitserver.Text(map[string]string{message: "x"}), Message: message, Parents: parents})
	}
	root := commit("main", "root")
	fork := commit("main", "fork", root)
	base := commit("main", "base", fork)
	side1 := commit("side", "side1", fork)
	side2 := commit("side", "side2", side1)
	merge := commit("main", "merge", base, side2)
	tip := commit("main", "tip", merge)
	r := NewRepo(t.TempDir(), config.Repository{URL: s.URL("shop"), Branch: "main", CAFile: s.CAFile(t)}, nil)
	if _, err := r.Fetch(t.Context(), []string{base}); err != nil {
		t.Fatal(err)
	}
	ids := func(s Span) []string {
		var out []string
		for _, c := range s.Commits {
			out = append(out, c.ID)
		}
		slices.Sort(out)
		return out
	}
	want := []string{side1, side2, merge, tip}
	slices.Sort(want)
	if span, err := r.Since(t.Context(), tip, base); err != nil || !span.Complete || !slices.Equal(ids(span), want) {
		t.Errorf("Since across a merge = %v, complete %v, %v, want %v", ids(span), span.Complete, err, want)
	}
	if span, err := r.Since(t.Context(), tip, strings.ToUpper(tip)); err != nil || !span.Complete || len(span.Commits) != 0 {
		t.Errorf("Since itself = %+v, %v", span, err)
	}
	// The branch is rewritten: base is an ancestor of the new tip no more.
	rewritten := commit("main", "rewritten", fork)
	if _, err := r.Fetch(t.Context(), []string{base}); err != nil {
		t.Fatal(err)
	}
	if span, err := r.Since(t.Context(), rewritten, base); err != nil || span.Complete || span.Truncated {
		t.Errorf("Since after a rewrite = %+v, %v", span, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Since(ctx, rewritten, base); !errors.Is(err, context.Canceled) {
		t.Errorf("Since with an ended context = %v", err)
	}
}

// TestPropose records an edit and then pushes it to a branch of its own, on
// the newest commit when the files it edits stand still, and refuses it as
// RZ-CP-012 when one changed or the server refuses the push.
func TestPropose(t *testing.T) {
	for name, settings := range map[string]func(*testing.T, *gitserver.Server, string) config.Repository{"https": overHTTPS, "ssh": overSSH} {
		t.Run(name, func(t *testing.T) {
			s := gitserver.Start(t, options())
			origin := s.Create("shop")
			base := origin.Commit(t, "main", gitserver.Commit{Message: "base", Files: gitserver.Text(map[string]string{
				"bundle/ruralz.yaml": "gateway", "bundle/routes/a.yaml": "a", "bundle/routes/b.yaml": "b", "bundle/old/c.yaml": "c", "README.md": "shop",
			}), Links: map[string]string{"bundle/link.yaml": "ruralz.yaml"}})
			r := NewRepo(t.TempDir(), settings(t, s, "shop"), nil)
			if _, err := r.Fetch(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			who := gitsig.Identity{Name: "alice", Email: "alice@ruralz.invalid"}
			draft := func(branch string, files ...EditedFile) Draft {
				return Draft{Base: base, Directory: "bundle", Files: files, Branch: branch, Author: who, Committer: gitsig.Identity{Name: "Ruralz Control", Email: "control@ruralz.invalid"}, Message: "Edit the routes\r\n\r\nBecause."}
			}
			moved := commitText(t, origin, "another file", map[string]string{"bundle/routes/b.yaml": "b2", "README.md": "shops"})
			var recorded []string
			record := func(commit, tip string) error {
				if origin.Tip("ruralz/staging/1") != "" {
					t.Error("the branch was pushed before the commit was recorded")
				}
				recorded = append(recorded, commit+" on "+tip)
				return nil
			}
			id, tip, err := r.Propose(t.Context(), draft("ruralz/staging/1",
				EditedFile{Path: "routes/a.yaml", Data: []byte("a2")}, EditedFile{Path: "old/c.yaml", Delete: true},
				EditedFile{Path: "new/deep/d.yaml", Data: []byte("d")}, EditedFile{Path: "routes/none.yaml", Delete: true}), record)
			if err != nil || tip != moved {
				t.Fatalf("Propose = %s on %s, %v, want on %s", id, tip, err, moved)
			}
			if !slices.Equal(recorded, []string{id + " on " + moved}) {
				t.Errorf("Propose recorded %q, want %s on %s", recorded, id, moved)
			}
			if origin.Tip("ruralz/staging/1") != id || origin.Tip("main") != moved {
				t.Errorf("the branch is at %s and main at %s", origin.Tip("ruralz/staging/1"), origin.Tip("main"))
			}
			want := map[string]string{
				"bundle/ruralz.yaml": "gateway", "bundle/routes/a.yaml": "a2", "bundle/routes/b.yaml": "b2", "bundle/new/deep/d.yaml": "d",
				"README.md": "shops", "bundle/link.yaml": "ruralz.yaml",
			}
			if got := origin.Files(t, id); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("the pushed commit holds %v, want %v", got, want)
			}
			c, err := gitsig.ParseCommit(origin.Object(t, id))
			if err != nil || c.Author.Name != "alice" || c.Committer.Name != "Ruralz Control" || c.Message != "Edit the routes\n\nBecause.\n" || !slices.Equal(c.Parents, []string{moved}) {
				t.Errorf("the pushed commit is %+v, %v", c, err)
			}
			for _, tt := range []struct {
				name  string
				draft Draft
				code  string
				want  string
			}{
				{"a file that changed since", draft("ruralz/staging/2", EditedFile{Path: "routes/b.yaml", Data: []byte("mine")}), CodeWriteBack, "routes/b.yaml changed"},
				{"a branch that exists", draft("ruralz/staging/1", EditedFile{Path: "routes/a.yaml", Data: []byte("a3")}), CodeWriteBack, "the branch exists"},
				{"an edit without effect", draft("ruralz/staging/3", EditedFile{Path: "routes/a.yaml", Data: []byte("a")}), CodeRequest, ErrNoEffect.Error()},
				{"no edit", draft("ruralz/staging/3"), CodeRequest, ErrNoEffect.Error()},
				{"a path outside the Bundle", draft("ruralz/staging/3", EditedFile{Path: "../README.md", Data: []byte("a")}), CodeRequest, "not the path"},
				{"a file twice", draft("ruralz/staging/3", EditedFile{Path: "x", Data: []byte("a")}, EditedFile{Path: "x", Data: []byte("b")}), CodeRequest, "edited twice"},
				{"a symbolic link", draft("ruralz/staging/3", EditedFile{Path: "link.yaml", Data: []byte("a")}), CodeRequest, "not a regular file"},
				{"a file below a file", draft("ruralz/staging/3", EditedFile{Path: "ruralz.yaml/a.yaml", Data: []byte("a")}), CodeRequest, "not a directory"},
				{"no message", func() Draft {
					d := draft("ruralz/staging/3", EditedFile{Path: "x", Data: []byte("a")})
					d.Message = " \n"
					return d
				}(), CodeRequest, "needs a message"},
				{"a control character in the message", func() Draft {
					d := draft("ruralz/staging/3", EditedFile{Path: "x", Data: []byte("a")})
					d.Message = "Edit\x1b[2J"
					return d
				}(), CodeRequest, "control character"},
				{"a long message", func() Draft {
					d := draft("ruralz/staging/3", EditedFile{Path: "x", Data: []byte("a")})
					d.Message = strings.Repeat("a", maxMessageBytes+1)
					return d
				}(), CodeRequest, "more than 16384 bytes"},
			} {
				refuse := func(string, string) error {
					t.Errorf("%s: Propose recorded a commit it does not push", tt.name)
					return nil
				}
				if tt.name == "a branch that exists" {
					refuse = func(string, string) error { return nil }
				}
				if _, _, err := r.Propose(t.Context(), tt.draft, refuse); err == nil || codeOf(err) != tt.code || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("%s: Propose = %v, want %s %q", tt.name, err, tt.code, tt.want)
				}
			}
			origin.Refuse("protected by policy")
			recorded = nil
			id, tip, err = r.Propose(t.Context(), draft("ruralz/staging/4", EditedFile{Path: "routes/a.yaml", Data: []byte("a4")}), func(commit, tip string) error {
				recorded = append(recorded, commit+" on "+tip)
				return nil
			})
			if codeOf(err) != CodeWriteBack || !strings.Contains(err.Error(), "protected by policy") {
				t.Errorf("a refused push = %v", err)
			}
			if !slices.Equal(recorded, []string{id + " on " + tip}) {
				t.Errorf("a refused push of %s on %s was recorded as %q", id, tip, recorded)
			}
			gone := draft("ruralz/staging/5", EditedFile{Path: "routes/a.yaml", Data: []byte("a5")})
			gone.Base = strings.Repeat("2", 40)
			if _, _, err := r.Propose(t.Context(), gone, nil); codeOf(err) != CodeWriteBack || !strings.Contains(err.Error(), "cannot be read") {
				t.Errorf("an unknown base = %v", err)
			}
			origin.Refuse("")
			failed := errors.New("no leader")
			if _, _, err := r.Propose(t.Context(), draft("ruralz/staging/6", EditedFile{Path: "routes/a.yaml", Data: []byte("a6")}), func(string, string) error { return failed }); !errors.Is(err, failed) || origin.Tip("ruralz/staging/6") != "" {
				t.Errorf("a commit that was not recorded = %v, and its branch is at %q", err, origin.Tip("ruralz/staging/6"))
			}
		})
	}
}

// TestHangUp repeats a session the server ends before it answered, a
// bounded number of times, and finds out what became of a push whose answer
// was lost.
func TestHangUp(t *testing.T) {
	s := gitserver.Start(t, options())
	origin := s.Create("shop")
	base := commitText(t, origin, "base", map[string]string{"bundle/ruralz.yaml": "gateway"})
	r := NewRepo(t.TempDir(), overSSH(t, s, "shop"), nil)
	for _, how := range []gitserver.Early{gitserver.HangUpUnread, gitserver.HangUpUnanswered} {
		s.HangUp(maxSessions, how)
		if _, err := r.Fetch(t.Context(), nil); codeOf(err) != CodeFetch || !strings.Contains(err.Error(), errHungUp.Error()) {
			t.Errorf("Fetch from a server that always hangs up = %v", err)
		}
	}
	s.HangUp(maxSessions-1, gitserver.HangUpUnread)
	if tip, err := r.Fetch(t.Context(), nil); err != nil || tip != base {
		t.Fatalf("Fetch = %s, %v, want %s", tip, err, base)
	}
	who := gitsig.Identity{Name: "alice", Email: "alice@ruralz.invalid"}
	for i, how := range []gitserver.Early{gitserver.HangUpUnread, gitserver.HangUpUnanswered, gitserver.HangUpDone} {
		branch := fmt.Sprintf("ruralz/staging/%d", i)
		draft := Draft{Base: base, Directory: "bundle", Files: []EditedFile{{Path: "a.yaml", Data: []byte(branch)}}, Branch: branch, Author: who, Committer: who, Message: "Edit"}
		// The fetch before the push takes no pack, so the push meets the end.
		s.HangUp(2, how)
		if id, _, err := r.Propose(t.Context(), draft, func(string, string) error { return nil }); err != nil || origin.Tip(branch) != id {
			t.Errorf("Propose with end %d = %s, %v, and the branch is at %s", how, id, err, origin.Tip(branch))
		}
		s.HangUp(0, how)
	}
	last := Draft{Base: base, Directory: "bundle", Files: []EditedFile{{Path: "a.yaml", Data: []byte("x")}}, Branch: "ruralz/staging/9", Author: who, Committer: who, Message: "Edit"}
	for _, how := range []gitserver.Early{gitserver.HangUpUnread, gitserver.HangUpUnanswered} {
		s.HangUp(3*maxSessions, how)
		if _, _, err := r.Propose(t.Context(), last, func(string, string) error { return nil }); codeOf(err) != CodeWriteBack || !strings.Contains(err.Error(), errHungUp.Error()) {
			t.Errorf("Propose to a server that always hangs up = %v, want RZ-CP-012", err)
		}
	}
	if origin.Tip("ruralz/staging/9") != "" {
		t.Error("the refused push made a branch")
	}
}

// TestPushWithoutAReport: a server that answers a push without a report on
// its branch has not said that it took it. The push has succeeded once the
// server has the branch at the commit, and is sent again when it has not, a
// bounded number of times.
func TestPushWithoutAReport(t *testing.T) {
	for name, answer := range map[string]string{
		"an empty answer":             "",
		"a report without the branch": "000eunpack ok\n0000",
	} {
		for _, tt := range []struct {
			name string
			// takes is the push that takes effect, 0 for none, and late has it
			// do so only as the next session starts.
			takes  int
			late   bool
			pushes int
		}{
			{"taken", 1, false, 1},
			{"taken late", 1, true, 1},
			{"taken the second time", 2, false, 2},
			{"never taken", 0, false, maxSessions},
		} {
			t.Run(name+", "+tt.name, func(t *testing.T) {
				s := gitserver.Start(t, options())
				origin := s.Create("shop")
				base := commitText(t, origin, "base", map[string]string{"bundle/ruralz.yaml": "gateway"})
				r := NewRepo(t.TempDir(), overHTTPS(t, s, "shop"), nil)
				var (
					mu     sync.Mutex
					pushes int
					kept   *http.Request
				)
				s.Intercept(func(w http.ResponseWriter, req *http.Request) bool {
					mu.Lock()
					defer mu.Unlock()
					if !strings.HasSuffix(req.URL.Path, "/git-receive-pack") {
						if kept != nil && req.URL.Query().Get("service") == "git-receive-pack" {
							s.Answer(httptest.NewRecorder(), kept)
							kept = nil
						}
						return false
					}
					body, err := io.ReadAll(req.Body)
					if err != nil {
						t.Errorf("read the push: %v", err)
					}
					req.Body = io.NopCloser(bytes.NewReader(body))
					if pushes++; pushes == tt.takes && tt.late {
						kept = req
					} else if pushes == tt.takes {
						s.Answer(httptest.NewRecorder(), req)
					}
					_, _ = io.WriteString(w, answer)
					return true
				})
				who := gitsig.Identity{Name: "alice", Email: "alice@ruralz.invalid"}
				draft := Draft{Base: base, Directory: "bundle", Files: []EditedFile{{Path: "a.yaml", Data: []byte("a")}}, Branch: "ruralz/staging/1", Author: who, Committer: who, Message: "Edit"}
				id, _, err := r.Propose(t.Context(), draft, func(string, string) error { return nil })
				switch tip := origin.Tip(draft.Branch); {
				case tt.takes == 0:
					if codeOf(err) != CodeWriteBack || !strings.Contains(err.Error(), errHungUp.Error()) || tip != "" {
						t.Errorf("Propose = %v, and the branch is at %q, want RZ-CP-012 and no branch", err, tip)
					}
				case err != nil || tip != id:
					t.Errorf("Propose = %s, %v, and the branch is at %q", id, err, tip)
				}
				mu.Lock()
				defer mu.Unlock()
				if pushes != tt.pushes {
					t.Errorf("%d pushes, want %d", pushes, tt.pushes)
				}
			})
		}
	}
}

// TestCheckEditPath refuses the paths an edit cannot have.
func TestCheckEditPath(t *testing.T) {
	for p, ok := range map[string]bool{
		"ruralz.yaml": true, "overlays/staging/a.yaml": true, ".ruralzignore": true,
		"": false, ".": false, "/a": false, "a/": false, "a//b": false, "a/../b": false, ".git/config": false, "a/.GIT/x": false, "a\\b": false, "a\nb": false,
	} {
		if err := CheckEditPath(p); (err == nil) != ok {
			t.Errorf("CheckEditPath(%q) = %v", p, err)
		}
	}
}

// TestDeltaTarget reads the size a delta makes, of which its header in a
// pack says nothing.
func TestDeltaTarget(t *testing.T) {
	for _, tt := range []struct {
		name string
		head []byte
		want int64
		ok   bool
	}{
		{"small", []byte{5, 7, 0x90}, 7, true},
		{"large", append([]byte{0x80, 1}, 0x80, 0x80, 0x80, 0x80, 0x10), 1 << 32, true},
		{"cut", []byte{5, 0x80}, 0, false},
		{"endless", bytes.Repeat([]byte{0x80}, 20), 0, false},
	} {
		if got, err := deltaTarget(tt.head); got != tt.want || (err == nil) != tt.ok {
			t.Errorf("%s: deltaTarget = %d, %v, want %d", tt.name, got, err, tt.want)
		}
	}
}
