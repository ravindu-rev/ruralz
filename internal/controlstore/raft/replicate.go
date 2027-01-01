// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// serveContent serves one connection of the content class of a replica: puts
// from the one storing an object on a quorum, and gets from one fetching an
// object that it lacks.
func (s *Store) serveContent(ctx context.Context, pc *controlstore.PeerConn) {
	peernet.ServeContent(ctx, pc, peernet.Content{
		Get: func(_ context.Context, d controlstore.Digest) (controlstore.Object, error) { return s.content.Get(d) },
		Put: s.receive,
	})
}

// receive stores one pushed object, verifying it as it streams.
func (s *Store) receive(d controlstore.Digest, header controlstore.ObjectHeader, r io.Reader) error {
	if s.content.Has(d) {
		_, err := io.CopyN(io.Discard, r, header.Size)
		return err
	}
	return s.content.Write(d, header, r)
}

// fetch fetches one object from a peer into the local store.
func (s *Store) fetch(ctx context.Context, address string, d controlstore.Digest) error {
	return s.net.Fetch(ctx, address, d, func(header controlstore.ObjectHeader, r io.Reader) error { return s.content.Write(d, header, r) })
}

// putQuorum stores objects here and on the other voters until a majority
// of the voter set holds them, else RZ-CP-013. Pushes past the quorum
// stop; replicas without an object fetch it when they need it.
func (s *Store) putQuorum(ctx context.Context, objs []controlstore.Object) error {
	for _, o := range objs {
		if err := s.content.Put(o); err != nil {
			return controlstore.Errorf(controlstore.ErrContentQuorum, "store %s locally: %w", o.Digest(), err)
		}
	}
	var voters []controlstore.Member
	s.machine.View(func(v controlstore.View) {
		for _, m := range v.Members() {
			if m.Voter {
				voters = append(voters, m)
			}
		}
	})
	need := len(voters)/2 + 1
	have := 0
	var others []controlstore.Member
	for _, m := range voters {
		if m.ServerID == s.id {
			have++
		} else {
			others = append(others, m)
		}
	}
	if have >= need {
		return nil
	}
	pushes, pctx := goroutine.NewGroup(ctx)
	defer pushes.Stop()
	results := make(chan error, len(others))
	for _, m := range others {
		pushes.Go(func() { results <- s.net.Push(pctx, m.Address, objs) })
	}
	var errs []error
	for answered := 0; answered < len(others) && have < need; answered++ {
		select {
		case err := <-results:
			if err == nil {
				have++
			} else {
				errs = append(errs, err)
			}
		case <-pushes.Faulted():
			// The push that panicked has no result; its panic goes on in Stop.
		}
	}
	if have >= need {
		return nil
	}
	return controlstore.Errorf(controlstore.ErrContentQuorum, "content reached %d of %d voters, a quorum is %d: %w",
		have, len(voters), need, errors.Join(errs...))
}

// PutContent stores objects here and on a replica quorum.
func (s *Store) PutContent(ctx context.Context, objs ...controlstore.Object) error {
	if err := s.check(); err != nil {
		return err
	}
	for _, o := range objs {
		if err := o.Validate(); err != nil {
			return err
		}
	}
	return s.putQuorum(ctx, objs)
}

// HasContent reports whether an object is stored here.
func (s *Store) HasContent(d controlstore.Digest) bool { return s.content.Has(d) }

// Content returns an object, fetching it from a peer when it is missing.
func (s *Store) Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	if err := s.check(); err != nil {
		return controlstore.Object{}, err
	}
	return s.object(ctx, d)
}

// object is Content without the state check, which a backup under way reads
// through.
func (s *Store) object(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	o, err := s.content.Get(d)
	if err == nil || !errors.Is(err, controlstore.ErrNotFound) {
		return o, err
	}
	if err := s.fetchFromPeers(ctx, d); err != nil {
		return controlstore.Object{}, err
	}
	return s.content.Get(d)
}

// fetchFromPeers fetches one object from the leader, then the other
// members, until one holds it.
func (s *Store) fetchFromPeers(ctx context.Context, d controlstore.Digest) error {
	var errs []error
	for _, addr := range s.peerAddresses() {
		err := s.fetch(ctx, addr, d)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	return fmt.Errorf("%w: no peer holds %s: %w", controlstore.ErrNotFound, d, errors.Join(errs...))
}

// peerAddresses returns the leader's address, then the other members',
// excluding this replica.
func (s *Store) peerAddresses() []string {
	_, leader := s.Leader()
	var out []string
	if leader != "" && leader != s.cfg.Address {
		out = append(out, leader)
	}
	s.machine.View(func(v controlstore.View) {
		for _, m := range v.Members() {
			if m.ServerID != s.id && m.Address != leader {
				out = append(out, m.Address)
			}
		}
	})
	return out
}

// fetchLoop fetches the referenced content this replica lacks: after
// entries, an InstallSnapshot or a join, and again at every status report
// until it holds everything, so an assignment is served once its content
// is local.
func (s *Store) fetchLoop() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.fetchCh:
		}
		var refs []controlstore.Digest
		s.machine.View(func(v controlstore.View) { refs = v.References() })
		for _, d := range s.content.Missing(refs) {
			if err := s.fetchFromPeers(s.ctx, d); err != nil && s.ctx.Err() == nil {
				s.log.Debug("content fetch failed", slog.String(catalog.KeyError, err.Error()))
			}
		}
	}
}
