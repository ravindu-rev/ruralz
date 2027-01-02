// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// liveFake is what the leader hears of the Nodes.
type liveFake struct {
	mu     sync.Mutex
	nodes  map[string]fleet.NodeStatus
	steady time.Time
	// moved is when the streams of one Cluster alone were disturbed.
	moved   map[string]time.Time
	changed chan struct{}
}

// report takes a Node's status.
func (l *liveFake) report(s fleet.NodeStatus) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nodes[s.NodeID] = s
}

// forget makes the leader hear nothing of a Node until it reports again.
func (l *liveFake) forget(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.nodes, id)
}

// disturb notes a disturbance of the streams.
func (l *liveFake) disturb(at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.steady = at
}

// disturbCluster notes a disturbance of the streams of one Cluster, as by a
// regional relay that was lost.
func (l *liveFake) disturbCluster(cluster string, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.moved = map[string]time.Time{cluster: at}
}

// notify tells whoever waits that a status changed.
func (l *liveFake) notify() {
	l.mu.Lock()
	defer l.mu.Unlock()
	close(l.changed)
	l.changed = make(chan struct{})
}

// Node implements fleet.Live.
func (l *liveFake) Node(id string) (fleet.NodeStatus, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s, ok := l.nodes[id]
	return s, ok
}

// Nodes implements fleet.Live.
func (l *liveFake) Nodes(cluster string) []fleet.NodeStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []fleet.NodeStatus
	for _, s := range l.nodes {
		if cluster == "" || s.Cluster == cluster {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b fleet.NodeStatus) int { return strings.Compare(a.NodeID, b.NodeID) })
	return out
}

// Steady implements fleet.Live.
func (l *liveFake) Steady(cluster string) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return later(l.steady, l.moved[cluster])
}

// Changed implements fleet.Live.
func (l *liveFake) Changed() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changed
}

// compilerFake says what each Revision fails with, and what replacing
// another by one changes.
type compilerFake struct {
	codes   map[controlstore.Digest][]string
	impacts map[controlstore.Digest]Impact
	// broken makes every compilation fail to tell.
	broken bool
	calls  int
}

// Codes implements Compiler.
func (c *compilerFake) Codes(_ context.Context, d controlstore.Digest, _ []byte) ([]string, error) {
	c.calls++
	if c.broken {
		return nil, errors.New("the compiler is broken")
	}
	return c.codes[d], nil
}

// Compare implements Compiler.
func (c *compilerFake) Compare(_ context.Context, _, to Content) (Impact, error) {
	c.calls++
	if c.broken {
		return Impact{}, errors.New("the compiler is broken")
	}
	return c.impacts[to.Digest], nil
}

// lockedKeys is a custody whose signer is out of reach while locked.
type lockedKeys struct {
	Keys
	locked bool
}

// Signer implements Keys.
func (k *lockedKeys) Signer() (signed.Signer, error) {
	if k.locked {
		return nil, errcode.Errorf(CodeUnsigned, "the external signer does not answer")
	}
	return k.Keys.Signer()
}
