// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// StatusMarks is the status-forwarding kind by which a follower fetches
// the marks the leader signed; Marks answers it.
const StatusMarks = "revocation-marks"

// maxMarksAnswer bounds the marks of one answer, since a status-forwarding
// message holds at most 64 KiB: a follower asks again for the rest.
const maxMarksAnswer = 48 << 10

// signWorkers is how many signatures are made at once, so that an external
// signer's round trips do not add up.
const signWorkers = 8

// mark is a signed high-water mark.
type mark struct {
	signed.HighWaterMark
	env signed.Envelope
}

// readMark reads a mark's content.
func readMark(env signed.Envelope) (mark, error) {
	m := mark{env: env}
	if err := json.Unmarshal(env.Payload, &m.HighWaterMark); err != nil {
		return mark{}, err
	}
	return m, m.Validate()
}

// newer reports whether m says more than old: it is of a later storeEpoch,
// or within one names a later sequence, or the same one at a later time.
func (m mark) newer(old mark) bool {
	if c := m.StoreEpoch.Compare(old.StoreEpoch.Time); c != 0 {
		return c > 0
	}
	if m.Sequence != old.Sequence {
		return m.Sequence > old.Sequence
	}
	return m.IssueTime.After(old.IssueTime.Time)
}

// takes reports whether m may go out with the copy's entries: it is of
// their storeEpoch, names no sequence the copy lacks, and says more than
// the mark in use.
func (f *feed) takes(m mark) bool {
	return f.err == nil && m.StoreEpoch.Equal(signed.TimeOf(f.head.Epoch).Time) && m.Sequence <= f.head.Sequence && m.newer(f.mark)
}

// offer takes marks this replica signed or fetched. One that is ahead of
// the copy waits until the copy reaches it.
func (s *Service) offer(ms []mark) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	cur := *s.feeds.Load()
	var next map[string]*feed
	for _, m := range ms {
		if old, ok := s.known[m.Cluster]; ok && !m.newer(old) {
			continue
		}
		s.known[m.Cluster] = m
		f := cur[m.Cluster]
		if f == nil || !f.takes(m) {
			continue
		}
		if next == nil {
			next = maps.Clone(cur)
		}
		g := *f
		g.mark = m
		next[m.Cluster] = &g
	}
	if next == nil {
		return
	}
	s.feeds.Store(&next)
	s.notify()
}

// issueTime returns the issue time of a feed's next mark: now, but later
// than every mark of the Cluster this replica knows of, because a Node
// takes no mark that is not. The leader before this one may have had a
// clock ahead.
func (s *Service) issueTime(cluster string, f *feed) signed.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.issued[cluster]
	if f != nil && f.mark.IssueTime.After(last) {
		last = f.mark.IssueTime.Time
	}
	t := s.o.Clock.Now().UTC()
	if !t.After(last) {
		t = last.Add(time.Millisecond)
	}
	s.issued[cluster] = t
	return signed.Time{Time: t}
}

// markOf returns the content of the next mark of a feed with that head.
func (s *Service) markOf(h headRecord, f *feed) signed.HighWaterMark {
	return signed.HighWaterMark{Sequence: h.Sequence, Cluster: h.Cluster, StoreEpoch: signed.TimeOf(h.Epoch), IssueTime: s.issueTime(h.Cluster, f)}
}

// markLoop signs a mark for every feed at once, and again every
// MarkInterval.
func (s *Service) markLoop(ctx context.Context) {
	failed := ""
	for {
		err := s.signMarks(ctx)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil && err.Error() != failed:
			failed = err.Error()
			s.log.WarnContext(ctx, "the revocation high-water marks cannot be signed; Nodes degrade once the last ones are 30 s old",
				slog.String(catalog.KeyError, failed))
		case err == nil && failed != "":
			failed = ""
			s.log.InfoContext(ctx, "the revocation high-water marks are signed again")
		}
		t := s.o.Clock.NewTimer(MarkInterval)
		if !wait(ctx, t.C()) {
			t.Stop()
			return
		}
	}
}

// signMarks signs a mark for every feed and puts it in use.
func (s *Service) signMarks(ctx context.Context) error {
	if err := s.sync(ctx); err != nil {
		return err
	}
	feeds := *s.feeds.Load()
	var contents []signed.HighWaterMark
	for _, cluster := range slices.Sorted(maps.Keys(feeds)) {
		if f := feeds[cluster]; f.err == nil {
			contents = append(contents, s.markOf(f.head, f))
		}
	}
	if len(contents) == 0 {
		return nil
	}
	signer, err := s.o.Signer()
	if err != nil {
		return err
	}
	envs, err := signAll(ctx, signer, contents)
	if err != nil {
		return err
	}
	ms := make([]mark, len(envs))
	for i, env := range envs {
		ms[i] = mark{HighWaterMark: contents[i], env: env}
	}
	s.offer(ms)
	return nil
}

// signAll signs contents, several at a time. Its failure is RZ-CP-014. A
// panic of the signer goes on here.
func signAll[T any](ctx context.Context, signer signed.Signer, contents []T) ([]signed.Envelope, error) {
	out := make([]signed.Envelope, len(contents))
	errs := make([]error, len(contents))
	var next atomic.Int64
	var failed atomic.Bool
	workers, signing := goroutine.NewGroup(ctx)
	for range min(signWorkers, len(contents)) {
		workers.Go(func() {
			for !failed.Load() && signing.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(contents) {
					return
				}
				if out[i], errs[i] = signed.Sign(signing, signer, contents[i]); errs[i] != nil {
					failed.Store(true)
				}
			}
		})
	}
	workers.Wait()
	// Once ctx ends, the workers leave some of them unsigned.
	for _, err := range append(errs, ctx.Err()) {
		if err != nil {
			return nil, signingFailed(err)
		}
	}
	return out, nil
}

// signingFailed gives a failure to sign the code of an unavailable key
// unless it carries one.
func signingFailed(err error) error {
	if _, ok := errcode.CodeOf(err); ok {
		return err
	}
	return errcode.Wrap(keys.CodeKeyUnavailable, fmt.Errorf("sign a revocation feed: %w", err))
}

// marksRequest asks for the newest marks of the Clusters after a name, in
// lexical order.
type marksRequest struct {
	After string `json:"after,omitempty"`
}

// marksAnswer holds marks, and in Next the name to ask on from when there
// are more.
type marksAnswer struct {
	Marks []signed.Envelope `json:"marks"`
	Next  string            `json:"next,omitempty"`
}

// Marks answers a follower's StatusMarks message on the leader, and that of a
// regional relay with the marks of the Clusters alone that its record names
// (docs/architecture/04-control-plane-and-gitops.md "The regional relay").
func (s *Service) Marks(_ context.Context, from controlstore.PeerIdentity, payload json.RawMessage) (json.RawMessage, error) {
	var req marksRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, fmt.Errorf("revocation: a malformed request for marks: %w", err)
	}
	var scope controlstore.Scope
	if err := s.o.Store.View(func(v controlstore.View) { scope = v.ScopeOf(from) }); err != nil {
		return nil, fmt.Errorf("revocation: %w", err)
	}
	feeds := *s.feeds.Load()
	a := marksAnswer{Marks: []signed.Envelope{}}
	size, last := 0, ""
	for _, cluster := range slices.Sorted(maps.Keys(feeds)) {
		f := feeds[cluster]
		if cluster <= req.After || f.err != nil || !scope.Has(cluster) {
			continue
		}
		b, err := json.Marshal(f.mark.env)
		if err != nil {
			return nil, err
		}
		if size += len(b) + 1; size > maxMarksAnswer && len(a.Marks) > 0 {
			a.Next = last
			break
		}
		a.Marks, last = append(a.Marks, f.mark.env), cluster
	}
	return json.Marshal(a)
}

// fetchLoop fetches the leader's marks while this replica does not lead.
func (s *Service) fetchLoop(ctx context.Context) {
	t := s.o.Clock.NewTimer(FetchInterval)
	defer t.Stop()
	for wait(ctx, t.C()) {
		if !s.leading.Load() {
			if err := s.fetchMarks(ctx); err != nil && ctx.Err() == nil {
				// Without a leader every replica says so already; a mark
				// that ages is what Nodes act on.
				s.log.DebugContext(ctx, "the leader's revocation marks cannot be fetched",
					slog.String(catalog.KeyError, err.Error()))
			}
		}
		t.Reset(FetchInterval)
	}
}

// fetchMarks fetches every Cluster's newest mark from the leader.
func (s *Service) fetchMarks(ctx context.Context) error {
	for after := ""; ; {
		payload, err := json.Marshal(marksRequest{After: after})
		if err != nil {
			return err
		}
		b, err := s.o.SendStatus(ctx, StatusMarks, payload)
		if err != nil {
			return err
		}
		var a marksAnswer
		if err := json.Unmarshal(b, &a); err != nil {
			return fmt.Errorf("the leader's answer: %w", err)
		}
		ms := make([]mark, 0, len(a.Marks))
		for _, env := range a.Marks {
			m, err := readMark(env)
			if err != nil {
				return fmt.Errorf("a mark of the leader's answer: %w", err)
			}
			ms = append(ms, m)
		}
		s.offer(ms)
		if a.Next <= after {
			return nil
		}
		after = a.Next
	}
}
