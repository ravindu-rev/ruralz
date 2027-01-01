// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Leader housekeeping (targets).
const (
	// tickInterval is how often a replica checks what no event announces:
	// its freshness and content that arrived, and the leader which replicas
	// and Nodes fell silent.
	tickInterval = time.Second
	// sweepInterval spaces the deletion of expired Enrollment tokens and
	// forgotten Nodes, and sweepBatch bounds the records of one entry.
	sweepInterval = 10 * time.Minute
	sweepBatch    = 200
	// forgetAfter is how long a Node's record outlives its last
	// certificate, so a late Hello still reads why it is refused and a
	// backup's revocation list still names it.
	forgetAfter = 30 * 24 * time.Hour
)

// term is what a replica keeps while it leads: nothing in it outlives the
// leadership, as every Node's stream is reported again to the next leader.
type term struct {
	s *Service
	// id names the term to the replicas, and began is when it started, from
	// which the leader's own work comes due.
	id       string
	began    time.Time
	sources  *enrollLimits
	relays   relays
	capacity *capacity
	table    *table
	audits   *auditor
	// minting serializes the minting, so two tokens never share the last
	// place of a quota.
	minting sync.Mutex
	// prepared names the Clusters whose metric label sets exist.
	preparing sync.Mutex
	prepared  map[string]struct{}
}

// newTerm starts a term.
func newTerm(s *Service) (*term, error) {
	now := s.clk.Now()
	id, err := ulid.New(now, rand.Reader)
	if err != nil {
		return nil, err
	}
	t := &term{
		s: s, id: id.String(), began: now, sources: newEnrollLimits(s.clk), relays: relays{of: map[controlstore.ServerID]*relaySource{}}, table: newTable(s.clk),
		audits: newAuditor(), capacity: &capacity{store: s.o.Store, clk: s.clk, log: s.log},
	}
	return t, s.o.Store.View(func(v controlstore.View) { t.prepare(definedIn(v)) })
}

// lead runs the leader's own work until ctx ends. It looks at the clock
// again a tickInterval after the time it last saw, so what passes while it
// works is not lost: work that came due meanwhile is done at once.
func (t *term) lead(ctx context.Context) {
	swept, audited := t.began, t.began
	tick := t.s.clk.NewTimerAt(t.began.Add(tickInterval))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C():
		}
		now := t.s.clk.Now()
		t.table.tick(now)
		t.logDropped(ctx, now)
		if now.Sub(audited) >= auditInterval {
			audited = now
			t.audit(ctx, now)
		}
		if now.Sub(swept) >= sweepInterval {
			swept = now
			t.sweep(ctx, now)
		}
		tick.ResetAt(now.Add(tickInterval))
	}
}

// prepare has the metrics follow the defined Clusters. It is called within
// the view that defined was read from, so an older one never comes last.
func (t *term) prepare(defined map[string]struct{}) {
	t.preparing.Lock()
	defer t.preparing.Unlock()
	if maps.Equal(defined, t.prepared) {
		return
	}
	t.prepared = defined
	t.s.met.prepare(defined)
}

// audit commits the audit entries of what the Nodes reported since the
// last time.
func (t *term) audit(ctx context.Context, now time.Time) {
	entries := t.audits.take(now, string(t.s.o.Store.ServerID()))
	raw := make([][]byte, 0, len(entries))
	for _, e := range entries {
		b, err := e.Encode()
		if err != nil {
			t.s.log.ErrorContext(ctx, "Node event audit", slog.String(catalog.KeyError, err.Error()))
			continue
		}
		raw = append(raw, b)
	}
	for batch := range slices.Chunk(raw, auditBatch) {
		if _, err := t.s.o.Store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: batch}}}); err != nil {
			if ctx.Err() == nil {
				t.s.log.WarnContext(ctx, "Node event audit", slog.String(catalog.KeyError, err.Error()))
			}
			return
		}
	}
}

// sweep deletes the Enrollment tokens that expired, which count against no
// quota any more, and the Nodes whose last certificate expired long ago,
// revoked ones included, and forgets the statuses of Nodes without a
// record, and the relays that are off it.
func (t *term) sweep(ctx context.Context, now time.Time) {
	var ops []controlstore.Op
	enrolled := map[string]bool{}
	var onRecord []controlstore.ServerID
	err := t.s.o.Store.View(func(v controlstore.View) {
		onRecord = v.RelayIDs()
		v.Records(fleet.BucketEnrollmentTokens, "", func(r controlstore.Record) bool {
			var rec fleet.EnrollmentToken
			if json.Unmarshal(r.Value, &rec) != nil || !now.Before(rec.Expires) && now.Sub(rec.IssuedAt) >= time.Hour {
				ops = append(ops, controlstore.Delete{Bucket: fleet.BucketEnrollmentTokens, Key: r.Key, Cond: controlstore.Cond{Index: r.ModifyIndex}})
			}
			return true
		})
		v.Records(fleet.BucketNodes, "", func(r controlstore.Record) bool {
			var n fleet.Node
			if err := json.Unmarshal(r.Value, &n); err != nil {
				t.s.log.ErrorContext(ctx, "a Node record does not decode", slog.String(catalog.KeyNodeID, r.Key), slog.String(catalog.KeyError, err.Error()))
				enrolled[r.Key] = true
				return true
			}
			if now.Sub(n.NotAfter) < forgetAfter {
				enrolled[r.Key] = true
				return true
			}
			ops = append(ops, controlstore.Delete{Bucket: fleet.BucketNodes, Key: r.Key, Cond: controlstore.Cond{Index: r.ModifyIndex}})
			return true
		})
	})
	if err != nil {
		return
	}
	t.table.keep(enrolled)
	t.keepRelays(onRecord)
	for len(ops) > 0 && ctx.Err() == nil {
		n := min(sweepBatch, len(ops))
		// A record that changed meanwhile rejects its batch, which the next
		// sweep reads again.
		if _, err := t.s.o.Store.Propose(ctx, controlstore.Proposal{Ops: ops[:n]}); err != nil && !errors.Is(err, controlstore.ErrRejected) {
			if ctx.Err() == nil {
				t.s.log.WarnContext(ctx, "enrollment sweep", slog.String(catalog.KeyError, err.Error()))
			}
			return
		}
		ops = ops[n:]
	}
}

// capacity counts the Nodes of each Cluster that hold a certificate which
// admits them, for the Node cap. Between two counts of the records it adds
// the enrollments this leader commits.
type capacity struct {
	store Store
	clk   interface{ Now() time.Time }
	log   *slog.Logger

	mu        sync.Mutex
	counted   time.Time
	certified map[string]int
}

// count counts the records; c.mu is held.
func (c *capacity) count(now time.Time) {
	certified := map[string]int{}
	var failed error
	if err := c.store.View(func(v controlstore.View) {
		var admissible func(fleet.Node) bool
		if admissible, failed = Admissible(v, now); failed != nil {
			return
		}
		v.Records(fleet.BucketNodes, "", func(r controlstore.Record) bool {
			var n fleet.Node
			if json.Unmarshal(r.Value, &n) == nil && admissible(n) {
				certified[n.Cluster]++
			}
			return true
		})
	}); err != nil {
		failed = err
	}
	if failed != nil {
		c.log.Warn("Node cap count", slog.String(catalog.KeyError, failed.Error()))
		return
	}
	c.counted, c.certified = now, certified
}

// fits reports whether a Cluster has room for another Node under limit;
// c.mu is held.
func (c *capacity) fits(cluster string, limit int) bool {
	now := c.clk.Now()
	if c.certified == nil || now.Sub(c.counted) >= capacityAge {
		c.count(now)
	}
	if c.certified[cluster] < limit {
		return true
	}
	// Certificates may have expired or been revoked since the last count.
	if now.Sub(c.counted) >= capacityFloor {
		c.count(now)
	}
	return c.certified[cluster] < limit
}

// room reports whether a Cluster has room for another Node under limit.
func (c *capacity) room(cluster string, limit int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fits(cluster, limit)
}

// reserve takes a place of a Cluster for a Node about to be committed,
// which release gives back when the commit fails; false at the cap.
func (c *capacity) reserve(cluster string, limit int) (release func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.fits(cluster, limit) {
		return nil, false
	}
	if c.certified == nil {
		c.certified = map[string]int{}
	}
	c.certified[cluster]++
	at := c.counted
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.counted.Equal(at) {
			c.certified[cluster]--
		}
	}, true
}

// auditInterval spaces the audit entries of what Nodes report, so a fleet
// that refuses a Revision writes one entry and not one per Node (target).
const auditInterval = 10 * time.Second

// Bounds of what one audit interval gathers (targets).
const (
	// maxAuditKeys is how many groups with a code and a Revision each Cluster
	// has. They are its own: the reports of one Cluster, whose codes and digests
	// come from its Nodes, never take the room of another.
	maxAuditKeys = 16
	// maxAuditNodes is how many Nodes an entry names.
	maxAuditNodes = 5
	// auditBatch bounds the audit entries of one log entry, which stays well
	// under controlstore.MaxEntryBytes whatever the number of Clusters.
	auditBatch = 200
)

// auditKey groups the Node events of one audit entry. The group of what does not
// fit into a Cluster's own groups has an action and the Cluster alone.
type auditKey struct {
	action, kind, cluster, code, digest string
}

// about says what the n events of a group are.
func (k auditKey) about(n int) string {
	what := "further reports of a signature that does not verify"
	if k.action == audit.ActionRevisionRejected {
		what = "further reports of a configuration that does not match its digest"
	}
	switch k.kind {
	case eventNack:
		what = "reports refused a configuration message with " + k.code
	case eventRehash:
		what = "reports failed the re-hash of a Node's configuration with " + k.code
	case eventAck:
		what = "reports acknowledged revocations with a signature that does not verify"
	}
	return fmt.Sprintf("Cluster %s: %d %s", k.cluster, n, what)
}

// auditGroup is one group's count and first Nodes.
type auditGroup struct {
	n     int
	nodes []string
}

// auditor gathers the Node events the audit log records: signatures and
// digests that failed on a Node.
type auditor struct {
	mu     sync.Mutex
	order  []auditKey
	groups map[auditKey]*auditGroup
	// own counts the groups of each Cluster, without those of what did not fit.
	own map[string]int
}

func newAuditor() *auditor {
	return &auditor{groups: map[auditKey]*auditGroup{}, own: map[string]int{}}
}

// actionOf returns the audit action of an event, and false for one the log
// does not record, as a Revision a Node cannot fetch or compile.
func actionOf(e event) (string, bool) {
	switch {
	case e.Kind == eventAck || signatureFailed(e):
		return audit.ActionSignatureFailed, true
	case e.Kind == eventRehash || e.Code == codeDigest:
		return audit.ActionRevisionRejected, true
	}
	return "", false
}

// signatureFailed reports whether a NACK is one of a signature that did not
// pass. The code comes from the Node, so only a code of such a failure counts.
// A transient RZ-CFG-033 alone is none: a Node refuses with it what is older
// than what it accepted, which a stale replica sent.
func signatureFailed(e event) bool {
	switch e.Code {
	case codeSignature:
		return e.Deterministic || e.SignatureFailed
	case codePolicyArtifact, codePinned:
		return e.SignatureFailed
	}
	return false
}

// add gathers an event.
func (a *auditor) add(e event) {
	action, ok := actionOf(e)
	if !ok {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	k := auditKey{action: action, kind: e.Kind, cluster: e.Cluster, code: e.Code, digest: e.Digest}
	g := a.groups[k]
	if g == nil && a.own[e.Cluster] >= maxAuditKeys {
		// What does not fit is still counted, in one group for each action.
		k = auditKey{action: action, cluster: e.Cluster}
		g = a.groups[k]
	}
	if g == nil {
		g = &auditGroup{}
		a.groups[k] = g
		a.order = append(a.order, k)
		if k.kind != "" {
			a.own[k.cluster]++
		}
	}
	g.n++
	if len(g.nodes) < maxAuditNodes {
		g.nodes = append(g.nodes, e.NodeID)
	}
}

// take returns the entries of the events gathered since the last call.
func (a *auditor) take(now time.Time, replica string) []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]audit.Entry, 0, len(a.order))
	for _, k := range a.order {
		g := a.groups[k]
		target := k.about(g.n) + "; Nodes " + strings.Join(g.nodes, ", ")
		if g.n > len(g.nodes) {
			target += " and others"
		}
		e := audit.Entry{
			Time: now, Actor: audit.Actor{Kind: audit.ActorReplica, Name: replica}, Action: k.action, Target: target, Result: audit.ResultFailure,
		}
		if k.digest != "" {
			e.Digests = []string{k.digest}
		}
		out = append(out, e)
	}
	a.order, a.groups, a.own = nil, map[auditKey]*auditGroup{}, map[string]int{}
	return out
}

// refusalOf returns the answer that refuses a request with an error's
// code.
func refusalOf(err error) enrollAnswer {
	return enrollAnswer{refusal: refuse(err)}
}

// refuse returns a coded error in the form the leader answers it.
func refuse(err error) refusal {
	code, detail := codeOf(err)
	r := refusal{Code: code, Detail: detail}
	var re *RetryError
	if errors.As(err, &re) {
		r.Retry = milli(re.After)
	}
	return r
}

// err returns a refusal as the error it was, nil for none.
func (r refusal) err() error {
	switch r.Code {
	case "":
		return nil
	case controlstream.CodeShed:
		return shedError(time.Duration(r.Retry)*time.Millisecond, "%s", r.Detail)
	}
	return errcode.Errorf(r.Code, "%s", r.Detail)
}

// codeOf returns an error's RZ code, empty for none, and its text without
// it.
func codeOf(err error) (code, detail string) {
	if err == nil {
		return "", ""
	}
	code, ok := errcode.CodeOf(err)
	if !ok {
		code = controlstore.CodeOf(err)
	}
	return code, strings.TrimPrefix(err.Error(), code+": ")
}

// coded returns the error a Node reads for a request the leader did not
// answer: its own code, else RZ-CP-004, as the Node tries again either
// way. What the leader refuses here is the request of this replica and not the
// Node's, so the Node reads no other code of such a refusal.
func coded(err error) error {
	if _, ok := errcode.CodeOf(err); ok {
		return err
	}
	code, detail := codeOf(err)
	var refused *controlstore.StatusError
	if code == "" || code != controlstream.CodeNoLeader && errors.As(err, &refused) {
		code, detail = controlstream.CodeNoLeader, "the leader did not answer"
	}
	return errcode.Errorf(code, "%s", detail)
}
