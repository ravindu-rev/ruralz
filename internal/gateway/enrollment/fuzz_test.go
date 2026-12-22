// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// FuzzEnrollResponse is the target of the one message Ruralz Control sends
// outside a stream (docs/engineering/03-testing-and-quality-strategy.md
// "Fuzzing"): whatever answers Enroll, the Node takes an identity of its
// token's Cluster and trust root that it can read again after a restart,
// or keeps what it had. certify puts a certificate for the request at the
// front of the chain, sign valid root signatures on the payloads as they
// are, so a run reaches what lies behind those checks, and enrolled starts
// from a Node that holds an identity.
func FuzzEnrollResponse(f *testing.F) {
	r := newRig(f)
	var last *controlv1.EnrollResponse
	r.answer = func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
		resp, err := r.auth.Enroll(req)
		last = resp
		return resp, err
	}
	id := r.enroll()
	held, err := r.dir.ReadFile(nodedir.IdentityFile, 1<<20)
	if err != nil {
		f.Fatal(err)
	}
	set, _ := r.auth.AnchorSet()
	valid := last
	r.auth.RotateRoot(f)
	r.auth.Retire(f, set.StoreEpoch, r.auth.NodeCA().Fingerprint())
	r.auth.Publish(f, mockcontrol.PluginPolicy(`{"allowUnsigned":true}`))
	r.newToken()
	r.enroll()
	rotated := last
	text := r.auth.Token(f)
	mockcontrol.WriteToken(f, r.token, text)
	token, err := enrolltoken.Parse(text)
	if err != nil {
		f.Fatal(err)
	}
	for _, edit := range []func(m *controlv1.EnrollResponse){
		func(*controlv1.EnrollResponse) {},
		func(m *controlv1.EnrollResponse) { m.Cluster = "prod-us-east" },
		func(m *controlv1.EnrollResponse) { m.Environment = "" },
		func(m *controlv1.EnrollResponse) { m.CertificateChain = nil },
		func(m *controlv1.EnrollResponse) { m.ServerCa = nil },
		func(m *controlv1.EnrollResponse) { m.TrustRoot = []byte("root") },
		func(m *controlv1.EnrollResponse) { m.RootLinks = nil },
		func(m *controlv1.EnrollResponse) { m.AnchorSet = &controlv1.Signed{} },
		func(m *controlv1.EnrollResponse) { m.AnchorSet.Payload = []byte(`{"version":1}`) },
	} {
		for _, base := range []*controlv1.EnrollResponse{valid, rotated} {
			m := proto.CloneOf(base)
			edit(m)
			b, err := proto.Marshal(m)
			if err != nil {
				f.Fatal(err)
			}
			f.Add(b, true, false, false)
			f.Add(b, true, false, true)
			f.Add(b, true, true, true)
			f.Add(b, false, false, false)
		}
	}
	f.Fuzz(func(t *testing.T, data []byte, certify, sign, enrolled bool) {
		m := new(controlv1.EnrollResponse)
		if proto.Unmarshal(data, m) != nil {
			return // the call fails
		}
		if sign {
			for _, o := range append(append(m.GetRootLinks(), m.GetRetirementRecords()...), m.GetAnchorSet()) {
				if o != nil {
					env := mockcontrol.SignPayload(t, r.auth.Root(0), o.GetPayload())
					o.KeyId, o.Signature = env.KeyID, env.Signature
				}
			}
		}
		r.t = t
		before := []byte(nil)
		if enrolled {
			before = held
			if err := r.lock.WriteFile(nodedir.IdentityFile, held); err != nil {
				t.Fatal(err)
			}
		} else if err := r.lock.Remove(nodedir.IdentityFile); err != nil {
			t.Fatal(err)
		}
		r.log = &syncBuffer{}
		r.requests, r.pins, r.changes = nil, nil, nil
		r.answer = func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
			if certify && len(m.GetCertificateChain()) > 0 {
				chain, err := r.auth.Certify(req.GetCsr(), nodecert.Identity{Cluster: m.GetCluster(), NodeID: req.GetNodeId()})
				if err != nil {
					return nil, err
				}
				m.CertificateChain[0] = chain[0]
			}
			return m, nil
		}
		r.restart()
		had := r.store.Current()
		if (had != nil) != enrolled {
			t.Fatalf("the Node holds %+v at start, enrolled is %t", had, enrolled)
		}
		if err := r.enroller.Enroll(t.Context()); err != nil {
			if r.store.Current() != had {
				t.Fatalf("a refused answer (%v) changed the identity", err)
			}
			if b, _ := r.dir.ReadFile(nodedir.IdentityFile, 1<<20); !bytes.Equal(b, before) {
				t.Fatalf("a refused answer (%v) changed identity.json", err)
			}
			return
		}
		got := r.store.Current()
		if got == had || got.Cluster != token.Cluster || got.Environment == "" || got.Environment != m.GetEnvironment() || had != nil && got.NodeID == id.NodeID {
			t.Fatalf("the Node enrolled as %s of %q in %q with a token of %q", got.NodeID, got.Cluster, got.Environment, token.Cluster)
		}
		r.restart()
		again := r.store.Current()
		if again == nil || again.NodeID != got.NodeID || again.AnchorSetVersion() != got.AnchorSetVersion() || len(again.Retired()) != len(got.Retired()) || again.Expires() != got.Expires() {
			t.Fatalf("a restarted Node holds %+v, want %+v", again, got)
		}
	})
}
