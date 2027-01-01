// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Errors of a Store.
var (
	// ErrConfig reports an unusable Config.
	ErrConfig = errors.New("enrollment: invalid configuration")
	// ErrNotHolder reports a change without the data directory lock: only
	// the lock holder writes identity/.
	ErrNotHolder = errors.New("enrollment: the process does not hold the data directory lock")
	// ErrNoIdentity reports a use of the identity before Enrollment.
	ErrNoIdentity = errors.New("enrollment: the Node holds no identity")
)

// Config configures a Store.
type Config struct {
	// Dir is the data directory; required.
	Dir *nodedir.Dir
	// Lock returns the data directory lock while the process holds it, nil
	// otherwise; required.
	Lock func() *nodedir.Lock
	// Changed is called after each change with the identity before, nil
	// without one, and the one now: the Node renames itself in its
	// telemetry and holder.json, and its Plugin trust policy follows the
	// anchor set. It runs under the Store's write lock and must not change
	// the Store. nil calls nothing.
	Changed func(before, now *Identity)
	// Clock dates what the Node accepts; nil means clock.Real().
	Clock clock.Clock
	// Logger receives the Store's records; nil discards them.
	Logger *slog.Logger
}

// Store holds a Control-mode Node's identity and keeps
// ${RURALZ_DATA_DIR}/identity/ equal to it. Its methods are safe for
// concurrent use.
type Store struct {
	dir     *nodedir.Dir
	lock    func() *nodedir.Lock
	changed func(before, now *Identity)
	clk     clock.Clock
	log     *slog.Logger

	cur atomic.Pointer[Identity]

	mu sync.Mutex // serializes changes and guards what follows
	// unsaved is set while the last change is not on disk (Flush).
	unsaved bool
	// lastDelivery and lastPromotion are what the Node accepted last: the
	// same signed objects again keep the time they were first accepted.
	lastDelivery  *lkg.Record
	lastPromotion *lkg.PromotionRecord
}

// NewStore returns a Store and reads the identity the data directory holds
// (Load).
func NewStore(cfg Config) (*Store, error) {
	if cfg.Dir == nil || cfg.Lock == nil {
		return nil, fmt.Errorf("%w: Dir and Lock are required", ErrConfig)
	}
	s := &Store{dir: cfg.Dir, lock: cfg.Lock, changed: cfg.Changed, clk: cfg.Clock, log: cfg.Logger}
	if s.clk == nil {
		s.clk = clock.Real()
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s, s.Load()
}

// Load reads identity.json again: at start, and once a process takes the
// data directory lock, since the holder before it may have changed the
// file. A missing file is no identity. One that is damaged is logged and
// counts as none, so the Node enrolls again. The lock holder also repairs
// identity/node-id, which a crash during a re-enrollment left behind.
func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.dir.ReadFile(nodedir.IdentityFile, maxIdentityBytes)
	if errors.Is(err, fs.ErrNotExist) {
		s.set(nil)
		return nil
	}
	if err != nil {
		return fmt.Errorf("enrollment: read the identity: %w", err)
	}
	id, err := decode(b)
	if err != nil {
		s.log.Error("the Node identity is unusable; the Node enrolls again", catalog.KeyError, err.Error())
		s.set(nil)
		return nil
	}
	if lk := s.lock(); lk != nil {
		if err := s.nameNode(lk, id.NodeID); err != nil {
			return err
		}
	}
	s.set(id)
	return nil
}

// nameNode makes identity/node-id hold id.
func (s *Store) nameNode(lk *nodedir.Lock, id ulid.ULID) error {
	if have, err := s.dir.NodeID(func() (ulid.ULID, error) { return id, nil }); err == nil && have == id {
		return nil
	}
	if err := lk.ReplaceNodeID(id); err != nil {
		return fmt.Errorf("enrollment: write node.id: %w", err)
	}
	return nil
}

// set publishes id; the caller holds mu.
func (s *Store) set(id *Identity) {
	s.unsaved = false
	before := s.cur.Swap(id)
	if s.changed != nil && before != id {
		s.changed(before, id)
	}
}

// Current returns the identity, nil before Enrollment.
func (s *Store) Current() *Identity { return s.cur.Load() }

// apply saves id and publishes it; the caller holds mu. A disk that takes
// no write changes nothing about the identity the process runs with:
// refusing a certificate the one-time token paid for, or the removal of a
// stolen key, would not make the disk writable. The Node uses the change,
// logs the failure and writes it again with Flush. Only a process that
// does not hold the lock is refused.
func (s *Store) apply(id *Identity) error {
	err := s.write(id)
	if errors.Is(err, ErrNotHolder) || errors.Is(err, nodedir.ErrReleased) {
		return err
	}
	s.set(id)
	if err != nil {
		s.unsaved = true
		s.log.Error("the Node identity could not be saved; it is written again with the next heartbeat", catalog.KeyError, err.Error())
	}
	return nil
}

// write writes identity.json, then identity/node-id.
func (s *Store) write(id *Identity) error {
	lk := s.lock()
	if lk == nil {
		return ErrNotHolder
	}
	b, err := id.encode()
	if err != nil {
		return err
	}
	if len(b) > maxIdentityBytes {
		return fmt.Errorf("enrollment: an identity of %d bytes is over the limit of %d", len(b), maxIdentityBytes)
	}
	if err := lk.WriteFile(nodedir.IdentityFile, b); err != nil {
		return fmt.Errorf("enrollment: write the identity: %w", err)
	}
	return s.nameNode(lk, id.NodeID)
}

// Flush writes an identity that could not be saved again; the session
// calls it with every heartbeat.
func (s *Store) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.unsaved {
		return
	}
	if err := s.write(s.Current()); err != nil {
		s.log.Debug("the Node identity could still not be saved", catalog.KeyError, err.Error())
		return
	}
	s.unsaved = false
	s.log.Info("the Node identity is saved")
}

// ServerCAs returns the fingerprint of the 8091 server CA a dial trusts,
// none before Enrollment (controlstream.ClientOptions.ServerCAs).
func (s *Store) ServerCAs() []string {
	if id := s.Current(); id != nil {
		return []string{id.ServerCA()}
	}
	return nil
}

// Cluster returns the Cluster that the Node is enrolled in, which the certificate
// of a regional relay has to name, "" before Enrollment
// (controlstream.ClientOptions.Cluster).
func (s *Store) Cluster() string {
	if id := s.Current(); id != nil {
		return id.Cluster
	}
	return ""
}

// Certificate returns the Node's client certificate for a dial
// (controlstream.ClientOptions.Certificate). An expired one is not
// presented: a server ends that handshake, while it answers a Node without
// a certificate RZ-CP-003, on which the Node enrolls again.
func (s *Store) Certificate() (*tls.Certificate, error) {
	id := s.Current()
	if id == nil || id.Expired(s.clk.Now()) {
		return &tls.Certificate{}, nil
	}
	return id.Certificate(), nil
}

// newKey generates an ECDSA P-256 key pair; private keys never leave the
// Node.
func newKey() (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("enrollment: generate a key pair: %w", err)
	}
	return key, nil
}

// Renewal is a certificate renewal in progress: a new key pair, whose
// request Ruralz Control signs.
type Renewal struct {
	key *ecdsa.PrivateKey
	// Request is the PKCS #10 request, DER.
	Request []byte
}

// NewRenewal generates the key pair and request of a renewal.
func (s *Store) NewRenewal() (*Renewal, error) {
	if s.Current() == nil {
		return nil, ErrNoIdentity
	}
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	csr, err := nodecert.Request(key)
	if err != nil {
		return nil, fmt.Errorf("enrollment: %w", err)
	}
	return &Renewal{key: key, Request: csr}, nil
}

// Renew switches to the renewed certificate chain, leaf first, which must
// name the same Node and Cluster, hold r's key and not be expired.
func (s *Store) Renew(r *Renewal, chain [][]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.Current()
	if cur == nil {
		return ErrNoIdentity
	}
	leaf, err := checkChain(chain, r.key, nodecert.Identity{Cluster: cur.Cluster, NodeID: cur.NodeID.String()})
	if err != nil {
		return fmt.Errorf("enrollment: the renewed certificate: %w", err)
	}
	if !s.clk.Now().Before(leaf.NotAfter) {
		return errors.New("enrollment: the renewed certificate is expired")
	}
	next := cur.clone()
	next.key, next.chain, next.leaf = r.key, chain, leaf
	return s.apply(next)
}
