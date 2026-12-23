// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestBounded keeps every user among a change's authors, however many
// commits it holds, and bounds the rest.
func TestBounded(t *testing.T) {
	var s Source
	s.Subject = strings.Repeat("é", 150)
	for i := range MaxAuthors + 5 {
		s.Authors = append(s.Authors, Author{Name: fmt.Sprint("dev ", i), Email: strings.Repeat("a", 300)})
	}
	s.Authors = append(s.Authors, Author{Name: "dev 1", Email: strings.Repeat("a", 300)}, Author{User: "alice"}, Author{User: "bob", Verified: true}, Author{User: "alice", Name: "A", Verified: true}, Author{User: "bob"}, Author{Name: "bad \xff name"})
	got := s.Bounded()
	if want := []Author{{User: "alice", Name: "A", Verified: true}, {User: "bob", Verified: true}}; !slices.Equal(got.Authors[:2], want) {
		t.Errorf("the users are %+v, want %+v", got.Authors[:2], want)
	}
	if n := len(got.Authors); n != 2+MaxAuthors+1 || got.Authors[n-1] != (Author{Name: "and 6 more"}) || len(got.Authors[2].Email) != maxAuthorText {
		t.Errorf("%d authors, the last %+v", n, got.Authors[n-1])
	}
	if got.ApprovalsNeeded() != 2 || !got.Authored("alice") || !got.Authored("bob") {
		t.Errorf("a bounded source needs %d approvals", got.ApprovalsNeeded())
	}
	if len(got.Subject) != maxSubject || !utf8.ValidString(got.Subject) {
		t.Errorf("the subject is %d bytes, valid: %t", len(got.Subject), utf8.ValidString(got.Subject))
	}
	if len(s.Authors) != MaxAuthors+11 || s.Authors[0].Name != "dev 0" {
		t.Error("Bounded changed its receiver")
	}
	if one := (Source{Subject: "fix\xff"}).Bounded(); one.Subject != "fix\uFFFD" || one.Authors != nil {
		t.Errorf("a title that is not UTF-8 reads %q", one.Subject)
	}
	// An é that starts below the bound and ends above it is left out whole.
	if one := (Source{Subject: "x" + strings.Repeat("é", 150)}).Bounded(); len(one.Subject) != maxSubject-1 || !utf8.ValidString(one.Subject) {
		t.Errorf("a title cut inside a character is %d bytes, valid: %t", len(one.Subject), utf8.ValidString(one.Subject))
	}
}

func TestGitSources(t *testing.T) {
	a := GitSource{URL: "https://git.example/shop", Branch: "main", Commit: "c1", At: testTime()}
	b := GitSource{URL: "https://git.example/shop", Branch: "release/1.x", Code: "RZ-CP-011", Error: "refused", Since: testTime()}
	if GitSourceKey(a.URL, a.Branch) == GitSourceKey(b.URL, b.Branch) || strings.Contains(GitSourceKey(b.URL, b.Branch), "/") {
		t.Error("two branches share a key, or a key holds a slash")
	}
	s := newStore(t, put(t, BucketGitSources, GitSourceKey(a.URL, a.Branch), a), put(t, BucketGitSources, GitSourceKey(b.URL, b.Branch), b))
	view(t, s, func(v controlstore.View) {
		got, err := GitSources(v)
		if err != nil || len(got) != 2 || !slices.Contains(got, a) || !slices.Contains(got, b) {
			t.Errorf("GitSources = %+v, %v", got, err)
		}
	})
}
