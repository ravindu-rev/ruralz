// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// backupResource is the backups and Node revocation lists.
func backupResource() resource {
	return resource{
		operations: []Operation{
			{Name: "backup.list", Method: http.MethodGet, Path: "/api/v1/backup", Role: access.RoleAdmin},
			{Name: "backup.create", Method: http.MethodPost, Path: "/api/v1/backup", Role: access.RoleAdmin, Placing: Leader},
			{Name: "backup.revocation-list", Method: http.MethodGet, Path: "/api/v1/backup/revocation-list", Role: access.RoleAdmin, Placing: Leader},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{"backup.list": s.listBackups, "backup.create": s.createBackup, "backup.revocation-list": s.getRevocationList}
		},
	}
}

// HeaderBackupID names a streamed backup.
const HeaderBackupID = "X-Ruralz-Backup-Id"

// backupPage is a page of the recorded backups, newest first.
type backupPage struct {
	Backups []backup.Record `json:"backups"`
	Next    string          `json:"next,omitempty"`
}

// listBackups lists the recorded backups.
func (s *Server) listBackups(w http.ResponseWriter, req *request) error {
	b, err := s.backups()
	if err != nil {
		return err
	}
	recs, err := b.List()
	if err != nil {
		return err
	}
	page, next, err := paged(req.r, recs, true, func(r backup.Record) string { return r.ID })
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, backupPage{Backups: page, Next: next})
}

// createBackup streams a new backup. What it needs is checked before the
// first byte; once streaming, a failure aborts the response, so the
// client holds no trailer and no backup it could restore. The backup is
// recorded with its control.backup.created entry before the trailer.
func (s *Server) createBackup(w http.ResponseWriter, req *request) error {
	b, err := s.backups()
	if err != nil {
		return err
	}
	p, err := b.Open()
	if err != nil {
		return err
	}
	defer p.Close()
	h := p.Header()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "ruralz-control-"+h.ID+".bak"))
	w.Header().Set(HeaderBackupID, h.ID)
	w.WriteHeader(http.StatusOK)
	// The status goes out before anything can fail, so the client, and the
	// follower forwarding to it, meets a failure as an answer broken off
	// and never as a replica that did not answer.
	_ = http.NewResponseController(w).Flush()
	actor := req.principal.Actor()
	entry := func(rec backup.Record) ([]byte, error) {
		return audit.Entry{
			Time: s.o.Clock.Now(), Actor: actor, Role: req.op.Role, Action: audit.ActionBackupCreated,
			Target: fmt.Sprintf("backup %s at index %d", rec.ID, rec.Index), Digests: []string{rec.Digest}, Source: req.source, Result: audit.ResultSuccess,
		}.Encode()
	}
	if _, err := p.Stream(req.r.Context(), w, actor.Kind+" "+actor.Name, entry); err != nil {
		s.o.Logger.WarnContext(req.r.Context(), "backup failed", slog.String(catalog.KeyError, err.Error()))
		if e, eerr := s.entry(req, audit.ActionBackupCreated, "backup "+h.ID, audit.ResultFailure); eerr == nil {
			_, _ = s.o.Store.Propose(context.WithoutCancel(req.r.Context()), controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{e}}}})
		}
		panic(http.ErrAbortHandler)
	}
	return nil
}

// getRevocationList answers the Node revocation list, signed by the
// online key; the download is audited.
func (s *Server) getRevocationList(w http.ResponseWriter, req *request) error {
	entry := func(l signed.RevocationList) ([]byte, error) {
		return s.entry(req, audit.ActionBackupCreated, fmt.Sprintf("Node revocation list at index %d", l.Index), audit.ResultSuccess)
	}
	b, err := s.backups()
	if err != nil {
		return err
	}
	env, _, err := b.RevocationList(req.r.Context(), entry)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, env)
}

// backups returns the backup service; a server without one serves no
// backups.
func (s *Server) backups() (*backup.Service, error) {
	if s.o.Backups == nil {
		return nil, errcode.Errorf(backup.CodeBackup, "this server takes no backups")
	}
	return s.o.Backups, nil
}
