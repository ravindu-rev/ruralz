// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package subst

import "strings"

// The functions of this file run outside stage E's units, so they call
// no Yield: Environ once per process on the binary's environment, Escape
// on rendered values and Literal on the paths of pinned files
// (TestLookupsMetered checks the other files).

// Environ returns the variables of an os.Environ snapshot taken by the
// binary's entry point (this package never reads the process
// environment). Entries without "=" or with an empty name (the Windows
// "=C:" drive entries) are skipped; the first of two equal names wins, as
// os.Getenv reads it.
func Environ(environ []string) Map {
	m := make(Map, len(environ))
	// bounded: runs once per process, outside stage E units.
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if _, dup := m[k]; !dup {
			m[k] = v
		}
	}
	return m
}

// Escape writes every literal ${ in s as $${, the form substitution reads
// back as ${: substituting Escape(s) yields s.
func Escape(s string) string { return strings.ReplaceAll(s, "${", "$${") }

// Literal returns what s reads as in every Environment, each $${ as ${. ok is
// false for a text that holds an expression, or a malformed one.
func Literal(s string) (text string, ok bool) {
	var b strings.Builder
	ok = true
	// bounded: runs outside stage E units.
	bad := scanEach(s, false, nil, func(sg segment) bool {
		ok = sg.name == ""
		b.WriteString(sg.lit)
		return ok
	})
	if !ok || bad != "" {
		return "", false
	}
	return b.String(), true
}
