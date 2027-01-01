// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package replicadir is the data directory of a Ruralz Control replica or
// regional relay, RURALZ_DATA_DIR (docs/architecture/04-control-plane-and-gitops.md
// "Certificates and replica join"). Beside the Control Store, which
// internal/controlstore/raft keeps in raft/, snapshots/ and content/ and of
// which internal/controlstore/postgres keeps the replica's place in postgres/
// and the content in content/, what a regional relay has of it, which
// internal/control/regional keeps in regional/ and content/, and the Plugin pull
// relay's cache, which internal/control/relay keeps in relay/, it holds which of
// the two it belongs to, its server ID,
// its advertised address, the peer a joined replica reports to until it
// knows the leader, the record that retired its deployment, if one did, and
// its local keys and certificates: the 8092 peer credential with the
// peer CA, which a replica under the postgres driver does not have, the 8091
// server credential, unless process configuration supplies one, the 8090
// credential and, on a replica that serves the conversion webhook, the 8093
// credential. Keys are ECDSA P-256 PKCS #8 files
// readable only by their user, and never leave the host; ruralz control
// serve, ruralz control join and ruralz control restore write it, join only
// while it holds no peer certificate. While a restore is prepared and not
// complete it holds the restored deployment's online key, and no replica
// starts from it.
package replicadir

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// File names at the directory's root.
const (
	// RoleFile says that the directory belongs to a regional relay. That of a
	// replica has none.
	RoleFile = "role"
	// ServerIDFile holds the server ID, a ULID.
	ServerIDFile = "server-id"
	// AdvertiseFile holds the advertised address, HOST:PORT: of a replica the
	// one of 8092, whose host its peer certificate names, and of a relay the one
	// of 8091, whose host its server certificate names.
	AdvertiseFile = "advertise"
	// JoinPeerFile holds the peer ruralz control join redeemed its token
	// at, which serve reports to until it knows the leader.
	JoinPeerFile = "join-peer"
	// PreparedKeyFile holds the online key ruralz control restore
	// --prepare generated, wrapped under the key-encryption key, which the
	// restore installs and removes last.
	PreparedKeyFile = "restore-online-key"
	// RetirementFile holds the retirement record a Node presented that names
	// this replica's deployment, a signed object in JSON.
	RetirementFile = "retirement-record.json"
)

// Kind is a local credential, a directory of the data directory.
type Kind string

// Credentials.
const (
	// Peer is the 8092 peer credential, issued by the peer CA.
	Peer Kind = "peer"
	// Server is the 8091 server credential, issued by the server CA.
	Server Kind = "server"
	// API is the 8090 credential, issued by the server CA unless process
	// configuration names api.tlsCertFile.
	API Kind = "api"
	// Webhook is the 8093 credential, issued by the server CA for the Service
	// of the conversion webhook.
	Webhook Kind = "webhook"
)

// Kinds returns every credential kind.
func Kinds() []Kind { return []Kind{Peer, Server, API, Webhook} }

// Files of a credential directory.
const (
	// KeyFile is the credential's private key, PKCS #8 PEM.
	KeyFile = "key.pem"
	// ChainFile is the certificate chain, leaf first, PEM.
	ChainFile = "chain.pem"
	// CAFile is the peer CA, in the peer directory only.
	CAFile = "ca.pem"
)

// maxFile bounds every file the directory holds.
const maxFile = 64 << 10

// ErrNoCertificate reports a credential without a certificate yet.
var ErrNoCertificate = errors.New("replicadir: no certificate yet")

// Dir is a replica's data directory.
type Dir struct {
	// Root is the directory, RURALZ_DATA_DIR.
	Root string
}

// ensure creates dir with nodedir.DirPerm.
func ensure(dir string) error {
	if err := os.MkdirAll(dir, nodedir.DirPerm); err != nil {
		return fmt.Errorf("replicadir: %w", err)
	}
	return nil
}

// read reads a file of at most maxFile bytes; false when it is absent.
func read(path string) ([]byte, bool, error) {
	f, err := os.Open(path) //nolint:gosec // G304: a fixed name under the operator's data directory.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("replicadir: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, false, fmt.Errorf("replicadir: %s: %w", path, err)
	}
	if len(b) > maxFile {
		return nil, false, fmt.Errorf("replicadir: %s is over %d bytes", path, maxFile)
	}
	return b, true, nil
}

// write replaces dir/name atomically with mode nodedir.FilePerm.
func write(dir, name string, data []byte) error {
	if err := ensure(dir); err != nil {
		return err
	}
	if err := nodedir.WriteFileAtomic(dir, name, data, nodedir.FilePerm); err != nil {
		return fmt.Errorf("replicadir: %w", err)
	}
	return nil
}

// line reads a one-line file.
func (d Dir) line(name string) (string, bool, error) {
	b, ok, err := read(filepath.Join(d.Root, name))
	if err != nil || !ok {
		return "", ok, err
	}
	s := strings.TrimSpace(string(b))
	if s == "" || strings.ContainsAny(s, "\r\n") {
		return "", false, fmt.Errorf("replicadir: %s holds no single value", name)
	}
	return s, true, nil
}

// ServerID returns the server ID; false when the directory has none.
func (d Dir) ServerID() (string, bool, error) {
	s, ok, err := d.line(ServerIDFile)
	if err != nil || !ok {
		return "", ok, err
	}
	if _, err := ulid.Parse(s); err != nil {
		return "", false, fmt.Errorf("replicadir: %s: %w", ServerIDFile, err)
	}
	return s, true, nil
}

// Role returns what the directory belongs to: a replica, as long as nothing says
// that it is a regional relay.
func (d Dir) Role() (controlstore.Role, error) {
	s, ok, err := d.line(RoleFile)
	switch {
	case err != nil:
		return "", err
	case !ok:
		return controlstore.RoleReplica, nil
	case s != string(controlstore.RoleRelay):
		return "", fmt.Errorf("replicadir: %s holds %q, and this release knows only %s", RoleFile, s, controlstore.RoleRelay)
	default:
		return controlstore.RoleRelay, nil
	}
}

// SetRole records what the directory belongs to, which is done before Init.
func (d Dir) SetRole(role controlstore.Role) error {
	if role == controlstore.RoleRelay {
		return write(d.Root, RoleFile, []byte(string(role)+"\n"))
	}
	if err := os.Remove(filepath.Join(d.Root, RoleFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("replicadir: %w", err)
	}
	return nil
}

// Advertise returns the advertised address; false when absent.
func (d Dir) Advertise() (string, bool, error) { return d.line(AdvertiseFile) }

// JoinPeer returns the peer a joined replica reports to first; false
// when absent.
func (d Dir) JoinPeer() (string, bool, error) { return d.line(JoinPeerFile) }

// HasControlStore reports whether the directory holds a Control Store: the
// log or a snapshot of the raft driver.
func (d Dir) HasControlStore() (bool, error) {
	if _, err := os.Stat(filepath.Join(d.Root, "raft", "raft.db")); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("replicadir: %w", err)
	}
	entries, err := os.ReadDir(filepath.Join(d.Root, "snapshots"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("replicadir: %w", err)
	}
	return len(entries) > 0, nil
}

// OnPostgres reports whether the directory belongs to a replica that keeps its
// Control Store in a PostgreSQL database: it holds the replica's place in that,
// the file applied.json of the postgres driver. This package only looks for the
// file, since programs that link no database driver use it.
func (d Dir) OnPostgres() (bool, error) {
	if _, err := os.Lstat(filepath.Join(d.Root, "postgres", "applied.json")); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("replicadir: %w", err)
	}
	return true, nil
}

// UnfinishedRestore reports whether the directory holds a prepared online
// key: a restore is prepared there, or was killed before its last step,
// whatever else it left. Serving or joining there would put another
// replica where the restored one goes.
func (d Dir) UnfinishedRestore() (bool, error) {
	if _, err := os.Lstat(filepath.Join(d.Root, PreparedKeyFile)); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("replicadir: %w", err)
	}
	return true, nil
}

// Init records the server ID and advertised address of a new replica or relay. The
// server ID, written last, must be absent; an address without one is what
// an Init that a stop interrupted left, and is replaced.
func (d Dir) Init(serverID, advertise string) error {
	if _, err := ulid.Parse(serverID); err != nil {
		return fmt.Errorf("replicadir: server ID: %w", err)
	}
	if _, err := os.Stat(filepath.Join(d.Root, ServerIDFile)); err == nil {
		return fmt.Errorf("replicadir: %s exists", ServerIDFile)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("replicadir: %w", err)
	}
	if err := write(d.Root, AdvertiseFile, []byte(advertise+"\n")); err != nil {
		return err
	}
	return write(d.Root, ServerIDFile, []byte(serverID+"\n"))
}

// Joined reports whether the directory holds a complete identity: a
// server ID, which join writes last, and the peer certificate that names
// it. What has one serves; it never joins again.
func (d Dir) Joined() (bool, error) {
	if _, ok, err := d.ServerID(); err != nil || !ok {
		return false, err
	}
	if _, err := d.Chain(Peer); errors.Is(err, ErrNoCertificate) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, nil
}

// ResetJoin removes what a join, or a first serve, that stopped before it
// was complete left, so another join starts over as on an empty data
// directory: the peer credential with the peer CA, the join peer, the role, the
// server ID and the address. The other credentials' keys stay. It refuses
// a directory that holds a Control Store, a complete identity or the place of
// a replica on PostgreSQL, which no join may replace.
func (d Dir) ResetJoin() error {
	if has, err := d.HasControlStore(); err != nil {
		return err
	} else if has {
		return fmt.Errorf("replicadir: %s holds a Control Store", d.Root)
	}
	if on, err := d.OnPostgres(); err != nil {
		return err
	} else if on {
		return fmt.Errorf("replicadir: %s belongs to a replica that keeps its Control Store in PostgreSQL", d.Root)
	}
	if done, err := d.Joined(); err != nil {
		return err
	} else if done {
		return fmt.Errorf("replicadir: %s holds the identity of a replica", d.Root)
	}
	for _, name := range []string{ServerIDFile, RoleFile, AdvertiseFile, JoinPeerFile, string(Peer)} {
		if err := os.RemoveAll(filepath.Join(d.Root, name)); err != nil {
			return fmt.Errorf("replicadir: %w", err)
		}
	}
	return nil
}

// SetJoinPeer records the peer a joined replica reports to first.
func (d Dir) SetJoinPeer(peer string) error { return write(d.Root, JoinPeerFile, []byte(peer+"\n")) }

// Retirement returns the retirement record that names this replica's
// deployment, as SetRetirement kept it; false when absent.
func (d Dir) Retirement() ([]byte, bool, error) { return read(filepath.Join(d.Root, RetirementFile)) }

// SetRetirement keeps a retirement record.
func (d Dir) SetRetirement(record []byte) error {
	if len(record) > maxFile {
		return fmt.Errorf("replicadir: a retirement record of %d bytes", len(record))
	}
	return write(d.Root, RetirementFile, record)
}

// path returns a credential file's path.
func (d Dir) path(k Kind, name string) string { return filepath.Join(d.Root, string(k), name) }

// Key returns a credential's key; false when absent.
func (d Dir) Key(k Kind) (*ecdsa.PrivateKey, bool, error) {
	b, ok, err := read(d.path(k, KeyFile))
	if err != nil || !ok {
		return nil, ok, err
	}
	block, _ := pem.Decode(b)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, false, fmt.Errorf("replicadir: %s/%s holds no PEM PRIVATE KEY", k, KeyFile)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, false, fmt.Errorf("replicadir: %s/%s: %w", k, KeyFile, err)
	}
	ec, isEC := key.(*ecdsa.PrivateKey)
	if !isEC || ec.Curve != elliptic.P256() {
		return nil, false, fmt.Errorf("replicadir: %s/%s is not an ECDSA P-256 key", k, KeyFile)
	}
	return ec, true, nil
}

// EnsureKey returns a credential's key, generating and storing one first
// when absent.
func (d Dir) EnsureKey(k Kind) (*ecdsa.PrivateKey, error) {
	key, ok, err := d.Key(k)
	if err != nil || ok {
		return key, err
	}
	key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("replicadir: generate the %s key: %w", k, err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("replicadir: %w", err)
	}
	if err := write(filepath.Join(d.Root, string(k)), KeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
		return nil, err
	}
	return key, nil
}

// WriteKey stores a credential's key, which must be absent.
func (d Dir) WriteKey(k Kind, key *ecdsa.PrivateKey) error {
	if _, ok, err := d.Key(k); err != nil || ok {
		if err == nil {
			err = fmt.Errorf("replicadir: %s/%s exists", k, KeyFile)
		}
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("replicadir: %w", err)
	}
	return write(filepath.Join(d.Root, string(k)), KeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// CSR returns a certificate request for a credential's key, generating
// the key first when absent. The issuer names the certificate; the
// request only proves the key.
func (d Dir) CSR(k Kind) ([]byte, error) {
	key, err := d.EnsureKey(k)
	if err != nil {
		return nil, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return nil, fmt.Errorf("replicadir: %s certificate request: %w", k, err)
	}
	return der, nil
}

// Chain returns a credential's certificate chain, leaf first;
// ErrNoCertificate when absent.
func (d Dir) Chain(k Kind) ([]*x509.Certificate, error) {
	b, ok, err := read(d.path(k, ChainFile))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoCertificate, k)
	}
	certs, err := parseCertificates(b)
	if err != nil {
		return nil, fmt.Errorf("replicadir: %s/%s: %w", k, ChainFile, err)
	}
	return certs, nil
}

// WriteChain replaces a credential's chain, whose leaf must certify the
// credential's key.
func (d Dir) WriteChain(k Kind, chain [][]byte) error {
	if len(chain) == 0 {
		return errors.New("replicadir: an empty chain")
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil {
		return fmt.Errorf("replicadir: the %s leaf: %w", k, err)
	}
	key, ok, err := d.Key(k)
	if err != nil {
		return err
	}
	if pub, isEC := leaf.PublicKey.(*ecdsa.PublicKey); !ok || !isEC || !pub.Equal(&key.PublicKey) {
		return fmt.Errorf("replicadir: the %s certificate does not certify the %s key", k, k)
	}
	var b []byte
	for _, der := range chain {
		b = append(b, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	return write(filepath.Join(d.Root, string(k)), ChainFile, b)
}

// PeerCA returns the peer CA; ErrNoCertificate when absent.
func (d Dir) PeerCA() (*x509.Certificate, error) {
	b, ok, err := read(d.path(Peer, CAFile))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: the peer CA", ErrNoCertificate)
	}
	certs, err := parseCertificates(b)
	if err != nil || len(certs) != 1 {
		return nil, fmt.Errorf("replicadir: %s/%s holds not one certificate: %w", Peer, CAFile, err)
	}
	return certs[0], nil
}

// WritePeerCA replaces the peer CA.
func (d Dir) WritePeerCA(ca *x509.Certificate) error {
	return write(filepath.Join(d.Root, string(Peer)), CAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}))
}

// parseCertificates reads every CERTIFICATE block of b.
func parseCertificates(b []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for {
		var block *pem.Block
		block, b = pem.Decode(b)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("a PEM %s block", block.Type)
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("no certificate")
	}
	return out, nil
}
