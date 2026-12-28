// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httprule

// MaxOverlap is how many places of the tree one path may lead to.
const MaxOverlap = maxOverlap

// Entries returns how many nodes, literals and bindings t holds together.
func (t *Table) Entries() int { return len(t.nodes) + len(t.child) + len(t.ends) }

// BindingOf returns a binding of t that calls no method.
func BindingOf(httpMethod string, t *Template) *Binding {
	return &Binding{httpMethod: httpMethod, template: t}
}
