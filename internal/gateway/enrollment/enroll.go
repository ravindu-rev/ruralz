// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// TokenRetry is how long a Node waits before it offers a credential Ruralz
// Control refused again while its file is unchanged: the window of the
// Enroll lockout, 10 failures in 10 minutes, which the Nodes of a Cluster
// behind one egress address share and which may be why it was refused. The
// wait doubles with each refusal, up to MaxTokenRetry (targets).
const (
	TokenRetry    = 10 * time.Minute
	MaxTokenRetry = time.Hour
)

// Errors of an Enrollment.
var (
	// ErrNoCredential reports a Node without RURALZ_ENROLLMENT_TOKEN_FILE.
	ErrNoCredential = errors.New("enrollment: no Enrollment token file is configured")
	// ErrTokenRefused reports a credential that is not offered again yet:
	// Ruralz Control refused it and its file is unchanged.
	ErrTokenRefused = errors.New("enrollment: Ruralz Control refused the Enrollment token, and its file is unchanged")
	// ErrTokenSpent reports a one-time token that already enrolled this
	// Node: a new Enrollment needs a new one.
	ErrTokenSpent = errors.New("enrollment: the Enrollment token already enrolled this Node; write a new one to its file")
	// ErrAnswer reports an EnrollResponse the Node does not trust.
	ErrAnswer = errors.New("enrollment: the answer to Enroll is not trusted")
)

// Caller redeems a credential; *controlstream.Client implements it.
type Caller interface {
	Enroll(ctx context.Context, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error)
}

// EnrollerConfig configures an Enroller. Every field but Credentials,
// Entropy, Clock and Logger is required.
type EnrollerConfig struct {
	// Store holds the identity an Enrollment replaces.
	Store *Store
	// Credentials reads the credential; nil without a token file, and every
	// Enrollment then fails with ErrNoCredential.
	Credentials CredentialSource
	// Dial returns a client for cred: its dial trusts the server CA that cred
	// names alone, takes no regional relay that does not serve the Cluster that cred
	// names, and presents no certificate.
	Dial func(cred Credential) (Caller, error)
	// Version is the Node's product version and SchemaLevels the highest
	// schema level it serves per apiVersion.
	Version      string
	SchemaLevels map[string]uint32
	// Entropy feeds node.id generation; nil means crypto/rand.
	Entropy io.Reader
	// Clock dates node.ids and refusals; nil means clock.Real().
	Clock clock.Clock
	// Logger receives the Enroller's records; nil discards them.
	Logger *slog.Logger
}

// Enroller enrolls the Node with Ruralz Control: at first start, and again
// under a new node.id and key pair whenever Ruralz Control refuses the
// identity it has.
type Enroller struct {
	cfg EnrollerConfig
	clk clock.Clock
	log *slog.Logger

	mu sync.Mutex // one Enrollment at a time, and guards what follows
	// next is what the next attempt offers, nil until it is chosen. An
	// attempt whose answer was lost may have enrolled the Node all the
	// same, so the one after it repeats the node.id and the key, for which
	// Ruralz Control gives the certificate again.
	next *offer
	// refused is the hash of the credential Ruralz Control last refused,
	// refusedAt when, and retryIn how long it is not offered again.
	refused   [sha256.Size]byte
	refusedAt time.Time
	retryIn   time.Duration
}

// offer is what a Node asks a certificate for: a node.id, and the key
// pair the certificate is to name.
type offer struct {
	id  ulid.ULID
	key *ecdsa.PrivateKey
}

// NewEnroller returns an Enroller.
func NewEnroller(cfg EnrollerConfig) (*Enroller, error) {
	if cfg.Store == nil || cfg.Dial == nil || cfg.Version == "" || len(cfg.SchemaLevels) == 0 {
		return nil, fmt.Errorf("%w: Store, Dial, Version and SchemaLevels are required", ErrConfig)
	}
	e := &Enroller{cfg: cfg, clk: cfg.Clock, log: cfg.Logger}
	if e.clk == nil {
		e.clk = clock.Real()
	}
	if e.log == nil {
		e.log = slog.New(slog.DiscardHandler)
	}
	return e, nil
}

// Enroll reads the credential, redeems it once and switches the Store to
// the identity it buys. The first Enrollment uses the node.id of the data
// directory; one that replaces an identity takes a new one, and so does
// the attempt after RZ-CP-002, a taken node.id. Every other attempt repeats
// the node.id and key pair of the one before, until one brought an
// identity. The Node keeps the identity it has when Enroll fails.
func (e *Enroller) Enroll(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfg.Credentials == nil {
		return ErrNoCredential
	}
	cred, err := e.cfg.Credentials.Read(ctx)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(cred.Token))
	cur := e.cfg.Store.Current()
	switch {
	case cred.OneTime && cur != nil && cur.credential == sum:
		return ErrTokenSpent
	case sum != e.refused:
		e.retryIn = 0
	case e.clk.Since(e.refusedAt) < e.retryIn:
		return ErrTokenRefused
	}
	if e.next == nil {
		id, err := e.nodeID(cur)
		if err != nil {
			return err
		}
		if e.next, err = offerOf(id); err != nil {
			return err
		}
	}
	csr, err := nodecert.Request(e.next.key)
	if err != nil {
		return fmt.Errorf("enrollment: %w", err)
	}
	c, err := e.cfg.Dial(cred)
	if err != nil {
		return fmt.Errorf("enrollment: %w", err)
	}
	resp, err := c.Enroll(ctx, &controlv1.EnrollRequest{
		Token: cred.Token, NodeId: e.next.id.String(), Version: e.cfg.Version, SchemaLevels: e.cfg.SchemaLevels, Csr: csr,
	})
	if err != nil {
		return fmt.Errorf("enrollment: enroll: %w", e.failed(err, sum))
	}
	a, err := openAnswer(resp, cred, e.next.id, e.next.key)
	if err != nil {
		return err
	}
	a.id.credential = sum
	if a.id.Expired(e.clk.Now()) {
		return fmt.Errorf("%w: its certificate expired at %s; check the clocks of this Node and Ruralz Control", ErrAnswer, a.id.Expires().UTC().Format(time.RFC3339))
	}
	if err := e.cfg.Store.enrolled(a); err != nil {
		return err
	}
	e.next = nil
	e.log.InfoContext(ctx, "the Node enrolled with Ruralz Control", catalog.KeyNodeID, a.id.NodeID.String(),
		catalog.KeyCluster, a.id.Cluster, catalog.KeyEnvironment, a.id.Environment, catalog.KeyNotAfter, a.id.Expires().UTC().Format(time.RFC3339))
	return nil
}

// failed notes what a refusal of the credential with hash sum asks of the
// next attempt, and returns err.
func (e *Enroller) failed(err error, sum [sha256.Size]byte) error {
	switch code, _ := errcode.CodeOf(err); code {
	case controlstream.CodeToken:
		e.refused, e.refusedAt = sum, e.clk.Now()
		e.retryIn = min(max(2*e.retryIn, TokenRetry), MaxTokenRetry)
	case controlstream.CodeNodeTaken:
		id, idErr := e.newNodeID()
		if idErr != nil {
			return errors.Join(err, idErr)
		}
		next, keyErr := offerOf(id)
		if keyErr != nil {
			return errors.Join(err, keyErr)
		}
		e.next = next
	}
	return err
}

// offerOf returns the offer of a node.id with a new key pair.
func offerOf(id ulid.ULID) (*offer, error) {
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	return &offer{id: id, key: key}, nil
}

// nodeID returns the node.id of a first attempt: the data directory's
// while the Node holds no identity, and a new one to replace cur.
func (e *Enroller) nodeID(cur *Identity) (ulid.ULID, error) {
	if cur != nil {
		return e.newNodeID()
	}
	id, err := e.cfg.Store.dir.NodeID(e.newNodeID)
	if err != nil {
		return ulid.ULID{}, fmt.Errorf("enrollment: node.id: %w", err)
	}
	return id, nil
}

// newNodeID generates a node.id.
func (e *Enroller) newNodeID() (ulid.ULID, error) {
	id, err := ulid.New(e.clk.Now(), e.cfg.Entropy)
	if err != nil {
		return ulid.ULID{}, fmt.Errorf("enrollment: generate a node.id: %w", err)
	}
	return id, nil
}

// answer is a verified EnrollResponse.
type answer struct {
	// id is the identity, trusting what the credential's root vouches for
	// and nothing the Node trusted before.
	id *Identity
	// links and records are the root links and retirement records of the
	// response.
	links, records []signed.Envelope
}

// openAnswer verifies an EnrollResponse: the server CA is the one the dial
// pinned, the certificate names this Node and key in the credential's
// Cluster, the root chain holds the root the credential names, and the
// anchor set verifies against the chain's newest root.
func openAnswer(resp *controlv1.EnrollResponse, cred Credential, nodeID ulid.ULID, key *ecdsa.PrivateKey) (answer, error) {
	bad := func(err error) (answer, error) { return answer{}, fmt.Errorf("%w: %w", ErrAnswer, err) }
	if got := capin.Fingerprint(resp.GetServerCa()); got != cred.ServerCA {
		return bad(fmt.Errorf("its server CA is %s, not the pinned %s", got, cred.ServerCA))
	}
	if cred.Cluster != "" && resp.GetCluster() != cred.Cluster {
		return bad(fmt.Errorf("it enrolls into Cluster %q, not the token's %q", resp.GetCluster(), cred.Cluster))
	}
	if resp.GetEnvironment() == "" {
		return bad(errors.New("it names no Environment"))
	}
	i := &Identity{
		NodeID: nodeID, Cluster: resp.GetCluster(), Environment: resp.GetEnvironment(),
		key: key, chain: resp.GetCertificateChain(),
	}
	var err error
	if i.leaf, err = checkChain(i.chain, key, nodecert.Identity{Cluster: i.Cluster, NodeID: nodeID.String()}); err != nil {
		return bad(err)
	}
	links, err := controlstream.Envelopes(resp.GetRootLinks())
	if err != nil {
		return bad(fmt.Errorf("the root links: %w", err))
	}
	if i.roots, err = pinnedChain(resp.GetTrustRoot(), links, cred.TrustRoot); err != nil {
		return bad(err)
	}
	if err := i.extendRoots(links); err != nil {
		return bad(err)
	}
	if i.anchorEnv, err = controlstream.Envelope(resp.GetAnchorSet()); err != nil {
		return bad(fmt.Errorf("the anchor set: %w", err))
	}
	if i.anchor, err = i.openAnchorSet(i.anchorEnv); err != nil {
		return bad(err)
	}
	if i.keys, err = i.anchor.Keys(); err != nil {
		return bad(err)
	}
	if i.anchor.ServerCAFingerprint == cred.ServerCA {
		i.serverCA = resp.GetServerCa()
	}
	records, err := controlstream.Envelopes(resp.GetRetirementRecords())
	if err != nil {
		return bad(fmt.Errorf("the retirement records: %w", err))
	}
	return answer{id: i, links: links, records: records}, nil
}

// pinnedChain returns the chain that starts at the root a credential pins:
// first, or a root a link names. The fingerprint alone vouches for that
// key, so the link holding it need not verify, while the roots before it
// are not trusted at all.
func pinnedChain(first []byte, links []signed.Envelope, pin string) (signed.RootChain, error) {
	keys := [][]byte{first}
	for _, l := range links {
		if root, ok := linkedRoot(l); ok {
			keys = append(keys, root)
		}
	}
	for _, der := range keys {
		if capin.Fingerprint(der) != pin {
			continue
		}
		pub, err := signed.ParsePublicKey(der)
		if err != nil {
			return signed.RootChain{}, fmt.Errorf("the trust root: %w", err)
		}
		return signed.NewRootChain(pub)
	}
	return signed.RootChain{}, fmt.Errorf("neither its trust root nor a root link holds the pinned root %s", pin)
}

// enrolled switches to the identity of a verified answer. An answer whose
// root chain reaches the Node's newest root continues the Node's trust:
// the anchor set must not go back, the retirement records and removed keys
// stay, a deployment one of those records names is refused, and so do the
// accepted sequences while the Cluster is the same. An answer whose newest
// root is one the Node saw replaced is refused. Any other answer comes
// from another trust root, which the operator chose with the token, and
// replaces the Node's trust.
func (s *Store) enrolled(a answer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := a.id
	if cur := s.Current(); cur != nil {
		kept := cur.clone()
		if err := kept.extendRoots(a.links); err != nil {
			return fmt.Errorf("%w: %w", ErrAnswer, err)
		}
		newest := next.roots.Roots[len(next.roots.Roots)-1].KeyID
		switch n := rootAt(kept.roots, newest); {
		case n == len(kept.roots.Roots)-1:
			if kept.Refuses(next.anchor.StoreEpoch, next.anchor.ServerCAFingerprint) {
				return ErrRetired
			}
			if err := kept.replaceAnchorSet(next.anchorEnv, next.anchor); err != nil {
				return err
			}
			next.roots, next.former, next.retired = kept.roots, kept.former, kept.retired
			if cur.Cluster == next.Cluster {
				next.assigned, next.promoted = kept.assigned, kept.promoted
			}
		case n >= 0:
			return fmt.Errorf("%w: its newest root %s was replaced since", ErrStale, newest)
		}
	}
	if err := s.addRetired(next, a.records); err != nil {
		return fmt.Errorf("%w: %w", ErrAnswer, err)
	}
	if next.Refuses(next.anchor.StoreEpoch, next.anchor.ServerCAFingerprint) {
		return ErrRetired
	}
	s.lastDelivery, s.lastPromotion = nil, nil
	return s.apply(next)
}

// linkedRoot returns the root key a link names, read without verifying the
// link: only a key whose fingerprint is pinned is used.
func linkedRoot(link signed.Envelope) ([]byte, bool) {
	var l signed.RootLink
	if err := json.Unmarshal(link.Payload, &l); err != nil {
		return nil, false
	}
	return l.RootKey, len(l.RootKey) > 0
}
