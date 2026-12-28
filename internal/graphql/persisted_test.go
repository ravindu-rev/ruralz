// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
)

// failingStore is a Store that is out of reach.
type failingStore struct{ err error }

// Document fails.
func (s failingStore) Document(context.Context, string) (string, bool, error) {
	return "", false, s.err
}

// Register fails.
func (s failingStore) Register(context.Context, string, string) error { return s.err }

// cacheOf returns a Cache with the given documents.
func cacheOf(t *testing.T, documents ...string) *Cache {
	t.Helper()
	c := NewCache(CacheBytes)
	for _, d := range documents {
		if err := c.Register(t.Context(), Hash(d), d); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// trustedOf returns the Trusted of the given documents.
func trustedOf(t *testing.T, documents ...string) *Trusted {
	t.Helper()
	b := []byte{'{'}
	for i, d := range documents {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendJSON(append(appendJSON(b, Hash(d)), ':'), d)
	}
	trusted, fs := ParseTrusted(append(b, '}'))
	if fs != nil {
		t.Fatalf("ParseTrusted: %v", fs)
	}
	return trusted
}

// TestHash checks the hash of a document against a known SHA-256, and the
// form of one at its edges.
func TestHash(t *testing.T) {
	t.Parallel()
	const abc = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := Hash("abc"); got != abc {
		t.Errorf("Hash(abc) = %s", got)
	}
	for s, want := range map[string]bool{
		abc: true, strings.Repeat("0", 64): true, strings.Repeat("f", 64): true,
		"": false, abc[1:]: false, abc + "0": false, strings.ToUpper(abc): false, "g" + abc[1:]: false, "/" + abc[1:]: false, ":" + abc[1:]: false, "`" + abc[1:]: false,
	} {
		if IsHash(s) != want {
			t.Errorf("IsHash(%q) = %t", s, !want)
		}
	}
}

// TestAnyOf checks that a document is found wherever it is, whatever is wrong
// with the others, and that a failure shows when none has it.
func TestAnyOf(t *testing.T) {
	t.Parallel()
	const known, other = "{a}", "{b}"
	down := errors.New("no connection")
	failing, cache, trusted := failingStore{down}, cacheOf(t, known), trustedOf(t, other)
	for _, tt := range []struct {
		name     string
		docs     AnyOf
		document string
		want     bool
		err      error
	}{
		{"none", nil, known, false, nil},
		{"the first", AnyOf{cache, trusted}, known, true, nil},
		{"the second", AnyOf{cache, trusted}, other, true, nil},
		{"unknown", AnyOf{cache, trusted}, "{c}", false, nil},
		{"behind a failure", AnyOf{failing, cache}, known, true, nil},
		{"unknown beside a failure", AnyOf{cache, failing, trusted}, "{c}", false, down},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok, err := tt.docs.Document(t.Context(), Hash(tt.document))
			if ok != tt.want || ok && got != tt.document || !errors.Is(err, tt.err) {
				t.Errorf("Document = %q, %t, %v, want %t and %v", got, ok, err, tt.want, tt.err)
			}
		})
	}
}

// TestCacheBound checks that a Node's documents stay within their bound and
// that the last ones used remain.
func TestCacheBound(t *testing.T) {
	t.Parallel()
	c := NewCache(100 << 10)
	first := "{first}"
	document := func(i int) string { return "{a" + strconv.Itoa(i) + strings.Repeat(" ", 1000) + "}" }
	if err := c.Register(t.Context(), Hash(first), first); err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		if err := c.Register(t.Context(), Hash(document(i)), document(i)); err != nil {
			t.Fatal(err)
		}
		if b := c.Bytes(); b > 100<<10 {
			t.Fatalf("the documents take %d bytes after %d of them, over the bound", b, i+2)
		}
		if _, ok, _ := c.Document(t.Context(), Hash(first)); !ok {
			t.Fatalf("a document in use is gone after %d others", i+1)
		}
	}
	if _, ok, _ := c.Document(t.Context(), Hash(document(0))); ok {
		t.Error("the document used the longest ago is still there")
	}
	if _, ok, _ := c.Document(t.Context(), Hash(document(999))); !ok {
		t.Error("the last document is gone")
	}
}
