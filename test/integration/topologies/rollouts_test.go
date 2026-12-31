// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// The states of a Rollout.
const (
	pending    = "pending"
	canary     = "canary"
	paused     = "paused"
	complete   = "complete"
	rolledBack = "rolled-back"
)

// rollout is a Rollout as GET /api/v1/rollouts lists it.
type rollout struct {
	ID         string `json:"id"`
	Cluster    string `json:"cluster"`
	Digest     string `json:"digest"`
	Previous   string `json:"previous"`
	State      string `json:"state"`
	Nodes      int    `json:"nodes"`
	Batches    int    `json:"batches"`
	Dispatched int    `json:"dispatched"`
	Code       string `json:"code"`
	Reason     string `json:"reason"`
}

// ended reports whether the Rollout changes no more.
func (o rollout) ended() bool {
	return slices.Contains([]string{complete, rolledBack, "failed"}, o.State)
}

// rollouts returns the Rollouts of cluster, newest first.
func (d *deployment) rollouts(ctx context.Context, cluster string) ([]rollout, error) {
	var list struct {
		Rollouts []rollout `json:"rollouts"`
	}
	_, err := d.ask(ctx, call{method: http.MethodGet, path: "/api/v1/rollouts?cluster=" + url.QueryEscape(cluster), as: d.admin}, &list)
	return list.Rollouts, err
}

// reaches waits until the Rollout of digest to cluster is in state, and
// returns it. One that ends in another state fails the test.
func (d *deployment) reaches(t *testing.T, factor time.Duration, cluster, digest, state string) rollout {
	t.Helper()
	return d.rolls(t, factor, cluster, digest, state, func(o rollout) bool { return o.State == state })
}

// rolls waits until the newest Rollout of digest to cluster is what the
// words describe and is tells, and returns it. One that ends before fails
// the test.
func (d *deployment) rolls(t *testing.T, factor time.Duration, cluster, digest, what string, is func(rollout) bool) rollout {
	t.Helper()
	var found rollout
	d.r.until(t, factor, fmt.Sprintf("the Rollout of %s to %s is %s", digest, cluster, what), func() error {
		list, err := d.rollouts(t.Context(), cluster)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(list, func(o rollout) bool { return o.Digest == digest })
		if i < 0 {
			return fmt.Errorf("the Rollouts are %+v", list)
		}
		if found = list[i]; !is(found) {
			if found.ended() {
				t.Fatalf("the Rollout ended as %+v, want it %s", found, what)
			}
			return fmt.Errorf("it is %+v", found)
		}
		return nil
	})
	return found
}

// knows waits until every Node of nodes, which are in cluster, has its stream and the
// leader counts it as connected. A Rollout plans with the Nodes that it counts then, and a
// busy machine ends streams while the clock runs fast, which are open again a moment
// later. So a step that wants every Node in a plan asks for this first, and has the clock
// run as time does until the plan is there.
func (d *deployment) knows(t *testing.T, factor time.Duration, cluster string, nodes ...*topology.Node) {
	t.Helper()
	d.r.until(t, factor, fmt.Sprintf("the leader counts %d Nodes of %s as connected", len(nodes), cluster), func() error {
		var list struct {
			Nodes []struct {
				ID    string `json:"nodeId"`
				State string `json:"state"`
			} `json:"nodes"`
		}
		if _, err := d.ask(t.Context(), call{method: http.MethodGet, path: "/api/v1/nodes?cluster=" + url.QueryEscape(cluster), as: d.admin}, &list); err != nil {
			return err
		}
		states := map[string]string{}
		for _, n := range list.Nodes {
			states[n.ID] = n.State
		}
		for _, n := range nodes {
			if state := states[nodeID(t, n)]; state != "connected" {
				return fmt.Errorf("%s is %q", n.Name(), state)
			}
			// A Node may miss its stream before the leader does.
			reasons, err := d.r.degraded(t, n)
			if err == nil && slices.Contains(reasons, detached) {
				err = fmt.Errorf("%s is degraded for %q", n.Name(), reasons)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// promotion is a promotion of a Revision as GET /api/v1/promotions lists it.
type promotion struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
	State  string `json:"state"`
	Reason string `json:"reason"`
	Needs  int    `json:"needs"`
}

// The states of a promotion that has not reached its Clusters.
const (
	awaitingApproval = "awaiting-approval"
	queued           = "queued"
	rejected         = "rejected"
	stopped          = "stopped"
)

// promotions returns the promotions of the Revision digest to the
// Environment env, newest first.
func (d *deployment) promotions(ctx context.Context, env, digest string) ([]promotion, error) {
	var list struct {
		Promotions []promotion `json:"promotions"`
	}
	_, err := d.ask(ctx, call{method: http.MethodGet, path: "/api/v1/promotions?environment=" + url.QueryEscape(env), as: d.admin}, &list)
	return slices.DeleteFunc(list.Promotions, func(p promotion) bool { return p.Digest != digest }), err
}

// promotes waits until the newest promotion of the Revision digest to the
// Environment env is in state, and returns it.
func (d *deployment) promotes(t *testing.T, env, digest, state string) promotion {
	t.Helper()
	var found promotion
	d.r.until(t, brisk, fmt.Sprintf("the promotion of %s to %s is %s", digest, env, state), func() error {
		list, err := d.promotions(t.Context(), env, digest)
		if err != nil {
			return err
		}
		if len(list) == 0 || list[0].State != state {
			return fmt.Errorf("its promotions are %+v", list)
		}
		found = list[0]
		return nil
	})
	return found
}

// publishes waits until Ruralz Control publishes a Node count of n for the
// Cluster euWest, and every Node of nodes holds it.
func (d *deployment) publishes(t *testing.T, n int, nodes ...*topology.Node) {
	t.Helper()
	d.r.until(t, fast, fmt.Sprintf("the Node count of %s is %d", euWest, n), func() error {
		var c struct {
			Count *int `json:"nodeCount"`
		}
		if _, err := d.ask(t.Context(), call{method: http.MethodGet, path: "/api/v1/clusters/" + euWest, as: d.admin}, &c); err != nil {
			return err
		}
		switch {
		case c.Count == nil:
			return errors.New("it is withheld")
		case *c.Count != n:
			return fmt.Errorf("it is %d", *c.Count)
		}
		return nil
	})
	// A Node takes it from the answer to its next heartbeat.
	for _, node := range nodes {
		d.r.until(t, fast, fmt.Sprintf("%s holds the Node count %d", node.Name(), n), func() error {
			got, err := nodeCount(node)
			if err == nil && got != n {
				err = fmt.Errorf("it holds %d", got)
			}
			return err
		})
	}
}

// built is one build of an Environment.
type built struct {
	Source struct {
		Ref string `json:"ref"`
	} `json:"source"`
	Digest string `json:"digest"`
	Code   string `json:"code"`
	// Retry is set while the build of the same commit is tried again.
	Retry bool `json:"retry"`
}

// builds returns the builds of the Environment env, newest first.
func (d *deployment) builds(ctx context.Context, env string) ([]built, error) {
	var e struct {
		Builds []built `json:"builds"`
	}
	_, err := d.ask(ctx, call{method: http.MethodGet, path: "/api/v1/environments/" + env, as: d.admin}, &e)
	return e.Builds, err
}

// revision waits until the deployment has built commit for the Environment
// env, and returns the digest of the Revision.
func (d *deployment) revision(t *testing.T, env, commit string) string {
	t.Helper()
	b := d.build(t, env, commit)
	if b.Digest == "" {
		t.Fatalf("the build of %s for %s failed with %s", commit, env, b.Code)
	}
	return b.Digest
}

// build waits until the deployment has built commit for the Environment
// env, or refused it for good, and returns the build. Time runs as it does
// meanwhile: the build runs the Plugins of a Bundle, which has a limit.
func (d *deployment) build(t *testing.T, env, commit string) built {
	t.Helper()
	var found built
	d.r.until(t, realTime, fmt.Sprintf("%s has a build of %s", env, commit), func() error {
		list, err := d.builds(t.Context(), env)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(list, func(b built) bool {
			return b.Source.Ref == commit && (b.Digest != "" || b.Code != "" && !b.Retry)
		})
		if i < 0 {
			return fmt.Errorf("the builds are %+v", list)
		}
		found = list[i]
		return nil
	})
	return found
}
