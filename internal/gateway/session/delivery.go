// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/delta"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Codes of the Nacks the Session itself sends, beside
// enrollment.CodeRefused.
const (
	// codeSize is RZ-CFG-001: content over the Node's source size limit.
	codeSize = "RZ-CFG-001"
	// codeDigest is RZ-CFG-027: content that does not hash to its digest.
	codeDigest = "RZ-CFG-027"
	// codeFault is RZ-CFG-045: a fault of the release while it activated
	// the Revision.
	codeFault = "RZ-CFG-045"
)

// message is one configuration message: a TrustUpdate, or a Snapshot or
// Delta received whole.
type message struct {
	st    *stream
	nonce []byte
	// trust is set for a TrustUpdate, which has none of the rest.
	trust *controlv1.TrustUpdate
	// assignment, record and promotion are the signed objects of a
	// delivery; promotion is nil while the Cluster has none.
	assignment, record, promotion *controlv1.Signed
	// content is a Snapshot's content, and delta is set for a Delta.
	content []byte
	delta   *controlv1.Delta
}

// failure names a Revision this Node rejected with a code that only counts
// as the Revision's own once it fails with it again.
type failure struct {
	digest, code string
}

// snapshot is a Snapshot being received.
type snapshot struct {
	message
	total uint64
}

// received notes the nonce of a configuration message, which the next Hello
// names. A message whose nonce is not one ends the stream: an answer could
// not name it.
func (st *stream) received(nonce []byte) error {
	if len(nonce) != controlstream.NonceBytes {
		return fmt.Errorf("%w: a nonce of %d bytes", controlstream.ErrMalformed, len(nonce))
	}
	st.s.mu.Lock()
	st.s.lastNonce = nonce
	st.s.mu.Unlock()
	return nil
}

// submit hands a configuration message to the worker. One that still waits
// for it is replaced: Ruralz Control sends the next once the last was
// answered, or on another stream.
func (s *Session) submit(m *message) {
	s.mu.Lock()
	if m.trust != nil {
		s.trust = m
	} else {
		s.config = m
	}
	s.mu.Unlock()
	notify(s.work)
}

// takeTrust takes a TrustUpdate.
func (st *stream) takeTrust(m *controlv1.TrustUpdate) error {
	if err := st.received(m.GetNonce()); err != nil {
		return err
	}
	st.s.submit(&message{st: st, nonce: m.GetNonce(), trust: m})
	return nil
}

// takeDelta takes a Delta.
func (st *stream) takeDelta(m *controlv1.Delta) error {
	if err := st.received(m.GetNonce()); err != nil {
		return err
	}
	st.snapshot = nil
	st.s.submit(&message{st: st, nonce: m.GetNonce(), assignment: m.GetAssignment(), record: m.GetSignature(), promotion: m.GetPromotion(), delta: m})
	return nil
}

// takeSnapshot adds a chunk to the Snapshot it belongs to, and hands the
// Snapshot to the worker with the last one. The chunk at offset 0 starts a
// Snapshot over whatever was being received; a later chunk of another nonce
// belongs to one the Node gave up. The announced size is checked before
// anything is kept, and the content grows with the chunks that came.
func (st *stream) takeSnapshot(ctx context.Context, m *controlv1.Snapshot) error {
	if m.GetOffset() == 0 {
		if err := st.received(m.GetNonce()); err != nil {
			return err
		}
		st.snapshot = &snapshot{total: m.GetTotalBytes(), message: message{
			st: st, nonce: m.GetNonce(), assignment: m.GetAssignment(), record: m.GetSignature(), promotion: m.GetPromotion(),
		}}
		if limit := uint64(st.s.cfg.MaxContent); m.GetTotalBytes() > limit { //nolint:gosec // G115: New requires a positive limit.
			st.refuse(ctx, codeSize, false, fmt.Sprintf("the Revision's content of %d bytes is over this Node's limit of %d", m.GetTotalBytes(), limit))
			return nil
		}
	}
	snap := st.snapshot
	if snap == nil || !bytes.Equal(snap.nonce, m.GetNonce()) {
		return nil
	}
	have := uint64(len(snap.content))
	if m.GetOffset() != have || uint64(len(m.GetChunk())) > snap.total-have {
		st.refuse(ctx, codeDigest, true, fmt.Sprintf("a chunk of %d bytes at offset %d does not continue the %d of %d bytes received",
			len(m.GetChunk()), m.GetOffset(), have, snap.total))
		return nil
	}
	snap.content = append(snap.content, m.GetChunk()...)
	if uint64(len(snap.content)) == snap.total {
		st.snapshot = nil
		st.s.submit(&snap.message)
	}
	return nil
}

// refuse gives up the Snapshot being received.
func (st *stream) refuse(ctx context.Context, code string, transient bool, detail string) {
	m := &st.snapshot.message
	st.snapshot = nil
	st.s.reject(ctx, m, m.digest(), source.Outcome{Code: code, Transient: transient, Detail: detail})
}

// digest returns the digest a delivery's assignment claims, before anything
// verified it: a Nack names what it refuses.
func (m *message) digest() string {
	var a struct {
		Digest string `json:"digest"`
	}
	if m.trust != nil || json.Unmarshal(m.assignment.GetPayload(), &a) != nil || !signed.IsDigest(a.Digest) {
		return ""
	}
	return a.Digest
}

// deliveries is the worker: it takes the waiting messages one at a time, a
// TrustUpdate first, since what follows it is signed by the keys it brings.
func (s *Session) deliveries(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopped:
			return
		case <-s.work:
		}
		for ctx.Err() == nil && !s.stopping() && s.handleNext(ctx) {
			continue
		}
	}
}

// handleNext takes the next waiting message to its end, and reports whether
// there was one.
func (s *Session) handleNext(ctx context.Context) bool {
	m := s.takeMessage()
	switch {
	case m == nil:
		return false
	case m.trust != nil:
		s.trustUpdate(ctx, m)
	default:
		s.delivery(ctx, m)
	}
	return true
}

// takeMessage returns the next waiting message, nil without one.
func (s *Session) takeMessage() *message {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.trust
	if m != nil {
		s.trust = nil
		return m
	}
	m, s.config = s.config, nil
	return m
}

// trustUpdate verifies and applies a TrustUpdate and answers it.
func (s *Session) trustUpdate(ctx context.Context, m *message) {
	err := func() error {
		anchor, err := controlstream.Envelope(m.trust.GetAnchorSet())
		if err != nil {
			return fmt.Errorf("the anchor set: %w", err)
		}
		links, err := controlstream.Envelopes(m.trust.GetRootLinks())
		if err != nil {
			return fmt.Errorf("the root links: %w", err)
		}
		records, err := controlstream.Envelopes(m.trust.GetRetirementRecords())
		if err != nil {
			return fmt.Errorf("the retirement records: %w", err)
		}
		return s.cfg.Store.AcceptTrust(anchor, links, records)
	}()
	if err != nil {
		s.refused(ctx, m, err)
		return
	}
	s.log.InfoContext(ctx, "a TrustUpdate is accepted", catalog.KeyAnchorSetVersion, s.cfg.Store.Current().AnchorSet().Version.UTC().Format(time.RFC3339Nano))
	m.st.answer(ackMessage(&controlv1.Ack{Nonce: m.nonce}))
}

// delivery verifies a Snapshot or Delta and offers its Revision to the
// loader, whose answer follows.
func (s *Session) delivery(ctx context.Context, m *message) {
	start := s.clk.Now()
	d, err := s.accept(m)
	if err != nil {
		s.refused(ctx, m, err)
		return
	}
	if d.Promotion != nil {
		s.loader.Promote(d.Promoted, d.Promotion)
	}
	content, err := s.content(m)
	if err == nil && revision.Sum(content) != d.Digest {
		err = fmt.Errorf("its content hashes to %s", revision.Sum(content))
	}
	if err != nil {
		s.reject(ctx, m, d.Digest.String(), source.Outcome{Code: codeDigest, Transient: true, Detail: err.Error()})
		return
	}
	spent := s.clk.Since(start)
	s.offer(source.Load{
		Trigger: source.TriggerDelivery, Start: start, Spent: spent, Verified: true, Verify: spent,
		Delivery: &source.Delivery{
			Digest: d.Digest, Content: content, Assignment: d.Assignment, Record: d.Record,
			Done: func(o source.Outcome) { s.done(m, d.Assignment, o) },
		},
	})
}

// accept verifies the signed objects of a delivery and saves their
// sequences.
func (s *Session) accept(m *message) (enrollment.Delivery, error) {
	assignment, err := controlstream.Envelope(m.assignment)
	if err != nil {
		return enrollment.Delivery{}, fmt.Errorf("the assignment: %w", err)
	}
	record, err := controlstream.Envelope(m.record)
	if err != nil {
		return enrollment.Delivery{}, fmt.Errorf("the Revision record: %w", err)
	}
	if m.promotion == nil {
		return s.cfg.Store.Accept(assignment, record, nil)
	}
	promotion, err := controlstream.Envelope(m.promotion)
	if err != nil {
		return enrollment.Delivery{}, fmt.Errorf("the promotion: %w", err)
	}
	return s.cfg.Store.Accept(assignment, record, &promotion)
}

// content returns the canonical content of a delivery: a Snapshot's own, or
// the active Revision's with the changes of a Delta, which names the
// Revision it starts from. What a Delta adds is bounded by its message, and
// the pipeline refuses content that grew past the source size limit.
func (s *Session) content(m *message) ([]byte, error) {
	if m.delta == nil {
		return m.content, nil
	}
	active := s.loader.State().Active
	if have := wireDigest(active.Digest); have != m.delta.GetBaseDigest() {
		return nil, fmt.Errorf("the Delta starts from %q, the active Revision is %q", m.delta.GetBaseDigest(), have)
	}
	if len(m.delta.GetOps()) == 0 {
		return active.Content, nil // new signatures alone
	}
	ops := make([]delta.Op, len(m.delta.GetOps()))
	for i, op := range m.delta.GetOps() {
		ops[i] = delta.Op{Kind: op.GetKind(), Name: op.GetName()}
		switch c := op.GetChange().(type) {
		case *controlv1.DeltaOp_Replace:
			ops[i].Replace = append([]byte{}, c.Replace...) // never nil, which deletes
		case *controlv1.DeltaOp_Delete:
		default:
			return nil, fmt.Errorf("the change of %s %q is neither a replacement nor a deletion", op.GetKind(), op.GetName())
		}
	}
	content, err := delta.Apply(active.Content, ops)
	if err != nil {
		return nil, fmt.Errorf("the Delta does not apply: %w", err)
	}
	return content, nil
}

// refused answers a message whose signed objects the Store refused, and
// does what the refusal asks for beside the Nack: the Node enrolls again
// when its trust or Environment is out of date, and leaves a deployment a
// retirement record names.
func (s *Session) refused(ctx context.Context, m *message, err error) {
	switch {
	case errors.Is(err, enrollment.ErrNotHolder), errors.Is(err, nodedir.ErrReleased):
		return // the process drains: the one that took the lock answers
	case errors.Is(err, enrollment.ErrRetired):
		s.log.ErrorContext(ctx, "the Node leaves a Ruralz Control deployment that a retirement record names", catalog.KeyError, err.Error())
		m.st.fail(err)
		return
	}
	// A stale replica's older sequence or anchor set says nothing about the
	// newer one.
	transient := errors.Is(err, enrollment.ErrFenced) || errors.Is(err, enrollment.ErrStale)
	var coded *errcode.Error
	detail := err.Error()
	if errors.As(err, &coded) && coded.Err != nil {
		detail = coded.Err.Error()
	}
	s.reject(ctx, m, m.digest(), source.Outcome{Code: enrollment.CodeRefused, Transient: transient, Detail: detail})
	if errors.Is(err, enrollment.ErrChain) || errors.Is(err, enrollment.ErrEnvironment) {
		s.enroll(wantIdentity)
	}
}

// reject logs and answers a message the Session itself refuses.
func (s *Session) reject(ctx context.Context, m *message, digest string, o source.Outcome) {
	if m.trust != nil {
		s.log.WarnContext(ctx, "a TrustUpdate is refused", catalog.KeyCode, o.Code, catalog.KeyDigest, digest, catalog.KeyReason, firstLine(o.Detail))
	} else {
		s.log.WarnContext(ctx, "a delivery of Ruralz Control is refused", catalog.KeyCode, o.Code, catalog.KeyDigest, digest, catalog.KeyReason, firstLine(o.Detail))
	}
	s.nack(m, digest, o)
}

// firstLine returns the first line of a detail, for a record.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// done answers a delivery the loader took: active, or rejected. A delivery
// that is neither, because the Node stopped or a newer one took its place,
// is not answered. It runs under the loader's lock.
func (s *Session) done(m *message, a signed.Assignment, o source.Outcome) {
	switch {
	case o.Active:
		s.mu.Lock()
		s.failed = failure{}
		s.mu.Unlock()
		m.st.answer(ackMessage(&controlv1.Ack{
			Nonce: m.nonce, Digest: a.Digest, StoreEpoch: controlstream.Timestamp(nanos(a.StoreEpoch)), AssignmentSeq: a.AssignmentSeq,
		}))
	case o.Code != "":
		s.nack(m, a.Digest, o)
	}
}

// nack answers a rejected message. A content mismatch and a fault of the
// release count as transient until the same Revision fails with the same
// code again, which shows that this Node reproduces them.
func (s *Session) nack(m *message, digest string, o source.Outcome) {
	if o.Code == codeDigest || o.Code == codeFault {
		f := failure{digest: digest, code: o.Code}
		s.mu.Lock()
		o.Transient = s.failed != f
		s.failed = f
		s.mu.Unlock()
	}
	class := controlv1.NackClass_NACK_CLASS_DETERMINISTIC
	if o.Transient {
		class = controlv1.NackClass_NACK_CLASS_TRANSIENT
	}
	m.st.answer(nackMessage(&controlv1.Nack{
		Nonce: m.nonce, Digest: digest, Code: o.Code, Class: class, Detail: controlstream.TruncateDetail(o.Detail),
		SignatureFailed: o.SignatureFailed,
	}))
}

// ackMessage and nackMessage return the envelope of an answer.
func ackMessage(a *controlv1.Ack) *controlv1.StreamRequest {
	return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: a}}
}

func nackMessage(n *controlv1.Nack) *controlv1.StreamRequest {
	return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Nack{Nack: n}}
}
