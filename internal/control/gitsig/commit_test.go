// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitsig

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// TestParseCommit reads every field of a commit, a root and a merge
// included, and leaves the signature headers out of the payload.
func TestParseCommit(t *testing.T) {
	c, err := ParseCommit([]byte(unsigned))
	if err != nil {
		t.Fatal(err)
	}
	if c.Tree != "2e81171448eb9f2ee3821e3d447aa6b2fe3ddba1" || !slices.Equal(c.Parents, []string{"fef5b7801475efae0a0659a95f95f46f55e51830"}) ||
		c.Author.Name != "Dana Author" || c.Author.Email != "dana@example.test" || c.Author.Time.Format("2006-01-02T15:04:05Z07:00") != "2026-06-01T10:11:12+02:00" ||
		c.Committer.Name != "Robin Merger" || c.Committer.Time.Format("2006-01-02T15:04:05Z07:00") != "2026-06-01T05:41:12-03:30" ||
		c.Message != "change the file\n\nWith a body.\n" || c.Signed() {
		t.Errorf("ParseCommit = %+v", c)
	}
	c, err = ParseCommit(fixture(t, "openpgp-ed25519.commit"))
	if err != nil || !c.Signed() || len(c.Parents) != 0 || strings.Contains(string(c.payload), "gpgsig") || !strings.HasSuffix(string(c.payload), "+0200\n\nadd a file\n\nWith a body.\n") {
		t.Errorf("a signed root commit = %+v, %v", c, err)
	}
	head, body, _ := strings.Cut(unsigned, "\n\n")
	extended := strings.Replace(head, "author ", "parent "+strings.Repeat("a", 40)+"\nauthor ", 1) +
		"\nencoding ISO-8859-1\nmergetag object x\n type commit\n \n tag one\nmergetag object y\n type commit\n" +
		"gpgsig-sha256 -----BEGIN SSH SIGNATURE-----\n AAAA\n -----END SSH SIGNATURE-----\nHG:rename a:b\n\n" + body
	c, err = ParseCommit([]byte(extended))
	if err != nil || len(c.Parents) != 2 || c.Signed() || strings.Contains(string(c.payload), "gpgsig-sha256") || !strings.Contains(string(c.payload), "mergetag object x\n type commit\n \n tag one\n") {
		t.Errorf("a merge with other headers = %+v, %v", c, err)
	}
}

// TestParseCommitRefuses refuses every object a reader could read in two
// ways, and every other malformed one.
func TestParseCommitRefuses(t *testing.T) {
	tree, author := "tree "+strings.Repeat("a", 40)+"\n", "author A <a@example.test> 1 +0000\n"
	committer := "committer C <c@example.test> 1 +0000\n"
	for name, tt := range map[string]struct{ in, want string }{
		"empty":                    {"", "ends in its headers"},
		"no message":               {tree + author + committer, "ends in its headers"},
		"no newline":               {"tree " + strings.Repeat("a", 40), "no end"},
		"a header without a value": {tree + author + committer + "x\n\nm", "no value"},
		"no tree":                  {author + committer + "\nm", "out of order"},
		"no committer":             {tree + author + "\nm", "lacks"},
		"nothing but a tree":       {tree + "\nm", "lacks"},
		"two trees":                {tree + tree + author + committer + "\nm", "out of order"},
		"a second tree at the end": {tree + author + committer + tree + "\nm", "repeated"},
		"a second author":          {tree + author + committer + author + "\nm", "repeated"},
		"a parent after the names": {tree + author + committer + "parent " + strings.Repeat("a", 40) + "\n\nm", "repeated"},
		"two signatures":           {tree + author + committer + "gpgsig a\ngpgsig b\n\nm", "repeated"},
		"a short object ID":        {"tree abc\n" + author + committer + "\nm", "not an object ID"},
		"an upper-case object ID":  {"tree " + strings.Repeat("A", 40) + "\n" + author + committer + "\nm", "not an object ID"},
		"an author without email":  {tree + "author A 1 +0000\n" + committer + "\nm", "NAME <EMAIL>"},
		"an author without time":   {tree + "author A <a>\n" + committer + "\nm", "seconds"},
		"a zone by name":           {tree + "author A <a> 1 UTC\n" + committer + "\nm", "time zone"},
	} {
		if _, err := ParseCommit([]byte(tt.in)); !errors.Is(err, ErrCommit) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: ParseCommit = %v, want ErrCommit naming %q", name, err, tt.want)
		}
	}
}
