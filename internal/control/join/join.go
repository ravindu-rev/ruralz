// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package join is how a replica and a regional relay come to a deployment
// (docs/architecture/04-control-plane-and-gitops.md "Certificates and replica
// join" and "The regional relay"). A join token, minted by an admin or
// the bootstrap credential, is one use, valid TokenLifetime, stored
// hashed, and names the peer to dial with the SHA-256 fingerprint of the
// 8092 peer CA that pins the dial; that of a relay also names its role and the
// Clusters that it may serve. ruralz control join redeems it over the
// 8092 Join class: one length-prefixed JSON request with the token, a CSR
// and the advertised address, one answer with the server ID, the peer
// certificate chain and the peer CA, each at most MaxMessage bytes. The
// leader assigns the server ID, records the pending member or the relay,
// consumes the token and audits in one entry. A follower answers RZ-CP-004
// naming the leader, which the client of a replica dials next under the same
// pin, and passes the join of a relay on to the leader itself, whose address
// the relay may not reach.
package join

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// TokenPrefix starts every join token.
const TokenPrefix = "rzjoin1."

// Limits (targets).
const (
	// TokenLifetime is a join token's validity.
	TokenLifetime = time.Hour
	// MaxMessage bounds a Join request and answer.
	MaxMessage = 16 << 10
	// exchangeTimeout bounds one Join exchange.
	exchangeTimeout = 30 * time.Second
	// secretBytes is a token secret's length.
	secretBytes = 32
)

// ALPN is the Join class's protocol name.
const ALPN = string(controlstore.ClassJoin)

// bucketTokens holds the hashed join tokens.
const bucketTokens = "join-tokens"

// TokenBucket returns the bucket of the unredeemed join tokens, which a
// restore drops.
func TokenBucket() string { return bucketTokens }

// Codes of a refused Join.
const (
	// CodeNoLeader: the replica dialed does not lead; the answer names
	// the leader when one is known.
	CodeNoLeader = "RZ-CP-004"
	// CodeRefused: a token that is not valid, expired or used, or a
	// request whose CSR or advertised address cannot join, such as the
	// address of a member or pending member, or the join of a replica under the
	// postgres driver.
	CodeRefused = "RZ-CP-007"
)

// ErrPostgres refuses the join of a replica, and a token for one, under the
// postgres driver: the database and the key-encryption key admit a replica
// there, so it needs nothing from the others.
var ErrPostgres = errcode.Errorf(CodeRefused, onPostgres)

// onPostgres is what ErrPostgres says.
const onPostgres = "no replica joins a deployment whose Control Store is in PostgreSQL: " +
	"start the new one with ruralz control serve on an empty data directory, with the process configuration, the database and the key-encryption key of the others"

// tokenRefused is the one answer for every token that does not redeem.
const tokenRefused = "the join token is not valid, expired or used"

// Token is a join token's content.
type Token struct {
	ID      string    `json:"id"`
	Secret  []byte    `json:"secret"`
	Peer    string    `json:"peer"`
	PeerCA  string    `json:"peerCa"`
	Expires time.Time `json:"expires"`
	// Role is controlstore.RoleRelay in the token of a relay, and empty in that
	// of a replica.
	Role controlstore.Role `json:"role,omitempty"`
	// Clusters are those that the relay may serve.
	Clusters []string `json:"clusters,omitempty"`
}

// Joins returns what the token makes of who redeems it.
func (t Token) Joins() controlstore.Role { return joins(t.Role) }

// joins returns the role that a token or its record names, where an empty one is
// that of a replica.
func joins(role controlstore.Role) controlstore.Role {
	if role == "" {
		return controlstore.RoleReplica
	}
	return role
}

// String encodes the token: TokenPrefix and the base64url of its JSON.
func (t Token) String() string {
	b, err := json.Marshal(t) //nolint:gosec // G117: the token is the secret, encoded only for its minter.
	if err != nil {
		return ""
	}
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// ParseToken decodes a join token.
func ParseToken(s string) (Token, error) {
	enc, ok := strings.CutPrefix(strings.TrimSpace(s), TokenPrefix)
	if !ok {
		return Token{}, fmt.Errorf("a join token starts with %s", TokenPrefix)
	}
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return Token{}, fmt.Errorf("the join token: %w", err)
	}
	var t Token
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return Token{}, fmt.Errorf("the join token: %w", err)
	}
	if t.ID == "" || len(t.Secret) != secretBytes || t.Peer == "" || !isFingerprint(t.PeerCA) || t.Expires.IsZero() {
		return Token{}, errors.New("the join token lacks its ID, secret, peer, peer CA fingerprint or expiry")
	}
	if err := checkRole(t.Role, t.Clusters); err != nil {
		return Token{}, fmt.Errorf("the join token: %w", err)
	}
	return t, nil
}

// checkRole checks what a token says of who redeems it: a relay has Clusters,
// and a replica, whose role is not written, has none of its own.
func checkRole(role controlstore.Role, clusters []string) error {
	switch {
	case role == controlstore.RoleRelay:
		return controlstore.CheckRelayClusters(clusters)
	case role != "":
		return fmt.Errorf("no token has the role %q", role)
	case len(clusters) > 0:
		return errors.New("only the token of a relay names Clusters")
	default:
		return nil
	}
}

// isFingerprint reports whether s is sha256: and 64 lower-case hex digits.
func isFingerprint(s string) bool {
	h, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(h) != 64 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil && strings.ToLower(h) == h
}

// tokenRecord is a minted token in the Control Store.
type tokenRecord struct {
	Hash    string    `json:"hash"`
	Expires time.Time `json:"expires"`
	// Role and Clusters are those of the token. The leader goes by them, whatever
	// the token that is presented says.
	Role     controlstore.Role `json:"role,omitempty"`
	Clusters []string          `json:"clusters,omitempty"`
}

// hash returns the hex SHA-256 of a secret.
func hash(secret []byte) string {
	sum := sha256.Sum256(secret)
	return hex.EncodeToString(sum[:])
}

// Store is what joining needs of the Control Store.
type Store interface {
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	View(fn func(controlstore.View)) error
}

// Leadership tells whether this replica leads, and the leader's peer
// address.
type Leadership interface {
	Leads() bool
	LeaderAddress() string
}

// Issuer issues peer certificates.
type Issuer interface {
	IssuePeer(csrDER []byte, serverID, advertise string) ([]byte, error)
	IssueRelay(csrDER []byte, serverID string) ([]byte, error)
	CA(kind string) (*x509.Certificate, error)
}

// Joiner mints and redeems join tokens on one replica.
type Joiner struct {
	store  Store
	lead   Leadership
	issuer Issuer
	clk    clock.Clock
	// noReplicas is true where no replica joins.
	noReplicas bool
	// ask asks the leader, nil where relays are not served.
	ask Ask
	// slot is held while the leader takes a relay in, so that no two do at once
	// what there is room for once.
	slot chan struct{}
}

// Option changes whom a Joiner takes in: replicas alone without one.
type Option func(*Joiner)

// WithoutReplicas refuses every replica with ErrPostgres.
func WithoutReplicas() Option { return func(j *Joiner) { j.noReplicas = true } }

// New returns a Joiner.
func New(store Store, lead Leadership, issuer Issuer, clk clock.Clock, opts ...Option) *Joiner {
	if clk == nil {
		clk = clock.Real()
	}
	j := &Joiner{store: store, lead: lead, issuer: issuer, clk: clk, slot: make(chan struct{}, 1)}
	for _, o := range opts {
		o(j)
	}
	return j
}

// MintOptions describe a join token to mint.
type MintOptions struct {
	// Peer is the 8092 address the token tells the new replica or relay to dial.
	Peer string
	// Role is what the token makes of who redeems it; empty is
	// controlstore.RoleReplica.
	Role controlstore.Role
	// Clusters are those that a relay may serve.
	Clusters []string
	// Defined refuses a Cluster that the deployment does not know; nil refuses
	// none.
	Defined func(v controlstore.View, cluster string) error
	// Audit builds the minting's audit entry for the token's ID; nil
	// commits none.
	Audit func(tokenID string) ([]byte, error)
	// Extra returns an op to commit with the token, such as the bootstrap
	// credential's record of it; nil adds none.
	Extra func(tokenID string) (controlstore.Op, error)
}

// Mint stores a new token pinned to the peer CA, with its audit entry and
// extra op in the same entry, and returns it.
func (j *Joiner) Mint(ctx context.Context, o MintOptions) (Token, error) {
	role, clusters, err := j.mintable(o)
	if err != nil {
		return Token{}, err
	}
	if _, err := pki.CheckAdvertise(o.Peer); err != nil {
		return Token{}, fmt.Errorf("join: the peer: %w", err)
	}
	ca, err := j.issuer.CA(pki.KindPeer)
	if err != nil {
		return Token{}, err
	}
	id, err := ulid.New(j.clk.Now(), rand.Reader)
	if err != nil {
		return Token{}, err
	}
	secret := make([]byte, secretBytes)
	if _, err := rand.Read(secret); err != nil {
		return Token{}, err
	}
	t := Token{
		ID: id.String(), Secret: secret, Peer: o.Peer, PeerCA: capin.Fingerprint(ca.Raw), Expires: j.clk.Now().UTC().Add(TokenLifetime),
		Role: role, Clusters: clusters,
	}
	rec, err := json.Marshal(tokenRecord{Hash: hash(secret), Expires: t.Expires, Role: role, Clusters: clusters})
	if err != nil {
		return Token{}, err
	}
	ops := []controlstore.Op{controlstore.Put{Bucket: bucketTokens, Key: t.ID, Value: rec, Cond: controlstore.Cond{Absent: true}}}
	if o.Extra != nil {
		op, err := o.Extra(t.ID)
		if err != nil {
			return Token{}, err
		}
		ops = append(ops, op)
	}
	if o.Audit != nil {
		entry, err := o.Audit(t.ID)
		if err != nil {
			return Token{}, err
		}
		ops = append(ops, controlstore.AppendAudit{Entries: [][]byte{entry}})
	}
	if _, err := j.store.Propose(ctx, controlstore.Proposal{Ops: ops}); err != nil {
		return Token{}, fmt.Errorf("join: mint: %w", err)
	}
	return t, nil
}

// request and answer are the Join exchange.
type request struct {
	Token     string `json:"token"`
	CSR       []byte `json:"csr"`
	Advertise string `json:"advertise"`
}

type answer struct {
	ServerID         string   `json:"serverId,omitempty"`
	CertificateChain [][]byte `json:"certificateChain,omitempty"`
	PeerCA           []byte   `json:"peerCa,omitempty"`
	Code             string   `json:"code,omitempty"`
	Detail           string   `json:"detail,omitempty"`
	Leader           string   `json:"leader,omitempty"`
}

// Serve answers one Join connection; source is the client address the
// audit entry records.
func (j *Joiner) Serve(ctx context.Context, conn net.Conn, source string) {
	// A socket deadline is real time, whatever clock times the tokens.
	_ = conn.SetDeadline(time.Now().Add(exchangeTimeout))
	var req request
	var a answer
	if err := readMessage(conn, &req); err != nil {
		a = answer{Code: CodeRefused, Detail: "a malformed Join request: " + err.Error()}
	} else {
		a = j.answer(ctx, req, source)
	}
	_ = writeMessage(conn, a)
}

// answer answers one request: on the leader it redeems the token, and any other
// replica names the leader, or passes the join of a relay on to it.
func (j *Joiner) answer(ctx context.Context, req request, source string) answer {
	t, err := ParseToken(req.Token)
	relay := err == nil && t.Role == controlstore.RoleRelay
	switch {
	case relay && j.ask == nil:
		return refused(tokenRefused)
	case !relay && j.noReplicas:
		return refused(onPostgres)
	case relay && !j.lead.Leads():
		return j.passOn(ctx, req, source)
	case !j.lead.Leads():
		return answer{Code: CodeNoLeader, Detail: "this replica does not lead", Leader: j.lead.LeaderAddress()}
	case err != nil:
		return refused(tokenRefused)
	default:
		return j.redeem(ctx, t, req, source)
	}
}

// refused is the answer to a request that nobody can join with.
func refused(detail string) answer { return answer{Code: CodeRefused, Detail: detail} }

// unable is the answer of a leader that failed.
func unable(err error) answer { return answer{Code: CodeNoLeader, Detail: err.Error()} }

// redeem redeems the token t of a request on the leader, by what the token's
// record says of it.
func (j *Joiner) redeem(ctx context.Context, t Token, req request, source string) answer {
	if _, err := pki.CheckAdvertise(req.Advertise); err != nil {
		return refused(err.Error())
	}
	var rec tokenRecord
	var idx uint64
	var found bool
	var decodeErr error
	_ = j.store.View(func(v controlstore.View) {
		if r, ok := v.Record(bucketTokens, t.ID); ok {
			found, idx = true, r.ModifyIndex
			decodeErr = json.Unmarshal(r.Value, &rec)
		}
	})
	if !found || decodeErr != nil || subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(hash(t.Secret))) != 1 ||
		!j.clk.Now().Before(rec.Expires) || rec.Role != t.Role {
		return refused(tokenRefused)
	}
	id, err := ulid.New(j.clk.Now(), rand.Reader)
	if err != nil {
		return unable(err)
	}
	r := redemption{token: t.ID, index: idx, id: controlstore.ServerID(id.String()), csr: req.CSR, advertise: req.Advertise, source: source}
	if rec.Role == controlstore.RoleRelay {
		return j.takeRelay(ctx, r, rec.Clusters)
	}
	return j.takeReplica(ctx, r)
}

// redemption is a token that redeems, and who redeems it.
type redemption struct {
	token string
	// index is that of the token's record, which one redemption alone deletes.
	index uint64
	// id is the server ID that the leader assigns.
	id        controlstore.ServerID
	csr       []byte
	advertise string
	source    string
}

// takeReplica takes a replica in as a pending member.
func (j *Joiner) takeReplica(ctx context.Context, r redemption) answer {
	var holder controlstore.ServerID
	_ = j.store.View(func(v controlstore.View) {
		for _, m := range v.Members() {
			if m.Address == r.advertise {
				holder = m.ServerID
			}
		}
		for _, p := range v.Pending() {
			if p.Address == r.advertise {
				holder = p.ServerID
			}
		}
	})
	// Two servers at one address would break the Raft configuration: the
	// old member or pending member is removed first, as after volume loss.
	if holder != "" {
		return refused(fmt.Sprintf("%s is the address of server %s; remove it first", r.advertise, holder))
	}
	leaf, err := j.issuer.IssuePeer(r.csr, string(r.id), r.advertise)
	if err != nil {
		return refused(err.Error())
	}
	a := j.commit(ctx, r, leaf, "replica "+string(r.id)+" at "+r.advertise,
		controlstore.AddPending{Member: controlstore.PendingMember{ServerID: r.id, Address: r.advertise}})
	if a.Code != "" && a.Code != CodeRefused {
		a.Leader = j.lead.LeaderAddress()
	}
	return a
}

// commit commits taken, the op that takes in who redeems a token, with the end
// of the token and the audit entry that names target, and answers with the
// certificate leaf.
func (j *Joiner) commit(ctx context.Context, r redemption, leaf []byte, target string, taken controlstore.Op) answer {
	ca, err := j.issuer.CA(pki.KindPeer)
	if err != nil {
		return unable(err)
	}
	entry, err := audit.Entry{
		Time: j.clk.Now(), Actor: audit.Actor{Kind: audit.ActorJoinToken, Name: r.token}, Action: audit.ActionReplicaJoined,
		Target: target, Source: r.source, Result: audit.ResultSuccess,
	}.Encode()
	if err != nil {
		return unable(err)
	}
	ops := []controlstore.Op{
		controlstore.Delete{Bucket: bucketTokens, Key: r.token, Cond: controlstore.Cond{Index: r.index}},
		taken,
		controlstore.AppendAudit{Entries: [][]byte{entry}},
	}
	if _, err := j.store.Propose(ctx, controlstore.Proposal{Ops: ops}); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return refused(tokenRefused)
		}
		code, ok := errcode.CodeOf(err)
		if !ok {
			code = CodeNoLeader
		}
		return answer{Code: code, Detail: err.Error()}
	}
	return answer{ServerID: string(r.id), CertificateChain: [][]byte{leaf, ca.Raw}, PeerCA: ca.Raw}
}

// readMessage reads one length-prefixed JSON message of at most
// MaxMessage bytes.
func readMessage(r io.Reader, v any) error {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(n[:])
	if size == 0 || size > MaxMessage {
		return fmt.Errorf("a message of %d bytes, not 1 to %d", size, MaxMessage)
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// writeMessage writes one length-prefixed JSON message.
func writeMessage(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > MaxMessage {
		return fmt.Errorf("a message of %d bytes, over %d", len(b), MaxMessage)
	}
	out := make([]byte, 4, 4+len(b))
	binary.BigEndian.PutUint32(out, uint32(len(b))) //nolint:gosec // G115: len(b) is at most MaxMessage.
	_, err = w.Write(append(out, b...))
	return err
}

// Result is a redeemed join: the server ID the leader assigned, the peer
// certificate chain, leaf first, the peer CA, the peer address that answered,
// what the token made of who redeemed it, and the Clusters that a relay may
// serve.
type Result struct {
	ServerID         string
	CertificateChain [][]byte
	PeerCA           *x509.Certificate
	Peer             string
	Role             controlstore.Role
	Clusters         []string
}

// Dialer opens a TCP connection.
type Dialer func(ctx context.Context, network, address string) (net.Conn, error)

// Client redeems join tokens.
type Client struct {
	// Dial opens TCP connections; nil uses a net.Dialer.
	Dial Dialer
	// Clock checks the peer's certificate validity; nil is clock.Real().
	Clock clock.Clock
	// Serving is what the build serves, which decides whether a relay joins
	// with it; nil is milestone.Current().
	Serving *milestone.Serving
}

// Join redeems token for csrDER, advertising advertise. It dials peer,
// the token's peer when empty, pinned to the token's peer CA fingerprint,
// and once more the leader a follower names.
func (c Client) Join(ctx context.Context, token, peer string, csrDER []byte, advertise string) (Result, error) {
	t, err := c.usable(token, advertise)
	if err != nil {
		return Result{}, err
	}
	if peer == "" {
		peer = t.Peer
	}
	dial, clk := c.Dial, c.Clock
	if dial == nil {
		var d net.Dialer
		dial = d.DialContext
	}
	if clk == nil {
		clk = clock.Real()
	}
	req := request{Token: strings.TrimSpace(token), CSR: csrDER, Advertise: advertise}
	for range 2 {
		a, err := exchange(ctx, dial, clk, peer, t.PeerCA, req)
		if err != nil {
			return Result{}, err
		}
		if a.Code == CodeNoLeader && a.Leader != "" && a.Leader != peer {
			peer = a.Leader
			continue
		}
		if a.Code != "" {
			if _, ok := errcode.Lookup(a.Code); !ok {
				return Result{}, fmt.Errorf("join refused: %s", a.Detail)
			}
			return Result{}, errcode.Errorf(a.Code, "join refused: %s", a.Detail)
		}
		ca, err := x509.ParseCertificate(a.PeerCA)
		if err != nil || capin.Fingerprint(ca.Raw) != t.PeerCA || len(a.CertificateChain) == 0 || a.ServerID == "" {
			return Result{}, errors.New("join: the answer does not hold the pinned peer CA and a certificate")
		}
		want := controlstore.PeerIdentity{Role: t.Joins(), ServerID: controlstore.ServerID(a.ServerID)}
		if err := checkLeaf(a.CertificateChain[0], want); err != nil {
			return Result{}, err
		}
		return Result{ServerID: a.ServerID, CertificateChain: a.CertificateChain, PeerCA: ca, Peer: peer, Role: want.Role, Clusters: t.Clusters}, nil
	}
	return Result{}, errcode.Errorf(CodeNoLeader, "join: no leader answered")
}

// usable reads a token that this build may redeem for who advertises advertise.
func (c Client) usable(token, advertise string) (Token, error) {
	t, err := ParseToken(token)
	if err != nil {
		return Token{}, err
	}
	if err := c.serves(t); err != nil {
		return Token{}, err
	}
	if _, err := pki.CheckAdvertise(advertise); err != nil {
		return Token{}, err
	}
	return t, nil
}

// checkLeaf reports whether the certificate of an answer names who the answer
// says that it is for.
func checkLeaf(der []byte, want controlstore.PeerIdentity) error {
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return fmt.Errorf("join: the certificate of the answer: %w", err)
	}
	if got, err := controlstore.PeerIdentityOf(leaf); err != nil || got != want {
		return fmt.Errorf("join: the certificate of the answer is not that of the %s %s", want.Role, want.ServerID)
	}
	return nil
}

// JoinDir joins the replica or the relay whose data directory is dir, as ruralz
// control join does: it refuses a directory holding a server ID, a peer
// certificate, a Control Store, the place of a replica in one in PostgreSQL or
// an unfinished restore, and writes nothing for a token that it cannot redeem. It
// generates the peer key there, redeems token for it, then stores the chain, the
// peer CA, the peer that answered and the role, and last the server ID and
// advertised address, so a directory a crash left half written is refused by
// serve and by a second join instead of serving as a new cluster.
func (c Client) JoinDir(ctx context.Context, dir replicadir.Dir, token, peer, advertise string) (Result, error) {
	if _, ok, err := dir.ServerID(); err != nil {
		return Result{}, fmt.Errorf("join: %w", err)
	} else if ok {
		role, err := dir.Role()
		if err != nil {
			return Result{}, fmt.Errorf("join: %w", err)
		}
		return Result{}, fmt.Errorf("join: %s already holds a server ID, that of a %s", dir.Root, role)
	}
	if _, err := dir.Chain(replicadir.Peer); err == nil {
		return Result{}, fmt.Errorf("join: %s already holds a peer certificate", dir.Root)
	} else if !errors.Is(err, replicadir.ErrNoCertificate) {
		return Result{}, fmt.Errorf("join: %w", err)
	}
	if has, err := dir.HasControlStore(); err != nil {
		return Result{}, fmt.Errorf("join: %w", err)
	} else if has {
		return Result{}, fmt.Errorf("join: %s already holds a Control Store", dir.Root)
	}
	if on, err := dir.OnPostgres(); err != nil {
		return Result{}, fmt.Errorf("join: %w", err)
	} else if on {
		return Result{}, fmt.Errorf("join: %s belongs to a replica that keeps its Control Store in PostgreSQL", dir.Root)
	}
	if restoring, err := dir.UnfinishedRestore(); err != nil {
		return Result{}, fmt.Errorf("join: %w", err)
	} else if restoring {
		return Result{}, fmt.Errorf("join: %s holds %s, the online key of an unfinished restore", dir.Root, replicadir.PreparedKeyFile)
	}
	if _, err := c.usable(token, advertise); err != nil {
		return Result{}, err
	}
	csr, err := dir.CSR(replicadir.Peer)
	if err != nil {
		return Result{}, err
	}
	res, err := c.Join(ctx, token, peer, csr, advertise)
	if err != nil {
		return Result{}, err
	}
	if err := dir.WriteChain(replicadir.Peer, res.CertificateChain); err != nil {
		return Result{}, err
	}
	if err := dir.WritePeerCA(res.PeerCA); err != nil {
		return Result{}, err
	}
	if err := dir.SetJoinPeer(res.Peer); err != nil {
		return Result{}, err
	}
	if err := dir.SetRole(res.Role); err != nil {
		return Result{}, err
	}
	if err := dir.Init(res.ServerID, advertise); err != nil {
		return Result{}, err
	}
	return res, nil
}

// exchange makes one Join exchange with peer under the pin.
func exchange(ctx context.Context, dial Dialer, clk clock.Clock, peer, pin string, req request) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, exchangeTimeout)
	defer cancel()
	raw, err := dial(ctx, "tcp", peer)
	if err != nil {
		return answer{}, fmt.Errorf("join: dial %s: %w", peer, err)
	}
	cfg := capin.Client(func() []string { return []string{pin} }, clk.Now, ALPN)
	// The pin decides whom the client trusts. A load balancer may go by the name.
	cfg.ServerName, _, _ = net.SplitHostPort(peer)
	conn := tls.Client(raw, cfg)
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if err := conn.HandshakeContext(ctx); err != nil {
		return answer{}, fmt.Errorf("join: %s: %w", peer, err)
	}
	if err := writeMessage(conn, req); err != nil {
		return answer{}, fmt.Errorf("join: %s: %w", peer, err)
	}
	var a answer
	if err := readMessage(conn, &a); err != nil {
		return answer{}, fmt.Errorf("join: %s: %w", peer, err)
	}
	return a, nil
}
