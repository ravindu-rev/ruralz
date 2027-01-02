// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"slices"
	"strings"
)

// A server-side apply merges an object by its fields, a map by its keys and a
// list with a key by its entries. Where an author takes away the last thing
// inside, the API server does not keep {} or []: it stores null or drops the
// field. The functions below mark the lowered schema of a spec so that what is
// stored still says what the author wrote
// (docs/architecture/02-configuration-model.md, "Kubernetes mapping"):
//
//   - An object that requires no field is replaced whole, so {} stays {}.
//   - An object that requires a field is never empty, so it merges.
//   - A map and a list with a key merge and take null, which means none.

// applySpec marks the lowered spec of a kind. The spec itself always merges,
// so that several authors can share an object; one that may be empty takes
// null for {}.
func applySpec(spec map[string]any, at string) error {
	if mayBeEmpty(spec) {
		spec["nullable"] = true
	}
	return applyFields(spec, at)
}

// mayBeEmpty reports whether {} is a value of a lowered object: it requires no
// field, and none of several either.
func mayBeEmpty(object map[string]any) bool {
	for _, rule := range asList(object["x-kubernetes-validations"]) {
		r, _ := rule.(map[string]any)
		message, _ := r["message"].(string)
		if strings.HasPrefix(message, oneOfThese) || strings.HasPrefix(message, someOfThese) {
			return false
		}
	}
	return len(stringList(object["required"])) == 0
}

// applyFields marks the fields of n, an object that merges.
func applyFields(n map[string]any, at string) error {
	props, _ := n["properties"].(map[string]any)
	for _, name := range sortedKeys(props) {
		field, _ := props[name].(map[string]any)
		if err := applyField(field, slices.Contains(stringList(n["required"]), name), at+"."+name); err != nil {
			return err
		}
	}
	return nil
}

// applyField marks the field n and what merges in it. Inside a value that is
// replaced whole nothing does.
func applyField(n map[string]any, required bool, at string) error {
	values, isMap := n["additionalProperties"].(map[string]any)
	keyed := n["x-kubernetes-list-type"] == "map"
	switch {
	case (isMap || keyed) && !required:
		n["nullable"] = true
	case (isMap || keyed) && n["minItems"] == nil && n["minProperties"] == nil:
		return fmt.Errorf("%s: the field is required and may be empty, and a server-side apply that empties it drops it", at)
	}
	switch {
	case isMap:
		return applyField(values, false, at+"{}")
	case keyed:
		items, _ := n["items"].(map[string]any)
		return applyFields(items, at+"[]")
	case n["type"] == "object" && len(stringList(n["required"])) == 0:
		n["x-kubernetes-map-type"] = "atomic"
	case n["type"] == "object":
		return applyFields(n, at)
	}
	return nil
}
