// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql/lru"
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

// PersistedQueries are the rules of one Route for documents that clients
// name by their hash.
type PersistedQueries struct {
	// Automatic lets a client send a hash alone and register its document
	// in Store.
	Automatic bool
	Store     Store
	// Trusted, unless nil, holds the only documents that run, whatever
	// Automatic says, and nothing registers.
	Trusted *Trusted
}

// Resolve gives r the document it runs: the one the client sent, once its
// hash is right, or the one known by the hash it sent alone. Its error is an
// *Error: PersistedQueryNotFound for a hash that Store does not know, and
// when Store fails, since the client then sends the document;
// PersistedQueryNotSupported for a hash alone without Automatic; else
// CodeRefused.
func (p PersistedQueries) Resolve(ctx context.Context, r *Request) error {
	if r.Query == "" && r.Hash == "" {
		return refuse(messageNoDocument)
	}
	if p.Trusted != nil {
		return p.resolveTrusted(ctx, r)
	}
	if r.Query != "" {
		if r.Hash != "" && Hash(r.Query) != r.Hash {
			return refuse(messageOtherHash)
		}
		return nil
	}
	if !p.Automatic {
		return &Error{Code: CodeQueryNotSupported, Message: messageQueryNotSupported}
	}
	return r.find(ctx, p.Store)
}

// messageOtherHash refuses a document that is not the one its hash names. It
// would register under the hash of another one.
const messageOtherHash = "the document is not the one that extensions.persistedQuery names by its hash"

// find looks up the document that r names by its hash alone.
func (r *Request) find(ctx context.Context, docs Documents) error {
	miss := &Error{Code: CodeQueryNotFound, Message: messageQueryNotFound}
	if docs == nil {
		return miss
	}
	document, ok, err := docs.Document(ctx, r.Hash)
	if err != nil {
		miss.Cause = err
		return miss
	}
	if !ok {
		return miss
	}
	r.Query, r.found = document, true
	return nil
}

// resolveTrusted is Resolve with trusted documents. One that a client sends
// is looked up by the hash of the text it sent, so it is the trusted one to
// the byte.
func (p PersistedQueries) resolveTrusted(ctx context.Context, r *Request) error {
	hash := r.Hash
	if r.Query != "" {
		if hash = Hash(r.Query); r.Hash != "" && r.Hash != hash {
			return refuse(messageOtherHash)
		}
	}
	document, ok, _ := p.Trusted.Document(ctx, hash)
	if !ok {
		return refuse("the document is none of the trusted documents of this Route")
	}
	r.Query, r.found = document, true
	return nil
}

// Register stores the document of r under the hash the client gave with it.
// It does nothing for a request without both, for one resolved by its hash,
// for a document past MaxRegisteredBytes, and on a Route that takes no
// automatic persisted queries or trusts a fixed set of documents. Callers
// register a document only once the request was authenticated and its
// operation passed every check. An error is that of Store, and the request
// runs whatever it says.
func (p PersistedQueries) Register(ctx context.Context, r *Request) error {
	if !p.Automatic || p.Trusted != nil || p.Store == nil || r.found || r.Hash == "" || r.Query == "" || len(r.Query) > MaxRegisteredBytes {
		return nil
	}
	return p.Store.Register(ctx, r.Hash, r.Query)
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
