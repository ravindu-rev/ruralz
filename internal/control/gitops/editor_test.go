// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
)

// TestEditorReads lists and reads the files of an Environment's Bundle at
// the newest commit and at an earlier one, with an edit applied, and says
// why it cannot.
func TestEditorReads(t *testing.T) {
	r := newRig(t)
	r.cfg.CRD.Bindings = []config.CRDBinding{{Namespace: "shop", Environment: "dev"}}
	first := r.commit(t, "first", shop(map[string]string{"bundle/README.md": "the shop"}))
	if _, err := r.Bundle("prod", "", nil); !errors.Is(err, access.ErrNotFound) {
		t.Errorf("an Environment nothing defines yet = %v, want ErrNotFound", err)
	}
	r.lead(t)
	r.built(t, "prod", first)
	r.due(t, PollInterval)
	big := bytes.Repeat([]byte("#"), int(loader.DefaultMaxSourceBytes)+1)
	second := r.origin.Commit(t, "main", gitserver.Commit{
		Files: map[string][]byte{"bundle/routes.yaml": []byte(routeDoc + "# two\n"), "bundle/big.txt": big}, Links: map[string]string{"bundle/link.yaml": "routes.yaml"}, Message: "second",
	})
	r.advance(t, PollInterval)
	r.built(t, "prod", second)

	b, err := r.Bundle("prod", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if b.Commit != second || b.Tip != second || b.URL != r.server.URL("shop") || b.Branch != "main" || b.Directory != "bundle" || b.Environment.Name != "prod" {
		t.Errorf("Bundle = %+v", b)
	}
	list := func(b *Bundle) string {
		t.Helper()
		files, truncated, err := b.List()
		if err != nil || truncated {
			t.Fatalf("List = %t, %v", truncated, err)
		}
		var out []string
		for _, f := range files {
			out = append(out, fmt.Sprintf("%s:%d", f.Path, f.Bytes))
		}
		return strings.Join(out, " ")
	}
	if got, want := list(b), fmt.Sprintf("README.md:8 big.txt:%d routes.yaml:%d ruralz.yaml:%d upstreams.yaml:%d", len(big), len(routeDoc)+6, len(gatewayDoc), len(upstreamDoc)); got != want {
		t.Errorf("List = %s, want %s", got, want)
	}
	if data, err := b.File("routes.yaml"); err != nil || string(data) != routeDoc+"# two\n" {
		t.Errorf("File = %q, %v", data, err)
	}
	for name, want := range map[string]string{"none.yaml": "", "link.yaml": "", "big.txt": CodeRequest, "../control/environments.yaml": CodeRequest, ".": CodeRequest} {
		if _, err := b.File(name); codeOf(err) != want || want == "" && !errors.Is(err, access.ErrNotFound) {
			t.Errorf("File(%s) = %v, want %q", name, err, want)
		}
	}
	if b, err = r.Bundle("prod", first, []EditedFile{{Path: "routes.yaml", Delete: true}, {Path: "new/a.yaml", Data: []byte("a")}}); err != nil || b.Commit != first || b.Tip != second {
		t.Fatalf("Bundle at the first commit = %+v, %v", b, err)
	}
	if got, want := list(b), fmt.Sprintf("README.md:8 new/a.yaml:1 ruralz.yaml:%d upstreams.yaml:%d", len(gatewayDoc), len(upstreamDoc)); got != want {
		t.Errorf("the edited Bundle lists %s, want %s", got, want)
	}
	blob := plumbing.ComputeHash(plumbing.BlobObject, []byte(gatewayDoc)).String()
	for name, tt := range map[string]struct {
		environment, commit string
		edits               []EditedFile
		code                string
	}{
		"an unknown Environment":    {environment: "qa"},
		"a CRD source":              {environment: "dev", code: CodeRequest},
		"a commit never fetched":    {environment: "prod", commit: strings.Repeat("0", 40)},
		"an object that is a file":  {environment: "prod", commit: blob},
		"a short commit":            {environment: "prod", commit: first[:12], code: CodeRequest},
		"an edit of another folder": {environment: "prod", edits: []EditedFile{{Path: "../x"}}, code: CodeRequest},
		"an edit of a link":         {environment: "prod", edits: []EditedFile{{Path: "link.yaml", Data: []byte("x")}}, code: CodeRequest},
	} {
		if _, err := r.Bundle(tt.environment, tt.commit, tt.edits); codeOf(err) != tt.code || tt.code == "" && !errors.Is(err, access.ErrNotFound) {
			t.Errorf("%s: %v, want %q", name, err, tt.code)
		}
	}
	// Asking for an object of another kind is no sign of a damaged disk.
	if _, now := r.stateOf(r.cfg.Git.Repository); now.failure != "" || r.branches[r.cfg.Git.Repository].repo.damaged.Load() {
		t.Error("a request marked the repository as damaged")
	}
	// A branch no fetch has reached says so. The leader term, which may still
	// read the configuration that changes here, ends first.
	r.halt()
	r.cfg.Git.Bundles = []config.GitBundle{{Repository: r.repository(t, "none"), Directory: "bundle", Environments: []string{"prod"}}}
	if _, err := r.Bundle("prod", "", nil); codeOf(err) != CodeFetch {
		t.Errorf("a branch not fetched = %v, want RZ-CP-011", err)
	}
	// So does a Bundle whose directory is a link.
	r.cfg.Git.Bundles = nil
	r.origin.Commit(t, "main", gitserver.Commit{Files: gitserver.Text(map[string]string{"x": "x"}), Links: map[string]string{"shop": "bundle"}, Message: "link"})
	r.cfg.Git.Bundles = []config.GitBundle{{Repository: r.cfg.Git.Repository, Directory: "shop", Environments: []string{"prod"}}}
	r.lead(t)
	r.due(t, PollInterval)
	if _, err := r.Bundle("prod", "", nil); codeOf(err) != CodeRequest || !strings.Contains(err.Error(), "shop is a symbolic link") {
		t.Errorf("a linked Bundle = %v, want RZ-CP-025", err)
	}
}

// TestSubmit commits an edit for a user, records it before the push, and
// takes the user for its verified author once it is merged.
func TestSubmit(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	r.built(t, "prod", first)
	by := builder.By{Actor: audit.Actor{Kind: "user", Name: "alice"}, Role: access.RoleEditor, Address: "192.0.2.1:1"}
	edit := Submission{
		Environment: "prod", Base: first, Files: []EditedFile{{Path: "routes.yaml", Data: []byte(strings.Replace(routeDoc, "/orders", "/v2/orders", 1))}},
		Message: "Move the orders\n\nTo version 2.", User: "alice", By: by,
	}
	w, err := r.Submit(t.Context(), edit)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(w.Branch, "ruralz/prod/") || w.Branch != strings.ToLower(w.Branch) || r.origin.Tip(w.Branch) != w.Commit || w.Base != first || w.User != "alice" || r.origin.Tip("main") != first {
		t.Fatalf("Submit = %+v, the branch is at %s", w, r.origin.Tip(w.Branch))
	}
	raw := string(r.origin.Object(t, w.Commit))
	at := r.clk.Now().Unix()
	for _, want := range []string{
		"parent " + first + "\n", fmt.Sprintf("author alice <alice@ruralz.invalid> %d +0000\n", at), fmt.Sprintf("committer Ruralz Control <control@ruralz.invalid> %d +0000\n", at), "\n\nMove the orders\n\nTo version 2.\n",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("the commit lacks %q:\n%s", want, raw)
		}
	}
	files := r.origin.Files(t, w.Commit)
	if !strings.Contains(files["bundle/routes.yaml"], "/v2/orders") || files[environments] == "" || len(files) != 4 {
		t.Errorf("the commit holds %v", files)
	}
	recorded := func(commit string) bool {
		t.Helper()
		ok := false
		if err := view(r.store, func(v controlstore.View) (err error) {
			_, ok, err = fleet.WriteBackOf(v, commit)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !recorded(w.Commit) {
		t.Error("the write-back is not recorded")
	}
	last := func() string { a := r.audits(t); return a[len(a)-1] }
	if got, want := last(), "user writeback.submitted success commit "+w.Commit+" on branch "+w.Branch+" of shop for Environment prod"; got != want {
		t.Errorf("the audit log ends with %q, want %q", got, want)
	}

	// Merged as it is, the commit is alice's; the tracked branch moved.
	merged := r.origin.Commit(t, "main", gitserver.Commit{Parents: []string{w.Commit}, Files: gitserver.Text(map[string]string{"NEWS.md": "x"}), Author: "Bob <bob@example.com>", Message: "news"})
	r.advance(t, PollInterval)
	if got := authorsOf(r.built(t, "prod", merged)); got != "alice true, Bob bob@example.com, earlier commits, Dev dev@example.com" {
		t.Errorf("the merged Revision is by %q", got)
	}
	r.due(t, PollInterval)

	// The file changed since the edit's base.
	entries := len(r.audits(t))
	if _, err := r.Submit(t.Context(), edit); codeOf(err) != CodeWriteBack {
		t.Errorf("a conflicting edit = %v, want RZ-CP-012", err)
	}
	if got := last(); len(r.audits(t)) != entries+1 || !strings.HasPrefix(got, "user writeback.submitted failure branch ruralz/prod/") || !strings.HasSuffix(got, " of shop for Environment prod: RZ-CP-012") {
		t.Errorf("the audit log ends with %q", got)
	}
	// The forge refuses the branch.
	edit.Base = merged
	edit.Files = []EditedFile{{Path: "more.yaml", Data: []byte("# more\n")}}
	r.origin.Refuse("branches of robots are closed")
	_, err = r.Submit(t.Context(), edit)
	if codeOf(err) != CodeWriteBack || !strings.Contains(err.Error(), "branches of robots are closed") {
		t.Errorf("a refused push = %v, want RZ-CP-012", err)
	}
	got := last()
	if len(r.audits(t)) != entries+3 || !strings.HasPrefix(got, "user writeback.submitted failure commit ") || !strings.HasSuffix(got, ": RZ-CP-012") {
		t.Errorf("the audit log ends with %q", got)
	}
	if commit := strings.Fields(got)[4]; recorded(commit) {
		t.Errorf("commit %s, which no branch holds, is still recorded", commit)
	}
	r.origin.Refuse("")
	// Without a Control Store that takes the record nothing is pushed.
	r.store.SetLeading(false)
	if _, err := r.Submit(t.Context(), edit); controlstore.CodeOf(err) != controlstore.CodeNoLeader {
		t.Errorf("Submit without a leader = %v, want RZ-CP-004", err)
	}
	r.store.SetLeading(true)
	// A client that goes away leaves in the audit log what became of its
	// push.
	for _, pushed := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		r.server.Intercept(func(_ http.ResponseWriter, req *http.Request) bool {
			if !strings.HasSuffix(req.URL.Path, "/git-receive-pack") {
				return false
			}
			if pushed {
				r.server.Answer(httptest.NewRecorder(), req)
			}
			cancel()
			// Once the body is read, the end of the connection ends req.
			_, _ = io.Copy(io.Discard, req.Body)
			<-req.Context().Done()
			return true
		})
		w, err := r.Submit(ctx, edit)
		r.server.Intercept(nil)
		result := "failure"
		if pushed {
			result = "success"
			if err != nil || r.origin.Tip(w.Branch) != w.Commit || !recorded(w.Commit) {
				t.Errorf("Submit of a client that went away after its push = %+v, %v", w, err)
			}
		} else if !errors.Is(err, context.Canceled) {
			t.Errorf("Submit of a client that went away = %v", err)
		}
		if got := last(); !strings.HasPrefix(got, "user writeback.submitted "+result+" commit ") {
			t.Errorf("the audit log ends with %q, want a %s", got, result)
		}
	}
	// Requests that cannot be done are no write-back.
	entries = len(r.audits(t))
	for name, tt := range map[string]struct {
		change func(*Submission)
		code   string
	}{
		"an unknown Environment": {func(s *Submission) { s.Environment = "qa" }, ""},
		"no base":                {func(s *Submission) { s.Base = "" }, CodeRequest},
		"no message":             {func(s *Submission) { s.Message = " " }, CodeRequest},
		"no change":              {func(s *Submission) { s.Files = []EditedFile{{Path: "ruralz.yaml", Data: []byte(gatewayDoc)}} }, CodeRequest},
		"a path outside":         {func(s *Submission) { s.Files = []EditedFile{{Path: "../control/environments.yaml", Delete: true}} }, CodeRequest},
	} {
		s := edit
		tt.change(&s)
		if _, err := r.Submit(t.Context(), s); codeOf(err) != tt.code || tt.code == "" && !errors.Is(err, access.ErrNotFound) {
			t.Errorf("%s: %v, want %q", name, err, tt.code)
		}
	}
	if n := len(r.audits(t)); n != entries {
		t.Errorf("refused requests left %d audit entries", n-entries)
	}
}

// TestSubmitConflict fetches the branch at once when an edit conflicts with a
// commit no poll and no webhook told of, so the editor can take it in.
func TestSubmitConflict(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	r.built(t, "prod", first)
	r.due(t, PollInterval)
	second := r.commit(t, "second", map[string]string{"bundle/routes.yaml": strings.Replace(routeDoc, "/orders", "/v2", 1)})
	if _, err := r.Submit(t.Context(), Submission{
		Environment: "prod", Base: first, Files: []EditedFile{{Path: "routes.yaml", Data: []byte(strings.Replace(routeDoc, "/orders", "/v3", 1))}},
		Message: "Version 3", User: "alice", By: builder.By{Actor: audit.Actor{Kind: "user", Name: "alice"}},
	}); codeOf(err) != CodeWriteBack {
		t.Fatalf("a conflicting edit = %v, want RZ-CP-012", err)
	}
	r.advance(t, kickGap)
	r.built(t, "prod", second)
	if b, err := r.Bundle("prod", "", nil); err != nil || b.Tip != second {
		t.Errorf("Bundle after the conflict = %+v, %v, want one at %s", b, err, second)
	}
}

// TestSubmitIdentity gives a user known by an email address that address.
func TestSubmitIdentity(t *testing.T) {
	r := newRig(t)
	first := r.commit(t, "first", shop(nil))
	r.lead(t)
	r.built(t, "prod", first)
	w, err := r.Submit(t.Context(), Submission{Environment: "prod", Base: first, Files: []EditedFile{{Path: "a.txt", Data: []byte("a")}}, Message: "a", User: "alice@example.com", By: builder.By{Actor: audit.Actor{Kind: "user", Name: "alice@example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	if raw := string(r.origin.Object(t, w.Commit)); !strings.Contains(raw, "author alice@example.com <alice@example.com> ") {
		t.Errorf("the commit is\n%s", raw)
	}
}

// TestListTruncated cuts a listing at MaxFiles.
func TestListTruncated(t *testing.T) {
	files := map[string][]byte{}
	for i := range MaxFiles + 1 {
		files[fmt.Sprintf("bundle/%05d", i)] = []byte("x")
	}
	repo, id := fetched(t, gitserver.Commit{Files: files, Message: "many"})
	tree, err := repo.Tree(id, "bundle")
	if err != nil {
		t.Fatal(err)
	}
	b := &Bundle{Files: tree}
	got, truncated, err := b.List()
	if err != nil || !truncated || len(got) != MaxFiles || got[0].Path != "00000" || !slices.IsSortedFunc(got, func(a, b File) int { return strings.Compare(a.Path, b.Path) }) {
		t.Errorf("List = %d files, %t, %v", len(got), truncated, err)
	}
	if _, err := fs.Stat(tree, "20000"); err != nil {
		t.Error(err)
	}
}
