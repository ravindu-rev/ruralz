// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transform

import (
	"errors"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// Errors of a computed path (package documentation, "Path target"). Their
// text never holds the path.
var (
	// errPathLength is a path over MaxPathBytes, computed or forwarded.
	errPathLength = errors.New("path longer than " + strconv.Itoa(MaxPathBytes) + " bytes")
	// errPathQuery is a path holding "?" or "#".
	errPathQuery = errors.New("path holds ? or #")
)

// checkPath returns the forwarded form of p, the string result of a set
// entry with target path: p holds no "?" or "#" and passes the rule of a
// path Ruralz sends in place of the client's, as a composition step's
// path does (routematch.CheckForwardPath: it starts with "/", has no "."
// or ".." segment in any spelling, and passes the hardening of the client
// path). The result is p normalized as the Router normalizes a client
// path (routematch.NormalizePath), and both p and the result are at most
// MaxPathBytes long.
func checkPath(p string) (string, error) {
	if len(p) > MaxPathBytes {
		return "", errPathLength
	}
	if strings.ContainsAny(p, "?#") {
		return "", errPathQuery
	}
	if err := routematch.CheckForwardPath(p); err != nil {
		return "", err
	}
	norm, err := routematch.NormalizePath(p)
	if err != nil {
		return "", err
	}
	if len(norm) > MaxPathBytes {
		return "", errPathLength
	}
	return norm, nil
}

// errMediaType is a contentType that is not an RFC 9110 media type.
var errMediaType = errors.New("not an RFC 9110 media type")

// checkMediaType reports whether s, a contentType, is an RFC 9110 media type
// (httpfield.MediaType) that a Policy may write as a field value
// (httpfield.CheckValue).
func checkMediaType(s string) error {
	if _, ok := httpfield.MediaType(s); !ok || httpfield.CheckValue(s) != nil {
		return errMediaType
	}
	return nil
}
