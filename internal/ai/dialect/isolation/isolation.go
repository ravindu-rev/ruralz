// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package isolation keeps apart the callers that share the account of one
// AIProvider on a Route with an auth-class Policy
// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts"): the
// prompt_cache_key of each request, and the tag behind each ID of what a
// provider stores.
//
// CacheKey or RandomCacheKey gives an attempt its Attempt.PromptCacheKey.
// Keeper.Holder says which provider keeps the stored state that a request names,
// and Keeper.Resolve what that calls it, for Attempt.StoredIDs. Keeper.Tagger
// gives the Reader or the Scanner of the answer its AnswerOptions.Tag. On a Route
// without an auth-class Policy nothing tells callers apart, so none of them is
// called and keys and IDs pass both ways.
//
// A principal is what internal/identity makes of a verified credential, and ""
// for a request that has none.
package isolation

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
)

// CacheKey returns the prompt_cache_key that a request of principal carries
// to an openai or a mistral provider: 43 characters, the base64url SHA-256 of
// the principal, with its length before it, and of client, the key that the
// client sent itself or "".
func CacheKey(principal, client string) string {
	h := sha256.New()
	h.Write(appendField(nil, principal))
	// The key of a client may be as long as its body, so no copy of it is made.
	var piece [256]byte
	for len(client) > 0 {
		n := copy(piece[:], client)
		h.Write(piece[:n])
		client = client[n:]
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// RandomCacheKey returns the prompt_cache_key of a request without a
// principal, which shares cached prompts with no other. random is a source of
// random bytes, such as crypto/rand.Reader.
func RandomCacheKey(random io.Reader) (string, error) {
	var b [sha256.Size]byte
	if _, err := io.ReadFull(random, b[:]); err != nil {
		return "", fmt.Errorf("isolation: a random prompt cache key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// Tags of stored IDs.
const (
	// MinKeyBytes is the shortest key of a Keeper.
	MinKeyBytes = 32

	// label opens what a tag authenticates. No entry of the State Store that
	// the same key authenticates starts with it: those start with rz1.
	label = "ruralz-ai-stored-id-1"
	// separator stands between an ID and its tag, which is the first macBytes
	// bytes of the HMAC in base64url.
	separator = "~"
	macBytes  = 16
	tagBytes  = len(separator) + 22
)

// ErrShortKey reports a key of less than MinKeyBytes bytes.
var ErrShortKey = errors.New("isolation: the MAC key is shorter than 32 bytes")

// Keeper tags the IDs of stored provider state on their way to a caller and
// checks the tags when they come back. A nil Keeper has no key: it tags
// nothing and refuses every request that names stored state. A Keeper is safe
// for concurrent use.
type Keeper struct{ key []byte }

// NewKeeper returns a Keeper with the key of RURALZ_STATE_STORE_MAC_KEY_FILE,
// or nil for an empty one. Every Node that may serve one caller needs the same
// key.
func NewKeeper(key []byte) (*Keeper, error) {
	switch {
	case len(key) == 0:
		return nil, nil //nolint:nilnil // a nil *Keeper is the documented one without a key
	case len(key) < MinKeyBytes:
		return nil, ErrShortKey
	default:
		return &Keeper{key: slices.Clone(key)}, nil
	}
}

// Tagger returns the function that gives the tag of an ID in an answer that
// the AIProvider named gave principal, for one AnswerOptions and one goroutine.
// It is nil without a key or a principal: the IDs then pass as they are, and no
// request can come back with them.
func (k *Keeper) Tagger(principal, provider string) func(id string) string {
	if k == nil || principal == "" {
		return nil
	}
	m := k.signer(principal, provider)
	// The events of one output item repeat its ID.
	var last, tag string
	return func(id string) string {
		if id != last || tag == "" {
			last, tag = id, string(m.tag(id))
		}
		return tag
	}
}

// The reasons for a refusal. None of them says whether an ID exists.
const (
	reasonForeign = "names stored provider state without the tag this gateway gave its ID for this caller"
	reasonUnknown = "names stored provider state that this gateway never returned"
	reasonMixed   = "names stored state of another provider than the rest of the request"
	reasonNobody  = "names stored provider state in a request without a principal"
	reasonNoKey   = "names stored provider state, which this gateway has no key to check"
)

// Holder checks the stored IDs that r names for principal. providers are the
// names of the AIProviders among the candidates of its model. It returns the
// one whose account holds the state, so that only its candidates are tried, or ""
// for a request that names no stored state.
//
// The error is a dialect.Refusal of the first ID that has no tag, or one for
// another caller, or that is of a kind the Node never returns, or of another
// provider than the ID before it. Nothing is sent then.
//
// It takes less than 4 KiB for each of the providers, and nothing for the IDs.
func (k *Keeper) Holder(principal string, providers []string, r *dialect.Request) (provider string, err error) {
	return k.find(principal, providers, r, func(string) {})
}

// Resolve is Holder, which returns the IDs without their tags too, for
// Attempt.StoredIDs and AnswerOptions.StoredIDs. The caller reserves the list of
// them before it asks, jsonval.ListSize[string] of their number.
func (k *Keeper) Resolve(principal string, providers []string, r *dialect.Request) (provider string, ids []string, err error) {
	if len(r.StoredIDs) == 0 {
		return "", nil, nil
	}
	ids = make([]string, 0, len(r.StoredIDs))
	if provider, err = k.find(principal, providers, r, func(id string) { ids = append(ids, id) }); err != nil {
		return "", nil, err
	}
	return provider, ids, nil
}

// find is Holder, which calls found with each ID without its tag, in their order.
func (k *Keeper) find(principal string, providers []string, r *dialect.Request, found func(id string)) (provider string, err error) {
	if len(r.StoredIDs) == 0 {
		return "", nil
	}
	refuse := func(id dialect.StoredID, reason string) (string, error) {
		return "", dialect.Refuse(r.Field(id.Value), reason)
	}
	for _, id := range r.StoredIDs {
		if !id.Returned {
			return refuse(id, reasonUnknown)
		}
	}
	switch {
	case principal == "":
		return refuse(r.StoredIDs[0], reasonNobody)
	case k == nil:
		return refuse(r.StoredIDs[0], reasonNoKey)
	}
	signers := make([]*signer, len(providers))
	for i, name := range providers {
		signers[i] = k.signer(principal, name)
	}
	// holder is the position of the provider of the IDs so far.
	holder := -1
	find := func(tagged string) (id string, at int) {
		id, tag, ok := cutTag(tagged)
		if !ok {
			return "", -1
		}
		if holder >= 0 && signers[holder].matches(id, tag) {
			return id, holder
		}
		return id, slices.IndexFunc(signers, func(s *signer) bool { return s.matches(id, tag) })
	}
	for _, stored := range r.StoredIDs {
		id, at := find(stored.ID)
		switch {
		case at < 0:
			return refuse(stored, reasonForeign)
		case holder >= 0 && at != holder:
			return refuse(stored, reasonMixed)
		}
		found(id)
		holder = at
	}
	return providers[holder], nil
}

// cutTag splits a tagged ID. One that is longer than any that gets a tag has
// none.
func cutTag(tagged string) (id, tag string, ok bool) {
	at := len(tagged) - tagBytes
	if at <= 0 || at > dialect.MaxIDBytes || tagged[at:at+len(separator)] != separator {
		return "", "", false
	}
	return tagged[:at], tagged[at:], true
}

// signer makes the tags of one principal and one provider. It is for one
// goroutine.
type signer struct {
	mac hash.Hash
	// prefix is what comes before the ID in all of them.
	prefix []byte
	sum    [sha256.Size]byte
	// text is storage for an ID, and for its tag.
	text []byte
}

func (k *Keeper) signer(principal, provider string) *signer {
	return &signer{
		mac:    hmac.New(sha256.New, k.key),
		prefix: appendField(appendField([]byte(label), principal), provider),
	}
}

// tag returns the tag of id, until the next call.
func (s *signer) tag(id string) []byte {
	s.mac.Reset()
	s.mac.Write(s.prefix)
	s.text = append(s.text[:0], id...)
	s.mac.Write(s.text)
	s.text = append(s.text[:0], separator...)
	s.text = base64.RawURLEncoding.AppendEncode(s.text, s.mac.Sum(s.sum[:0])[:macBytes])
	return s.text
}

// matches compares tag with that of id in constant time.
func (s *signer) matches(id, tag string) bool {
	return hmac.Equal(s.tag(id), []byte(tag))
}

// appendField appends s with its length before it, so that no two lists of
// fields read alike.
func appendField(dst []byte, s string) []byte {
	return append(binary.BigEndian.AppendUint64(dst, uint64(len(s))), s...)
}
