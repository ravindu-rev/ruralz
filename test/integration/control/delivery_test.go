// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestDelivery takes one deployment through what its Nodes receive and
// answer.
func TestDelivery(t *testing.T) {
	s := newSite(t)
	d := s.bringUp(t, "shop", "", binding{directory: "bundles/first", environment: "first"})
	t.Run("first delivery", func(t *testing.T) { firstDelivery(t, d) })
}

// firstDelivery: a Node that enrolls before its Environment has a Revision
// is not ready; it takes the first one as a Snapshot, acknowledges it,
// serves its Route and is ready, and the reply to a Heartbeat after the
// Rollout completed names the digest it keeps as its Last-Known-Good.
func firstDelivery(t *testing.T, d *deployment) {
	c := d.newCluster("first", "")
	path, definition := c.definition()
	d.commit(t, map[string]string{path: definition}, "Define the first Cluster")
	d.announce(t)
	d.clk.until(t, "the Cluster to be defined", 0, func() bool {
		return d.staff.ops.try(t, http.MethodGet, "/api/v1/clusters/first", nil, nil) == nil
	})
	n := c.newNode(t)
	n.start(t)
	d.clk.until(t, "the Node to enroll and to open its stream", 0, func() bool { return n.id() != "" && len(d.tap.streamsOf(n.id())) > 0 })
	if n.ready() {
		t.Error("a Node without a Revision is ready")
	}
	digest := c.publish(t, "Add the first Bundle", map[string]string{"bundles/first/ruralz.yaml": d.bundle()})
	d.clk.until(t, "the Node to serve the Revision", 0, func() bool { return n.ready() && serve(c.nodes, "r0") })
	c.reaches(t, digest, "complete")
	d.clk.until(t, "the promoted digest to be the Last-Known-Good", 0, func() bool { return n.lastKnownGood() == digest })
	if got := d.tap.since(0, of(n.id(), isSnapshot)); len(got) != 1 {
		t.Errorf("the Node got %d Snapshots, want one", len(got))
	}
	if v, err := n.metrics().Value("ruralz_config_revision_info", promtext.L("role", "active")); err != nil || v != 1 {
		t.Errorf("ruralz_config_revision_info = %v, %v", v, err)
	}
}
