// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/revocation"
)

// errCap reports a feed at its entry cap.
var errCap = errors.New("the revocation entry cap is reached")

// Create adds the entry an operator asks for to a Cluster's feed, signed at
// the next sequence, and returns it; false when an entry that lasts as long
// already revokes the credential, which is then the one returned. The item
// is in the form package revocation documents, where a subject item may
// leave out its cut-off, the present time by default. A token's exp is
// capped at the maximum token lifetime. An entry whose credential has one
// that ends earlier takes its place, and a cut-off takes that of the
// subject's jwt entries it outdates, so either is accepted at the cap.
//
// It fails with access.ErrNotFound for a Cluster that does not exist,
// RZ-CP-025 for an invalid item, RZ-CP-022 at the cap, which is audited,
// RZ-CP-014 without a signing key and RZ-CP-020 when the feed cannot be
// read.
func (s *Service) Create(ctx context.Context, who access.Who, cluster string, item json.RawMessage, reason string) (Entry, bool, error) {
	i, err := s.parse(item, reason)
	if err != nil {
		return Entry{}, false, err
	}
	if _, ok, err := s.Environment(cluster); err != nil {
		return Entry{}, false, err
	} else if !ok {
		return Entry{}, false, fmt.Errorf("%w: cluster %s", access.ErrNotFound, cluster)
	}
	var seq uint64
	var created bool
	err = s.update(ctx, cluster, func(ctx context.Context, d *draft) error {
		seq, created, err = d.revoke(ctx, who, i, reason)
		return err
	})
	if errors.Is(err, errCap) {
		return Entry{}, false, s.refuse(ctx, who, cluster, i, reason)
	}
	if err != nil {
		return Entry{}, false, err
	}
	e, err := s.Get(entryID(cluster, seq))
	return e, created, err
}

// refuse commits the audit entry of an entry refused at the cap and returns
// RZ-CP-022.
func (s *Service) refuse(ctx context.Context, who access.Who, cluster string, i revocation.Item, reason string) error {
	b, err := audit.Entry{
		Time: s.o.Clock.Now(), Actor: who.Actor, Role: who.Role, Action: audit.ActionCredentialRevoked,
		Target: describe(cluster, 0, "refused at the entry cap", i, reason), Source: who.Source, Result: audit.ResultFailure,
	}.Encode()
	if err == nil {
		_, err = s.o.Store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{b}}}})
	}
	if err != nil {
		return err
	}
	return errcode.Errorf(CodeCap, "%w: Cluster %s takes %d entries, %d of them only for revoked IdP keys", errCap, cluster, s.limit, s.reserved)
}

// parse reads the item an operator sent, and fills and caps its times.
func (s *Service) parse(b json.RawMessage, reason string) (revocation.Item, error) {
	if strings.TrimSpace(reason) == "" || len(reason) > MaxReason || !utf8.ValidString(reason) {
		return revocation.Item{}, errcode.Errorf(access.CodeInvalid, "reason is required, at most %d bytes of UTF-8", MaxReason)
	}
	i, err := revocation.DecodeItem(b)
	if err != nil {
		return revocation.Item{}, errcode.Wrap(access.CodeInvalid, err)
	}
	if i.Type.Housekeeping() {
		return revocation.Item{}, errcode.Errorf(access.CodeInvalid, "only Ruralz Control writes an item of type %s", i.Type)
	}
	now := s.o.Clock.Now().UTC()
	if i.Type == revocation.TypeSubject && i.CutOff.IsZero() {
		i.CutOff = now
	}
	if i, err = i.Normal(); err == nil {
		err = i.Validate()
	}
	if err != nil {
		return revocation.Item{}, errcode.Wrap(access.CodeInvalid, err)
	}
	if i.Type == revocation.TypeSubject && i.CutOff.After(now.Add(revocation.ClockSkew)) {
		return revocation.Item{}, errcode.Errorf(access.CodeInvalid, "cutOff %s lies ahead: it is the present time at the latest", i.CutOff.UTC().Format(time.RFC3339))
	}
	if t := i.Expires(); !t.IsZero() && !t.After(now) {
		return revocation.Item{}, errcode.Errorf(access.CodeInvalid, "the item revokes nothing: what it refuses expired by %s", t.UTC().Format(time.RFC3339))
	}
	if last := now.Add(revocation.MaxTokenLifetime); i.Type == revocation.TypeJWT && i.Exp.After(last) {
		i.Exp = last
	}
	return i, nil
}

// revoke adds an entry unless one that lasts as long revokes the credential
// already; it returns the sequence of the entry that does, or errCap.
func (d *draft) revoke(ctx context.Context, who access.Who, i revocation.Item, reason string) (seq uint64, created bool, err error) {
	var gone []int
	if d.f != nil {
		now := d.at.UnixNano()
		if at, ok := d.f.match(credentialOf(i), now); ok {
			if held := d.f.recs[at]; held.expires == 0 || i.Expires().UnixNano() <= held.expires {
				return held.seq, false, nil
			}
			gone = append(gone, at)
		}
		gone = append(gone, d.f.outdatedBy(i, now)...)
		slices.Sort(gone)
	}
	if !d.room(i.Type, len(gone)) {
		return 0, false, errCap
	}
	if seq, err = d.append(ctx, i, reason, who.Actor); err != nil {
		return 0, false, err
	}
	for _, r := range spans(gone) {
		// What does not fit is left to the next collection.
		if d.full() {
			break
		}
		if _, err := d.cover(ctx, r); err != nil {
			return 0, false, err
		}
	}
	return seq, true, d.audit(who, audit.ActionCredentialRevoked, describe(d.head.Cluster, seq, "added", i, reason))
}

// room reports whether the feed takes one more entry of a type when gone of
// the others leave it: key entries up to the cap, and others up to what is
// not kept for key entries.
func (d *draft) room(t revocation.Type, gone int) bool {
	live := d.live - gone
	if t == revocation.TypeKey {
		return live < d.s.limit
	}
	return live-d.keys+max(d.keys, d.s.reserved) < d.s.limit
}

// outdatedBy returns the positions of the jwt entries that a subject item
// makes superfluous: their tokens are the subject's, and were issued before
// its cut-off.
func (f *feed) outdatedBy(i revocation.Item, now int64) []int {
	if i.Type != revocation.TypeSubject {
		return nil
	}
	var out []int
	subject := credentialOf(i)
	for at := range f.recs {
		if r := &f.recs[at]; r.subject == subject && r.live(now) && r.outdated(i.CutOff.UnixNano()) {
			out = append(out, at)
		}
	}
	return out
}

// Remove ends a key entry for an operator who knows that the key is no
// danger: a removed item tells every Node. It fails with access.ErrNotFound
// for an entry that does not exist, and with RZ-CP-025 for one of another
// type, which expires or is collected.
func (s *Service) Remove(ctx context.Context, who access.Who, id string) error {
	notFound := fmt.Errorf("%w: revocation entry %s", access.ErrNotFound, id)
	cluster, seq, ok := splitID(id)
	if !ok {
		return notFound
	}
	if f, err := s.feedOf(cluster); err != nil {
		return err
	} else if f == nil {
		return notFound
	}
	return s.update(ctx, cluster, func(ctx context.Context, d *draft) error {
		at, ok := d.f.find(seq)
		if !ok || d.f.recs[at].typ.Housekeeping() {
			return notFound
		}
		if t := d.f.recs[at].typ; t != revocation.TypeKey {
			return errcode.Errorf(access.CodeInvalid, "revocation entry %s is of type %s: only a key entry is removed, every other one expires or is collected", id, t)
		}
		return d.end(ctx, who, at, "removed")
	})
}

// end ends an entry that would not end by itself: a removed item at the
// next sequence tells the Nodes that hold it.
func (d *draft) end(ctx context.Context, who access.Who, at int, how string) error {
	seq := d.f.recs[at].seq
	if _, err := d.append(ctx, revocation.Item{Type: revocation.TypeRemoved, Sequence: seq}, "", who.Actor); err != nil {
		return err
	}
	if _, err := d.cover(ctx, span{first: at, last: at}); err != nil {
		return err
	}
	return d.audit(who, audit.ActionCredentialRevoked, describe(d.head.Cluster, seq, how, d.f.item(at), ""))
}

// describe is an entry in the audit log and in a log line: its ID, what
// happened to it, the credential it revokes and why. None of it is a
// secret: an API key is named by its digest. Sequence zero stands for an
// entry that never came to be.
func describe(cluster string, seq uint64, how string, i revocation.Item, reason string) string {
	id := entryID(cluster, seq)
	if seq == 0 {
		id = "of Cluster " + cluster
	}
	out := fmt.Sprintf("revocation entry %s %s: %s", id, how, nameOf(i))
	if reason != "" {
		out += "; reason: " + reason
	}
	return out
}

// nameOf names an item's credential.
func nameOf(i revocation.Item) string {
	switch i.Type {
	case revocation.TypeJWT:
		return fmt.Sprintf("jwt %q of issuer %q", i.JTI, i.Issuer)
	case revocation.TypeSubject:
		return fmt.Sprintf("tokens of subject %q of issuer %q issued before %s", i.Subject, i.Issuer, i.CutOff.UTC().Format(time.RFC3339))
	case revocation.TypeKey:
		return fmt.Sprintf("key %q of issuer %q", i.KID, i.Issuer)
	case revocation.TypeAPIKey:
		return "API key " + i.Hash
	case revocation.TypeBasic:
		return fmt.Sprintf("user %q", i.Username)
	case revocation.TypeCertificate:
		return fmt.Sprintf("certificate %s of issuer %q", i.Serial, i.Issuer)
	default:
		return string(i.Type)
	}
}
