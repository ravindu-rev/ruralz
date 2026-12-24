// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/control/gitops"
)

// hooksResource is the webhooks of the forges.
func hooksResource() resource {
	return resource{
		operations: []Operation{
			{Name: "hooks.git", Method: http.MethodPost, Path: "/api/v1/hooks/git", Placing: Leader, Public: true, MaxBody: gitops.MaxWebhookBytes},
		},
		handlers: func(s *Server) map[string]handler { return map[string]handler{"hooks.git": s.gitHook} },
	}
}

// gitHook fetches the repositories whose secret signed the request. The
// answer says no more than that: the fetch goes on after it.
func (s *Server) gitHook(w http.ResponseWriter, req *request) error {
	g, err := s.gitOps()
	if err != nil {
		return err
	}
	address := req.source
	if host, _, err := net.SplitHostPort(address); err == nil {
		address = host
	}
	if err := g.Source.Webhook(req.r.Context(), req.r.Header, req.r.Body, address); err != nil {
		return err
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}
