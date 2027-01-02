// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// bulkConnections bounds the transactions of a replica that carry content or
// snapshots, each on a connection of its own.
const bulkConnections = 2

// contentPatience is how long a replica goes on trying to store an object in
// a database that does not take it (target), the length of a lease.
const contentPatience = 10 * time.Second

// referenced reports whether committed state references d.
func (s *Store) referenced(d controlstore.Digest) bool {
	var ok bool
	s.machine.View(func(v controlstore.View) { ok = v.Referenced(d) })
	return ok
}

// inBulk runs fn once one of the bulk connections is free.
func (s *Store) inBulk(ctx context.Context, fn func(context.Context) error) error {
	select {
	case s.bulk <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.bulk }()
	return fn(ctx)
}

// putAll stores objects here and in the database, where every replica finds
// them, else RZ-CP-013.
func (s *Store) putAll(ctx context.Context, objs []controlstore.Object) error {
	for _, o := range objs {
		if err := s.content.Put(o); err != nil {
			return controlstore.Errorf(controlstore.ErrContentQuorum, "store %s locally: %w", o.Digest(), err)
		}
	}
	for _, o := range objs {
		if err := s.upload(ctx, o); err != nil {
			return controlstore.Errorf(controlstore.ErrContentQuorum, "store %s in the database: %w", o.Digest(), err)
		}
	}
	return nil
}

// upload stores an object in the database. Storing it twice changes nothing,
// so what broke under way is tried again.
func (s *Store) upload(ctx context.Context, o controlstore.Object) error {
	began := s.rclk.Now()
	for failures := 0; ; failures++ {
		err := s.inBulk(ctx, func(ctx context.Context) error { return s.db.putContent(ctx, o.Digest(), o) })
		if err == nil || ctx.Err() != nil || s.rclk.Since(began) >= contentPatience {
			return err
		}
		if s.rclk.Sleep(ctx, s.backoff(failures)) != nil {
			return err
		}
	}
}

// PutContent stores objects here and in the database.
func (s *Store) PutContent(ctx context.Context, objs ...controlstore.Object) error {
	if err := s.check(); err != nil {
		return err
	}
	for _, o := range objs {
		if err := o.Validate(); err != nil {
			return err
		}
	}
	return s.putAll(ctx, objs)
}

// HasContent reports whether an object is stored here.
func (s *Store) HasContent(d controlstore.Digest) bool { return s.content.Has(d) }

// Content returns an object, fetching it from the database when it is missing.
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
	return s.fetch(ctx, d)
}

// fetch copies an object of the database here. One whose bytes do not hash to
// its digest counts as missing.
func (s *Store) fetch(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	var o controlstore.Object
	err := s.inBulk(ctx, func(ctx context.Context) error {
		var err error
		o, err = s.db.content(ctx, d)
		return err
	})
	switch {
	case errors.Is(err, controlstore.ErrNotFound):
		return controlstore.Object{}, err
	case err != nil:
		return controlstore.Object{}, fmt.Errorf("%w: content %s: %w", controlstore.ErrNotFound, d, err)
	case o.Digest() != d:
		return controlstore.Object{}, fmt.Errorf("%w: content %s of the database failed its digest check", controlstore.ErrNotFound, d)
	}
	if err := s.content.Put(o); err != nil {
		return controlstore.Object{}, err
	}
	return o, nil
}

// fetchLoop fetches the referenced content that this replica lacks: after
// entries and snapshots, and again at every status report until it holds
// everything, so an assignment is served once its content is local.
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
			if _, err := s.fetch(s.ctx, d); err != nil && s.ctx.Err() == nil {
				s.log.Debug("content fetch failed", slog.String(catalog.KeyError, err.Error()))
			}
		}
	}
}
