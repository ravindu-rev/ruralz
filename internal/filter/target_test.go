// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package filter_test

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
)

// TestTarget: the path and the query of a request's legs are those that its request
// Phases left, in the Phases of the request, whose message has them, as in those of
// the response, whose message has none. Without a rewrite they are the client's.
func TestTarget(t *testing.T) {
	rewritten := &expr.Request{Path: "/v2/items"}
	rewritten.SetRawQuery("page=2")
	untouched := &expr.Request{}
	response := &filtertest.Message{Code: 200}
	for _, tc := range []struct {
		name        string
		x           *filtertest.Exchange
		path, query string
	}{
		{"of the request message", &filtertest.Exchange{Msg: &filtertest.Message{PathV: "/v2/items", Query: "page=2"}}, "/v2/items", "page=2"},
		{"of a request message with a query alone", &filtertest.Exchange{Msg: &filtertest.Message{Query: "page=2"}}, "/items", "page=2"},
		{"of a query that was taken away", &filtertest.Exchange{Msg: &filtertest.Message{PathV: "/v2/items"}}, "/v2/items", ""},
		{"beside a response message", &filtertest.Exchange{Msg: response, VarsV: &expr.Vars{Request: rewritten}}, "/v2/items", "page=2"},
		{"without a path in the variables", &filtertest.Exchange{Msg: response, VarsV: &expr.Vars{Request: untouched}}, "/items", ""},
		{"without either", &filtertest.Exchange{}, "/items", "page=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.x.PathV, tc.x.ReceivedV.RawQuery = "/items", "page=1"
			if path, query := filter.Target(tc.x); path != tc.path || query != tc.query {
				t.Errorf("Target() = %q, %q, want %q, %q", path, query, tc.path, tc.query)
			}
		})
	}
}
