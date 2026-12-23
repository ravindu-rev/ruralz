// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// revisionsPushResource is the Bundles ruralz bundle push sends.
func revisionsPushResource() resource {
	return resource{
		operations: []Operation{
			{Name: "revisions.push", Method: http.MethodPost, Path: "/api/v1/revisions", Role: access.RoleEditor, Scoped: true, Placing: Leader, MaxBody: maxPushBody},
		},
		handlers: func(s *Server) map[string]handler { return map[string]handler{"revisions.push": s.pushRevision} },
	}
}

// pushedRevision is the build that recorded a pushed Bundle.
type pushedRevision struct {
	Environment string              `json:"environment"`
	Digest      controlstore.Digest `json:"digest"`
	Source      fleet.Source        `json:"source"`
	At          time.Time           `json:"at"`
	// Diagnostics are the warnings.
	Diagnostics json.RawMessage `json:"diagnostics,omitempty"`
}

// push is a source Bundle as a request carries it.
type push struct {
	environment string
	digest      controlstore.Digest
	files       []sourcetree.File
}

// receivePush reads a push.
func (s *Server) receivePush(req *request) (p push, done func(), err error) {
	done, err = s.receive(req, func(dec *json.Decoder, name string) (bool, error) {
		var err error
		switch name {
		case "environment":
			err = dec.Decode(&p.environment)
		case "digest":
			err = dec.Decode(&p.digest)
		case "files":
			p.files, err = list[sourcetree.File](dec)
		default:
			return false, nil
		}
		return true, err
	})
	if err != nil {
		return p, nil, err
	}
	switch {
	case p.environment == "":
		err = errcode.Errorf(access.CodeInvalid, "a push names its environment")
	case p.digest.IsZero():
		err = errcode.Errorf(access.CodeInvalid, "a push names the digest its Bundle renders to")
	default:
		return p, done, nil
	}
	done()
	return p, nil, err
}

// pushRevision renders a pushed source Bundle and records its Revision when
// it renders to the digest the push names.
func (s *Server) pushRevision(w http.ResponseWriter, req *request) error {
	g, err := s.gitOps()
	if err != nil {
		return err
	}
	in, done, err := s.receivePush(req)
	if err != nil {
		return err
	}
	defer done()
	env, err := s.environment(req, req.op.Role, in.environment)
	if err != nil {
		return err
	}
	tree, err := sourcetree.New(in.files)
	if err != nil {
		return errcode.Errorf(access.CodeInvalid, "files: %w", err)
	}
	encoded, err := tree.Encode()
	if err != nil {
		return errcode.Errorf(access.CodeInvalid, "files: %w", err)
	}
	by := req.by()
	b, err := g.Builder.Push(req.r.Context(), env, builder.Change{
		Files: tree, By: by, Ungated: g.AllowUngated(env.Name),
		Source: fleet.Source{
			Kind: fleet.SourcePush, Name: by.Actor.Kind + " " + by.Actor.Name, Ref: controlstore.Sum(encoded).String(), Time: s.o.Clock.Now().UTC(),
			Authors: []fleet.Author{{User: req.principal.User, Verified: true}},
		},
	}, in.digest)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, pushedRevision{Environment: b.Environment, Digest: b.Digest, Source: b.Source, At: b.At, Diagnostics: b.Diagnostics})
}

// environment returns the applied definition of the Environment a request
// names, once the principal is known to hold role there: who does not learns
// nothing of whether it exists.
func (s *Server) environment(req *request, role, name string) (fleet.Environment, error) {
	if err := req.allow(role, name, ""); err != nil {
		return fleet.Environment{}, err
	}
	var env fleet.Environment
	var ok bool
	var failed error
	if err := s.o.Store.View(func(v controlstore.View) {
		env, _, ok, failed = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name)
	}); err != nil {
		return env, err
	}
	if failed == nil && !ok {
		failed = fmt.Errorf("%w: Environment %s", access.ErrNotFound, name)
	}
	return env, failed
}

// by returns the request's principal as the builder audits it.
func (q *request) by() builder.By {
	who := q.who()
	return builder.By{Actor: who.Actor, Role: who.Role, Address: who.Source}
}
