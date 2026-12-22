// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"
	"slices"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Collection page sizes (targets).
const (
	defaultLimit = 100
	maxLimit     = 1000
)

// limitOf returns a collection request's limit parameter: 1 to maxLimit,
// defaultLimit without one.
func limitOf(r *http.Request) (int, error) {
	v := r.URL.Query().Get("limit")
	if v == "" {
		return defaultLimit, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maxLimit {
		return 0, errcode.Errorf(access.CodeInvalid, "limit is 1 to %d", maxLimit)
	}
	return n, nil
}

// paged cuts a request's page out of a collection sorted by key: newest
// first, descending, when its keys are ULIDs or Raft indexes in fixed
// width, else ascending by name. The page starts after the cursor
// parameter, the key of the last item of the page before it, whether or
// not that item is still there; next is the cursor of the page after it,
// empty for the last one.
func paged[T any](r *http.Request, items []T, descending bool, key func(T) string) (page []T, next string, err error) {
	limit, err := limitOf(r)
	if err != nil {
		return nil, "", err
	}
	page = items
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		i := slices.IndexFunc(items, func(t T) bool {
			if descending {
				return key(t) < cursor
			}
			return key(t) > cursor
		})
		if i < 0 {
			i = len(items)
		}
		page = items[i:]
	}
	if len(page) > limit {
		page = page[:limit]
		next = key(page[limit-1])
	}
	if page == nil {
		page = []T{}
	}
	return page, next, nil
}
