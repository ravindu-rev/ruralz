// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockcontrol

import (
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// Relay is a fake of Ruralz Control's Plugin pull relay on a Server's port
// (docs/architecture/04-control-plane-and-gitops.md "Plugin pull relay"):
// it answers GET and HEAD of manifests, blobs and referrers by digest, for
// a client whose certificate the Node CA issued, and nothing else.
type Relay struct {
	content http.Handler

	mu    sync.Mutex
	pulls []Pull
	down  bool
}

// Pull is one request a Relay answered.
type Pull struct {
	// Node is the node.id of the client certificate.
	Node string
	// Registry and Repository are the artifact's own; for a file that a
	// Revision pins, "" and relayref.Pinned.
	Registry, Repository string
	// Kind is manifests, blobs or referrers.
	Kind string
	// Digest is the content's.
	Digest string
	// UserAgent is the request's.
	UserAgent string
}

// Relay serves the Plugin pull relay from content, an OCI registry that
// holds each artifact under the repository relayref.Repository names, and
// each file that a Revision pins as a blob of relayref.Pinned. Call it at
// most once, before a Node dials.
func (s *Server) Relay(content http.Handler) *Relay {
	r := &Relay{content: content}
	s.Handle("/v2/", r)
	return r
}

// SetDown answers every request with 503 while down, as a relay whose
// registry does not answer does.
func (r *Relay) SetDown(down bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.down = down
}

// Pulls returns the requests answered so far.
func (r *Relay) Pulls() []Pull {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pulls)
}

// ServeHTTP implements http.Handler.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.TLS == nil || len(req.TLS.VerifiedChains) == 0 {
		http.Error(w, "no Node certificate", http.StatusUnauthorized)
		return
	}
	id, err := nodecert.Of(req.TLS.VerifiedChains[0][0])
	if err != nil {
		http.Error(w, "not a Node certificate", http.StatusForbidden)
		return
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		http.Error(w, "read-only", http.StatusMethodNotAllowed)
		return
	}
	p, ok := pullOf(req.URL.Path)
	if !ok {
		http.NotFound(w, req)
		return
	}
	p.Node, p.UserAgent = id.NodeID, req.UserAgent()
	r.mu.Lock()
	down := r.down
	if !down {
		r.pulls = append(r.pulls, p)
	}
	r.mu.Unlock()
	if down {
		http.Error(w, "the registry does not answer", http.StatusServiceUnavailable)
		return
	}
	r.content.ServeHTTP(w, req)
}

// pullOf splits a relay path; false for one that names no content by
// digest.
func pullOf(path string) (Pull, bool) {
	rest, ok := strings.CutPrefix(path, "/v2/")
	if !ok {
		return Pull{}, false
	}
	for _, kind := range []string{"manifests", "blobs", "referrers"} {
		i := strings.LastIndex(rest, "/"+kind+"/")
		if i < 0 {
			continue
		}
		digest := rest[i+len(kind)+2:]
		if _, err := signing.ParseDigest(digest); err != nil {
			return Pull{}, false
		}
		if rest[:i] == relayref.Pinned {
			return Pull{Repository: relayref.Pinned, Kind: kind, Digest: digest}, kind == "blobs"
		}
		registry, repository, err := relayref.Split(rest[:i])
		if err != nil {
			return Pull{}, false
		}
		return Pull{Registry: registry, Repository: repository, Kind: kind, Digest: digest}, true
	}
	return Pull{}, false
}
