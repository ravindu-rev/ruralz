// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// RZ codes a Node reports that a stream acts on.
const (
	// codeDigest is RZ-CFG-027: a patched Revision or a re-hashed one does
	// not hash to its digest.
	codeDigest = "RZ-CFG-027"
	// codeSignature is RZ-CFG-033: a signature does not verify, that of a
	// Plugin included.
	codeSignature = "RZ-CFG-033"
	// codePolicyArtifact and codePinned are RZ-CFG-054 and RZ-CFG-063: a
	// policy artifact, and content pinned by digest, that is unavailable or
	// refused, for its signature too.
	codePolicyArtifact = "RZ-CFG-054"
	codePinned         = "RZ-CFG-063"
)

// Bounds of what a Node's messages may hold (targets): what a replica keeps
// of a Node, and forwards to the leader, never grows past them.
const (
	maxLevels      = 16
	maxLevelName   = 128
	maxVersionText = 64
	// maxCounted bounds the Rollouts of a Heartbeat's counters, of which a
	// Node reports two: that of its active Revision and the one before.
	maxCounted   = 8
	maxRolloutID = 64
	// maxServedText bounds the issuers and kids kept of a Heartbeat's
	// revokedKeysServed.
	maxServedText = 16 << 10
	// maxPresented bounds the retirement records of a Hello.
	maxPresented = 64
)

// malformed returns an error the Node reads as an invalid argument.
func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: %s", controlstream.ErrMalformed, fmt.Sprintf(format, args...))
}

// helloMsg is a Hello whose fields have their documented form.
type helloMsg struct {
	active, lkg controlstore.Digest
	// version is empty for a Hello without a valid one, which counts as the
	// first ruralz.control.v1 release.
	version string
	levels  map[string]uint32
	// fence is that of the highest assignment the Node accepted.
	fence      controlstore.Fence
	anchorSet  uint64
	revocation uint64
	retired    []signed.Envelope
}

// ackMsg is an Ack.
type ackMsg struct {
	nonce     []byte
	ref       fleet.AssignmentRef
	signature *signed.Envelope
}

// nackMsg is a Nack; its nonce is empty for a failed re-hash.
type nackMsg struct {
	nonce         []byte
	code          string
	deterministic bool
	detail        string
	digest        controlstore.Digest
	// signatureFailed is set when code is that of an artifact whose signature
	// did not pass.
	signatureFailed bool
}

// beatMsg is a Heartbeat.
type beatMsg struct {
	active, lkg       controlstore.Digest
	activeKey, lkgKey string
	levels            map[string]uint32
	ready, draining   bool
	revocation        uint64
	counters          map[string]fleet.Counters
	served            []fleet.ServedKey
	servedCut         bool
}

// renewMsg is a RenewRequest. proof is the Node's signature over its certificate
// request, nil of a Node before release 0.6.0.
type renewMsg struct {
	csr   []byte
	proof *signed.Envelope
}

// digestOf reads a digest, zero for the empty text of a Node without one.
func digestOf(field, s string) (controlstore.Digest, error) {
	if s == "" {
		return controlstore.Digest{}, nil
	}
	d, err := controlstore.ParseDigest(s)
	if err != nil {
		return controlstore.Digest{}, malformed("%s is no digest", field)
	}
	return d, nil
}

// keyIDOf reads a signing key's ID, empty for none.
func keyIDOf(field, s string) (string, error) {
	if s != "" && !signed.IsDigest(s) {
		return "", malformed("%s is no key ID", field)
	}
	return s, nil
}

// nonceOf reads a nonce, or none where the message may lack one.
func nonceOf(b []byte, optional bool) ([]byte, error) {
	if len(b) == controlstream.NonceBytes || optional && len(b) == 0 {
		return b, nil
	}
	return nil, malformed("a nonce of %d bytes", len(b))
}

// levelsOf reads the schema levels, by apiVersion.
func levelsOf(m map[string]uint32) (map[string]uint32, error) {
	if len(m) > maxLevels {
		return nil, malformed("schema_levels of %d apiVersions", len(m))
	}
	for name := range m {
		if name == "" || len(name) > maxLevelName || clean(name, maxLevelName) != name {
			return nil, malformed("schema_levels names an apiVersion of %d bytes", len(name))
		}
	}
	return m, nil
}

// versionOf returns a Node's binary version, empty for a text that is none, which
// counts as the first ruralz.control.v1 release.
func versionOf(v string) string {
	if len(v) > maxVersionText || clean(v, maxVersionText) != v {
		return ""
	}
	if _, err := controlstore.ParseVersion(v); err != nil {
		return ""
	}
	return v
}

// checkCounters checks the counters that a Node keeps, by rolloutId.
func checkCounters[T any](m map[string]T) error {
	if len(m) > maxCounted {
		return malformed("rollout_counters of %d Rollouts", len(m))
	}
	for id := range m {
		if id == "" || len(id) > maxRolloutID || clean(id, maxRolloutID) != id {
			return malformed("rollout_counters names a Rollout of %d bytes", len(id))
		}
	}
	return nil
}

// servedOf returns the revoked keys that a Node still sees served, as many as
// maxServedText holds; cut is true when there were more.
func servedOf(keys []fleet.ServedKey) (kept []fleet.ServedKey, cut bool, err error) {
	text := 0
	for i, k := range keys {
		if text += len(k.Issuer) + len(k.KeyID); text > maxServedText {
			return slices.Clone(keys[:i]), true, nil
		}
		if k.Issuer == "" || strings.ToValidUTF8(k.Issuer+k.KeyID, "") != k.Issuer+k.KeyID {
			return nil, false, malformed("revoked_keys_served names a key without an issuer")
		}
	}
	return keys, false, nil
}

// readHello reads a Hello.
func readHello(m *controlv1.Hello) (helloMsg, error) {
	h := helloMsg{revocation: m.GetRevocationSeq(), version: versionOf(m.GetBinaryVersion())}
	var err error
	if h.active, err = digestOf("active_digest", m.GetActiveDigest()); err != nil {
		return helloMsg{}, err
	}
	if h.lkg, err = digestOf("lkg_digest", m.GetLkgDigest()); err != nil {
		return helloMsg{}, err
	}
	if h.levels, err = levelsOf(m.GetSchemaLevels()); err != nil {
		return helloMsg{}, err
	}
	// The nonce of the last message only shows which one the Node got: what
	// it runs is what its digest and sequences say.
	if _, err = nonceOf(m.GetLastNonce(), true); err != nil {
		return helloMsg{}, err
	}
	if h.fence.Epoch, err = controlstream.Nanos(m.GetStoreEpoch()); err != nil {
		return helloMsg{}, err
	}
	if h.fence.Seq = m.GetAssignmentSeq(); h.fence.Epoch == 0 && h.fence.Seq != 0 {
		return helloMsg{}, malformed("assignment_seq %d without a store_epoch", h.fence.Seq)
	}
	if h.anchorSet, err = controlstream.Nanos(m.GetAnchorSetVersion()); err != nil {
		return helloMsg{}, err
	}
	if n := len(m.GetRetirementRecords()); n > maxPresented {
		return helloMsg{}, malformed("%d retirement_records", n)
	}
	if h.retired, err = controlstream.Envelopes(m.GetRetirementRecords()); err != nil {
		return helloMsg{}, err
	}
	return h, nil
}

// readAck reads an Ack. What it says beside its nonce depends on the
// message it answers, which the session knows.
func readAck(m *controlv1.Ack) (ackMsg, error) {
	nonce, err := nonceOf(m.GetNonce(), false)
	if err != nil {
		return ackMsg{}, err
	}
	a := ackMsg{nonce: nonce, ref: fleet.AssignmentRef{Seq: m.GetAssignmentSeq()}}
	if a.ref.Digest, err = digestOf("digest", m.GetDigest()); err != nil {
		return ackMsg{}, err
	}
	if a.ref.Epoch, err = controlstream.Nanos(m.GetStoreEpoch()); err != nil {
		return ackMsg{}, err
	}
	if a.signature, err = bySelf(m.GetSignature()); err != nil {
		return ackMsg{}, err
	}
	return a, nil
}

// bySelf reads an object that the Node signed, nil for none.
func bySelf(m *controlv1.Signed) (*signed.Envelope, error) {
	if m == nil {
		return nil, nil //nolint:nilnil // a message may lack it, which is no error.
	}
	env, err := controlstream.Envelope(m)
	if err != nil {
		return nil, err
	}
	if !small(env) {
		return nil, malformed("an object of %d bytes that the Node signed", len(env.Payload)+len(env.Signature))
	}
	return &env, nil
}

// small reports whether an object that a Node signed is no larger than what one
// signs.
func small(env signed.Envelope) bool {
	return len(env.Payload) <= controlstream.MaxNackDetail && len(env.Signature) <= controlstream.MaxNackDetail
}

// readNack reads a Nack. One without a nonce reports a failed re-hash and
// has no other code than RZ-CFG-027.
func readNack(m *controlv1.Nack) (nackMsg, error) {
	nonce, err := nonceOf(m.GetNonce(), true)
	if err != nil {
		return nackMsg{}, err
	}
	n := nackMsg{
		nonce: nonce, code: m.GetCode(), deterministic: m.GetClass() == controlv1.NackClass_NACK_CLASS_DETERMINISTIC,
		detail: nodeText(m.GetDetail()), signatureFailed: m.GetSignatureFailed(),
	}
	if n.digest, err = digestOf("digest", m.GetDigest()); err != nil {
		return nackMsg{}, err
	}
	if !errcode.Valid(n.code) {
		return nackMsg{}, malformed("a Nack's code of %d bytes is no RZ code", len(n.code))
	}
	if len(nonce) == 0 && n.code != codeDigest {
		return nackMsg{}, malformed("a Nack with %s answers no message", n.code)
	}
	return n, nil
}

// readHeartbeat reads a Heartbeat.
func readHeartbeat(m *controlv1.Heartbeat) (beatMsg, error) {
	b := beatMsg{ready: m.GetReady(), draining: m.GetDraining(), revocation: m.GetRevocationSeq()}
	var err error
	if b.active, err = digestOf("active_digest", m.GetActiveDigest()); err != nil {
		return beatMsg{}, err
	}
	if b.lkg, err = digestOf("lkg_digest", m.GetLkgDigest()); err != nil {
		return beatMsg{}, err
	}
	if b.activeKey, err = keyIDOf("active_signing_key_id", m.GetActiveSigningKeyId()); err != nil {
		return beatMsg{}, err
	}
	if b.lkgKey, err = keyIDOf("lkg_signing_key_id", m.GetLkgSigningKeyId()); err != nil {
		return beatMsg{}, err
	}
	if b.levels, err = levelsOf(m.GetSchemaLevels()); err != nil {
		return beatMsg{}, err
	}
	if err = checkCounters(m.GetRolloutCounters()); err != nil {
		return beatMsg{}, err
	}
	for id, c := range m.GetRolloutCounters() {
		if b.counters == nil {
			b.counters = map[string]fleet.Counters{}
		}
		b.counters[id] = fleet.Counters{Requests: c.GetRequests(), ServerErrors: c.GetServerErrors(), Rejections: c.GetRejections()}
	}
	var served []fleet.ServedKey
	for _, k := range m.GetRevokedKeysServed() {
		served = append(served, fleet.ServedKey{Issuer: k.GetIssuer(), KeyID: k.GetKid()})
	}
	if b.served, b.servedCut, err = servedOf(served); err != nil {
		return beatMsg{}, err
	}
	return b, nil
}

// readRenew reads a RenewRequest.
func readRenew(m *controlv1.RenewRequest) (renewMsg, error) {
	if n := len(m.GetCsr()); n > controlstream.MaxEnrollBytes {
		return renewMsg{}, malformed("a csr of %d bytes", n)
	}
	if _, err := nodecert.CheckRequest(m.GetCsr()); err != nil {
		return renewMsg{}, malformed("%s", err)
	}
	proof, err := bySelf(m.GetProof())
	if err != nil {
		return renewMsg{}, err
	}
	return renewMsg{csr: m.GetCsr(), proof: proof}, nil
}

// maxAnswers bounds the ACKs and NACKs that wait for the session: a Node
// answers at most the configuration message and the RevocationUpdate it was
// sent, once more each when they are sent again, and reports a failed
// re-hash hourly.
const maxAnswers = 16

// inbox holds the messages a session has not handled, in the order they
// came. Only the newest Heartbeat and the newest RenewRequest are kept, as
// each says everything the ones before it did.
type inbox struct {
	items   []any
	answers int
	// unknown counts the messages of a kind this release does not know.
	unknown int
}

// put reads a message and queues it, or fails for one that is malformed or
// that no Node sends at this point.
func (b *inbox) put(m *controlv1.StreamRequest) error {
	var item any
	var err error
	switch m := m.GetMessage().(type) {
	case *controlv1.StreamRequest_Hello:
		return malformed("a second Hello")
	case *controlv1.StreamRequest_Ack:
		item, err = readAck(m.Ack)
	case *controlv1.StreamRequest_Nack:
		item, err = readNack(m.Nack)
	case *controlv1.StreamRequest_Heartbeat:
		item, err = readHeartbeat(m.Heartbeat)
	case *controlv1.StreamRequest_RenewRequest:
		item, err = readRenew(m.RenewRequest)
	default:
		// A newer Node's message, which is ignored and counted
		// (docs/engineering/04-release-versioning-and-compatibility.md
		// "Control Stream versioning").
		b.unknown++
		return nil
	}
	if err != nil {
		return err
	}
	switch item.(type) {
	case beatMsg:
		b.items = slices.DeleteFunc(b.items, func(o any) bool { _, ok := o.(beatMsg); return ok })
	case renewMsg:
		b.items = slices.DeleteFunc(b.items, func(o any) bool { _, ok := o.(renewMsg); return ok })
	default:
		if b.answers++; b.answers > maxAnswers {
			return malformed("more than %d answers at once", maxAnswers)
		}
	}
	b.items = append(b.items, item)
	return nil
}

// take empties the inbox.
func (b *inbox) take() []any {
	items := b.items
	b.items, b.answers = nil, 0
	return items
}

// sameStatus reports whether a Heartbeat says of the Node what its status
// already does, its counters apart.
func (b beatMsg) sameStatus(st *fleet.NodeStatus) bool {
	return b.active == st.ActiveDigest && b.lkg == st.LKGDigest && b.activeKey == st.ActiveSigningKeyID && b.lkgKey == st.LKGSigningKeyID &&
		b.ready == st.Ready && b.draining == st.Draining && b.servedCut == st.RevokedKeysCut &&
		maps.Equal(b.levels, st.SchemaLevels) && slices.Equal(b.served, st.RevokedKeysServed)
}

// apply writes what a Heartbeat says into a status.
func (b beatMsg) apply(st *fleet.NodeStatus) {
	st.ActiveDigest, st.LKGDigest, st.ActiveSigningKeyID, st.LKGSigningKeyID = b.active, b.lkg, b.activeKey, b.lkgKey
	st.Ready, st.Draining, st.SchemaLevels = b.ready, b.draining, b.levels
	st.RevokedKeysServed, st.RevokedKeysCut, st.Counters = b.served, b.servedCut, b.counters
}

// sameNonce reports whether an answer names a message.
func sameNonce(a, b []byte) bool { return len(a) > 0 && bytes.Equal(a, b) }
