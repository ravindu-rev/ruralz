// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
)

// releaseHeader is the response header by which a Revision of the suite's
// Bundle says which release it is.
const releaseHeader = "X-Release"

// bundle returns the ruralz.yaml of the suite's Bundle, which every
// Environment builds with variables of its own: ORDERS_ADDR is the Upstream
// of /orders, and RELEASE what its answers name. more are documents of a
// case.
func (s *site) bundle(more ...string) string {
	listeners := fmt.Sprintf("{name: web, protocol: http, port: %d}", s.webPort)
	if s.listeners != "" {
		listeners += ", " + s.listeners
	}
	return strings.Join(append([]string{
		fmt.Sprintf(`apiVersion: ruralz/v1alpha1
kind: Gateway
metadata: {name: shop}
spec:
  admin: {port: %d}
  listeners: [%s]
`, s.adminPort, listeners),
		`apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: orders}
spec: {protocol: http, endpoints: [{address: "${ORDERS_ADDR}"}]}
`,
		`apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: release}
spec: {type: headers, config: {response: {set: [{name: ` + releaseHeader + `, value: "${RELEASE}"}]}}}
`,
		`apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: orders}
spec: {match: {path: {prefix: /orders}}, upstreams: [{name: orders}], policies: [{name: release}]}
`,
	}, more...), "---\n")
}

// commit commits files to the main branch and returns the commit.
func (s *site) commit(t *testing.T, files map[string]string, message string) string {
	t.Helper()
	return s.repo.Commit(t, "main", gitserver.Commit{Files: gitserver.Text(files), Message: message, Time: s.clk.Now()})
}

// announce has the forge tell Ruralz Control of a push with its webhook.
func (d *deployment) announce(t *testing.T) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"ref": "refs/heads/main"})
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte(d.webhookSecret))
	_, _ = mac.Write(body)
	header := map[string]string{"X-Hub-Signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil))}
	d.clk.until(t, "the webhook to be taken", 0, func() bool {
		_, refused := d.send(t, http.MethodPost, "/api/v1/hooks/git", header, body)
		if refused != nil && !refused.pending() {
			t.Fatalf("the webhook is refused: %s", refused)
		}
		return refused == nil
	})
}

// cluster is an Environment with one Cluster of the same name and its
// Nodes, which a case has to itself.
type cluster struct {
	d    *deployment
	name string
	// environment is the Cluster's spec.environment.
	environment string
	// variables are the Environment's, and rollout is the Cluster's
	// spec.rollout, "" for the defaults.
	variables map[string]string
	rollout   string
	nodes     []*node
}

// newCluster returns a Cluster that nothing defines yet, on the Upstream
// that answers.
func (d *deployment) newCluster(name, rollout string) *cluster {
	return &cluster{d: d, name: name, environment: name, rollout: rollout, variables: map[string]string{"ORDERS_ADDR": d.orders.Addr(), "RELEASE": "r0"}}
}

// definition returns the file under control/ that defines the Environment
// and the Cluster.
func (c *cluster) definition() (path, content string) {
	variables := make([]string, 0, len(c.variables))
	for _, k := range slices.Sorted(maps.Keys(c.variables)) {
		variables = append(variables, fmt.Sprintf("%s: %q", k, c.variables[k]))
	}
	spec := "environment: " + c.environment
	if c.rollout != "" {
		spec += ", rollout: " + c.rollout
	}
	return "control/" + c.name + ".yaml", fmt.Sprintf(`apiVersion: ruralz/v1alpha1
kind: Environment
metadata: {name: %[1]s}
spec: {variables: {%[2]s}}
---
apiVersion: ruralz/v1alpha1
kind: Cluster
metadata: {name: %[1]s}
spec: {%[3]s}
`, c.name, strings.Join(variables, ", "), spec)
}

// publish commits the Cluster's definition with files beside it, and
// returns the digest of the Revision that Ruralz Control built from the
// commit.
func (c *cluster) publish(t *testing.T, message string, files map[string]string) string {
	t.Helper()
	path, content := c.definition()
	all := map[string]string{path: content}
	maps.Copy(all, files)
	commit := c.d.commit(t, all, message)
	c.d.announce(t)
	return c.built(t, commit)
}

// declare publishes the Cluster's definition and no Revision: its Environment
// lacks the variables the Bundle asks for, so it does not build yet.
func (c *cluster) declare(t *testing.T) {
	t.Helper()
	variables := c.variables
	c.variables = nil
	path, content := c.definition()
	c.variables = variables
	c.d.commit(t, map[string]string{path: content}, "Declare "+c.name)
	c.d.announce(t)
	type defined struct {
		Name string `json:"name"`
	}
	c.d.clk.until(t, "the Cluster "+c.name+" to be defined", 0, func() bool {
		var v struct {
			Clusters []defined `json:"clusters"`
		}
		c.d.staff.ops.call(t, http.MethodGet, "/api/v1/clusters", nil, &v)
		return slices.Contains(v.Clusters, defined{c.name})
	})
}

// release publishes a Revision whose answers name it as release.
func (c *cluster) release(t *testing.T, release string) string {
	t.Helper()
	c.variables["RELEASE"] = release
	return c.publish(t, "Release "+release+" to "+c.name, nil)
}

// built waits for the Revision of the Environment at a commit and returns
// its digest.
func (c *cluster) built(t *testing.T, commit string) string {
	t.Helper()
	digest := ""
	c.d.clk.until(t, "the Revision of "+c.name+" at "+commit, 0, func() bool {
		var v struct {
			Revisions []struct {
				Digest string `json:"digest"`
				Source struct {
					Ref string `json:"ref"`
				} `json:"source"`
			} `json:"revisions"`
		}
		c.d.staff.ops.call(t, http.MethodGet, "/api/v1/revisions?environment="+c.name, nil, &v)
		for _, r := range v.Revisions {
			if r.Source.Ref == commit {
				digest = r.Digest
			}
		}
		return digest != ""
	})
	return digest
}

// rolloutView is what the suite reads of a Rollout.
type rolloutView struct {
	ID         string    `json:"id"`
	Digest     string    `json:"digest"`
	Previous   string    `json:"previous"`
	StartedBy  string    `json:"startedBy"`
	State      string    `json:"state"`
	Strategy   string    `json:"strategy"`
	StartedAt  time.Time `json:"startedAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
	Nodes      int       `json:"nodes"`
	Batches    int       `json:"batches"`
	Dispatched int       `json:"dispatched"`
	Code       string    `json:"code"`
	Reason     string    `json:"reason"`
	Revert     *struct {
		By string `json:"by"`
	} `json:"revert"`
	Held *struct {
		Needs int `json:"needs"`
	} `json:"held"`
}

// rollouts lists the Rollouts of the Cluster, newest first.
func (c *cluster) rollouts(t *testing.T) []rolloutView {
	t.Helper()
	var v struct {
		Rollouts []rolloutView `json:"rollouts"`
	}
	c.d.staff.ops.call(t, http.MethodGet, "/api/v1/rollouts?cluster="+c.name, nil, &v)
	return v.Rollouts
}

// reaches waits until the newest Rollout of the Cluster is of digest and in
// a state, and returns it.
func (c *cluster) reaches(t *testing.T, digest, state string) rolloutView {
	t.Helper()
	var last rolloutView
	c.d.clk.until(t, "the Rollout of "+digest+" to "+c.name+" to be "+state, 0, func() bool {
		all := c.rollouts(t)
		if len(all) == 0 {
			return false
		}
		last = all[0]
		return last.Digest == digest && last.State == state
	})
	return last
}

// newNode returns a Node of the Cluster that dials the deployment's ready
// replicas, with an Enrollment token a security-admin minted for it.
func (c *cluster) newNode(t *testing.T) *node {
	t.Helper()
	s := c.d.site
	dir := s.owner.TempDir()
	// A Node serves on an address of its own: the pid keeps the addresses
	// of two runs of the suite on one machine apart.
	i, pid := len(s.nodes)+1, os.Getpid()
	n := &node{
		s: s, name: fmt.Sprintf("%s-%d", c.name, len(c.nodes)+1), host: fmt.Sprintf("127.%d.%d.%d", 16+pid/250%200, 1+pid%250, i),
		dir: filepath.Join(dir, "data"), cluster: c.name, tokenFile: filepath.Join(dir, "enrollment-token"), log: &logBuffer{},
	}
	n.front = newFront(s.owner, len(c.nodes), c.d.streams)
	n.env = nodeEnv(n.dir, n.front.address(), s.adminToken, n.tokenFile)
	maps.Copy(n.env, s.nodeEnv)
	c.mint(t, n.tokenFile)
	s.nodes, c.nodes = append(s.nodes, n), append(c.nodes, n)
	return n
}

// mint has a security-admin write an Enrollment token of the Cluster to a
// file with ruralz node token.
func (c *cluster) mint(t *testing.T, file string) {
	t.Helper()
	sec := c.d.staff.sec
	c.d.must(t, nil, nil, append([]string{"node", "token", "--cluster", c.name, "--output-file", file}, sec.as(t)...)...)
}

// leave cuts the Node off from Ruralz Control: its stream ends, and its load
// balancer has no replica left for it.
func (n *node) leave() {
	n.pin()
	n.front.hangUp()
}

// back has the Node's load balancer send it to the ready replicas of a
// deployment.
func (n *node) back(d *deployment) { n.front.aim(d.streams) }

// pin has the Node's load balancer send it to one replica alone, for its
// next connection; none leaves the connections it has and finds nobody for
// the next.
func (n *node) pin(to ...*replica) {
	n.front.aim(func() []string {
		var out []string
		for _, r := range to {
			out = append(out, r.address(control.PortStream))
		}
		return out
	})
}

// moveTo ends the Node's stream and has it open its next one on a replica.
func (n *node) moveTo(t *testing.T, r *replica) {
	t.Helper()
	had := n.streams()
	n.pin(r)
	n.front.hangUp()
	n.s.clk.until(t, "Node "+n.name+" to hold a stream on "+r.name, 0, func() bool {
		return n.attached(had) && last(n.s.tap.streamsOf(n.id())).replica == r.name
	})
}

// streams returns how many streams the Node opened so far.
func (n *node) streams() int { return len(n.s.tap.streamsOf(n.id())) }

// attached reports whether the Node holds a stream that a replica answered
// on and that is none of the first had it opened.
func (n *node) attached(had int) bool {
	all := n.s.tap.streamsOf(n.id())
	if len(all) <= had {
		return false
	}
	s := last(all)
	return s.ended.IsZero() && len(n.s.tap.since(0, func(m message) bool { return m.stream == s.number && isReply(m) })) > 0
}

// last returns the last of a list, which holds one.
func last[T any](all []T) T { return all[len(all)-1] }

// start starts count new Nodes of the Cluster and waits until each serves.
func (c *cluster) start(t *testing.T, count int) []*node {
	t.Helper()
	first := len(c.nodes)
	for range count {
		c.newNode(t).start(t)
	}
	added := c.nodes[first:]
	c.d.clk.until(t, fmt.Sprintf("%d Nodes of %s to be ready", count, c.name), 0, func() bool { return ready(added) })
	return added
}

// ready reports whether every Node is ready.
func ready(nodes []*node) bool {
	return !slices.ContainsFunc(nodes, func(n *node) bool { return !n.ready() })
}

// serve reports whether every Node answers /orders from the release.
func serve(nodes []*node, release string) bool {
	return !slices.ContainsFunc(nodes, func(n *node) bool {
		r := n.request("/orders")
		return r.status != http.StatusOK || r.release != release
	})
}

// stop stops every Node of the Cluster.
func (c *cluster) stop(t *testing.T) {
	t.Helper()
	for _, n := range c.nodes {
		if n.exit != nil {
			n.cancel()
		}
	}
	for _, n := range c.nodes {
		n.ended(t)
	}
}

// nodeView is what the suite reads of an enrolled Node.
type nodeView struct {
	NodeID              string    `json:"nodeId"`
	Cluster             string    `json:"cluster"`
	State               string    `json:"state"`
	CertificateNotAfter time.Time `json:"certificateNotAfter"`
	RevokedAt           time.Time `json:"revokedAt"`
	Status              struct {
		Replica            string    `json:"replica"`
		Connected          bool      `json:"connected"`
		LastSeen           time.Time `json:"lastSeen"`
		Ready              bool      `json:"ready"`
		Draining           bool      `json:"draining"`
		ActiveDigest       string    `json:"activeDigest"`
		ActiveSigningKeyID string    `json:"activeSigningKeyId"`
		LKGDigest          string    `json:"lkgDigest"`
		LKGSigningKeyID    string    `json:"lkgSigningKeyId"`
		AnchorSetVersion   time.Time `json:"anchorSetVersion"`
		RevocationSeq      uint64    `json:"revocationSeq"`
		Delivery           string    `json:"delivery"`
		Owed               fence     `json:"owed"`
		Acked              fence     `json:"acked"`
		Nack               *struct {
			Assignment    fence  `json:"assignment"`
			Code          string `json:"code"`
			Deterministic bool   `json:"deterministic"`
			Detail        string `json:"detail"`
			Count         int    `json:"count"`
		} `json:"nack"`
	} `json:"status"`
}

// fence is an assignment by its epoch, its sequence and its digest.
type fence struct {
	StoreEpoch    time.Time `json:"storeEpoch"`
	AssignmentSeq uint64    `json:"assignmentSeq"`
	Digest        string    `json:"digest"`
}

// view reads what Ruralz Control knows of a Node.
func (d *deployment) view(t *testing.T, id string) nodeView {
	t.Helper()
	var v nodeView
	d.staff.ops.call(t, http.MethodGet, "/api/v1/nodes/"+id, nil, &v)
	return v
}
