// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/feed"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// What one relay has under way at most, beside its feed (target). A relay waits
// for its turn itself, and a replica closes what a relay opens beyond that.
const (
	// maxRequests is how many requests to the leader.
	maxRequests = 64
	// maxReads is how many objects.
	maxReads = 4
)

// Source is what a Hub needs of the Control Store of its replica. Every
// controlstore.Replica is one.
type Source interface {
	feed.Source
	Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
}

// HubConfig configures a Hub.
type HubConfig struct {
	// Store is the Control Store of the replica.
	Store Source
	// Clock times the feeds as the Control Store times its contact with the
	// leader; nil is the real one.
	Clock  clock.Clock
	Logger *slog.Logger
}

// Hub serves the relays of a deployment on a replica: their feeds, the content
// of their Clusters, and the way to the leader. Its methods are safe for
// concurrent use.
type Hub struct {
	store           Source
	feeds           *feed.Server
	log             *slog.Logger
	requests, reads slots
}

// NewHub returns the Hub of a replica.
func NewHub(cfg HubConfig) *Hub {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	return &Hub{
		store: cfg.Store, log: cfg.Logger,
		feeds:    feed.NewServer(feed.ServerConfig{Source: cfg.Store, Admit: Admits, Look: Look, Clock: cfg.Clock, Logger: cfg.Logger}),
		requests: slots{most: maxRequests}, reads: slots{most: maxReads},
	}
}

// Relays returns how many relays this replica feeds.
func (h *Hub) Relays() int64 { return h.feeds.Relays() }

// Silent returns how many relays on record have no status report of the last
// controlstore.ReportFresh before now. Only the leader has the reports.
func Silent(s controlstore.Replica, now time.Time) int64 {
	silent := map[controlstore.ServerID]bool{}
	if s.View(func(v controlstore.View) {
		for _, r := range v.Relays() {
			silent[r.ServerID] = true
		}
	}) != nil {
		return 0
	}
	for _, r := range s.LiveReports() {
		if now.Sub(r.At) <= controlstore.ReportFresh {
			delete(silent, r.ServerID)
		}
	}
	return int64(len(silent))
}

// Classes returns the classes of 8092 that a relay may open.
func Classes() []controlstore.Class {
	return []controlstore.Class{controlstore.ClassFeed, controlstore.ClassStatus, controlstore.ClassContent}
}

// Serve is the controlstore.Handler of the Classes.
func (h *Hub) Serve(ctx context.Context, pc *controlstore.PeerConn) {
	switch pc.Class {
	case controlstore.ClassFeed:
		h.feeds.Serve(ctx, pc)
	case controlstore.ClassStatus:
		h.within(ctx, &h.requests, pc, func() { peernet.ServeStatus(ctx, pc, h.forward) })
	case controlstore.ClassContent:
		h.within(ctx, &h.reads, pc, func() {
			peernet.ServeContent(ctx, pc, peernet.Content{Get: func(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
				return h.object(ctx, pc.Peer.ServerID, d)
			}})
		})
	default:
	}
}

// within serves one connection of a relay, unless the relay has as many as s
// allows.
func (h *Hub) within(ctx context.Context, s *slots, pc *controlstore.PeerConn, serve func()) {
	if !s.take(pc.Peer.ServerID) {
		h.log.WarnContext(ctx, "a relay opened too many connections of one class", slog.String(catalog.KeyServerID, string(pc.Peer.ServerID)),
			slog.String(catalog.KeyReason, fmt.Sprintf("it has %d of class %s", s.most, pc.Class)))
		return
	}
	defer s.release(pc.Peer.ServerID)
	serve()
}

// forward passes a request of a relay on to the leader, with the name that the
// relay's certificate gives it.
func (h *Hub) forward(ctx context.Context, from controlstore.PeerIdentity, req controlstore.StatusRequest) controlstore.StatusResponse {
	if req.Kind == controlstore.StatusRelayed || req.Kind == controlstore.StatusPosition {
		return controlstore.StatusResponse{Detail: fmt.Sprintf("a relay sends no request of kind %q", req.Kind)}
	}
	payload, err := json.Marshal(controlstore.RelayedRequest{Relay: from.ServerID, Request: req})
	if err != nil {
		return controlstore.StatusResponse{Detail: err.Error()}
	}
	out, err := h.store.SendStatus(ctx, controlstore.StatusRelayed, payload)
	var refused *controlstore.StatusError
	switch {
	case errors.As(err, &refused):
		return controlstore.StatusResponse{Code: refused.Code, Detail: refused.Detail}
	case err != nil:
		return controlstore.StatusResponse{Code: controlstore.CodeNoLeader, Detail: strings.TrimPrefix(err.Error(), controlstore.CodeNoLeader+": ")}
	default:
		return controlstore.StatusResponse{Accepted: true, Payload: out}
	}
}

// object returns an object that the relay id may have. Any other one is
// controlstore.ErrNotFound, whether it is there or not.
func (h *Hub) object(ctx context.Context, id controlstore.ServerID, d controlstore.Digest) (controlstore.Object, error) {
	allowed := false
	if err := h.store.View(func(v controlstore.View) { allowed = mayFetch(v, id, d) }); err != nil {
		return controlstore.Object{}, err
	}
	if !allowed {
		return controlstore.Object{}, fmt.Errorf("%w: content %s", controlstore.ErrNotFound, d)
	}
	return h.store.Content(ctx, d)
}

// slots bounds how much of one kind each relay has under way.
type slots struct {
	most int

	mu   sync.Mutex
	used map[controlstore.ServerID]int
}

// take takes a slot of a relay, unless it has all that it may have.
func (s *slots) take(id controlstore.ServerID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used[id] >= s.most {
		return false
	}
	if s.used == nil {
		s.used = map[controlstore.ServerID]int{}
	}
	s.used[id]++
	return true
}

// release gives a slot back.
func (s *slots) release(id controlstore.ServerID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used[id]--; s.used[id] <= 0 {
		delete(s.used, id)
	}
}
