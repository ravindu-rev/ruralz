// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/stream"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// Nodes enrolls and revokes Nodes on the leader; the Control Stream does.
type Nodes interface {
	Mint(ctx context.Context, m stream.MintRequest) (string, enrolltoken.Token, error)
	Revoke(ctx context.Context, id string, entry func(fleet.Node) ([]byte, error)) (fleet.Node, error)
}

// nodesResource is the enrolled Nodes and the Enrollment tokens. Reading
// Nodes is a leader operation, since the leader alone knows what every one
// reports. The minting is scoped to the Cluster the token admits into, so
// an API token of that Cluster's security-admin can enroll its Nodes.
func nodesResource() resource {
	return resource{
		operations: []Operation{
			{Name: "nodes.list", Method: http.MethodGet, Path: "/api/v1/nodes", Role: access.RoleViewer, Scoped: true, Placing: Leader},
			{Name: "nodes.get", Method: http.MethodGet, Path: "/api/v1/nodes/{nodeId}", Role: access.RoleViewer, Scoped: true, Placing: Leader},
			{Name: "nodes.revoke", Method: http.MethodPost, Path: "/api/v1/nodes/{nodeId}/revoke", Role: access.RoleSecurityAdmin, Scoped: true, Placing: Leader},
			{Name: "enrollment-tokens.create", Method: http.MethodPost, Path: "/api/v1/enrollment-tokens", Role: access.RoleSecurityAdmin, Scoped: true, Placing: Leader, MaxBody: MaxBody},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"nodes.list": s.listNodes, "nodes.get": s.getNode, "nodes.revoke": s.revokeNode,
				"enrollment-tokens.create": s.createEnrollmentToken,
			}
		},
	}
}

// nodeState sums a Node up in one word.
type nodeState string

// Node states; a Node is in the first one that applies.
const (
	// nodeRevoked: it was revoked, and its node.id never connects again.
	nodeRevoked nodeState = "revoked"
	// nodeExpired: its certificate admits it no more, since it expired before
	// the Node renewed it, a restore refuses it, or its Cluster moved to
	// another Environment, so the Node has to enroll again.
	nodeExpired nodeState = "expired"
	// nodeQuarantined: a quarantine keeps what its Cluster is served from
	// it.
	nodeQuarantined nodeState = "quarantined"
	// nodeDisconnected: no replica holds its stream, or none has reported it
	// to a leader that has just begun to lead.
	nodeDisconnected nodeState = "disconnected"
	// nodeLagging: it answered neither its assignment nor the retries.
	nodeLagging nodeState = "lagging"
	// nodeConnected: a replica holds its stream.
	nodeConnected nodeState = "connected"
)

// nodeStates returns the states, in the order they apply.
func nodeStates() []nodeState {
	return []nodeState{nodeRevoked, nodeExpired, nodeQuarantined, nodeDisconnected, nodeLagging, nodeConnected}
}

// nodeView is an enrolled Node: what its enrollment recorded, the
// quarantine that holds it back, and what it last reported.
type nodeView struct {
	NodeID              string          `json:"nodeId"`
	Cluster             string          `json:"cluster"`
	Environment         string          `json:"environment"`
	State               nodeState       `json:"state"`
	Admission           string          `json:"admission"`
	EnrolledAt          time.Time       `json:"enrolledAt"`
	CertificateNotAfter time.Time       `json:"certificateNotAfter"`
	RevokedAt           time.Time       `json:"revokedAt,omitzero"`
	Quarantine          *quarantineView `json:"quarantine,omitempty"`
	// Status is nil until the Node reported to the current leader.
	Status *nodeStatusView `json:"status,omitempty"`
}

// quarantineView says why a Node is held back. By is the operator who
// quarantined it, empty for Ruralz Control.
type quarantineView struct {
	Reason fleet.QuarantineReason `json:"reason"`
	Detail string                 `json:"detail,omitempty"`
	At     time.Time              `json:"at"`
	By     string                 `json:"by,omitempty"`
}

// nodeStatusView is a fleet.NodeStatus as the API answers it: a digest or
// an assignment is absent rather than zero, and storeEpochs and the version
// of an anchor set are times, since a client in JavaScript would round
// their nanoseconds.
type nodeStatusView struct {
	Replica            string                    `json:"replica"`
	Connected          bool                      `json:"connected"`
	ConnectedAt        time.Time                 `json:"connectedAt"`
	LastSeen           time.Time                 `json:"lastSeen"`
	BinaryVersion      string                    `json:"binaryVersion"`
	SchemaLevels       map[string]uint32         `json:"schemaLevels"`
	Ready              bool                      `json:"ready"`
	Draining           bool                      `json:"draining"`
	ActiveDigest       string                    `json:"activeDigest,omitempty"`
	ActiveSigningKeyID string                    `json:"activeSigningKeyId,omitempty"`
	LKGDigest          string                    `json:"lkgDigest,omitempty"`
	LKGSigningKeyID    string                    `json:"lkgSigningKeyId,omitempty"`
	AnchorSetVersion   *signed.Time              `json:"anchorSetVersion,omitempty"`
	RevocationSeq      uint64                    `json:"revocationSeq"`
	RevokedKeysServed  []fleet.ServedKey         `json:"revokedKeysServed,omitempty"`
	RevokedKeysCut     bool                      `json:"revokedKeysCut,omitempty"`
	Delivery           fleet.DeliveryState       `json:"delivery"`
	Owed               *assignmentView           `json:"owed,omitempty"`
	Acked              *assignmentView           `json:"acked,omitempty"`
	Nack               *nackView                 `json:"nack,omitempty"`
	RedeliveredAt      time.Time                 `json:"redeliveredAt,omitzero"`
	RehashFailures     int                       `json:"rehashFailures,omitempty"`
	RehashFailedAt     time.Time                 `json:"rehashFailedAt,omitzero"`
	Counters           map[string]fleet.Counters `json:"counters,omitempty"`
}

// assignmentView names an assignment.
type assignmentView struct {
	StoreEpoch    signed.Time `json:"storeEpoch"`
	AssignmentSeq uint64      `json:"assignmentSeq"`
	Digest        string      `json:"digest"`
}

// nackView is a Node's last NACK of the assignment it is owed.
type nackView struct {
	Assignment    assignmentView `json:"assignment"`
	Code          string         `json:"code"`
	Deterministic bool           `json:"deterministic"`
	Detail        string         `json:"detail,omitempty"`
	At            time.Time      `json:"at"`
	Count         int            `json:"count"`
}

// digestText returns a digest's text, empty for none.
func digestText(d controlstore.Digest) string {
	if d.IsZero() {
		return ""
	}
	return d.String()
}

// assignmentOf returns the view of an assignment, nil for none.
func assignmentOf(a fleet.AssignmentRef) *assignmentView {
	if a.Epoch == 0 {
		return nil
	}
	return &assignmentView{StoreEpoch: signed.TimeOf(a.Epoch), AssignmentSeq: a.Seq, Digest: a.Digest.String()}
}

// statusView returns what a Node last reported.
func statusView(st fleet.NodeStatus) *nodeStatusView {
	out := &nodeStatusView{
		Replica: string(st.Replica), Connected: st.Connected, ConnectedAt: st.ConnectedAt.UTC(), LastSeen: st.LastSeen.UTC(),
		BinaryVersion: st.BinaryVersion, SchemaLevels: st.SchemaLevels, Ready: st.Ready, Draining: st.Draining,
		ActiveDigest: digestText(st.ActiveDigest), ActiveSigningKeyID: st.ActiveSigningKeyID,
		LKGDigest: digestText(st.LKGDigest), LKGSigningKeyID: st.LKGSigningKeyID,
		RevocationSeq: st.RevocationSeq, RevokedKeysServed: st.RevokedKeysServed, RevokedKeysCut: st.RevokedKeysCut,
		Delivery: st.Delivery, Owed: assignmentOf(st.Owed), Acked: assignmentOf(st.Acked), RedeliveredAt: st.RedeliveredAt,
		RehashFailures: st.RehashFailures, RehashFailedAt: st.RehashFailedAt, Counters: st.Counters,
	}
	if out.SchemaLevels == nil {
		out.SchemaLevels = map[string]uint32{}
	}
	if st.AnchorSetVersion != 0 {
		v := signed.TimeOf(st.AnchorSetVersion)
		out.AnchorSetVersion = &v
	}
	if n := st.Nack; n != nil {
		if a := assignmentOf(n.Assignment); a != nil {
			out.Nack = &nackView{Assignment: *a, Code: n.Code, Deterministic: n.Deterministic, Detail: n.Detail, At: n.At.UTC(), Count: n.Count}
		}
	}
	return out
}

// nodeRecord is what the Control Store holds of a Node: its record, whether
// that still admits it, and the quarantine that holds it back, nil for
// none.
type nodeRecord struct {
	fleet.Node
	admissible bool
	held       *fleet.Quarantine
}

// quarantineOf returns the quarantine that keeps what a Node's Cluster is
// served from the Node, nil for none. A Rollout serves the Nodes it has not
// reached the Base of the delivery, so a quarantine of either counts until
// the Rollout engine deletes the one a later assignment released.
func quarantineOf(v controlstore.View, n fleet.Node) (*fleet.Quarantine, error) {
	q, _, ok, err := fleet.Get[fleet.Quarantine](v, fleet.BucketQuarantine, fleet.Key(n.Cluster, n.ID))
	if err != nil || !ok {
		return nil, err
	}
	d, _, ok, err := fleet.DeliveryOf(v, n.Cluster)
	if err != nil || !ok {
		return nil, err
	}
	if !q.Holds(d.Epoch, d.Target) && (d.Plan.IsZero() || d.Base == 0 || !q.Holds(d.Epoch, d.Base)) {
		return nil, nil
	}
	return &q, nil
}

// nodeRecords returns the Nodes keep keeps, by node.id.
func (s *Server) nodeRecords(keep func(fleet.Node) bool) ([]nodeRecord, error) {
	var out []nodeRecord
	var failed error
	now := s.o.Clock.Now()
	if err := s.o.Store.View(func(v controlstore.View) {
		var admissible func(fleet.Node) bool
		if admissible, failed = stream.Admissible(v, now); failed != nil {
			return
		}
		var nodes []fleet.Node
		if nodes, failed = fleet.List[fleet.Node](v, fleet.BucketNodes, ""); failed != nil {
			return
		}
		for _, n := range nodes {
			if !keep(n) {
				continue
			}
			rec := nodeRecord{Node: n, admissible: admissible(n)}
			if rec.held, failed = quarantineOf(v, n); failed != nil {
				return
			}
			out = append(out, rec)
		}
	}); err != nil {
		return nil, err
	}
	return out, failed
}

// nodeOf returns the Node a request's path names, once the principal holds
// the operation's role for its Cluster.
func (s *Server) nodeOf(req *request) (nodeRecord, error) {
	id := req.r.PathValue("nodeId")
	var rec nodeRecord
	var ok bool
	var failed error
	now := s.o.Clock.Now()
	if err := s.o.Store.View(func(v controlstore.View) {
		if rec.Node, _, ok, failed = fleet.Get[fleet.Node](v, fleet.BucketNodes, id); !ok || failed != nil {
			return
		}
		var admissible func(fleet.Node) bool
		if admissible, failed = stream.Admissible(v, now); failed != nil {
			return
		}
		rec.admissible = admissible(rec.Node)
		rec.held, failed = quarantineOf(v, rec.Node)
	}); err != nil {
		return nodeRecord{}, err
	}
	switch {
	case failed != nil:
		return nodeRecord{}, failed
	case !ok:
		return nodeRecord{}, fmt.Errorf("%w: Node %s", access.ErrNotFound, id)
	}
	return rec, req.allow(req.op.Role, rec.Environment, rec.Cluster)
}

// nodeViewOf returns the view of a Node.
func (s *Server) nodeViewOf(rec nodeRecord) nodeView {
	out := nodeView{
		NodeID: rec.ID, Cluster: rec.Cluster, Environment: rec.Environment, Admission: rec.Admission,
		EnrolledAt: rec.EnrolledAt, CertificateNotAfter: rec.NotAfter, RevokedAt: rec.RevokedAt,
	}
	if q := rec.held; q != nil {
		out.Quarantine = &quarantineView{Reason: q.Reason, Detail: q.Detail, At: q.At, By: q.By}
	}
	var st fleet.NodeStatus
	if s.o.Live != nil {
		var ok bool
		if st, ok = s.o.Live.Node(rec.ID); ok {
			out.Status = statusView(st)
		}
	}
	switch {
	case !rec.RevokedAt.IsZero():
		out.State = nodeRevoked
	case !rec.admissible:
		out.State = nodeExpired
	case rec.held != nil:
		out.State = nodeQuarantined
	case !st.Connected:
		out.State = nodeDisconnected
	case st.Delivery == fleet.DeliveryLagging:
		out.State = nodeLagging
	default:
		out.State = nodeConnected
	}
	return out
}

// listNodes lists the Nodes of the Clusters the principal may read, newest
// first, of one Cluster or in one state when the request asks for that.
func (s *Server) listNodes(w http.ResponseWriter, req *request) error {
	query := req.r.URL.Query()
	cluster, state := query.Get("cluster"), nodeState(query.Get("state"))
	if state != "" && !slices.Contains(nodeStates(), state) {
		var names []string
		for _, n := range nodeStates() {
			names = append(names, string(n))
		}
		return errcode.Errorf(access.CodeInvalid, "state is one of %s", strings.Join(names, ", "))
	}
	recs, err := s.nodeRecords(func(n fleet.Node) bool {
		return (cluster == "" || n.Cluster == cluster) && req.covers(n.Environment, n.Cluster)
	})
	if err != nil {
		return err
	}
	var views []nodeView
	for _, rec := range slices.Backward(recs) {
		if v := s.nodeViewOf(rec); state == "" || v.State == state {
			views = append(views, v)
		}
	}
	page, next, err := paged(req.r, views, true, func(v nodeView) string { return v.NodeID })
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, nodePage{Nodes: page, Next: next})
}

// nodePage is one page of Nodes.
type nodePage struct {
	Nodes []nodeView `json:"nodes"`
	Next  string     `json:"next,omitempty"`
}

// getNode answers one Node.
func (s *Server) getNode(w http.ResponseWriter, req *request) error {
	rec, err := s.nodeOf(req)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, s.nodeViewOf(rec))
}

// errNoNodes answers for a server that enrolls no Nodes.
func errNoNodes() error {
	return errcode.Errorf(controlstore.CodeNoLeader, "this server runs no Control Stream")
}

// revokeNode revokes a Node and answers it. One that is revoked already is
// answered as it is.
func (s *Server) revokeNode(w http.ResponseWriter, req *request) error {
	if s.o.Nodes == nil {
		return errNoNodes()
	}
	rec, err := s.nodeOf(req)
	if err != nil {
		return err
	}
	if rec.Node, err = s.o.Nodes.Revoke(req.r.Context(), rec.ID, func(n fleet.Node) ([]byte, error) {
		return s.entry(req, audit.ActionNodeRevoked, fmt.Sprintf("node %s of Cluster %s", n.ID, n.Cluster), audit.ResultSuccess)
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, s.nodeViewOf(rec))
}

// enrollmentTokenRequest asks for an Enrollment token.
type enrollmentTokenRequest struct {
	Cluster string `json:"cluster"`
}

// enrollmentTokenAnswer is a minted Enrollment token, shown once, with the
// fingerprints it pins.
type enrollmentTokenAnswer struct {
	ID                   string    `json:"id"`
	Cluster              string    `json:"cluster"`
	Token                string    `json:"token"`
	Expires              time.Time `json:"expires"`
	ServerCAFingerprint  string    `json:"serverCaFingerprint"`
	TrustRootFingerprint string    `json:"trustRootFingerprint"`
}

// createEnrollmentToken mints a one-time token that admits one Node into a
// Cluster.
func (s *Server) createEnrollmentToken(w http.ResponseWriter, req *request) error {
	if s.o.Nodes == nil {
		return errNoNodes()
	}
	var in enrollmentTokenRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	if in.Cluster == "" {
		return errcode.Errorf(access.CodeInvalid, "cluster names the Cluster the token admits a Node into")
	}
	// A Cluster no definition names has no Environment: who holds the role
	// for it nonetheless reads that it does not exist.
	var c fleet.Cluster
	var failed error
	if err := s.o.Store.View(func(v controlstore.View) {
		c, _, _, failed = fleet.Get[fleet.Cluster](v, fleet.BucketClusters, in.Cluster)
	}); err != nil || failed != nil {
		return errors.Join(err, failed)
	}
	if err := req.allow(req.op.Role, c.Spec.Environment, in.Cluster); err != nil {
		return err
	}
	text, t, err := s.o.Nodes.Mint(req.r.Context(), stream.MintRequest{Cluster: in.Cluster, Audit: func(t enrolltoken.Token) ([]byte, error) {
		return s.entry(req, audit.ActionNodeTokenIssued, fmt.Sprintf("Enrollment token %s for Cluster %s", t.ID, t.Cluster), audit.ResultSuccess)
	}})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, enrollmentTokenAnswer{
		ID: t.ID, Cluster: t.Cluster, Token: text, Expires: t.Expires, ServerCAFingerprint: t.ServerCA, TrustRootFingerprint: t.TrustRoot,
	})
}
