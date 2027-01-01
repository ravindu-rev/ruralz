// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The status-forwarding kinds of the Control Stream, which a replica sends
// the leader.
const (
	// kindEnroll redeems an Enrollment token.
	kindEnroll = "nodeEnroll"
	// kindRenew renews a Node's certificate.
	kindRenew = "nodeRenew"
	// kindReport carries a replica's Node statuses.
	kindReport = "nodeReport"
	// kindRetired carries a retirement record a Node presented.
	kindRetired = "nodeRetired"
)

// Reporting bounds (targets).
const (
	// reportInterval is how often a replica sends the leader its
	// heartbeats, aggregated; ACKs, NACKs and changed streams go at once.
	reportInterval = 5 * time.Second
	// reportRetry is how long a replica waits after a report that did not
	// reach a leader.
	reportRetry = time.Second
	// maxReportBytes keeps a report under the 64 KiB a status-forwarding
	// message holds, its envelope included, and maxStatusBytes one status
	// under half of it.
	maxReportBytes = 56 << 10
	maxStatusBytes = 24 << 10
	// maxReportEvents bounds the events of one report, and maxEventDetail
	// what a Node says of one.
	maxReportEvents = 64
	maxEventDetail  = 512
	// lostAfter is how long a replica the leader does not hear from still
	// counts as there.
	lostAfter = 3 * reportInterval
)

// report is what a replica tells the leader of its streams. Times are ages,
// so the replicas' clocks need not agree, but for those of a NACK and of a
// failed re-hash: they tell one from the next, so the leader and the one
// after it read what the replica noted, in every report the same.
type report struct {
	// Instance names this start of the replica: what an earlier one held is
	// gone.
	Instance string `json:"instance"`
	// Fresh counts how often the replica became fresh again after it was
	// stale, and Streams the streams it holds.
	Fresh   uint64 `json:"fresh"`
	Streams int    `json:"streams"`
	// Refused counts the Enroll requests the replica refused itself since
	// it started, Counted of which a leader knows already.
	Refused uint64            `json:"refused"`
	Counted uint64            `json:"counted"`
	Nodes   []json.RawMessage `json:"nodes,omitempty"`
	Beats   []json.RawMessage `json:"beats,omitempty"`
	Events  []event           `json:"events,omitempty"`
}

// nodeReport is one Node's whole status, whose LastSeen and ConnectedAt are
// unset.
type nodeReport struct {
	// Stream numbers the replica's streams and Rev the changes of the
	// status, so a repeated or late report changes nothing.
	Stream uint64 `json:"stream"`
	Rev    uint64 `json:"rev"`
	// Opened, Seen and Connected are how long ago, in milliseconds, the
	// stream opened, the Node was heard from and it connected.
	Opened    int64 `json:"opened"`
	Seen      int64 `json:"seen"`
	Connected int64 `json:"connected"`
	// Interval is the heartbeat interval the Node was told, in
	// milliseconds.
	Interval int64            `json:"interval"`
	Status   fleet.NodeStatus `json:"status"`
	// Proof shows that the Node acknowledged Status.RevocationSeq, from a
	// regional relay alone and where the leader has no proof of it yet.
	Proof *ackProof `json:"proof,omitempty"`
	// acked is, on the leader, the sequence that Proof shows, 0 for none.
	acked uint64
}

// beatReport is a heartbeat that changed nothing but the counters.
type beatReport struct {
	NodeID   string                    `json:"nodeId"`
	Stream   uint64                    `json:"stream"`
	Seen     int64                     `json:"seen"`
	Interval int64                     `json:"interval"`
	Counters map[string]fleet.Counters `json:"counters,omitempty"`
}

// reportAnswer is the leader's answer to a report.
type reportAnswer struct {
	refusal
	// Term names the leader's term: a replica that reads another one than
	// before sends everything again.
	Term string `json:"term,omitempty"`
	// Ends are the replica's streams a newer stream on another replica took
	// the place of, and Refused the newer ones that may not, since streams
	// of the node.id keep ending each other.
	Ends    []uint64 `json:"ends,omitempty"`
	Refused []uint64 `json:"refused,omitempty"`
	// Connected is how long ago, in milliseconds, each named Node connected
	// that has been connected longer than the report said.
	Connected map[string]int64 `json:"connected,omitempty"`
}

// refusal is how the leader refuses a request: a handler's error would
// reach the replica without its code.
type refusal struct {
	Code   string `json:"code,omitempty"`
	Detail string `json:"detail,omitempty"`
	// Retry is how long the caller waits before it asks again, in
	// milliseconds.
	Retry int64 `json:"retry,omitempty"`
}

// milli returns a duration in whole milliseconds, never negative.
func milli(d time.Duration) int64 { return max(0, d.Milliseconds()) }

// maxAge is the greatest age that a report may tell: a greater one counts as it, so
// that none turns into a time to come.
const maxAge = 100 * 365 * 24 * time.Hour

// ago returns the time an age in milliseconds before now.
func ago(now time.Time, age int64) time.Time {
	return now.Add(-time.Duration(min(max(0, age), milli(maxAge))) * time.Millisecond)
}

// clean returns a Node's text without control characters and invalid
// UTF-8, cut to limit bytes.
func clean(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
	for len(s) > limit {
		cut := limit
		for cut > 0 && s[cut]&0xc0 == 0x80 {
			cut--
		}
		s = s[:cut]
	}
	return s
}

// batch is one report being sent and what it confirms once the leader took
// it.
type batch struct {
	report report
	revs   map[string]uint64
	// proofs are the proofs in it, by Node.
	proofs map[string]proven
	seq    uint64
	beats  []string
}

// proven is a proof in a report: of which stream, and up to which sequence.
type proven struct{ stream, upTo uint64 }

// empty reports whether the batch says nothing.
func (b *batch) empty() bool {
	return len(b.report.Nodes) == 0 && len(b.report.Beats) == 0 && len(b.report.Events) == 0
}

// collect returns the next report: the events and changed statuses the
// leader lacks and, with an aggregate, the newer heartbeats, as many as
// fit; more is true when some did not.
func (l *local) collect(aggregate bool) (b *batch, more bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	b = &batch{revs: map[string]uint64{}, proofs: map[string]proven{}}
	b.report.Refused, b.report.Counted, b.report.Streams = l.refused, l.counted, l.open
	size := 256
	for i, e := range l.events {
		n := len(e.Detail)*6 + 512
		if i == maxReportEvents || size+n > maxReportBytes {
			more = true
			break
		}
		size += n
		b.report.Events, b.seq = append(b.report.Events, e), e.Seq
	}
	for id := range l.dirty {
		if size >= maxReportBytes {
			more = true
			break
		}
		h := l.nodes[id]
		raw, err := encodeStatus(h, now)
		if err != nil {
			return nil, false, err
		}
		if size+len(raw)+1 > maxReportBytes {
			more = true
			break
		}
		size += len(raw) + 1
		b.report.Nodes = append(b.report.Nodes, raw)
		b.revs[id] = h.rev
		if h.owesProof() {
			b.proofs[id] = proven{stream: h.stream, upTo: h.st.RevocationSeq}
		}
	}
	if !aggregate {
		return b, more, nil
	}
	for id := range l.beats {
		if size >= maxReportBytes {
			more = true
			break
		}
		h := l.nodes[id]
		raw, err := json.Marshal(beatReport{
			NodeID: id, Stream: h.stream, Seen: milli(now.Sub(h.st.LastSeen)), Interval: milli(h.interval), Counters: h.st.Counters,
		})
		if err != nil {
			return nil, false, err
		}
		if size+len(raw)+1 > maxReportBytes {
			more = true
			break
		}
		size += len(raw) + 1
		b.beats = append(b.beats, id)
		b.report.Beats = append(b.report.Beats, raw)
	}
	return b, more, nil
}

// owesProof reports whether the leader has to be shown that the Node acknowledged
// the revocations that its status says, and can be.
func (h *held) owesProof() bool { return h.proof != nil && h.st.RevocationSeq > h.proven }

// encodeStatus returns a Node's report. What a Node itself worded is cut
// until the report fits.
func encodeStatus(h *held, now time.Time) (json.RawMessage, error) {
	r := nodeReport{
		Stream: h.stream, Rev: h.rev, Opened: milli(now.Sub(h.opened)), Seen: milli(now.Sub(h.st.LastSeen)),
		Connected: milli(now.Sub(h.st.ConnectedAt)), Interval: milli(h.interval), Status: h.st,
	}
	r.Status.LastSeen, r.Status.ConnectedAt = time.Time{}, time.Time{}
	if h.owesProof() {
		r.Proof = h.proof
	}
	if h.st.Nack != nil {
		n := *h.st.Nack
		r.Status.Nack = &n
	}
	for {
		b, err := json.Marshal(r)
		if err != nil || len(b) <= maxStatusBytes {
			return b, err
		}
		if r.Status.Nack != nil && r.Status.Nack.Detail != "" {
			r.Status.Nack.Detail = clean(r.Status.Nack.Detail, len(r.Status.Nack.Detail)/2)
			continue
		}
		if len(r.Status.RevokedKeysServed) == 0 {
			return b, nil
		}
		r.Status.RevokedKeysServed, r.Status.RevokedKeysCut = r.Status.RevokedKeysServed[:len(r.Status.RevokedKeysServed)/2], true
	}
}

// confirm records that the leader took a report.
func (l *local) confirm(b *batch) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, rev := range b.revs {
		h := l.nodes[id]
		if h == nil {
			continue
		}
		h.sent = rev
		if h.rev == rev {
			delete(l.dirty, id)
			// The leader knows that the Node left: nothing to keep.
			if h.sess == nil {
				l.forget(id)
			}
		}
	}
	for id, p := range b.proofs {
		if h := l.nodes[id]; h != nil && h.stream == p.stream {
			h.proven = max(h.proven, p.upTo)
		}
	}
	for _, id := range b.beats {
		delete(l.beats, id)
	}
	l.counted = max(l.counted, b.report.Refused)
	n := 0
	for n < len(l.events) && l.events[n].Seq <= b.seq {
		n++
	}
	l.events = l.events[n:]
}

// resend marks every status as unknown to the leader, as after it changed.
func (l *local) resend() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, h := range l.nodes {
		h.sent, h.proven = 0, 0
		l.dirty[id] = struct{}{}
	}
	clear(l.beats)
}

// answered applies the leader's answer: it returns the streams to end, and
// the ones that may not take their Node's place. A Node is connected since
// the earlier of the times the replica and the leader know, as an age grows
// on the answer's way too.
func (l *local) answered(a reportAnswer) (superseded, refused []*session) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	for id, age := range a.Connected {
		h := l.nodes[id]
		if h == nil || h.sess == nil {
			continue
		}
		if at := ago(now, age); at.Before(h.st.ConnectedAt) {
			h.st.ConnectedAt = at
		}
	}
	if len(a.Ends) == 0 && len(a.Refused) == 0 {
		return nil, nil
	}
	byStream := make(map[uint64]*session, len(l.nodes))
	for _, h := range l.nodes {
		if h.sess != nil {
			byStream[h.stream] = h.sess
		}
	}
	for _, id := range a.Ends {
		if s := byStream[id]; s != nil {
			superseded = append(superseded, s)
		}
	}
	for _, id := range a.Refused {
		if s := byStream[id]; s != nil {
			refused = append(refused, s)
		}
	}
	return superseded, refused
}

// report runs the reports of this replica to the leader until ctx ends: at
// once for what the leader acts on, every reportInterval from began on for
// the heartbeats. An empty report still goes with each aggregate, so the leader
// knows that the replica is there and answers which streams end. A retired
// replica serves nobody: it reports how its streams ended, if a leader
// still takes that, and nothing after, no empty report either.
func (s *Service) report(ctx context.Context, began time.Time) {
	if s.retired.Load() {
		return
	}
	due := began.Add(reportInterval)
	tick := s.clk.NewTimerAt(due)
	defer tick.Stop()
	retry := s.clk.NewTimer(reportInterval)
	defer retry.Stop()
	retry.Stop()
	failed := false
	for {
		aggregate := false
		urgent := s.local.urgent
		if failed {
			// Until the retry, what is urgent only gathers.
			urgent = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-urgent:
		case <-retry.C():
		case <-tick.C():
			aggregate = true
			due = due.Add(reportInterval)
			if now := s.clk.Now(); due.Before(now) {
				due = now.Add(reportInterval)
			}
			tick.ResetAt(due)
		}
		retired := s.retired.Load()
		last := retired && s.local.streams() == 0
		err := s.flush(ctx, aggregate && !last)
		if ctx.Err() != nil || last || retired && err != nil {
			return
		}
		if err != nil {
			if aggregate {
				// The next aggregate holds newer heartbeats: this one is lost.
				s.met.dropped()
			}
			if !failed {
				s.log.WarnContext(ctx, "the leader takes no Node reports", slog.String(catalog.KeyError, err.Error()))
			}
			retry.Reset(reportRetry)
		}
		failed = err != nil
	}
}

// flush sends the leader what it lacks, in as many reports as that takes.
func (s *Service) flush(ctx context.Context, aggregate bool) error {
	for first := true; ; first = false {
		b, more, err := s.local.collect(aggregate)
		if err != nil {
			return err
		}
		if b.empty() && (!aggregate || !first) {
			return nil
		}
		b.report.Instance, b.report.Fresh = s.instance, s.freshened.Load()
		var a reportAnswer
		if err := s.ask(ctx, kindReport, b.report, &a); err != nil {
			return err
		}
		if a.Code != "" {
			return a.err()
		}
		if last := s.leaderTerm; last != a.Term {
			// Another leader, or another term of this one: it knows nothing yet.
			s.leaderTerm = a.Term
			if last != "" {
				s.local.confirm(&batch{seq: b.seq, report: report{Refused: b.report.Refused}})
				s.local.resend()
				continue
			}
		}
		s.local.confirm(b)
		superseded, refused := s.local.answered(a)
		for _, old := range superseded {
			old.end(errSuperseded())
		}
		for _, copied := range refused {
			copied.end(errCopied())
		}
		if !more {
			return nil
		}
	}
}

// ask sends the leader a status-forwarding request and decodes its answer.
func (s *Service) ask(ctx context.Context, kind string, req, answer any) error {
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	raw, err := s.o.Store.SendStatus(ctx, kind, payload)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, answer)
}

// nodeText cuts what a Node words in a NACK to what a report holds.
func nodeText(s string) string { return clean(s, controlstream.MaxNackDetail) }

// decoded decodes the statuses of a report. One that does not read must not
// hold back the others.
func decoded[T any](raw []json.RawMessage, unread func(error)) []T {
	out := make([]T, 0, len(raw))
	for _, b := range raw {
		var v T
		if err := json.Unmarshal(b, &v); err != nil {
			unread(err)
			continue
		}
		out = append(out, v)
	}
	return out
}

// report applies a replica's or a regional relay's report to the leader's table, and
// counts and gathers for the audit log what its Nodes did.
func (t *term) report(ctx context.Context, from controlstore.PeerIdentity, payload json.RawMessage) (any, error) {
	var r told
	if err := json.Unmarshal(payload, &r.report); err != nil {
		return nil, fmt.Errorf("stream: a Node report: %w", err)
	}
	unread := func(err error) {
		if relayed(from) {
			t.drop(from, catalog.FeedDropReport, whyForm)
			return
		}
		t.s.log.ErrorContext(ctx, "a Node status does not decode", slog.String(catalog.KeyServerID, string(from.ServerID)), slog.String(catalog.KeyError, err.Error()))
	}
	r.nodes, r.beats = decoded[nodeReport](r.Nodes, unread), decoded[beatReport](r.Beats, unread)
	if relayed(from) {
		if err := t.takeReport(from, &r); err != nil {
			t.dropRefused(from, catalog.FeedDropReport, err)
			return answerOf(err)
		}
	}
	a, seen := t.table.merge(from.ServerID, r)
	a.Term = t.id
	if relayed(from) {
		seen.refused = min(seen.refused, maxRefusedTold)
	}
	for _, e := range seen.events {
		if e.Kind != eventAck {
			t.s.met.nack(e.Cluster, e.Code, e.Deterministic)
		}
		t.audits.add(e)
	}
	if seen.refused > 0 {
		t.s.met.enrolled(resultRejected, seen.refused)
	}
	return a, nil
}
