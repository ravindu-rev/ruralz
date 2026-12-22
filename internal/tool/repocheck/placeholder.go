// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os/exec"
	"slices"
	"strings"
)

const (
	// placeholderPage is the one committed file of internal/console/dist,
	// which make console overwrites with the page of Ruralz Console.
	placeholderPage = "internal/console/dist/index.html"
	// placeholderDigest is the SHA-256 of its content.
	placeholderDigest = "9cef35ca41262ba3d215fdd01a3940b55c986c4d13bf11fe9794211f56aa611c"
)

// checkPlaceholder requires the committed placeholder page wherever
// internal/console embeds it. A local build of Ruralz Console overwrites
// the page in the working tree, which is no finding as long as git still
// holds the placeholder: a build must not reach a commit.
func checkPlaceholder(r *repo) ([]finding, error) {
	embeds := func(rel string) bool { return strings.HasPrefix(rel, "internal/console/") }
	page, err := r.read(placeholderPage)
	if errors.Is(err, fs.ErrNotExist) {
		if !slices.ContainsFunc(r.files, embeds) {
			return nil, nil
		}
		return []finding{{path: placeholderPage, msg: "missing: the Go build embeds it when Ruralz Console is not built"}}, nil
	}
	if err != nil {
		return nil, err
	}
	if digestOf(page) == placeholderDigest {
		return nil, nil
	}
	if kept, err := staged(context.Background(), r.root, placeholderPage); err == nil && digestOf(kept) == placeholderDigest {
		return nil, nil
	}
	return []finding{{
		path: placeholderPage,
		msg:  "not the placeholder page of Ruralz Console: a build is never committed, and a new placeholder needs its digest in internal/tool/repocheck/placeholder.go",
	}}, nil
}

// digestOf returns the hex SHA-256 of b.
func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// staged returns the content of rel, a path under root, in git's index.
func staged(ctx context.Context, root, rel string) ([]byte, error) {
	//nolint:gosec // The arguments are the repository's root and a fixed path in it, passed without a shell.
	return exec.CommandContext(ctx, "git", "-C", root, "show", ":./"+rel).Output()
}
