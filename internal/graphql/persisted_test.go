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

// TestResolve checks which document runs for each form of a request under
// each set of rules.
func TestResolve(t *testing.T) {
	t.Parallel()
	const known, other = "{a}", "{b}"
	automatic := PersistedQueries{Automatic: true, Store: cacheOf(t, known)}
	off := PersistedQueries{Store: cacheOf(t, known)}
	trusted := PersistedQueries{Automatic: true, Store: cacheOf(t, other), Trusted: trustedOf(t, known)}
	trustedOff := PersistedQueries{Trusted: trustedOf(t, known)}
	tests := []struct {
		name  string
		rules PersistedQueries
		r     Request
		want  string // the document that runs, or empty
		code  string
		text  string
	}{
		{"a document", automatic, Request{Query: other}, other, "", ""},
		{"a document with its hash", automatic, Request{Query: other, Hash: Hash(other)}, other, "", ""},
		{"a document with the hash of another", automatic, Request{Query: other, Hash: Hash(known)}, "", CodeRefused, "names by its hash"},
		{"a known hash", automatic, Request{Hash: Hash(known)}, known, "", ""},
		{"an unknown hash", automatic, Request{Hash: Hash(other)}, "", CodeQueryNotFound, "PersistedQueryNotFound"},
		{"neither", automatic, Request{}, "", CodeRefused, "neither a document nor the hash"},
		{"no store", PersistedQueries{Automatic: true}, Request{Hash: Hash(known)}, "", CodeQueryNotFound, "PersistedQueryNotFound"},

		{"off: a document", off, Request{Query: other}, other, "", ""},
		{"off: a document with its hash", off, Request{Query: other, Hash: Hash(other)}, other, "", ""},
		{"off: a document with the hash of another", off, Request{Query: other, Hash: Hash(known)}, "", CodeRefused, "names by its hash"},
		{"off: a known hash", off, Request{Hash: Hash(known)}, "", CodeQueryNotSupported, "PersistedQueryNotSupported"},
		{"off: neither", off, Request{}, "", CodeRefused, "neither a document nor the hash"},

		{"trusted: its hash", trusted, Request{Hash: Hash(known)}, known, "", ""},
		{"trusted: its text", trusted, Request{Query: known}, known, "", ""},
		{"trusted: both", trusted, Request{Query: known, Hash: Hash(known)}, known, "", ""},
		{"trusted: its text with another hash", trusted, Request{Query: known, Hash: Hash(other)}, "", CodeRefused, "names by its hash"},
		{"trusted: another text", trusted, Request{Query: other}, "", CodeRefused, "none of the trusted documents"},
		{"trusted: another text with its hash", trusted, Request{Query: other, Hash: Hash(known)}, "", CodeRefused, "names by its hash"},
		{"trusted: its text with one more space", trusted, Request{Query: known + " "}, "", CodeRefused, "none of the trusted documents"},
		{"trusted: a hash the store knows", trusted, Request{Hash: Hash(other)}, "", CodeRefused, "none of the trusted documents"},
		{"trusted: neither", trusted, Request{}, "", CodeRefused, "neither a document nor the hash"},
		{"trusted, automatic off: its hash", trustedOff, Request{Hash: Hash(known)}, known, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := tt.r
			err := tt.rules.Resolve(t.Context(), &r)
			if tt.code != "" {
				if err == nil {
					t.Fatalf("Resolve gives %q, want %s", r.Query, tt.code)
				}
				wantRefusal(t, err, tt.code, tt.text)
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if r.Query != tt.want {
				t.Errorf("Resolve gives %q, want %q", r.Query, tt.want)
			}
		})
	}
}

// TestResolveWithoutTheStore checks that a store that fails makes a client
// send its document again, and that the failure is not lost.
func TestResolveWithoutTheStore(t *testing.T) {
	t.Parallel()
	down := errors.New("no connection")
	p := PersistedQueries{Automatic: true, Store: failingStore{down}}
	err := p.Resolve(t.Context(), &Request{Hash: hashA})
	if err == nil {
		t.Fatal("Resolve finds a document in a store that is down")
	}
	wantRefusal(t, err, CodeQueryNotFound, "PersistedQueryNotFound")
	if !errors.Is(err, down) {
		t.Errorf("the error %v does not lead to the store's", err)
	}
	if err := p.Register(t.Context(), &Request{Query: "{a}", Hash: hashA}); !errors.Is(err, down) {
		t.Errorf("Register = %v, want the store's error", err)
	}
}

// TestRegister checks which documents a request registers.
func TestRegister(t *testing.T) {
	t.Parallel()
	long := func(n int) string { return "{a}" + strings.Repeat(" ", n-3) }
	tests := []struct {
		name       string
		automatic  bool
		trusted    bool
		document   string
		hash       bool
		registered bool
	}{
		{"a document with its hash", true, false, "{a}", true, true},
		{"a document alone", true, false, "{a}", false, false},
		{"a document of 64 KiB", true, false, long(64 << 10), true, true},
		{"a document of 64 KiB and a byte", true, false, long(64<<10 + 1), true, false},
		{"without automatic persisted queries", false, false, "{a}", true, false},
		{"with trusted documents", true, true, "{a}", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := cacheOf(t)
			p := PersistedQueries{Automatic: tt.automatic, Store: store}
			if tt.trusted {
				p.Trusted = trustedOf(t, tt.document)
			}
			r := &Request{Query: tt.document}
			if tt.hash {
				r.Hash = Hash(tt.document)
			}
			if err := p.Resolve(t.Context(), r); err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if err := p.Register(t.Context(), r); err != nil {
				t.Fatalf("Register: %v", err)
			}
			d, ok, _ := store.Document(t.Context(), Hash(tt.document))
			if ok != tt.registered || ok && d != tt.document {
				t.Errorf("the store holds the document: %t, want %t", ok, tt.registered)
			}
		})
	}
}

// TestRegisterNeedsNoStore checks a Node that keeps no documents.
func TestRegisterNeedsNoStore(t *testing.T) {
	t.Parallel()
	if err := (PersistedQueries{Automatic: true}).Register(t.Context(), &Request{Query: "{a}", Hash: hashA}); err != nil {
		t.Errorf("Register without a store: %v", err)
	}
}

// countingStore counts the registrations.
type countingStore struct {
	*Cache
	n int
}

// Register counts and keeps document.
func (s *countingStore) Register(ctx context.Context, hash, document string) error {
	s.n++
	return s.Cache.Register(ctx, hash, document)
}

// TestRegisteredOnce checks the whole flow of the protocol: a hash that is
// not known, the document with it, and the hash again, which registers
// nothing anew.
func TestRegisteredOnce(t *testing.T) {
	t.Parallel()
	store := &countingStore{Cache: NewCache(CacheBytes)}
	p := PersistedQueries{Automatic: true, Store: store}
	send := func(body string) (*Operation, error) {
		r, err := DecodeBody([]byte(body), nil)
		if err != nil {
			return nil, err
		}
		if err := p.Resolve(t.Context(), r); err != nil {
			return nil, err
		}
		o, err := r.Operation()
		if err != nil {
			return nil, err
		}
		return o, p.Register(t.Context(), r)
	}
	extensions := `"extensions":{"persistedQuery":{"version":1,"sha256Hash":"` + hashA + `"}}`
	_, err := send(`{` + extensions + `}`)
	wantRefusal(t, err, CodeQueryNotFound, "PersistedQueryNotFound")
	if _, err := send(`{"query":"{a}",` + extensions + `}`); err != nil {
		t.Fatalf("the document with its hash: %v", err)
	}
	o, err := send(`{` + extensions + `}`)
	if err != nil {
		t.Fatalf("the hash alone, once its document is known: %v", err)
	}
	if o.Text() != "query{a}" || store.n != 1 {
		t.Errorf("the hash runs %q after %d registrations, want query{a} after 1", o.Text(), store.n)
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
