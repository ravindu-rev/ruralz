// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// auditResource is the audit log.
func auditResource() resource {
	return resource{
		operations: []Operation{
			{Name: "audit.list", Method: http.MethodGet, Path: "/api/v1/audit", Role: access.RoleAuditor},
			{Name: "audit.verify", Method: http.MethodGet, Path: "/api/v1/audit/verify", Role: access.RoleAuditor},
			{Name: "audit.export", Method: http.MethodGet, Path: "/api/v1/audit/export", Role: access.RoleAuditor},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{"audit.list": s.listAudit, "audit.verify": s.verifyAudit, "audit.export": s.exportAudit}
		},
	}
}

// entryView is one committed audit entry: its sequence number, the Raft
// index and time it committed at, whether it is sealed, and the entry.
type entryView struct {
	Seq    uint64          `json:"seq"`
	Index  uint64          `json:"index"`
	At     time.Time       `json:"at"`
	Sealed bool            `json:"sealed"`
	Entry  json.RawMessage `json:"entry"`
}

// auditFilter selects entries.
type auditFilter struct {
	action, actor string
	since, until  time.Time
}

// parseFilter reads the filter parameters.
func parseFilter(r *http.Request) (auditFilter, error) {
	q := r.URL.Query()
	f := auditFilter{action: q.Get("action"), actor: q.Get("actor")}
	for name, dst := range map[string]*time.Time{"since": &f.since, "until": &f.until} {
		if v := q.Get(name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return auditFilter{}, errcode.Errorf(access.CodeInvalid, "%s is an RFC 3339 time: %v", name, err)
			}
			*dst = t
		}
	}
	return f, nil
}

// match reports whether an entry passes the filter.
func (f auditFilter) match(e entryView) bool {
	if !f.since.IsZero() && e.At.Before(f.since) || !f.until.IsZero() && !e.At.Before(f.until) {
		return false
	}
	if f.action == "" && f.actor == "" {
		return true
	}
	var a audit.Entry
	if json.Unmarshal(e.Entry, &a) != nil {
		return false
	}
	return (f.action == "" || a.Action == f.action) && (f.actor == "" || a.Actor.Name == f.actor)
}

// auditState is what the audit handlers read of the Control Store.
type auditState struct {
	segments []controlstore.AuditSegment
	entries  []controlstore.AuditEntry
	head     controlstore.Digest
}

// readAudit takes the audit state.
func (s *Server) readAudit() (auditState, error) {
	var st auditState
	err := s.o.Store.View(func(v controlstore.View) {
		st.segments, st.entries, st.head = v.AuditSegments(), v.AuditEntries(), v.AuditHead()
	})
	return st, err
}

// segmentEntries fetches and decodes one sealed segment.
func (s *Server) segmentEntries(ctx context.Context, seg controlstore.AuditSegment) ([]entryView, audit.Segment, error) {
	o, err := s.o.Store.Content(ctx, seg.Digest)
	if err != nil {
		return nil, audit.Segment{}, err
	}
	content, err := audit.DecodeSegment(o.Data)
	if err != nil {
		return nil, audit.Segment{}, err
	}
	out := make([]entryView, 0, len(content.Entries))
	for _, e := range content.Entries {
		out = append(out, entryView{Seq: e.Seq, Index: e.Index, At: e.At, Sealed: true, Entry: e.Data})
	}
	return out, content, nil
}

// listAudit lists entries newest first, limit at a time, from the cursor,
// the sequence number below which the page starts.
func (s *Server) listAudit(w http.ResponseWriter, req *request) error {
	f, err := parseFilter(req.r)
	if err != nil {
		return err
	}
	limit, err := limitOf(req.r)
	if err != nil {
		return err
	}
	below := uint64(0)
	if v := req.r.URL.Query().Get("cursor"); v != "" {
		if below, err = strconv.ParseUint(v, 10, 64); err != nil || below == 0 {
			return errcode.Errorf(access.CodeInvalid, "the cursor is a sequence number")
		}
	}
	st, err := s.readAudit()
	if err != nil {
		return err
	}
	var page []entryView
	var next string
	take := func(e entryView) bool {
		if below != 0 && e.Seq >= below || !f.match(e) {
			return true
		}
		if len(page) == limit {
			next = strconv.FormatUint(page[len(page)-1].Seq, 10)
			return false
		}
		page = append(page, e)
		return true
	}
	more := true
	for i := len(st.entries) - 1; i >= 0 && more; i-- {
		e := st.entries[i]
		more = take(entryView{Seq: e.Seq, Index: e.Index, At: e.At, Entry: e.Data})
	}
	for i := len(st.segments) - 1; i >= 0 && more; i-- {
		seg := st.segments[i]
		if below != 0 && seg.FirstSeq >= below {
			continue
		}
		entries, _, err := s.segmentEntries(req.r.Context(), seg)
		if err != nil {
			return err
		}
		for j := len(entries) - 1; j >= 0 && more; j-- {
			more = take(entries[j])
		}
	}
	if page == nil {
		page = []entryView{}
	}
	return writeJSON(w, http.StatusOK, struct {
		Entries []entryView `json:"entries"`
		Next    string      `json:"next,omitempty"`
	}{page, next})
}

// verification is the result of checking the audit chain.
type verification struct {
	OK       bool     `json:"ok"`
	Segments int      `json:"segments"`
	Entries  int      `json:"entries"`
	FirstSeq uint64   `json:"firstSeq,omitempty"`
	LastSeq  uint64   `json:"lastSeq,omitempty"`
	Head     string   `json:"head,omitempty"`
	Problems []string `json:"problems"`
}

// verifyAudit checks the chain: each sealed segment's content against its
// digest, its link to the previous segment, its sequence numbers against
// its record, and the unsealed entries continuing after the last one.
// Segments the retention pruned leave the chain starting at the oldest
// kept segment.
func (s *Server) verifyAudit(w http.ResponseWriter, req *request) error {
	st, err := s.readAudit()
	if err != nil {
		return err
	}
	v := verification{Segments: len(st.segments), Entries: len(st.entries), Head: DigestText(st.head), Problems: []string{}}
	problem := func(format string, args ...any) { v.Problems = append(v.Problems, fmt.Sprintf(format, args...)) }
	var prev controlstore.Digest
	var nextSeq uint64
	for i, seg := range st.segments {
		_, content, err := s.segmentEntries(req.r.Context(), seg)
		if err != nil {
			problem("segment %s: %v", seg.Digest, err)
			continue
		}
		if i > 0 && content.Prev != DigestText(prev) {
			problem("segment %s links to %s, not the previous segment %s", seg.Digest, content.Prev, prev)
		}
		if content.Prev != DigestText(seg.Prev) || content.FirstSeq != seg.FirstSeq || content.LastSeq != seg.LastSeq {
			problem("segment %s does not match its record", seg.Digest)
		}
		if i > 0 && content.FirstSeq != nextSeq {
			problem("segment %s starts at %d, not %d", seg.Digest, content.FirstSeq, nextSeq)
		}
		if i == 0 {
			v.FirstSeq = content.FirstSeq
		}
		prev, nextSeq = seg.Digest, content.LastSeq+1
		v.Entries += len(content.Entries)
	}
	if len(st.segments) > 0 && st.head != prev {
		problem("the head %s is not the last segment %s", st.head, prev)
	}
	for i, e := range st.entries {
		if (len(st.segments) > 0 || i > 0) && e.Seq != nextSeq {
			problem("entry %d follows %d", e.Seq, nextSeq-1)
		}
		if len(st.segments) == 0 && i == 0 {
			v.FirstSeq = e.Seq
		}
		nextSeq = e.Seq + 1
	}
	if nextSeq > 0 {
		v.LastSeq = nextSeq - 1
	}
	v.OK = len(v.Problems) == 0
	return writeJSON(w, http.StatusOK, v)
}

// exportAudit streams the entries oldest first as NDJSON, one entryView
// per line, filtered as the list is.
func (s *Server) exportAudit(w http.ResponseWriter, req *request) error {
	f, err := parseFilter(req.r)
	if err != nil {
		return err
	}
	st, err := s.readAudit()
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	write := func(e entryView) error {
		if !f.match(e) {
			return nil
		}
		return enc.Encode(e)
	}
	for _, seg := range st.segments {
		if !f.until.IsZero() && !seg.FirstAt.Before(f.until) || !f.since.IsZero() && seg.LastAt.Before(f.since) {
			continue
		}
		entries, _, err := s.segmentEntries(req.r.Context(), seg)
		if err != nil {
			return nil //nolint:nilerr // the status is sent; the stream ends early.
		}
		for _, e := range entries {
			if err := write(e); err != nil {
				return nil //nolint:nilerr // the client went away.
			}
		}
	}
	for _, e := range slices.Clone(st.entries) {
		if err := write(entryView{Seq: e.Seq, Index: e.Index, At: e.At, Entry: e.Data}); err != nil {
			return nil //nolint:nilerr // the client went away.
		}
	}
	return nil
}

// DigestText renders a digest as segments name it: empty for none.
func DigestText(d controlstore.Digest) string {
	if d.IsZero() {
		return ""
	}
	return d.String()
}
