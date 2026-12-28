// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"errors"
	"net/url"

	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// defaultPath is where a subgraph is called whose URL has no path.
const defaultPath = "/graphql"

// callPath returns the path that a subgraph with the URL raw is called at, on
// the Endpoints of its Upstream (docs/architecture/07-multi-protocol.md
// "Supergraph"): the path of the URL as it is written, or defaultPath for a URL
// without one and for none. Its scheme, host and query are not used. The path
// keeps the rules of every path Ruralz sends in place of a client's.
func callPath(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// The error of the url package holds the URL, which may hold a
		// password.
		return "", errors.New("it does not parse")
	}
	if u.Opaque != "" {
		return "", errors.New("it has no path after its scheme")
	}
	path := u.EscapedPath()
	if path == "" {
		return defaultPath, nil
	}
	if err := routematch.CheckForwardPath(path); err != nil {
		reason := err.Error()
		if pe := (*routematch.PathError)(nil); errors.As(err, &pe) {
			reason = pe.Reason.String()
		}
		return "", errors.New("its path is refused (" + reason + ")")
	}
	return path, nil
}
