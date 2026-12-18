// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"context"
	"strconv"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/storage"
)

// store is the read-only storage.Store of one engine's data document: the
// document never changes once compiled, so reads take no lock and every
// transaction is the same. It holds the document as an ast.Value, which
// the evaluator reads without converting it per request. Writes, policies
// and triggers are refused.
type store struct {
	storage.WritesNotSupported
	storage.PolicyNotSupported
	storage.TriggersNotSupported
	data ast.Object
}

var _ storage.Store = (*store)(nil)

// newStore returns the store of data, an object.
func newStore(data ast.Object) *store {
	if data == nil {
		data = ast.NewObject()
	}
	return &store{data: data}
}

// readTxn is the store's one transaction, read only.
type readTxn struct{}

// ID returns 1: every transaction reads the same document.
func (readTxn) ID() uint64 { return 1 }

// NewTransaction returns the read transaction; one that asks to write is
// refused.
func (s *store) NewTransaction(_ context.Context, params ...storage.TransactionParams) (storage.Transaction, error) {
	for _, p := range params {
		if p.Write {
			return nil, &storage.Error{Code: storage.WritesNotSupportedErr, Message: "the data of an authz.opa Policy is read only"}
		}
	}
	return readTxn{}, nil
}

// Read returns the document at path: an object member by key, an array
// element by its decimal index; a path that leads nowhere is not found.
func (s *store) Read(_ context.Context, _ storage.Transaction, path storage.Path) (any, error) {
	var cur ast.Value = s.data
	for _, k := range path {
		switch v := cur.(type) {
		case ast.Object:
			t := v.Get(ast.StringTerm(k))
			if t == nil {
				return nil, notFound(path)
			}
			cur = t.Value
		case *ast.Array:
			i, err := strconv.Atoi(k)
			if err != nil || i < 0 || i >= v.Len() || strconv.Itoa(i) != k {
				return nil, notFound(path)
			}
			cur = v.Elem(i).Value
		default:
			return nil, notFound(path)
		}
	}
	return cur, nil
}

// notFound is the storage error of a path that leads nowhere.
func notFound(path storage.Path) error {
	return &storage.Error{Code: storage.NotFoundErr, Message: path.String() + ": document missing"}
}

// Commit ends the read transaction.
func (s *store) Commit(context.Context, storage.Transaction) error { return nil }

// Abort ends the read transaction.
func (s *store) Abort(context.Context, storage.Transaction) {}

// Truncate is refused: the data never changes.
func (s *store) Truncate(context.Context, storage.Transaction, storage.TransactionParams, storage.Iterator) error {
	return &storage.Error{Code: storage.WritesNotSupportedErr, Message: "the data of an authz.opa Policy is read only"}
}
