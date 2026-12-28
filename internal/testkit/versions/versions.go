// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package versions gives tests the registries of configuration apiVersions
// that no release decides. What a build serves and which apiVersion it
// deprecates changes from one milestone to the next; a test about the
// documents of one apiVersion, a schema level, the hub or a conversion takes
// its registry here, writes its documents In the version that it means, and
// says the same under every release
// (docs/engineering/03-testing-and-quality-strategy.md "apiVersions in
// tests").
package versions

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// Removal is the release that removes ruralz/v1alpha1 in the registry of
// Deprecating: none that a document or a table of this source names.
const Removal = "9.9.0"

// All returns a registry that serves every apiVersion of this source and
// deprecates none.
func All() *convert.Registry { return registry(convert.Lifecycle{}) }

// Deprecating returns a registry that serves every apiVersion of this source
// and deprecates ruralz/v1alpha1: ruralz/v1beta1 takes its place, and Removal
// removes it.
func Deprecating() *convert.Registry {
	return registry(convert.Lifecycle{APIVersions: map[string]convert.Notice{
		v1alpha1.APIVersion: {Removal: Removal, Replacement: v1beta1.APIVersion},
	}})
}

// In returns docs, the text of YAML or JSON documents, with apiVersion in the
// place of every apiVersion of this source.
func In(apiVersion, docs string) string {
	const group = "ruralz/"
	served := All().Served()
	var b strings.Builder
	for {
		start := strings.Index(docs, group)
		if start < 0 {
			break
		}
		end := start + len(group)
		for end < len(docs) && (docs[end] >= 'a' && docs[end] <= 'z' || docs[end] >= '0' && docs[end] <= '9') {
			end++
		}
		v := docs[start:end]
		if slices.Contains(served, v) {
			v = apiVersion
		}
		b.WriteString(docs[:start])
		b.WriteString(v)
		docs = docs[end:]
	}
	b.WriteString(docs)
	return b.String()
}

// registry returns the registry of every apiVersion with the deprecation
// table lc. It panics when the converters make no registry, which no table
// changes.
func registry(lc convert.Lifecycle) *convert.Registry {
	r, err := convert.NewRegistry(lc, convert.V1alpha1(), convert.V1beta1())
	if err != nil {
		panic(fmt.Sprintf("versions: %v", err))
	}
	return r
}
