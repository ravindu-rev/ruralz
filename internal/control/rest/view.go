// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// read runs fn on the committed state, which is valid until fn returns.
func (s *Server) read(fn func(v controlstore.View) error) error {
	var failed error
	if err := s.o.Store.View(func(v controlstore.View) { failed = fn(v) }); err != nil {
		return err
	}
	return failed
}

// digestValue reads the digest a request names in value: sha256: and 64
// lower-case hexadecimal digits.
func digestValue(name, value string) (controlstore.Digest, error) {
	d, err := controlstore.ParseDigest(value)
	if err != nil {
		return d, errcode.Errorf(access.CodeInvalid, "%s: %w", name, err)
	}
	return d, nil
}

// choice reads a query parameter that takes one of values, empty without
// one.
func choice[T ~string](r *http.Request, name string, values []T) (T, error) {
	v := T(r.URL.Query().Get(name))
	if v != "" && !slices.Contains(values, v) {
		return "", errcode.Errorf(access.CodeInvalid, "%s is one of %v", name, values)
	}
	return v, nil
}

// present returns a list that JSON writes as an array when it is empty.
func present[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}
