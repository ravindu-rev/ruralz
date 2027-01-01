// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"context"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// CodeBackup is RZ-CP-015: a backup or restore failed.
const CodeBackup = "RZ-CP-015"

// bucketBackups holds the recorded backups by ID, kept as long as the
// audit log keeps entries.
const bucketBackups = "backups"

// Record is one completed backup, as GET /api/v1/backup lists it.
type Record struct {
	ID         string      `json:"id"`
	Index      uint64      `json:"index"`
	At         time.Time   `json:"at"`
	StoreEpoch signed.Time `json:"storeEpoch"`
	// Digest is the header digest the manifest signs.
	Digest     string   `json:"digest"`
	Size       int64    `json:"size"`
	Recipients []string `json:"recipients"`
	By         string   `json:"by,omitempty"`
}

// Store is what the service needs of the Control Store.
type Store interface {
	OpenBackup() (controlstore.BackupSource, error)
	View(fn func(controlstore.View)) error
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
}

// ServiceOptions configure a Service.
type ServiceOptions struct {
	Store Store
	// Signer returns the active online key's signer.
	Signer func() (signed.Signer, error)
	// Recipients returns the keys backup.recipientFiles[] names now.
	Recipients func() ([]Recipient, error)
	// Clock times backups and lists; nil is clock.Real().
	Clock clock.Clock
}

// Service takes backups and Node revocation lists on the leader.
type Service struct {
	o ServiceOptions
}

// NewService returns a Service.
func NewService(o ServiceOptions) *Service {
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	return &Service{o: o}
}

// Pending is a backup ready to stream: its state taken, its header built
// and its data key sealed to every recipient.
type Pending struct {
	s       *Service
	src     controlstore.BackupSource
	signer  signed.Signer
	header  Header
	head    []byte
	digest  [sha256.Size]byte
	dataKey []byte
}

// Open takes a backup's state and checks what streaming it needs before
// a byte is sent: recipients, the accepted anchor set listing the active
// online key, the trust root's chain and the server CA. Its failures
// are RZ-CP-015, or RZ-CP-014 without a usable online key.
func (s *Service) Open() (*Pending, error) {
	recipients, err := s.o.Recipients()
	if err != nil {
		return nil, errcode.Wrap(CodeBackup, err)
	}
	if len(recipients) == 0 {
		return nil, errcode.Errorf(CodeBackup, "backup.recipientFiles names no public key to encrypt a backup to")
	}
	signer, err := s.o.Signer()
	if err != nil {
		return nil, err
	}
	signerID, err := signed.KeyID(signer.Public())
	if err != nil {
		return nil, errcode.Errorf(keys.CodeKeyUnavailable, "the online key: %v", err)
	}
	src, err := s.o.Store.OpenBackup()
	if err != nil {
		return nil, err
	}
	p, err := s.pending(src, recipients, signer, signerID)
	if err != nil {
		src.Close()
		return nil, err
	}
	return p, nil
}

// pending builds a backup's header from its state.
func (s *Service) pending(src controlstore.BackupSource, recipients []Recipient, signer signed.Signer, signerID string) (*Pending, error) {
	info := src.Info()
	var accepted controlstore.AnchorSet
	var hasSet bool
	var chain signed.RootChain
	var hasChain bool
	var serverCA string
	var readErr error
	src.View(func(v controlstore.View) {
		accepted, hasSet = v.AnchorSet()
		if chain, hasChain, readErr = keys.RootChainOf(v); readErr != nil {
			return
		}
		ca, err := pki.CAOf(v, pki.KindServer)
		if err != nil {
			readErr = err
			return
		}
		serverCA = pki.Fingerprint(ca)
	})
	switch {
	case readErr != nil:
		return nil, errcode.Wrap(CodeBackup, readErr)
	case !hasSet || !hasChain:
		return nil, errcode.Errorf(keys.CodeKeyUnavailable, "no anchor set is accepted yet, so no online key may sign a backup")
	}
	env, err := signed.ParseEnvelope(accepted.Signed)
	if err != nil {
		return nil, errcode.Wrap(CodeBackup, fmt.Errorf("the accepted anchor set: %w", err))
	}
	set, err := chain.OpenAnchorSet(env)
	if err != nil {
		return nil, errcode.Wrap(CodeBackup, fmt.Errorf("the accepted anchor set: %w", err))
	}
	setKeys, err := set.Keys()
	if err != nil {
		return nil, errcode.Wrap(CodeBackup, err)
	}
	if _, ok := setKeys[signerID]; !ok {
		return nil, errcode.Errorf(keys.CodeKeyUnavailable, "the active online key %s is not in the backed-up anchor set", signerID)
	}
	now := s.o.Clock.Now().UTC()
	id, err := ulid.New(now, rand.Reader)
	if err != nil {
		return nil, err
	}
	dataKey := make([]byte, dataKeySize)
	if _, err := io.ReadFull(rand.Reader, dataKey); err != nil {
		return nil, err
	}
	kdf, aead := suite()
	entries := make([]RecipientEntry, 0, len(recipients))
	for _, r := range recipients {
		enc, sender, err := hpke.NewSender(r.pub, kdf, aead, []byte(hpkeInfo))
		if err != nil {
			return nil, errcode.Wrap(CodeBackup, fmt.Errorf("seal the data key to %s: %w", r.KeyID, err))
		}
		sealed, err := sender.Seal(nil, dataKey)
		if err != nil {
			return nil, errcode.Wrap(CodeBackup, fmt.Errorf("seal the data key to %s: %w", r.KeyID, err))
		}
		entries = append(entries, RecipientEntry{KeyID: r.KeyID, KEM: r.kem, Enc: enc, SealedKey: sealed})
	}
	h := Header{
		Format: Format, ID: id.String(), Created: now, Index: info.Index, Version: info.Version.String(), BinaryVersion: info.BinaryVersion,
		StoreEpoch: set.StoreEpoch, ServerCAFingerprint: serverCA, AnchorSet: env, RootChain: chain, Recipients: entries,
	}
	if set.ServerCAFingerprint != serverCA {
		return nil, errcode.Errorf(CodeBackup, "the accepted anchor set names server CA %s, not this deployment's %s", set.ServerCAFingerprint, serverCA)
	}
	head, err := encodeHeader(h)
	if err != nil {
		return nil, errcode.Wrap(CodeBackup, err)
	}
	return &Pending{s: s, src: src, signer: signer, header: h, head: head, digest: sha256.Sum256(head), dataKey: dataKey}, nil
}

// Header returns the backup's header.
func (p *Pending) Header() Header { return p.header }

// Close releases the backup's state.
func (p *Pending) Close() { p.src.Close() }

// Result is a streamed backup.
type Result struct {
	Record Record
	// Manifest is the trailer's Signed manifest.
	Manifest signed.Envelope
}

// uncoded returns the cause of a Control Store failure that carries this
// package's code, so an error names RZ-CP-015 once.
func uncoded(err error) error {
	var e *controlstore.Error
	if errors.As(err, &e) && e.Code() == CodeBackup && e.Unwrap() != nil {
		return e.Unwrap()
	}
	return err
}

// countingWriter counts what it writes.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// Stream writes the backup to w: the header, the encrypted stream and,
// once the Control Store recorded the backup with entry, its audit entry,
// in one entry, the signed trailer. A backup whose record fails has no
// trailer, so no unaudited backup restores. by names who took it.
func (p *Pending) Stream(ctx context.Context, w io.Writer, by string, entry func(Record) ([]byte, error)) (Result, error) {
	cw := &countingWriter{w: w}
	fail := func(err error) (Result, error) {
		return Result{}, errcode.Wrap(CodeBackup, fmt.Errorf("backup %s: %w", p.header.ID, uncoded(err)))
	}
	if _, err := cw.Write(p.head); err != nil {
		return fail(err)
	}
	seal, err := newSealer(cw, p.dataKey, p.digest[:])
	if err != nil {
		return fail(err)
	}
	if err := p.src.WriteTo(ctx, seal); err != nil {
		return fail(err)
	}
	if err := seal.Close(); err != nil {
		return fail(err)
	}
	manifest := signed.BackupManifest{HeaderDigest: digestText(p.digest[:]), PlaintextDigest: seal.plaintextDigest(), Index: p.header.Index, StoreEpoch: p.header.StoreEpoch}
	env, err := signed.Sign(ctx, p.signer, manifest)
	if err != nil {
		return Result{}, errcode.Wrap(keys.CodeKeyUnavailable, fmt.Errorf("sign backup %s: %w", p.header.ID, err))
	}
	trailer, err := encodeTrailer(env)
	if err != nil {
		return fail(err)
	}
	rec := Record{
		ID: p.header.ID, Index: p.header.Index, At: p.s.o.Clock.Now().UTC(), StoreEpoch: p.header.StoreEpoch,
		Digest: manifest.HeaderDigest, Size: cw.n + int64(len(trailer)), By: by,
	}
	for _, r := range p.header.Recipients {
		rec.Recipients = append(rec.Recipients, r.KeyID)
	}
	if err := p.s.record(ctx, rec, entry); err != nil {
		return fail(err)
	}
	if _, err := cw.Write(trailer); err != nil {
		return fail(err)
	}
	return Result{Record: rec, Manifest: env}, nil
}

// record commits a completed backup: the Control Store's backup record,
// the listed record and the audit entry, in one entry.
func (s *Service) record(ctx context.Context, rec Record, entry func(Record) ([]byte, error)) error {
	e, err := entry(rec)
	if err != nil {
		return err
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	ops := []controlstore.Op{
		controlstore.RecordBackup{Backup: controlstore.BackupRecord{ID: rec.ID, Index: rec.Index, At: rec.At}},
		controlstore.Put{Bucket: bucketBackups, Key: rec.ID, Value: b, Cond: controlstore.Cond{Absent: true}},
		controlstore.AppendAudit{Entries: [][]byte{e}},
	}
	if _, err := s.o.Store.Propose(ctx, controlstore.Proposal{Ops: ops}); err != nil {
		return fmt.Errorf("record: %w", err)
	}
	return nil
}

// List returns the recorded backups, newest first: by descending ID, a
// ULID, which REST API cursors follow.
func (s *Service) List() ([]Record, error) {
	var out []Record
	var decodeErr error
	if err := s.o.Store.View(func(v controlstore.View) {
		v.Records(bucketBackups, "", func(r controlstore.Record) bool {
			var rec Record
			if err := json.Unmarshal(r.Value, &rec); err != nil {
				decodeErr = fmt.Errorf("backup record %s: %w", r.Key, err)
				return false
			}
			out = append(out, rec)
			return true
		})
	}); err != nil {
		return nil, err
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	slices.SortFunc(out, func(a, b Record) int { return strings.Compare(b.ID, a.ID) })
	return out, nil
}

// Sweep deletes the backup records older than retention, as the audit log
// keeps its entries that long, and returns how many.
func (s *Service) Sweep(ctx context.Context, retention time.Duration) (int, error) {
	cutoff := s.o.Clock.Now().Add(-retention)
	var ops []controlstore.Op
	if err := s.o.Store.View(func(v controlstore.View) {
		v.Records(bucketBackups, "", func(r controlstore.Record) bool {
			var rec Record
			if json.Unmarshal(r.Value, &rec) == nil && rec.At.Before(cutoff) {
				ops = append(ops, controlstore.Delete{Bucket: bucketBackups, Key: r.Key, Cond: controlstore.Cond{Index: r.ModifyIndex}})
			}
			return true
		})
	}); err != nil {
		return 0, err
	}
	n := 0
	for batch := range slices.Chunk(ops, controlstore.MaxSweepOps) {
		_, err := s.o.Store.Propose(ctx, controlstore.Proposal{Ops: batch})
		if errors.Is(err, controlstore.ErrRejected) {
			// A record changed since the view; the next sweep takes it.
			continue
		}
		if err != nil {
			return n, err
		}
		n += len(batch)
	}
	return n, nil
}

// RevocationList signs the Node revocation list at the applied index,
// commits its audit entry from entry, and returns the Signed list.
func (s *Service) RevocationList(ctx context.Context, entry func(signed.RevocationList) ([]byte, error)) (signed.Envelope, signed.RevocationList, error) {
	signer, err := s.o.Signer()
	if err != nil {
		return signed.Envelope{}, signed.RevocationList{}, err
	}
	var list signed.RevocationList
	var decodeErr error
	if err := s.o.Store.View(func(v controlstore.View) {
		list.Index, list.StoreEpoch = v.Index(), signed.TimeOf(v.Epoch())
		list, decodeErr = revocationsOf(v, list)
	}); err != nil {
		return signed.Envelope{}, signed.RevocationList{}, err
	}
	if decodeErr != nil {
		return signed.Envelope{}, signed.RevocationList{}, errcode.Wrap(CodeBackup, decodeErr)
	}
	if err := list.Validate(); err != nil {
		return signed.Envelope{}, signed.RevocationList{}, errcode.Wrap(CodeBackup, fmt.Errorf("the Node revocation list: %w", err))
	}
	env, err := signed.Sign(ctx, signer, list)
	if errors.Is(err, signed.ErrContent) {
		// The list, not the key: more than a Signed object holds.
		return signed.Envelope{}, signed.RevocationList{}, errcode.Wrap(CodeBackup, fmt.Errorf("the Node revocation list: %w", err))
	}
	if err != nil {
		return signed.Envelope{}, signed.RevocationList{}, errcode.Wrap(keys.CodeKeyUnavailable, fmt.Errorf("sign the Node revocation list: %w", err))
	}
	e, err := entry(list)
	if err != nil {
		return signed.Envelope{}, signed.RevocationList{}, err
	}
	if _, err := s.o.Store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{e}}}}); err != nil {
		return signed.Envelope{}, signed.RevocationList{}, err
	}
	return env, list, nil
}

// revocationsOf fills a list's revoked node.ids and serials from the
// fleet's Node records, sorted and each once.
func revocationsOf(v controlstore.View, list signed.RevocationList) (signed.RevocationList, error) {
	nodes, err := fleet.List[fleet.Node](v, fleet.BucketNodes, "")
	if err != nil {
		return list, err
	}
	ids := map[string]bool{}
	serials := map[string]bool{}
	for _, n := range nodes {
		if n.RevokedAt.IsZero() {
			continue
		}
		ids[n.ID] = true
		for _, sn := range n.Serials {
			serials[sn] = true
		}
	}
	list.NodeIDs = sortedKeys(ids)
	list.Serials = sortedKeys(serials)
	return list, nil
}

// sortedKeys returns a set's members sorted, never nil.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
