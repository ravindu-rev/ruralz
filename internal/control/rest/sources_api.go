// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/gitops"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// GitOps is what the operations on the sources of Revisions need beside the
// Control Store.
type GitOps struct {
	// Source is the Git source: its state, its webhooks and the Bundle
	// editor's files.
	Source *gitops.Controller
	// Builder renders the editor's previews and pushed Bundles, and
	// compares Revisions.
	Builder *builder.Builder
	// AllowUngated reports whether sources.allowUngated[] of the process
	// configuration names an Environment: a push reaches it although it
	// requires approval.
	AllowUngated func(environment string) bool
	// CustomResources returns how the CustomResourceDefinitions of the
	// Kubernetes cluster stand, on the leader of a deployment that reads their
	// objects; nil knows of none.
	CustomResources func() []conversion.State
}

// gitOps returns the access to the sources; a server without one serves no
// operation on them.
func (s *Server) gitOps() (*GitOps, error) {
	if s.o.GitOps == nil {
		return nil, errcode.Errorf(gitops.CodeFetch, "this server runs no source of Revisions")
	}
	return s.o.GitOps, nil
}

// sourcesResource is where Revisions and definitions come from.
func sourcesResource() resource {
	return resource{
		operations: []Operation{
			{Name: "sources.list", Method: http.MethodGet, Path: "/api/v1/sources", Role: access.RoleViewer, Placing: Leader},
		},
		handlers: func(s *Server) map[string]handler { return map[string]handler{"sources.list": s.listSources} },
	}
}

// sourceList is the tracked branches, that of git.url first, the state of the
// Environment and Cluster definitions per kind of source, and the
// CustomResourceDefinitions that define the objects of the CRD source.
type sourceList struct {
	Git                       []trackedBranch   `json:"git"`
	Definitions               []definitionState `json:"definitions"`
	CustomResourceDefinitions []customResource  `json:"customResourceDefinitions,omitempty"`
}

// trackedBranch is a branch Ruralz Control follows.
type trackedBranch struct {
	URL    string `json:"url"`
	Branch string `json:"branch"`
	// Control reports that its control/ defines the Environments and
	// Clusters.
	Control bool                 `json:"control"`
	Bundles []gitops.BoundBundle `json:"bundles"`
	// Commit is the newest commit, missing before the first fetch, and At
	// when it was found.
	Commit string    `json:"commit,omitempty"`
	At     time.Time `json:"at,omitzero"`
	// Code and Error say why the last fetch failed, and Since when the
	// first of the failures in a row happened.
	Code  string    `json:"code,omitempty"`
	Error string    `json:"error,omitempty"`
	Since time.Time `json:"since,omitzero"`
}

// definitionState is how the definitions of one kind of source stand.
type definitionState struct {
	Kind fleet.SourceKind `json:"kind"`
	// Source is the newest change, and At when it was read.
	Source fleet.Source `json:"source"`
	At     time.Time    `json:"at"`
	// InForce names the newest change that applies whole, and Promotion the
	// promotion that holds what waits for approval.
	InForce   string `json:"inForce,omitempty"`
	Promotion string `json:"promotion,omitempty"`
	// Code and Diagnostics say why a change applies nothing.
	Code        string          `json:"code,omitempty"`
	Diagnostics json.RawMessage `json:"diagnostics,omitempty"`
}

// customResource is how a CustomResourceDefinition stands.
type customResource struct {
	Name string `json:"name"`
	// Versions are those it serves, and Storage the one that an object is
	// stored in when it is written.
	Versions []string `json:"versions"`
	Storage  string   `json:"storage,omitempty"`
	// Webhook is what its spec.conversion names: a Service, as
	// NAMESPACE/NAME, or a URL.
	Webhook string            `json:"webhook,omitempty"`
	Status  conversion.Status `json:"status"`
	Message string            `json:"message,omitempty"`
}

// listSources lists the sources.
func (s *Server) listSources(w http.ResponseWriter, _ *request) error {
	g, err := s.gitOps()
	if err != nil {
		return err
	}
	branches, err := g.Source.Sources()
	if err != nil {
		return err
	}
	out := sourceList{Git: make([]trackedBranch, len(branches)), Definitions: []definitionState{}}
	for i, b := range branches {
		out.Git[i] = trackedBranch{
			URL: b.URL, Branch: b.Branch, Control: b.Control, Bundles: b.Bundles, Commit: b.Commit, At: b.At, Code: b.Code, Error: b.Error, Since: b.Since,
		}
	}
	var failed error
	if err := s.o.Store.View(func(v controlstore.View) {
		for _, kind := range []fleet.SourceKind{fleet.SourceGit, fleet.SourceCRD} {
			d, index, err := fleet.DefinitionsOf(v, kind)
			if err != nil {
				failed = err
				return
			}
			if index != 0 {
				out.Definitions = append(out.Definitions, definitionState{
					Kind: kind, Source: d.Source, At: d.At, InForce: d.InForce, Promotion: d.Promotion, Code: d.Code, Diagnostics: d.Diagnostics,
				})
			}
		}
	}); err != nil {
		return err
	}
	if failed != nil {
		return failed
	}
	if g.CustomResources != nil {
		for _, d := range g.CustomResources() {
			out.CustomResourceDefinitions = append(out.CustomResourceDefinitions, customResource{
				Name: d.Name, Versions: append([]string{}, d.Versions...), Storage: d.Storage, Webhook: d.Webhook, Status: d.Status, Message: d.Message,
			})
		}
	}
	return writeJSON(w, http.StatusOK, out)
}
