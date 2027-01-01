// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"fmt"
	"reflect"
	"testing"
)

// missing returns the paths below path at which v, a struct or an array of handles, has
// none.
func missing(path string, v reflect.Value) (out []string) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			out = append(out, missing(path+"."+v.Type().Field(i).Name, v.Field(i))...)
		}
	case reflect.Array:
		for i := range v.Len() {
			out = append(out, missing(fmt.Sprintf("%s[%d]", path, i), v.Index(i))...)
		}
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			out = append(out, path)
		}
	default:
	}
	return out
}

// TestNoopHandles checks that a request without handles of its own finds each that there
// is for a listener or an event source, and for a Route.
func TestNoopHandles(t *testing.T) {
	var n noopHandles
	n.init()
	for _, path := range append(missing("listener", reflect.ValueOf(n.listener)), missing("route", reflect.ValueOf(n.route))...) {
		t.Errorf("there is no handle at %s", path)
	}
}
