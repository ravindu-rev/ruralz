// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrollcred"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// TestFirstEnrollment covers the first Enrollment: the request a Node
// sends, the pinned dial, and the identity it keeps in memory and on disk.
func TestFirstEnrollment(t *testing.T) {
	r := newRig(t)
	if r.store.Current() != nil || r.store.ServerCAs() != nil || r.store.Cluster() != "" {
		t.Fatal("a new data directory holds an identity")
	}
	id := r.enroll()
	if id.Cluster != testCluster || id.Environment != testEnvironment || id.NodeID.String() != r.nodeID() {
		t.Errorf("identity = %s/%s %s, want the Enrollment's and the data directory's node.id %s", id.Cluster, id.Environment, id.NodeID, r.nodeID())
	}
	req := r.requests[0]
	if req.GetNodeId() != r.nodeID() || req.GetVersion() != testVersion || req.GetSchemaLevels()["ruralz/v1alpha1"] != 2 {
		t.Errorf("EnrollRequest = %v", req)
	}
	text, err := os.ReadFile(r.token)
	if err != nil {
		t.Fatal(err)
	}
	if req.GetToken() != strings.TrimSpace(string(text)) {
		t.Error("the request does not carry the whole token text")
	}
	if _, err := nodecert.CheckRequest(req.GetCsr()); err != nil {
		t.Errorf("CSR: %v", err)
	}
	if want := r.auth.ServerCA().Fingerprint(); len(r.pins) != 1 || r.pins[0] != want || r.store.ServerCAs()[0] != want {
		t.Errorf("pins = %v, then %v, want %s", r.pins, r.store.ServerCAs(), want)
	}
	if len(r.clusters) != 1 || r.clusters[0] != testCluster || r.store.Cluster() != testCluster {
		t.Errorf("a regional relay is good for the Clusters %q, then %q, want %s, which the token names", r.clusters, r.store.Cluster(), testCluster)
	}
	cert, err := r.store.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if got, err := nodecert.Of(leaf); err != nil || got != (nodecert.Identity{Cluster: testCluster, NodeID: r.nodeID()}) {
		t.Errorf("certificate names %v, %v", got, err)
	}
	set, _ := r.auth.AnchorSet()
	if want, _ := set.Version.Nanos(); id.AnchorSetVersion() != want {
		t.Errorf("anchor set version %d, want %d", id.AnchorSetVersion(), want)
	}
	if want := []string{"none to " + testCluster + "/" + testEnvironment}; len(r.changes) != 1 || r.changes[0] != want[0] {
		t.Errorf("changes = %v, want %v", r.changes, want)
	}

	// identity.json holds all of it, for its user only, and no log line
	// quotes the token.
	path := r.dir.Path(nodedir.IdentityFile)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("identity.json has mode %v, want 0600", fi.Mode().Perm())
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: a path of this test.
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(b, &members); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"format", "nodeId", "cluster", "environment", "privateKey", "certificateChain", "serverCa", "roots", "anchorSet", "credentialHash"} {
		if len(members[m]) == 0 {
			t.Errorf("identity.json holds no %s", m)
		}
	}
	if strings.Contains(string(b), req.GetToken()) || strings.Contains(r.log.String(), req.GetToken()) {
		t.Error("the token text was written to identity.json or the log")
	}
	before := id
	r.restart()
	id = r.store.Current()
	if id == nil || id.NodeID != before.NodeID || id.AnchorSetVersion() != before.AnchorSetVersion() || id.Environment != testEnvironment || !id.key.Equal(before.key) {
		t.Errorf("identity after a restart = %+v, want the enrolled one", id)
	}
}

// TestEnrollPinsRootLink: a token minted after a root rotation pins the
// root a link names, and one minted before it pins the chain from the
// first root on.
func TestEnrollPinsRootLink(t *testing.T) {
	for name, pin := range map[string]int{"the first root": 0, "a root a link names": 1, "the newest root": 2} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.auth.RotateRoot(t)
			r.auth.RotateRoot(t)
			r.auth.Publish(t, nil)
			mockcontrol.WriteToken(t, r.token, r.auth.TokenFor(t, r.auth.Root(pin)))
			id := r.enroll()
			if got, want := len(id.roots.Roots), 3-pin; got != want {
				t.Errorf("the chain holds %d roots, want %d", got, want)
			}
			if got, want := id.roots.Roots[0].KeyID, mockcontrol.KeyID(t, r.auth.Root(pin)); got != want {
				t.Errorf("the chain starts at %s, want the pinned root %s", got, want)
			}
		})
	}
}

// TestEnrollRefusesAnswer covers every EnrollResponse a Node does not
// trust: the Node keeps no identity.
func TestEnrollRefusesAnswer(t *testing.T) {
	other := func(t *testing.T, r *rig) *mockcontrol.Authority {
		return mockcontrol.NewAuthority(t, r.clk, testCluster, testEnvironment)
	}
	for name, tc := range map[string]struct {
		edit func(t *testing.T, r *rig, resp *controlv1.EnrollResponse)
		want string
	}{
		"another server CA": {
			edit: func(t *testing.T, r *rig, resp *controlv1.EnrollResponse) {
				resp.ServerCa = other(t, r).ServerCA().Certificate.Raw
			}, want: "server CA",
		},
		"another Cluster": {
			edit: func(_ *testing.T, _ *rig, resp *controlv1.EnrollResponse) { resp.Cluster = "staging-eu" }, want: `Cluster "staging-eu"`,
		},
		"no Environment": {
			edit: func(_ *testing.T, _ *rig, resp *controlv1.EnrollResponse) { resp.Environment = "" }, want: "no Environment",
		},
		"no certificate": {
			edit: func(_ *testing.T, _ *rig, resp *controlv1.EnrollResponse) { resp.CertificateChain = nil }, want: "0 certificates",
		},
		"a certificate that does not parse": {
			edit: func(_ *testing.T, _ *rig, resp *controlv1.EnrollResponse) {
				resp.CertificateChain = [][]byte{[]byte("x")}
			}, want: "certificate 0",
		},
		"a certificate for another Node": {
			edit: func(t *testing.T, r *rig, resp *controlv1.EnrollResponse) {
				chain, err := r.auth.Certify(r.requests[0].GetCsr(), nodecert.Identity{Cluster: testCluster, NodeID: ulid.ULID{1}.String()})
				if err != nil {
					t.Fatal(err)
				}
				resp.CertificateChain = chain
			}, want: "the certificate names",
		},
		"a certificate for another key": {
			edit: func(t *testing.T, r *rig, resp *controlv1.EnrollResponse) {
				csr, err := nodecert.Request(mockcontrol.NewKey(t))
				if err != nil {
					t.Fatal(err)
				}
				if resp.CertificateChain, err = r.auth.Certify(csr, nodecert.Identity{Cluster: testCluster, NodeID: r.nodeID()}); err != nil {
					t.Fatal(err)
				}
			}, want: "another key",
		},
		"an expired certificate": {
			edit: func(_ *testing.T, r *rig, _ *controlv1.EnrollResponse) {
				r.clk.Advance(mockcontrol.NodeCertificateLife)
			}, want: "expired",
		},
		"another trust root": {
			edit: func(t *testing.T, r *rig, resp *controlv1.EnrollResponse) {
				der, err := signed.PublicKeyDER(&other(t, r).Root(0).PublicKey)
				if err != nil {
					t.Fatal(err)
				}
				resp.TrustRoot = der
			}, want: "pinned root",
		},
		"a root link the pinned root did not sign": {
			edit: func(t *testing.T, r *rig, resp *controlv1.EnrollResponse) {
				link := r.auth.RotateRoot(t)
				resp.RootLinks = controlstream.SignedList([]signed.Envelope{mockcontrol.Tamper(t, link, `"version":"2026`, `"version":"2027`)})
			}, want: "root link 0",
		},
		"an anchor set of another root": {
			edit: func(t *testing.T, r *rig, resp *controlv1.EnrollResponse) {
				_, env := other(t, r).AnchorSet()
				resp.AnchorSet = controlstream.Signed(env)
			}, want: ErrChain.Error(),
		},
		"a tampered anchor set": {
			edit: func(t *testing.T, r *rig, resp *controlv1.EnrollResponse) {
				_, env := r.auth.AnchorSet()
				resp.AnchorSet = controlstream.Signed(mockcontrol.Tamper(t, env, `"onlineKeys"`, `"onlineKeyz"`))
			}, want: "does not verify",
		},
		"no anchor set": {
			edit: func(_ *testing.T, _ *rig, resp *controlv1.EnrollResponse) { resp.AnchorSet = nil }, want: "the anchor set",
		},
		"an anchor set of the root before the newest": {
			edit: func(t *testing.T, r *rig, resp *controlv1.EnrollResponse) {
				resp.RootLinks = controlstream.SignedList([]signed.Envelope{r.auth.RotateRoot(t)})
			}, want: "is replaced",
		},
		"a deployment it says is retired": {
			edit: func(t *testing.T, r *rig, resp *controlv1.EnrollResponse) {
				set, _ := r.auth.AnchorSet()
				resp.RetirementRecords = controlstream.SignedList([]signed.Envelope{r.auth.Retire(t, set.StoreEpoch, set.ServerCAFingerprint)})
			}, want: ErrRetired.Error(),
		},
		"a tampered retirement record": {
			edit: func(t *testing.T, r *rig, resp *controlv1.EnrollResponse) {
				set, _ := r.auth.AnchorSet()
				env := r.auth.Retire(t, set.StoreEpoch, r.auth.NodeCA().Fingerprint())
				resp.RetirementRecords = controlstream.SignedList([]signed.Envelope{mockcontrol.Tamper(t, env, "retiredStoreEpoch", "retiredStoreEpocs")})
			}, want: "retirement record 0",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.answer = func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
				resp, err := r.auth.Enroll(req)
				if err != nil {
					return nil, err
				}
				tc.edit(t, r, resp)
				return resp, nil
			}
			err := r.enroller.Enroll(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Enroll() = %v, want an error naming %q", err, tc.want)
			}
			if r.store.Current() != nil {
				t.Error("the Node keeps an identity it does not trust")
			}
			if _, err := os.Stat(r.dir.Path(nodedir.IdentityFile)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("identity.json exists: %v", err)
			}
		})
	}
}

// TestEnrollRetirementRecordOfAnOlderRoot: a record signed by a root the
// token's root replaced cannot be verified, and is left out without
// refusing the Enrollment.
func TestEnrollRetirementRecordOfAnOlderRoot(t *testing.T) {
	r := newRig(t)
	set, _ := r.auth.AnchorSet()
	r.auth.Retire(t, set.StoreEpoch, r.auth.NodeCA().Fingerprint())
	r.auth.RotateRoot(t)
	r.auth.Publish(t, nil)
	r.auth.Retire(t, set.StoreEpoch, set.ServerCAFingerprint)
	r.auth.Publish(t, mockcontrol.OpenEpoch)
	mockcontrol.WriteToken(t, r.token, r.auth.TokenFor(t, r.auth.Root(1)))
	id := r.enroll()
	if n := len(id.Retired()); n != 1 {
		t.Errorf("the Node holds %d retirement records, want the one its root signed", n)
	}
	if !strings.Contains(r.log.String(), "root this Node does not trust") {
		t.Errorf("no log line names the record left out:\n%s", r.log)
	}
}

// TestEnrollTokenRefused covers a token Ruralz Control refuses: it is not
// offered again before the lockout's window passed, at doubling intervals,
// unless its file changes.
func TestEnrollTokenRefused(t *testing.T) {
	r := newRig(t)
	text, err := enrolltoken.Token{
		ID: "01J9ZK3M7Q8R2T4V6X8Y0A1B2C", Cluster: testCluster, Secret: make([]byte, enrolltoken.SecretBytes),
		ServerCA: r.auth.ServerCA().Fingerprint(), TrustRoot: mockcontrol.Fingerprint(t, r.auth.Root(0)), Expires: r.clk.Now().Add(time.Hour),
	}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	mockcontrol.WriteToken(t, r.token, text)
	attempt := func() error { return r.enroller.Enroll(t.Context()) }
	if err := attempt(); !hasCode(err, controlstream.CodeToken) {
		t.Fatalf("Enroll() = %v, want %s", err, controlstream.CodeToken)
	}
	for i, wait := range []time.Duration{TokenRetry, 2 * TokenRetry, 4 * TokenRetry, MaxTokenRetry, MaxTokenRetry} {
		r.clk.Advance(wait - time.Second)
		if err := attempt(); !errors.Is(err, ErrTokenRefused) {
			t.Errorf("attempt %d, %v after the refusal: %v, want ErrTokenRefused", i, wait-time.Second, err)
		}
		r.clk.Advance(time.Second)
		if err := attempt(); !hasCode(err, controlstream.CodeToken) {
			t.Errorf("attempt %d, %v after the refusal: %v, want %s", i, wait, err, controlstream.CodeToken)
		}
	}
	if n := len(r.requests); n != 6 {
		t.Errorf("the Node offered the token %d times, want 6", n)
	}
	r.newToken()
	id := r.enroll()
	if id.NodeID.String() != r.nodeID() {
		t.Errorf("node.id = %s, want the data directory's %s", id.NodeID, r.nodeID())
	}
	if strings.Contains(r.log.String(), text) {
		t.Error("the log quotes the token")
	}
}

// hasCode reports whether err carries an RZ code.
func hasCode(err error, code string) bool {
	got, ok := errcode.CodeOf(err)
	return ok && got == code
}

// TestEnrollNodeTaken: RZ-CP-002 makes the next Enrollment use a new
// node.id, which the data directory then holds.
func TestEnrollNodeTaken(t *testing.T) {
	r := newRig(t)
	r.answer = func(*controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
		return nil, errcode.Errorf(controlstream.CodeNodeTaken, "node.id taken")
	}
	if err := r.enroller.Enroll(t.Context()); !hasCode(err, controlstream.CodeNodeTaken) {
		t.Fatalf("Enroll() = %v, want %s", err, controlstream.CodeNodeTaken)
	}
	first := r.nodeID()
	r.answer = r.auth.Enroll
	id := r.enroll()
	if id.NodeID.String() == first || r.requests[1].GetNodeId() != id.NodeID.String() {
		t.Errorf("node.id = %s after %s was taken, request %s", id.NodeID, first, r.requests[1].GetNodeId())
	}
	if r.nodeID() != id.NodeID.String() {
		t.Errorf("the data directory holds node.id %s, want %s", r.nodeID(), id.NodeID)
	}
}

// TestEnrollAnswerLost: an attempt that got no answer may have spent the
// token, so the next one repeats the node.id and the key, and the
// certificate issued before reaches the Node.
func TestEnrollAnswerLost(t *testing.T) {
	r := newRig(t)
	var lost *controlv1.EnrollResponse
	r.answer = func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
		resp, err := r.auth.Enroll(req)
		if err != nil {
			return nil, err
		}
		lost = resp
		return nil, errors.New("the connection was reset")
	}
	if err := r.enroller.Enroll(t.Context()); err == nil || lost == nil {
		t.Fatalf("Enroll() = %v with the answer %v, want an error after the token was spent", err, lost)
	}
	r.answer = r.auth.Enroll
	id := r.enroll()
	if first, second := r.requests[0], r.requests[1]; first.GetNodeId() != second.GetNodeId() || id.NodeID.String() != first.GetNodeId() {
		t.Errorf("the attempts named the node.ids %s and %s, and the Node is %s, want one", first.GetNodeId(), second.GetNodeId(), id.NodeID)
	}
	if !bytes.Equal(id.chain[0], lost.GetCertificateChain()[0]) {
		t.Error("the Node does not hold the certificate of the lost answer")
	}

	// What the next Enrollment offers is new again.
	r.newToken()
	again := r.enroll()
	if again.NodeID == id.NodeID || again.key.Equal(id.key) {
		t.Error("the Enrollment after it repeats the node.id or the key")
	}
}

// TestReenroll covers a Node Ruralz Control no longer accepts: it enrolls
// again under a new node.id and key pair with the token file read again,
// and keeps its trust, removed keys, retirement records and accepted
// sequences.
func TestReenroll(t *testing.T) {
	r := newRig(t)
	first := r.enroll()
	old := r.auth.Signer()
	r.auth.SignWith(r.auth.AddKey(t))
	set, _ := r.auth.AnchorSet()
	r.auth.Retire(t, set.StoreEpoch, r.auth.NodeCA().Fingerprint())
	r.auth.DropKey(t, old, nil)
	acceptTrust(t, r)
	assignment, record := r.auth.Assign(t, digest("a"), "")
	promotion := r.auth.Promote(t, digest("a"))
	if _, err := r.store.Accept(assignment, record, &promotion); err != nil {
		t.Fatal(err)
	}

	if err := r.enroller.Enroll(t.Context()); !errors.Is(err, ErrTokenSpent) {
		t.Fatalf("Enroll() with the token that enrolled this Node = %v, want ErrTokenSpent", err)
	}
	r.restart()
	if err := r.enroller.Enroll(t.Context()); !errors.Is(err, ErrTokenSpent) {
		t.Fatalf("Enroll() with the spent token after a restart = %v, want ErrTokenSpent", err)
	}
	r.newToken()
	id := r.enroll()
	if id.NodeID == first.NodeID || id.key.Equal(first.key) {
		t.Error("the Node kept its node.id or key pair")
	}
	if r.nodeID() != id.NodeID.String() {
		t.Errorf("the data directory holds node.id %s, want %s", r.nodeID(), id.NodeID)
	}
	if id.Assigned() == nil || id.Assigned().Sequence != 1 || id.Promoted() == nil || id.Promoted().Sequence != 1 {
		t.Errorf("accepted sequences = %+v, %+v, want both kept", id.Assigned(), id.Promoted())
	}
	if len(id.former) != 1 || len(id.Retired()) != 1 {
		t.Errorf("the Node keeps %d removed keys and %d retirement records, want 1 and 1", len(id.former), len(id.Retired()))
	}
	r.restart()
	if got := r.store.Current(); got == nil || got.NodeID != id.NodeID {
		t.Errorf("identity after a restart = %+v, want the new one", got)
	}
}

// acceptTrust hands the Node the deployment's newest trust.
func acceptTrust(t testing.TB, r *rig) {
	t.Helper()
	if err := tryTrust(t, r); err != nil {
		t.Fatal(err)
	}
}

// tryTrust hands the Node the deployment's newest trust and returns what
// it answers.
func tryTrust(t testing.TB, r *rig) error {
	t.Helper()
	u := r.auth.TrustUpdate(t)
	anchor, err := controlstream.Envelope(u.GetAnchorSet())
	if err != nil {
		t.Fatal(err)
	}
	links, err := controlstream.Envelopes(u.GetRootLinks())
	if err != nil {
		t.Fatal(err)
	}
	records, err := controlstream.Envelopes(u.GetRetirementRecords())
	if err != nil {
		t.Fatal(err)
	}
	return r.store.AcceptTrust(anchor, links, records)
}

// TestReenrollAcrossTrust covers what an Enrollment that replaces an
// identity does with the trust the Node had.
func TestReenrollAcrossTrust(t *testing.T) {
	// enrolled is a Node with an accepted assignment and promotion.
	enrolled := func(t *testing.T) *rig {
		r := newRig(t)
		r.enroll()
		assignment, record := r.auth.Assign(t, digest("a"), "")
		promotion := r.auth.Promote(t, digest("a"))
		if _, err := r.store.Accept(assignment, record, &promotion); err != nil {
			t.Fatal(err)
		}
		return r
	}
	t.Run("another Cluster starts its own sequences", func(t *testing.T) {
		r := enrolled(t)
		r.auth.Cluster = "prod-us-east"
		r.newToken()
		if id := r.enroll(); id.Assigned() != nil || id.Promoted() != nil || id.Cluster != "prod-us-east" {
			t.Errorf("identity = %+v, want no accepted sequence", id)
		}
	})
	t.Run("another Environment of the Cluster keeps them", func(t *testing.T) {
		r := enrolled(t)
		r.auth.Environment = "staging"
		r.newToken()
		if id := r.enroll(); id.Assigned() == nil || id.Environment != "staging" {
			t.Errorf("identity = %+v, want the accepted sequence kept", id)
		}
	})
	t.Run("another trust root replaces the trust", func(t *testing.T) {
		r := enrolled(t)
		r.auth = mockcontrol.NewAuthority(t, r.clk, testCluster, testEnvironment)
		r.answer = r.auth.Enroll
		r.newToken()
		id := r.enroll()
		if id.Assigned() != nil || len(id.roots.Roots) != 1 || id.roots.Roots[0].KeyID != mockcontrol.KeyID(t, r.auth.Root(0)) {
			t.Errorf("identity = %+v, want the new deployment's trust alone", id)
		}
	})
	t.Run("a chain beyond the retained links replaces the trust", func(t *testing.T) {
		r := enrolled(t)
		r.auth.RotateRoot(t)
		r.auth.RotateRoot(t)
		r.auth.Publish(t, nil)
		r.auth.DropLinks(2)
		r.newToken()
		if id := r.enroll(); len(id.roots.Roots) != 1 {
			t.Errorf("the chain holds %d roots, want the pinned one", len(id.roots.Roots))
		}
	})
	t.Run("an older anchor set of the same root is refused", func(t *testing.T) {
		r := enrolled(t)
		_, stale := r.auth.AnchorSet()
		r.auth.Publish(t, nil)
		acceptTrust(t, r)
		r.answer = func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
			resp, err := r.auth.Enroll(req)
			if err == nil {
				resp.AnchorSet = controlstream.Signed(stale)
			}
			return resp, err
		}
		r.newToken()
		before := r.store.Current()
		if err := r.enroller.Enroll(t.Context()); !errors.Is(err, ErrStale) || r.store.Current() != before {
			t.Errorf("Enroll() = %v, want ErrStale and the identity kept", err)
		}
	})
	t.Run("a root the Node saw replaced is refused", func(t *testing.T) {
		r := enrolled(t)
		_, stale := r.auth.AnchorSet()
		r.auth.RotateRoot(t)
		r.auth.Publish(t, nil)
		acceptTrust(t, r)
		r.answer = func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
			resp, err := r.auth.Enroll(req)
			if err == nil {
				resp.AnchorSet, resp.RootLinks = controlstream.Signed(stale), nil
			}
			return resp, err
		}
		r.newToken()
		before := r.store.Current()
		if err := r.enroller.Enroll(t.Context()); !errors.Is(err, ErrStale) || r.store.Current() != before {
			t.Errorf("Enroll() = %v, want ErrStale and the identity kept", err)
		}
	})
	t.Run("a retired deployment is refused", func(t *testing.T) {
		r := enrolled(t)
		set, _ := r.auth.AnchorSet()
		record := r.auth.Retire(t, set.StoreEpoch, set.ServerCAFingerprint)
		old, oldEnv := r.auth.AnchorSet()
		r.auth.Publish(t, mockcontrol.OpenEpoch)
		acceptTrust(t, r)
		if !r.store.Current().Refuses(old.StoreEpoch, old.ServerCAFingerprint) {
			t.Fatal("the Node does not hold the retirement record")
		}
		r.answer = func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
			resp, err := r.auth.Enroll(req)
			if err == nil {
				resp.AnchorSet, resp.RetirementRecords = controlstream.Signed(oldEnv), nil
			}
			return resp, err
		}
		r.newToken()
		if err := r.enroller.Enroll(t.Context()); !errors.Is(err, ErrRetired) {
			t.Errorf("Enroll() = %v, want ErrRetired (record %s)", err, record.KeyID)
		}
	})
}

// TestTokenFile covers what RURALZ_ENROLLMENT_TOKEN_FILE may hold.
func TestTokenFile(t *testing.T) {
	r := newRig(t)
	token := r.auth.Token(t)
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	c, err := TokenFile{Path: write("padded", "\n  "+token+" \r\n")}.Read(t.Context())
	if err != nil || c.Token != token || c.Cluster != testCluster || !c.OneTime || c.ServerCA != r.auth.ServerCA().Fingerprint() || c.TrustRoot != mockcontrol.Fingerprint(t, r.auth.Root(0)) {
		t.Errorf("Read() = %v, %v", c, err)
	}
	if s := c.String(); strings.Contains(s, token) {
		t.Errorf("String() = %q quotes the token", s)
	}
	if err := os.Symlink(write("target", token), filepath.Join(dir, "link")); err == nil {
		if c, err := (TokenFile{Path: filepath.Join(dir, "link")}).Read(t.Context()); err != nil || c.Token != token {
			t.Errorf("Read() through a symbolic link = %v, %v", c, err)
		}
	}
	for name, path := range map[string]string{
		"missing": filepath.Join(dir, "none"), "a directory": dir, "empty": write("empty", ""), "another credential": write("jwt", "eyJhbGciOiJSUzI1NiJ9.e30.c2ln"),
		"cut": write("cut", token[:len(token)-3]), "too large": write("large", strings.Repeat(" ", enrollcred.MaxTokenBytes+1)),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := TokenFile{Path: path}.Read(t.Context())
			if !errors.Is(err, ErrCredential) || strings.Contains(err.Error(), token[:40]) {
				t.Errorf("Read() = %v, want ErrCredential without the content", err)
			}
		})
	}
}

// projectToken puts a service account token in the rig's token file, and
// the fingerprints of ca and root beside it, "" for a file that is missing.
func (r *rig) projectToken(token, ca, root string) {
	r.t.Helper()
	for name, content := range map[string]string{
		filepath.Base(r.token): token, enrollcred.ServerCAFile: ca, enrollcred.TrustRootFile: root,
	} {
		path := filepath.Join(filepath.Dir(r.token), name)
		if content == "" {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				r.t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(path, []byte(content+"\n"), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
}

// TestEnrollServiceAccountToken covers a Kubernetes pod's credential: its
// projected service account token, which names no Cluster and is no
// one-time token. The fingerprints beside it pin the dial and the answer,
// Ruralz Control names the Cluster, and the same token enrolls the Node
// again. Without both fingerprints it is never sent.
func TestEnrollServiceAccountToken(t *testing.T) {
	const jwt = "eyJhbGciOiJSUzI1NiJ9.e30.c2ln"
	r := newRig(t)
	r.answer = func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
		if req.GetToken() != jwt {
			t.Errorf("the Node sent %q, want the service account token", req.GetToken())
		}
		return r.auth.Answer(req)
	}
	ca, root := r.auth.ServerCA().Fingerprint(), mockcontrol.Fingerprint(t, r.auth.Root(0))
	r.projectToken(jwt, ca, root)
	c, err := TokenFile{Path: r.token}.Read(t.Context())
	if want := (Credential{Token: jwt, ServerCA: ca, TrustRoot: root}); err != nil || c != want {
		t.Fatalf("Read() = %+v, %v, want %+v", c, err, want)
	}
	if s := c.String(); strings.Contains(s, jwt) {
		t.Errorf("String() = %q quotes the token", s)
	}
	first := r.enroll()
	if first.Cluster != testCluster || first.Environment != testEnvironment || len(r.pins) != 1 || r.pins[0] != ca {
		t.Errorf("identity = %s/%s over the pins %v, want the answer's Cluster over %s", first.Cluster, first.Environment, r.pins, ca)
	}
	if len(r.clusters) != 1 || r.clusters[0] != "" || r.store.Cluster() != testCluster {
		t.Errorf("a regional relay is good for the Clusters %q, then %q, want one that the answer names, then %s", r.clusters, r.store.Cluster(), testCluster)
	}
	if again := r.enroll(); again.NodeID == first.NodeID {
		t.Errorf("the second Enrollment kept node.id %s", again.NodeID)
	}

	other := "sha256:" + strings.Repeat("0a", 32)
	for name, tc := range map[string]struct {
		ca, root string
		want     error
		sent     bool
	}{
		"another trust root's fingerprint": {ca, other, ErrAnswer, true},
		"another server CA's fingerprint":  {other, root, ErrAnswer, true},
		"no trust root fingerprint":        {ca, "", ErrCredential, false},
		"no server CA fingerprint":         {"", root, ErrCredential, false},
	} {
		t.Run(name, func(t *testing.T) {
			r.projectToken(jwt, tc.ca, tc.root)
			before := len(r.requests)
			if err := r.enroller.Enroll(t.Context()); !errors.Is(err, tc.want) {
				t.Errorf("Enroll() = %v, want %v", err, tc.want)
			}
			if sent := len(r.requests) > before; sent != tc.sent {
				t.Errorf("the token was sent %v, want %v", sent, tc.sent)
			}
		})
	}
	if strings.Contains(r.log.String(), jwt) {
		t.Error("the log quotes the token")
	}
}

// TestEnrollerWithoutCredential: a Node without a token file cannot enroll,
// and says so.
func TestEnrollerWithoutCredential(t *testing.T) {
	r := newRig(t)
	e, err := NewEnroller(EnrollerConfig{Store: r.store, Version: testVersion, SchemaLevels: map[string]uint32{"a": 1}, Dial: func(Credential) (Caller, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Enroll(t.Context()); !errors.Is(err, ErrNoCredential) {
		t.Errorf("Enroll() = %v, want ErrNoCredential", err)
	}
	if _, err := NewEnroller(EnrollerConfig{Store: r.store}); !errors.Is(err, ErrConfig) {
		t.Errorf("NewEnroller without its fields = %v, want ErrConfig", err)
	}
	if _, err := NewStore(Config{}); !errors.Is(err, ErrConfig) {
		t.Errorf("NewStore without its fields = %v, want ErrConfig", err)
	}
}

// keyOf returns the online key of an identity by the authority's key.
func keyOf(t *testing.T, i *Identity, k *ecdsa.PrivateKey) *ecdsa.PublicKey {
	t.Helper()
	return i.Keys()[mockcontrol.KeyID(t, k)]
}
