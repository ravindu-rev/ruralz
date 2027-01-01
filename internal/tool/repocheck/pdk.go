// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
)

// The legal files a published PDK package carries (ADR-0002).
const (
	licenseName    = "LICENSE"
	noticeName     = "NOTICE"
	thirdPartyName = "THIRD_PARTY_LICENSES"
)

// pdkManifests are the manifests that make a directory of sdk/ a package
// published on its own, as path.Match patterns: a Go module, a crate, an npm
// package or a NuGet package.
func pdkManifests() []string {
	return []string{"Cargo.toml", "go.mod", "package.json", "*.nuspec"}
}

// pdkDirs returns the directories directly under sdk/ that hold such a
// manifest, in order.
func pdkDirs(r *repo) []string {
	var out []string
	for _, f := range r.files {
		dir, name := path.Split(f)
		dir = strings.TrimSuffix(dir, "/")
		manifest := slices.ContainsFunc(pdkManifests(), func(pattern string) bool {
			ok, err := path.Match(pattern, name)
			return ok && err == nil
		})
		if path.Dir(dir) == "sdk" && manifest && !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	return out
}

// checkPDKs verifies that every PDK directory carries the legal files of
// its published package: a Go module is fetched as the tagged directory, and
// a crate, an npm package and a NuGet package hold the files of theirs, none of
// them with anything from the repository root. LICENSE is the repository's,
// NOTICE starts with the repository's, and depgate -check holds NOTICE and
// THIRD_PARTY_LICENSES to what the package ships.
func checkPDKs(r *repo) ([]finding, error) {
	dirs := pdkDirs(r)
	if len(dirs) == 0 {
		return nil, nil
	}
	license, err := r.read(licenseName)
	if err != nil {
		return nil, err
	}
	notice, err := r.read(noticeName)
	if err != nil {
		return nil, err
	}
	var out []finding
	for _, dir := range dirs {
		for _, c := range []struct {
			name string
			ok   func(data []byte) bool
			msg  string
		}{
			{licenseName, func(d []byte) bool { return bytes.Equal(d, license) }, "differs from the repository LICENSE"},
			{noticeName, func(d []byte) bool { return bytes.HasPrefix(d, notice) }, "does not start with the repository NOTICE"},
			{thirdPartyName, func(d []byte) bool { return bytes.HasPrefix(d, []byte(thirdPartyName+" for ")) }, "is not what depgate writes"},
		} {
			rel := path.Join(dir, c.name)
			data, err := r.read(rel)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				out = append(out, finding{path: rel, msg: "missing: the published PDK carries it; run make generate"})
			case err != nil:
				return nil, err
			case !c.ok(data):
				out = append(out, finding{path: rel, msg: fmt.Sprintf("%s; run make generate", c.msg)})
			}
		}
	}
	return out, nil
}
