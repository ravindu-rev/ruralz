// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// revocation is a RevocationUpdate and the stream it arrived on.
type revocation struct {
	st *stream
	m  *controlv1.RevocationUpdate
}

// takeRevocations queues a RevocationUpdate, which has its own window of
// one beside the configuration message: a Snapshot being compiled never
// delays it. A peer that sends more than the queue holds without an answer
// breaks the protocol, and dropping one would lose entries, so the stream
// ends and the next Hello asks for what is missing.
func (st *stream) takeRevocations(m *controlv1.RevocationUpdate) error {
	if st.s.cfg.Revocations == nil {
		return nil
	}
	if n := len(m.GetNonce()); n != controlstream.NonceBytes {
		return fmt.Errorf("%w: a nonce of %d bytes", controlstream.ErrMalformed, n)
	}
	select {
	case st.s.revoked <- &revocation{st: st, m: m}:
		return nil
	default:
		return errors.New("more revocation updates than answers came")
	}
}

// revocations applies the revocation updates in the order they arrived.
func (s *Session) revocations(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopped:
			return
		case r := <-s.revoked:
			if err := s.revoke(ctx, r); err != nil {
				s.log.WarnContext(ctx, "a RevocationUpdate is not acknowledged", catalog.KeyError, err.Error())
			}
		}
	}
}

// revoke applies one update and acknowledges it with the Node's own
// signature over the nonce and the sequence of the mark, so no replica or
// relay can answer for the Node. An update the Node cannot take has no
// answer, and Ruralz Control sends it again.
func (s *Session) revoke(ctx context.Context, r *revocation) error {
	entries, err := controlstream.Envelopes(r.m.GetEntries())
	if err != nil {
		return fmt.Errorf("the entries: %w", err)
	}
	env, err := controlstream.Envelope(r.m.GetHighWaterMark())
	if err != nil {
		return fmt.Errorf("the high-water mark: %w", err)
	}
	keys := s.cfg.Store.Current().Keys()
	var mark signed.HighWaterMark
	if err := signed.Open(env, keys, &mark); err != nil {
		return fmt.Errorf("the high-water mark: %w", err)
	}
	if mark.Cluster != r.st.id.Cluster {
		return fmt.Errorf("the high-water mark: it is of the Cluster %s", mark.Cluster)
	}
	if err := s.cfg.Revocations.Apply(entries, env, keys); err != nil {
		return err
	}
	ack, err := r.st.id.SignRevocationAck(ctx, r.m.GetNonce(), mark.Sequence)
	if err != nil {
		return err
	}
	r.st.answer(ackMessage(&controlv1.Ack{Nonce: r.m.GetNonce(), Signature: controlstream.Signed(ack)}))
	return nil
}

// revocationSeq returns the highest revocation sequence the Node holds.
func (s *Session) revocationSeq() uint64 {
	if s.cfg.Revocations == nil {
		return 0
	}
	return s.cfg.Revocations.Sequence()
}

// servedKeys returns the revoked IdP keys a Heartbeat names, as many as
// leave it within the message limit.
func (s *Session) servedKeys() []*controlv1.ServedKey {
	if s.cfg.Revocations == nil {
		return nil
	}
	var out []*controlv1.ServedKey
	size := 0
	for issuer, kid := range s.cfg.Revocations.RevokedKeysServed() {
		if size += len(issuer) + len(kid) + 16; size > maxServedKeyBytes {
			break
		}
		out = append(out, &controlv1.ServedKey{Issuer: issuer, Kid: kid})
	}
	return out
}
