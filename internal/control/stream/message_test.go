// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
)

// nonce returns a nonce of the documented length.
func nonce() []byte { return bytes.Repeat([]byte{7}, controlstream.NonceBytes) }

// digestText is a digest's text.
var digestText = "sha256:" + strings.Repeat("ab", 32)

// wireSigned returns a signed object of the documented form.
func wireSigned() *controlv1.Signed {
	return &controlv1.Signed{Payload: []byte("{}"), KeyId: digestText, Signature: []byte{1}}
}

// levels returns n schema levels.
func levels(n int) map[string]uint32 {
	out := map[string]uint32{}
	for i := range n {
		out[fmt.Sprintf("ruralz/v%d", i)] = 1
	}
	return out
}

// TestHelloFields: a Hello whose fields lack their documented form, or hold
// more than a replica keeps, is malformed; a binary_version that is no
// version counts as none.
func TestHelloFields(t *testing.T) {
	early := &timestamppb.Timestamp{Seconds: -5}
	bad := &timestamppb.Timestamp{Seconds: 1, Nanos: -1}
	cases := []struct {
		name string
		h    *controlv1.Hello
		ok   bool
	}{
		{"empty", &controlv1.Hello{}, true},
		{"complete", &controlv1.Hello{
			ActiveDigest: digestText, LkgDigest: digestText, BinaryVersion: "0.2.0", SchemaLevels: levels(maxLevels), LastNonce: nonce(),
			StoreEpoch: timestamppb.New(testStart()), AssignmentSeq: 4, AnchorSetVersion: timestamppb.New(testStart()), RevocationSeq: 9,
			RetirementRecords: slices.Repeat([]*controlv1.Signed{wireSigned()}, maxPresented),
		}, true},
		{"an active digest that is none", &controlv1.Hello{ActiveDigest: "sha256:zz"}, false},
		{"an LKG digest that is none", &controlv1.Hello{LkgDigest: "x"}, false},
		{"too many schema levels", &controlv1.Hello{SchemaLevels: levels(maxLevels + 1)}, false},
		{"a schema level without a name", &controlv1.Hello{SchemaLevels: map[string]uint32{"": 1}}, false},
		{"a schema level with a control character", &controlv1.Hello{SchemaLevels: map[string]uint32{"a\nb": 1}}, false},
		{"a long schema level name", &controlv1.Hello{SchemaLevels: map[string]uint32{strings.Repeat("a", maxLevelName+1): 1}}, false},
		{"a short nonce", &controlv1.Hello{LastNonce: nonce()[1:]}, false},
		{"an invalid store_epoch", &controlv1.Hello{StoreEpoch: bad}, false},
		{"a store_epoch before 1970", &controlv1.Hello{StoreEpoch: early}, false},
		{"a sequence without a store_epoch", &controlv1.Hello{AssignmentSeq: 1}, false},
		{"an anchor_set_version before 1970", &controlv1.Hello{AnchorSetVersion: early}, false},
		{"too many retirement records", &controlv1.Hello{RetirementRecords: slices.Repeat([]*controlv1.Signed{wireSigned()}, maxPresented+1)}, false},
		{"a retirement record without a signature", &controlv1.Hello{RetirementRecords: []*controlv1.Signed{{Payload: []byte("{}"), KeyId: digestText}}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := readHello(c.h); (err == nil) != c.ok || err != nil && !errors.Is(err, controlstream.ErrMalformed) {
				t.Errorf("readHello = %v, want ok %v", err, c.ok)
			}
		})
	}
	for version, want := range map[string]string{
		"0.2.0": "0.2.0", "1.4.0-rc.1": "1.4.0-rc.1", "": "", "devel": "", "0.2.0-\x00": "", "0.2.0-" + strings.Repeat("1", 80): "",
	} {
		h, err := readHello(&controlv1.Hello{BinaryVersion: version})
		if err != nil || h.version != want {
			t.Errorf("binary_version %q reads %q, %v, want %q", version, h.version, err, want)
		}
	}
}

// request wraps a message of a Node.
func request(m any) *controlv1.StreamRequest {
	switch m := m.(type) {
	case *controlv1.Hello:
		return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Hello{Hello: m}}
	case *controlv1.Ack:
		return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: m}}
	case *controlv1.Nack:
		return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Nack{Nack: m}}
	case *controlv1.Heartbeat:
		return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Heartbeat{Heartbeat: m}}
	case *controlv1.RenewRequest:
		return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_RenewRequest{RenewRequest: m}}
	default:
		return &controlv1.StreamRequest{}
	}
}

// TestInboxRefusesMalformedMessages: every message after the Hello is read
// field by field; one that lacks its documented form ends the stream, and
// one of a kind this release does not know changes nothing.
func TestInboxRefusesMalformedMessages(t *testing.T) {
	p384 := must(ecdsa.GenerateKey(elliptic.P384(), rand.Reader))(t)
	wrongCurve := must(x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, p384))(t)
	counters := map[string]*controlv1.RolloutCounters{}
	for i := range maxCounted + 1 {
		counters[fmt.Sprint(i)] = &controlv1.RolloutCounters{}
	}
	large := &controlv1.Signed{Payload: make([]byte, controlstream.MaxNackDetail+1), KeyId: digestText, Signature: []byte{1}}
	cases := []struct {
		name string
		m    any
		ok   bool
	}{
		{"a second Hello", &controlv1.Hello{}, false},
		{"a message of an unknown kind", nil, true},

		{"an Ack", &controlv1.Ack{Nonce: nonce(), Digest: digestText, StoreEpoch: timestamppb.New(testStart()), AssignmentSeq: 1}, true},
		{"an Ack with a signature", &controlv1.Ack{Nonce: nonce(), Signature: wireSigned()}, true},
		{"an Ack without a nonce", &controlv1.Ack{Digest: digestText}, false},
		{"an Ack with a short nonce", &controlv1.Ack{Nonce: nonce()[1:]}, false},
		{"an Ack of no digest", &controlv1.Ack{Nonce: nonce(), Digest: "x"}, false},
		{"an Ack with an invalid epoch", &controlv1.Ack{Nonce: nonce(), StoreEpoch: &timestamppb.Timestamp{Seconds: -1}}, false},
		{"an Ack with half a signature", &controlv1.Ack{Nonce: nonce(), Signature: &controlv1.Signed{Payload: []byte("{}")}}, false},
		{"an Ack that signs too much", &controlv1.Ack{Nonce: nonce(), Signature: large}, false},

		{"a Nack", &controlv1.Nack{Nonce: nonce(), Code: "RZ-CFG-033", Digest: digestText}, true},
		{"a failed re-hash", &controlv1.Nack{Code: codeDigest, Digest: digestText}, true},
		{"a Nack without a nonce", &controlv1.Nack{Code: "RZ-CFG-033"}, false},
		{"a Nack with a short nonce", &controlv1.Nack{Nonce: nonce()[1:], Code: codeDigest}, false},
		{"a Nack without a code", &controlv1.Nack{Nonce: nonce()}, false},
		{"a Nack with a code that is none", &controlv1.Nack{Nonce: nonce(), Code: "E_FAIL"}, false},
		{"a Nack of no digest", &controlv1.Nack{Nonce: nonce(), Code: codeDigest, Digest: "x"}, false},

		{"an empty Heartbeat", &controlv1.Heartbeat{}, true},
		{"a Heartbeat with an active digest that is none", &controlv1.Heartbeat{ActiveDigest: "x"}, false},
		{"a Heartbeat with an LKG digest that is none", &controlv1.Heartbeat{LkgDigest: "x"}, false},
		{"a Heartbeat with an active key ID that is none", &controlv1.Heartbeat{ActiveSigningKeyId: "x"}, false},
		{"a Heartbeat with an LKG key ID that is none", &controlv1.Heartbeat{LkgSigningKeyId: "x"}, false},
		{"a Heartbeat with too many levels", &controlv1.Heartbeat{SchemaLevels: levels(maxLevels + 1)}, false},
		{"a Heartbeat with counters of too many Rollouts", &controlv1.Heartbeat{RolloutCounters: counters}, false},
		{"counters without a Rollout", &controlv1.Heartbeat{RolloutCounters: map[string]*controlv1.RolloutCounters{"": {}}}, false},
		{"counters of a Rollout with a control character", &controlv1.Heartbeat{RolloutCounters: map[string]*controlv1.RolloutCounters{"a\tb": {}}}, false},
		{"counters of a Rollout with a long name", &controlv1.Heartbeat{RolloutCounters: map[string]*controlv1.RolloutCounters{strings.Repeat("r", maxRolloutID+1): {}}}, false},
		{"a served key without an issuer", &controlv1.Heartbeat{RevokedKeysServed: []*controlv1.ServedKey{{Kid: "k"}}}, false},

		{"a renewal", &controlv1.RenewRequest{Csr: must(nodecert.Request(newKey(t)))(t)}, true},
		{"a renewal without a CSR", &controlv1.RenewRequest{}, false},
		{"a renewal whose CSR is none", &controlv1.RenewRequest{Csr: []byte("csr")}, false},
		{"a renewal of another curve", &controlv1.RenewRequest{Csr: wrongCurve}, false},
		{"a renewal with a large CSR", &controlv1.RenewRequest{Csr: make([]byte, controlstream.MaxEnrollBytes+1)}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var b inbox
			err := b.put(request(c.m))
			if (err == nil) != c.ok || err != nil && !errors.Is(err, controlstream.ErrMalformed) {
				t.Fatalf("put = %v, want ok %v", err, c.ok)
			}
			if want := map[bool]int{true: 1}[c.ok && c.m != nil]; len(b.take()) != want {
				t.Errorf("the inbox holds something else than %d messages", want)
			}
		})
	}
}

// TestInboxIsBounded: of Heartbeats and RenewRequests only the newest
// waits, and more answers than a Node owes end the stream.
func TestInboxIsBounded(t *testing.T) {
	var b inbox
	first, second := must(nodecert.Request(newKey(t)))(t), must(nodecert.Request(newKey(t)))(t)
	for i, m := range []any{
		&controlv1.Heartbeat{RevocationSeq: 1}, &controlv1.RenewRequest{Csr: first},
		&controlv1.Heartbeat{RevocationSeq: 2}, &controlv1.RenewRequest{Csr: second},
	} {
		if err := b.put(request(m)); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
	}
	items := b.take()
	if len(items) != 2 || items[0].(beatMsg).revocation != 2 || !bytes.Equal(items[1].(renewMsg).csr, second) {
		t.Errorf("the inbox holds %+v, want the newest Heartbeat and RenewRequest", items)
	}
	for i := range maxAnswers {
		if err := b.put(request(&controlv1.Ack{Nonce: nonce()})); err != nil {
			t.Fatalf("answer %d: %v", i, err)
		}
	}
	if err := b.put(request(&controlv1.Ack{Nonce: nonce()})); !errors.Is(err, controlstream.ErrMalformed) {
		t.Errorf("answer %d = %v", maxAnswers, err)
	}
	b.take()
	if err := b.put(request(&controlv1.Ack{Nonce: nonce()})); err != nil {
		t.Errorf("an answer after the others were handled = %v", err)
	}
}

// TestHeartbeatStatus: a Heartbeat's fields become the Node's status, the
// revoked keys it serves cut to what a replica keeps, and a Heartbeat that
// changes nothing but counters is recognized.
func TestHeartbeatStatus(t *testing.T) {
	served := []*controlv1.ServedKey{{Issuer: "https://idp.example", Kid: "k1"}}
	h := &controlv1.Heartbeat{
		ActiveDigest: digestText, LkgDigest: digestText, SchemaLevels: levels(1), Ready: true, Draining: true, RevocationSeq: 3,
		ActiveSigningKeyId: digestText, LkgSigningKeyId: digestText, RevokedKeysServed: served,
		RolloutCounters: map[string]*controlv1.RolloutCounters{"r1": {Requests: 9, ServerErrors: 2, Rejections: 1}},
	}
	b, err := readHeartbeat(h)
	if err != nil {
		t.Fatal(err)
	}
	var st fleet.NodeStatus
	if b.sameStatus(&st) {
		t.Error("a first Heartbeat changes nothing")
	}
	b.apply(&st)
	if st.ActiveDigest.String() != digestText || st.LKGDigest.String() != digestText || st.ActiveSigningKeyID != digestText || st.LKGSigningKeyID != digestText ||
		!st.Ready || !st.Draining || len(st.SchemaLevels) != 1 || st.Counters["r1"] != (fleet.Counters{Requests: 9, ServerErrors: 2, Rejections: 1}) ||
		len(st.RevokedKeysServed) != 1 || st.RevokedKeysServed[0] != (fleet.ServedKey{Issuer: "https://idp.example", KeyID: "k1"}) || st.RevokedKeysCut {
		t.Errorf("status = %+v", st)
	}
	h.RolloutCounters["r1"].Requests++
	if b, err = readHeartbeat(h); err != nil || !b.sameStatus(&st) {
		t.Errorf("a Heartbeat with other counters is another status, %v", err)
	}
	h.Ready = false
	if b, err = readHeartbeat(h); err != nil || b.sameStatus(&st) {
		t.Errorf("a Heartbeat that is not ready is the same status, %v", err)
	}
	for i := range 200 {
		h.RevokedKeysServed = append(h.RevokedKeysServed, &controlv1.ServedKey{Issuer: "https://idp.example/" + strings.Repeat("x", 100), Kid: fmt.Sprint(i)})
	}
	if b, err = readHeartbeat(h); err != nil || !b.servedCut || len(b.served) > maxServedText/100 {
		t.Errorf("%d served keys kept, cut %v, %v", len(b.served), b.servedCut, err)
	}
}

// TestNackDetail: a Nack's detail is a Node's text, kept without control
// characters and within its bound.
func TestNackDetail(t *testing.T) {
	n, err := readNack(&controlv1.Nack{Nonce: nonce(), Code: codeDigest, Class: controlv1.NackClass_NACK_CLASS_DETERMINISTIC, Detail: "a\x1b[31m\nb\xff" + strings.Repeat("é", controlstream.MaxNackDetail)})
	if err != nil || !n.deterministic || !strings.HasPrefix(n.detail, "a [31m b\uFFFD") || len(n.detail) > controlstream.MaxNackDetail || strings.ToValidUTF8(n.detail, "") != n.detail {
		t.Errorf("detail of %d bytes %.20q, deterministic %v, %v", len(n.detail), n.detail, n.deterministic, err)
	}
	if n, err = readNack(&controlv1.Nack{Nonce: nonce(), Code: codeDigest}); err != nil || n.deterministic {
		t.Errorf("a Nack without a class is deterministic %v, %v", n.deterministic, err)
	}
}

// TestAges: a report's ages never put a time after now.
func TestAges(t *testing.T) {
	now := testStart()
	if got := ago(now, milli(-time.Second)); !got.Equal(now) {
		t.Errorf("a time after now became %s", got)
	}
	if got := ago(now, milli(1500*time.Millisecond)); !got.Equal(now.Add(-1500 * time.Millisecond)) {
		t.Errorf("1.5 s ago became %s", got)
	}
}
