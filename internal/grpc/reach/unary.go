// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reach

import "github.com/ravindu-rev/ruralz/internal/grpc/descriptor"

// Unary reports whether set proves unary every call that a match.grpc of a
// service and a method lets through, where method "" is every method of the
// service. It proves nothing about a service or a method that it does not have,
// nor about a service without methods.
func Unary(set *descriptor.Set, service, method string) bool {
	if method != "" {
		m := set.Method(service, method)
		return m != nil && m.Unary()
	}
	s := set.Service(service)
	if s == nil || s.Len() == 0 {
		return false
	}
	for m := range s.Methods() {
		if !m.Unary() {
			return false
		}
	}
	return true
}

// Oracle finds the descriptor set that an Upstream pins, from a Bundle B and the
// pinned content D, and reports false when the content is not at hand. As an
// Oracle[*hub.Bundle, *v1alpha1.PinnedContent] it is the
// precedence.MethodOracle of the protocol fit check
// (docs/architecture/07-multi-protocol.md "Validation rules").
type Oracle[B, D any] func(bundle B, content D) (*descriptor.Set, bool)

// Unary reports what [Unary] does for the set of content, and whether the set
// is known.
func (o Oracle[B, D]) Unary(bundle B, content D, service, method string) (unary, known bool) {
	set, known := o(bundle, content)
	return known && Unary(set, service, method), known
}
