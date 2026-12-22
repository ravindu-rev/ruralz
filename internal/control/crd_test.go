// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/crd"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// recorder records the builds it is asked for as done.
type recorder struct {
	n *node

	mu    sync.Mutex
	calls []crd.Change
}

// Build implements crd.Builder.
func (b *recorder) Build(ctx context.Context, c crd.Change) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, c)
	var ops []controlstore.Op
	for _, environment := range c.Environments {
		op, err := fleet.Put(fleet.BucketBuilds, fleet.Key(environment, "1"), fleet.Build{
			ID: "1", Environment: environment, Source: c.Source, At: b.n.h.clk.Now(), Digest: controlstore.Sum([]byte(c.Source.Ref)),
		}, controlstore.Cond{})
		if err != nil {
			return err
		}
		ops = append(ops, op)
	}
	_, err := b.n.r.store.Propose(ctx, controlstore.Proposal{Ops: ops})
	return err
}

func (b *recorder) called() []crd.Change {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

// TestCRDService: the leader reads the namespace process configuration
// binds from the API server of its Pod's cluster, hands its objects to the
// builder, audits the change, writes the objects' conditions as
// ruralz-control, and lets go of the namespace once a reload unbinds it.
func TestCRDService(t *testing.T) {
	h := newHarness(t)
	n := h.newNode("crd:\n  bindings:\n    - {namespace: shop, environment: staging}\n")
	c := newCluster(t)
	c.host(n)
	n.startFirst()
	op, err := fleet.Put(fleet.BucketEnvironments, "staging", fleet.Environment{Name: "staging"}, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{op}}); err != nil {
		t.Fatal(err)
	}

	b := &recorder{n: n}
	s := n.r.crdService(b, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() { s.lead(ctx) })
	soon := func(what string, cond func() bool) {
		t.Helper()
		waitFor(t, what, func() bool {
			h.clk.Advance(time.Second)
			return cond()
		})
	}
	soon("the build", func() bool { return len(b.called()) > 0 })
	change := b.called()[0]
	if src := change.Source; src.Kind != fleet.SourceCRD || src.Name != "shop" || len(src.Authors) != 1 || src.Authors[0].Name != "kubectl" {
		t.Errorf("source %+v, want namespace shop changed by kubectl", src)
	}
	if _, ok := change.Files["routes/orders.json"]; !ok || !slices.Equal(change.Environments, []string{"staging"}) {
		t.Errorf("built %v for %v, want the Route for staging", change.Files, change.Environments)
	}
	if !n.hasAudit(audit.ActionCRDChanged, change.Source.Ref) {
		t.Errorf("no %s entry of %s", audit.ActionCRDChanged, change.Source.Ref)
	}
	soon("the conditions", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return strings.Contains(c.status, `"type":"Accepted"`) && strings.Contains(c.status, "Environment staging has no Cluster")
	})
	if !strings.Contains(n.out.String(), `"component":"crd"`) {
		t.Error("the log has no record of component crd")
	}
	soon("eight watches", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.watches == 8 })

	n.writeConfig("")
	soon("the watches to end", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.watches == 0 })
}
