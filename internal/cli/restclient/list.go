// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// pageSize is the items List asks for at a time, the most a page holds.
const pageSize = 1000

// List reads the whole collection at path that query selects, page after
// page in the API's order, never nil. member is the name of a page's items
// beside next, the cursor of the page after it.
func List[T any](ctx context.Context, c *Client, path string, query url.Values, member string) ([]T, error) {
	items := []T{}
	q := url.Values{"limit": {strconv.Itoa(pageSize)}}
	for k, v := range query {
		q[k] = v
	}
	for {
		var page map[string]json.RawMessage
		if err := c.Call(ctx, http.MethodGet, path+"?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		var part []T
		if err := json.Unmarshal(page[member], &part); err != nil {
			return nil, command.NoResultf("GET %s: the answer's %s: %w", path, member, err)
		}
		items = append(items, part...)
		var next string
		if raw, ok := page["next"]; ok {
			if err := json.Unmarshal(raw, &next); err != nil {
				return nil, command.NoResultf("GET %s: the answer's next: %w", path, err)
			}
		}
		if next == "" {
			return items, nil
		}
		if next == q.Get("cursor") {
			return nil, command.NoResultf("GET %s: the answer names itself as the next page", path)
		}
		q.Set("cursor", next)
	}
}
