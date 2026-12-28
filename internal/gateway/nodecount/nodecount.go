// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package nodecount keeps the Node count Ruralz Control publishes for a
// Control-mode Node's Cluster (docs/_meta/foundation-pack.md section 8.8).
//
// The clusterNodeCount of a HeartbeatReply replaces the count; a reply
// without one, and a Ruralz Control outage, keep the last. The request
// path reads it: derived per-Node Rate Limit ceilings, the fail-open
// allowance and the first-seen budget (internal/filter/ratelimit), the
// memory rules of the caches and the memory driver's degraded states
// (internal/statestore). A published 0, a Cluster of which no Node has
// qualified yet, derives nothing, so those readers treat it like no count.
// Without one the memory rules count with Gateway spec.stateStore.nodes
// (statestore.NodeSetter); no other reader takes that number.
//
// # Persistence
//
// The process holding the data-directory lock writes each changed count to
// node-count.json under ${RURALZ_DATA_DIR}, with the Cluster it is for
// (docs/architecture/03-data-plane.md "Durable and shared state"). A
// restarted Node uses the count it finds there, flagged stale until Ruralz
// Control publishes the next one, and only when it is enrolled in that
// Cluster. A write that fails is logged once and tried again with the next
// published count. The holder of a Zero-Downtime Upgrade also hands its
// count to its successor in the handover's accepted message.
package nodecount

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Format is the format member of node-count.json.
const Format = "ruralz.nodecount.v1"

// maxFile bounds node-count.json in bytes.
const maxFile = 4 << 10

// Errors.
var (
	// ErrConfig reports an unusable Config.
	ErrConfig = errors.New("nodecount: invalid configuration")
	// ErrInvalid reports a node-count.json that holds no usable count.
	ErrInvalid = errors.New("nodecount: invalid count file")
	// errNone reports that no count is kept for the Node's Cluster.
	errNone = errors.New("nodecount: no count for this cluster")
)

// Config configures New.
type Config struct {
	// Dir is the Node's data directory, which holds node-count.json.
	Dir *nodedir.Dir
	// Lock returns the data-directory lock while this process holds it,
	// else nil: only its holder writes the file.
	Lock func() *nodedir.Lock
	// Clock dates the counts; nil is the real clock.
	Clock clock.Clock
	// Logger receives every changed count and the file's failures; nil
	// discards them.
	Logger *slog.Logger
}

// Published is one count Ruralz Control published.
type Published struct {
	// Nodes counts the Cluster's qualified Nodes.
	Nodes uint32
	// Since is when the Node first received this count.
	Since time.Time
	// Stale is set for a count read back from the data directory, until
	// the next one arrives.
	Stale bool
}

// Count is the Node count in use. Its read methods never block, so the
// request path reads it for every decision; it is safe for concurrent use.
type Count struct {
	cfg Config
	clk clock.Clock
	log *slog.Logger

	// cur is the count in use; nil without one.
	cur atomic.Pointer[Published]

	// mu serializes the writers and guards the fields below.
	mu sync.Mutex
	// cluster is the Cluster the Node is enrolled in, "" before its first
	// Enrollment.
	cluster string
	// written is what node-count.json holds for cluster; nil for nothing.
	written *uint32
	// failing is set while the file cannot be written.
	failing bool
	// changed is closed at the next change of the count.
	changed chan struct{}
}

// New returns a Count without a count.
func New(cfg Config) (*Count, error) {
	if cfg.Dir == nil || cfg.Lock == nil {
		return nil, fmt.Errorf("%w: a data directory and its lock are needed", ErrConfig)
	}
	c := &Count{cfg: cfg, clk: cfg.Clock, log: cfg.Logger, changed: make(chan struct{})}
	if c.clk == nil {
		c.clk = clock.Real()
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	return c, nil
}

// Count returns the published count, 0 without one, and that the Node runs
// in Control mode: a ratelimit.NodeCount.
func (c *Count) Count() (n int64, control bool) { return c.Nodes(), true }

// Nodes returns the published count, 0 without one: the Node count of
// statestore.Deps.
func (c *Count) Nodes() int64 {
	p := c.cur.Load()
	if p == nil {
		return 0
	}
	return int64(p.Nodes)
}

// Current returns the count in use; false without one.
func (c *Count) Current() (Published, bool) {
	p := c.cur.Load()
	if p == nil {
		return Published{}, false
	}
	return *p, true
}

// Changed returns a channel that is closed when the count next changes, so
// a reader that takes the channel before it reads the count misses no
// change.
func (c *Count) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

// Enrolled names the Cluster the Node is enrolled in: at the start, from
// its persisted identity, and after each Enrollment. For a Cluster it was
// not enrolled in before, the count the data directory holds for it is
// used, flagged stale; the count of the former Cluster is dropped, since
// it says nothing about this one.
func (c *Count) Enrolled(cluster string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cluster == c.cluster {
		return
	}
	c.cluster, c.written = cluster, nil
	p, err := c.read()
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errNone) {
		c.log.Warn("the persisted Node count is unusable: the Node has none until Ruralz Control publishes one",
			catalog.KeyPath, nodedir.NodeCountFile, catalog.KeyError, err.Error())
	}
	c.set(p)
}

// Publish records the count of a HeartbeatReply. While this process holds
// the data-directory lock it writes a count the file does not hold.
func (c *Count) Publish(nodes uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := &Published{Nodes: nodes, Since: c.clk.Now().UTC()}
	if old := c.cur.Load(); old != nil && old.Nodes == nodes {
		p.Since = old.Since
	}
	c.set(p)
	c.write(p)
}

// Adopt takes the count the holder of the data-directory lock hands its
// successor, with its stale flag. A process that already received a count
// itself keeps that one, which is newer.
func (c *Count) Adopt(nodes uint32, stale bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.cur.Load()
	if old != nil && !old.Stale {
		return
	}
	p := &Published{Nodes: nodes, Since: c.clk.Now().UTC(), Stale: stale}
	if old != nil && old.Nodes == nodes {
		p.Since = old.Since
	}
	c.set(p)
}

// set makes p the count in use, tells the readers waiting for a change and
// logs it. The caller holds mu.
func (c *Count) set(p *Published) {
	old := c.cur.Swap(p)
	if p == nil && old == nil {
		return
	}
	if p != nil && old != nil && p.Nodes == old.Nodes {
		if old.Stale && !p.Stale {
			c.log.Info("the stale Node count is confirmed", "nodes", p.Nodes, "since", stamp(p.Since))
		}
		return
	}
	close(c.changed)
	c.changed = make(chan struct{})
	switch {
	case p == nil:
		c.log.Info("the Node count of the former Cluster is dropped", "cluster", c.cluster)
	case p.Stale:
		c.log.Info("the last published Node count is used, flagged stale until Ruralz Control publishes the next",
			"nodes", p.Nodes, "since", stamp(p.Since), "stale", true)
	default:
		c.log.Info("Ruralz Control published another Node count", "nodes", p.Nodes)
	}
}

// file is node-count.json.
type file struct {
	Format  string    `json:"format"`
	Cluster string    `json:"cluster"`
	Count   *uint32   `json:"count"`
	Since   time.Time `json:"since"`
}

// read returns the count node-count.json holds for the Node's Cluster,
// flagged stale; errNone when the Node has no Cluster or the file holds
// another one's. The caller holds mu.
func (c *Count) read() (*Published, error) {
	if c.cluster == "" {
		return nil, errNone
	}
	b, err := c.cfg.Dir.ReadFile(nodedir.NodeCountFile, maxFile)
	if err != nil {
		return nil, err
	}
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if f.Format != Format || f.Cluster == "" || f.Count == nil {
		return nil, fmt.Errorf("%w: format %q, cluster %q", ErrInvalid, f.Format, f.Cluster)
	}
	if f.Cluster != c.cluster {
		return nil, errNone
	}
	c.written = f.Count
	return &Published{Nodes: *f.Count, Since: f.Since, Stale: true}, nil
}

// write persists p unless the file already holds its count or this process
// does not hold the data-directory lock. A failed write leaves the count in
// use and is tried again with the next published one. The caller holds mu.
func (c *Count) write(p *Published) {
	if c.cluster == "" || (c.written != nil && *c.written == p.Nodes) {
		return
	}
	lock := c.cfg.Lock()
	if lock == nil {
		return
	}
	b, err := json.Marshal(file{Format: Format, Cluster: c.cluster, Count: &p.Nodes, Since: p.Since})
	if err == nil {
		err = lock.WriteFile(nodedir.NodeCountFile, append(b, '\n'))
	}
	switch {
	case errors.Is(err, nodedir.ErrReleased):
		// The Drain released the lock: the count is its next holder's.
	case err != nil:
		if !c.failing {
			c.log.Warn("the published Node count cannot be persisted: it is tried again with the next one",
				catalog.KeyPath, nodedir.NodeCountFile, catalog.KeyError, err.Error())
		}
		c.failing = true
	default:
		if c.failing {
			c.log.Info("the published Node count is persisted again", catalog.KeyPath, nodedir.NodeCountFile)
		}
		c.failing, c.written = false, &p.Nodes
	}
}

// stamp renders t for a log record.
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
