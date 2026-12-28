// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql/lru"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Bounds of automatic persisted queries (targets)
// (docs/architecture/07-multi-protocol.md "Depth, complexity and persisted
// queries").
const (
	// CacheBytes is how much memory a Node's cache of registered documents
	// takes.
	CacheBytes = 32 << 20
	// MaxRegisteredBytes is the length of the longest document that
	// registers. A longer one runs and stays unknown.
	MaxRegisteredBytes = 64 << 10
)

// hashLen is the length of a Hash.
const hashLen = 2 * sha256.Size

// Hash returns the lower-case hexadecimal SHA-256 of a document, by which
// clients name it. It reads the document in pieces and makes no copy of it.
func Hash(document string) string {
	h := sha256.New()
	var piece [512]byte
	for rest := document; rest != ""; {
		n := copy(piece[:], rest)
		_, _ = h.Write(piece[:n])
		rest = rest[n:]
	}
	return hex.EncodeToString(h.Sum(piece[:0]))
}

// IsHash reports whether s has the form of a Hash.
func IsHash(s string) bool {
	if len(s) != hashLen {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Documents finds documents by their hash.
type Documents interface {
	// Document returns the document whose Hash is hash, and whether it is
	// known.
	Document(ctx context.Context, hash string) (string, bool, error)
}

// Store is Documents that clients register theirs in. A document it loses
// is sent again, so it may forget one at any time.
type Store interface {
	Documents
	// Register keeps document, whose Hash is hash.
	Register(ctx context.Context, hash, document string) error
}

// AnyOf is the Documents that several of them know together. A document is the
// same whichever of them has it, as its hash says.
type AnyOf []Documents

// Document returns the document whose Hash is hash from the first that knows
// it. Its error is that of one that failed, when none of the others does.
func (ds AnyOf) Document(ctx context.Context, hash string) (string, bool, error) {
	var failed error
	for _, d := range ds {
		document, ok, err := d.Document(ctx, hash)
		if ok && err == nil {
			return document, true, nil
		}
		if failed == nil {
			failed = err
		}
	}
	return "", false, failed
}

// find gives r the document that it names by its hash alone. Its error is an
// *Error with CodeQueryNotFound, when docs, which may be nil, fails too: the
// client then sends the document. The request takes the memory of the document as if
// it had sent it, since docs may forget it at any time; the error of that is returned
// as it is.
func (r *Request) find(ctx context.Context, docs Documents) error {
	if docs == nil {
		return notFound(nil)
	}
	document, ok, err := docs.Document(ctx, r.Hash)
	if err != nil || !ok {
		return notFound(err)
	}
	if err := r.mem.Reserve(jsonval.StringSize(int64(len(document)))); err != nil {
		return err
	}
	r.Query = document
	return nil
}

// Cache is the Store of a Node: the registered documents used last, in a
// fixed amount of memory. It is gone with the process, and what it forgets
// clients register again.
type Cache struct {
	documents *lru.Cache[string, string]
}

// NewCache returns an empty Cache that takes at most maxBytes, which is
// CacheBytes on a Node.
func NewCache(maxBytes int64) *Cache {
	return &Cache{documents: lru.New[string, string](maxBytes)}
}

// Document returns the document whose Hash is hash, and whether the Cache
// holds it.
func (c *Cache) Document(_ context.Context, hash string) (string, bool, error) {
	document, ok := c.documents.Get(hash)
	return document, ok, nil
}

// Register keeps document, whose Hash is hash.
func (c *Cache) Register(_ context.Context, hash, document string) error {
	// Copies: a document may be a part of a longer text, such as a query
	// string, which would stay in memory with it.
	c.documents.Add(strings.Clone(hash), strings.Clone(document), int64(len(hash)+len(document)))
	return nil
}

// Bytes returns how much memory the documents take.
func (c *Cache) Bytes() int64 { return c.documents.Bytes() }
