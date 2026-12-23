// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restclient

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
)

// client returns a client of c.
func client(t *testing.T, c *resttest.Control, o Options) *Client {
	t.Helper()
	api, err := New(Config{URL: c.URL, TokenFile: c.TokenFile}, o)
	if err != nil {
		t.Fatal(err)
	}
	return api
}

// TestList follows the pages of a collection to the last, with the query on
// every request.
func TestList(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{"GET /api/v1/nodes": resttest.InTurn(
		resttest.JSON(http.StatusOK, `{"nodes":[{"nodeId":"c"},{"nodeId":"b"}],"next":"b/1"}`),
		resttest.JSON(http.StatusOK, `{"nodes":[{"nodeId":"a"}]}`),
	)})
	type node struct {
		ID string `json:"nodeId"`
	}
	got, err := List[node](t.Context(), client(t, c, Options{}), "/api/v1/nodes", url.Values{"cluster": {"eu"}}, "nodes")
	if want := []node{{"c"}, {"b"}, {"a"}}; err != nil || !slices.Equal(got, want) {
		t.Errorf("List = %v, %v, want %v", got, err, want)
	}
	if got, want := c.Lines(), []string{"GET /api/v1/nodes?cluster=eu&limit=1000", "GET /api/v1/nodes?cluster=eu&cursor=b%2F1&limit=1000"}; !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}

// TestListEmpty is an empty list, not none.
func TestListEmpty(t *testing.T) {
	c := resttest.New(t, map[string]http.HandlerFunc{"GET /api/v1/nodes": resttest.JSON(http.StatusOK, `{"nodes":[]}`)})
	if got, err := List[string](t.Context(), client(t, c, Options{}), "/api/v1/nodes", nil, "nodes"); err != nil || got == nil || len(got) != 0 {
		t.Errorf("List = %#v, %v, want an empty list", got, err)
	}
}

// TestListRefusals exits 2 for a refused page, an answer without the
// collection and one whose next page is itself, which would never end.
func TestListRefusals(t *testing.T) {
	for _, tt := range []struct {
		name string
		h    http.HandlerFunc
		want string
	}{
		{"a problem document", resttest.Problem(http.StatusForbidden, "RZ-CP-007", "viewer is needed"), "RZ-CP-007: viewer is needed"},
		{"no collection", resttest.JSON(http.StatusOK, `{}`), "the answer's nodes"},
		{"next is no string", resttest.JSON(http.StatusOK, `{"nodes":[],"next":4}`), "the answer's next"},
		{"a page that names itself", resttest.JSON(http.StatusOK, `{"nodes":[],"next":"b"}`), "names itself as the next page"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := resttest.New(t, map[string]http.HandlerFunc{"GET /api/v1/nodes": tt.h})
			_, err := List[string](t.Context(), client(t, c, Options{}), "/api/v1/nodes", nil, "nodes")
			if err == nil || !strings.Contains(err.Error(), tt.want) || command.Code(t.Context(), err) != command.ExitNoResult {
				t.Errorf("List = %v, want exit 2 with %q", err, tt.want)
			}
		})
	}
}
