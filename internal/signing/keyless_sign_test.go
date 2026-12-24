// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// The fake Sigstore services keyless signing calls in these tests: Fulcio
// on a certificate authority of the test's own, Rekor v1 and a timestamp
// authority on sigstore-go's VirtualSigstore, whose log and timestamp keys
// the trusted root names. Each serves plain HTTP on loopback. The
// timestamp authority receives only the signature's hash, so it answers
// for a signature the fake log recorded, which the signer logs before it
// timestamps.

// fakeIssuer is the OIDC issuer of the test tokens.
const fakeIssuer = "https://issuer.test"

// fakeSigstore is the fake services and their trusted root.
type fakeSigstore struct {
	ss                 *ca.VirtualSigstore
	rootCert, interCrt *x509.Certificate
	interKey           *ecdsa.PrivateKey
	fulcio, rekor, tsa *httptest.Server

	mu    sync.Mutex
	sigs  map[[sha256.Size]byte][]byte
	index int64
	// fail answers the named service's next requests with 500.
	fail map[string]bool
}

// newFakeSigstore starts the services, closed at the test's end.
func newFakeSigstore(t *testing.T) *fakeSigstore {
	t.Helper()
	ss, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	rootCert, rootKey, err := ca.GenerateRootCa()
	if err != nil {
		t.Fatal(err)
	}
	inter, interKey, err := ca.GenerateFulcioIntermediate(rootCert, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSigstore{ss: ss, rootCert: rootCert, interCrt: inter, interKey: interKey, sigs: map[[sha256.Size]byte][]byte{}, fail: map[string]bool{}}
	f.fulcio = httptest.NewServer(http.HandlerFunc(f.serveFulcio))
	f.rekor = httptest.NewServer(http.HandlerFunc(f.serveRekor))
	f.tsa = httptest.NewServer(http.HandlerFunc(f.serveTSA))
	t.Cleanup(func() { f.fulcio.Close(); f.rekor.Close(); f.tsa.Close() })
	return f
}

// services are the fake services as a signing configuration selects them.
func (f *fakeSigstore) services() Services {
	return Services{Fulcio: f.fulcio.URL, Rekor: []string{f.rekor.URL}, TSA: []string{f.tsa.URL}}
}

// trustedRoot returns the trusted root of the fake services, JSON.
func (f *fakeSigstore) trustedRoot(t *testing.T) []byte {
	t.Helper()
	fulcio := &root.FulcioCertificateAuthority{Root: f.rootCert, Intermediates: []*x509.Certificate{f.interCrt}, ValidityPeriodStart: f.rootCert.NotBefore, ValidityPeriodEnd: f.rootCert.NotAfter}
	tr, err := root.NewTrustedRoot(root.TrustedRootMediaType01, []root.CertificateAuthority{fulcio},
		rawLogIDs(t, f.ss.CTLogs()), f.ss.TimestampingAuthorities(), rawLogIDs(t, f.ss.RekorLogs()))
	if err != nil {
		t.Fatal(err)
	}
	b, err := tr.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// failing reports and consumes a forced failure of service.
func (f *fakeSigstore) failing(service string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fail[service]
}

// testToken returns an unsigned OIDC token of the fake issuer; the fake
// Fulcio reads its claims without verifying it.
func testToken(claims map[string]string) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]string{"alg": "none"}) + "." + enc(claims) + ".c2ln"
}

// serveFulcio issues a certificate for the request's key to the token's
// email, after checking the proof of possession over it.
func (f *fakeSigstore) serveFulcio(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/v2/signingCert" || f.failing("fulcio") {
		http.Error(w, "refused", http.StatusInternalServerError)
		return
	}
	var req struct {
		Credentials struct {
			OIDCIdentityToken string `json:"oidcIdentityToken"`
		} `json:"credentials"`
		PublicKeyRequest struct {
			PublicKey struct {
				Content string `json:"content"`
			} `json:"publicKey"`
			ProofOfPossession []byte `json:"proofOfPossession"`
		} `json:"publicKeyRequest"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	subject, err := tokenSubject(req.Credentials.OIDCIdentityToken)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	block, _ := pem.Decode([]byte(req.PublicKeyRequest.PublicKey.Content))
	if block == nil {
		http.Error(w, "no public key", http.StatusBadRequest)
		return
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	key, ok := pub.(*ecdsa.PublicKey)
	digest := sha256.Sum256([]byte(subject))
	if err != nil || !ok || !ecdsa.VerifyASN1(key, digest[:], req.PublicKeyRequest.ProofOfPossession) {
		http.Error(w, "the proof of possession does not verify", http.StatusBadRequest)
		return
	}
	issuerV2, _ := asn1.MarshalWithParams(fakeIssuer, "utf8")
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:   big.NewInt(now.UnixNano()),
		NotBefore:      now.Add(-time.Minute),
		NotAfter:       now.Add(10 * time.Minute),
		KeyUsage:       x509.KeyUsageDigitalSignature,
		ExtKeyUsage:    []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		EmailAddresses: []string{subject},
		ExtraExtensions: []pkix.Extension{
			{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 1}, Value: []byte(fakeIssuer)},
			{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 8}, Value: issuerV2},
		},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, f.interCrt, key, f.interKey)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	certPEM := func(raw []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw}))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"signedCertificateEmbeddedSct": map[string]any{
		"chain": map[string]any{"certificates": []string{certPEM(der), certPEM(f.interCrt.Raw), certPEM(f.rootCert.Raw)}},
	}})
}

// serveRekor records a dsse 0.0.1 entry and answers it as Rekor v1 does,
// with a signed entry timestamp and an inclusion proof under the
// VirtualSigstore's log key.
func (f *fakeSigstore) serveRekor(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/v1/log/entries" || f.failing("rekor") {
		http.Error(w, "refused", http.StatusInternalServerError)
		return
	}
	var req struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Spec       struct {
			ProposedContent struct {
				Envelope  string   `json:"envelope"`
				Verifiers [][]byte `json:"verifiers"`
			} `json:"proposedContent"`
		} `json:"spec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Kind != rekorKind || req.APIVersion != rekorVersion || len(req.Spec.ProposedContent.Verifiers) != 1 {
		http.Error(w, "no dsse 0.0.1 proposal", http.StatusBadRequest)
		return
	}
	var env envelopeJSON
	if err := json.Unmarshal([]byte(req.Spec.ProposedContent.Envelope), &env); err != nil || len(env.Signatures) != 1 {
		http.Error(w, "no envelope", http.StatusBadRequest)
		return
	}
	payload, _ := base64.StdEncoding.DecodeString(env.Payload)
	sig, _ := base64.StdEncoding.DecodeString(env.Signatures[0].Sig)
	envHash := sha256.Sum256([]byte(req.Spec.ProposedContent.Envelope))
	payloadHash := sha256.Sum256(payload)
	body, _ := json.Marshal(map[string]any{
		"apiVersion": rekorVersion, "kind": rekorKind,
		"spec": map[string]any{
			"envelopeHash": map[string]string{"algorithm": "sha256", "value": hex.EncodeToString(envHash[:])},
			"payloadHash":  map[string]string{"algorithm": "sha256", "value": hex.EncodeToString(payloadHash[:])},
			"signatures":   []map[string]string{{"signature": env.Signatures[0].Sig, "verifier": base64.StdEncoding.EncodeToString(req.Spec.ProposedContent.Verifiers[0])}},
		},
	})
	f.mu.Lock()
	f.sigs[sha256.Sum256(sig)] = sig
	index := f.index
	f.index++
	f.mu.Unlock()
	logID, err := f.ss.RekorLogID()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	integrated := time.Now().Unix()
	set, err := f.ss.RekorSignPayload(tlog.RekorPayload{Body: base64.StdEncoding.EncodeToString(body), IntegratedTime: integrated, LogIndex: index, LogID: logID})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	proof, err := f.ss.GetInclusionProof(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{fmt.Sprintf("%064x", index): map[string]any{
		"body": base64.StdEncoding.EncodeToString(body), "integratedTime": integrated, "logID": logID, "logIndex": index,
		"verification": map[string]any{
			"signedEntryTimestamp": set,
			"inclusionProof": map[string]any{
				"checkpoint": *proof.Checkpoint, "hashes": proof.Hashes, "logIndex": *proof.LogIndex,
				"rootHash": *proof.RootHash, "treeSize": *proof.TreeSize,
			},
		},
	}})
}

// serveTSA timestamps a signature the fake log recorded, found by the
// request's SHA-256 message imprint.
func (f *fakeSigstore) serveTSA(w http.ResponseWriter, r *http.Request) {
	if f.failing("tsa") {
		http.Error(w, "refused", http.StatusInternalServerError)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Version        int
		MessageImprint struct {
			HashAlgorithm pkix.AlgorithmIdentifier
			HashedMessage []byte
		}
		Rest asn1.RawValue `asn1:"optional"`
	}
	if _, err := asn1.Unmarshal(body, &req); err != nil || len(req.MessageImprint.HashedMessage) != sha256.Size {
		http.Error(w, "no timestamp request", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	sig, ok := f.sigs[[sha256.Size]byte(req.MessageImprint.HashedMessage)]
	f.mu.Unlock()
	if !ok {
		http.Error(w, "an unknown signature", http.StatusBadRequest)
		return
	}
	resp, err := f.ss.TimestampResponse(sig)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/timestamp-reply")
	_, _ = w.Write(resp)
}

// keylessPolicy trusts the fake services and the identity email.
func keylessPolicy(t *testing.T, f *fakeSigstore, email string) Policy {
	t.Helper()
	tr, err := ParseTrustedRoot(f.trustedRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	return Policy{Mode: ModeEnforce, Root: tr, Identities: []Identity{{Issuer: fakeIssuer, Subject: email}}}
}

// staticToken is a token source of one token.
func staticToken(tok string) TokenSource {
	return func(context.Context) (string, error) { return tok, nil }
}

// TestKeylessSign signs through Fulcio, Rekor v1 and a timestamp
// authority, and the bundle verifies under a policy trusting the identity,
// with the log entry and the timestamp the bundle carries.
func TestKeylessSign(t *testing.T) {
	f := newFakeSigstore(t)
	const email = "dev@example.test"
	subject := revision.Sum([]byte("plugin manifest"))
	st, err := SignatureStatement(subject, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := NewKeylessSigner(f.services(), staticToken(testToken(map[string]string{"iss": fakeIssuer, "sub": "u-1", "email": email})), http.DefaultClient)
	b, err := s.Sign(t.Context(), st)
	if err != nil {
		t.Fatal(err)
	}
	var got bundleJSON
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.VerificationMaterial.TlogEntries) != 1 || got.VerificationMaterial.TimestampVerificationData == nil ||
		len(got.VerificationMaterial.TimestampVerificationData.RFC3161Timestamps) != 1 || got.VerificationMaterial.Certificate == nil {
		t.Fatalf("the bundle carries %d log entries, timestamps %+v and certificate %v", len(got.VerificationMaterial.TlogEntries), got.VerificationMaterial.TimestampVerificationData, got.VerificationMaterial.Certificate != nil)
	}
	v, err := NewSigstoreVerifier(keylessPolicy(t, f, email))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := v.VerifyBundle(b, subject)
	if err != nil {
		t.Fatalf("the keyless bundle does not verify: %v", err)
	}
	if want := fakeIssuer + " " + email; sig.Signer != want || len(sig.Timestamps) != 2 {
		t.Errorf("the signature names %q with %d timestamps, want %q with the log's and the authority's", sig.Signer, len(sig.Timestamps), want)
	}
	other, err := NewSigstoreVerifier(keylessPolicy(t, f, "someone@example.test"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.VerifyBundle(b, subject); err == nil {
		t.Error("the bundle verifies under a policy trusting another identity")
	}
}

// TestKeylessSignWithoutTimestampAuthority: without a timestamp authority
// the log's signed entry timestamp is the bundle's one timestamp, and it
// verifies.
func TestKeylessSignWithoutTimestampAuthority(t *testing.T) {
	f := newFakeSigstore(t)
	svc := f.services()
	svc.TSA = nil
	subject := revision.Sum([]byte("plugin manifest"))
	st, err := SignatureStatement(subject, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewKeylessSigner(svc, staticToken(testToken(map[string]string{"iss": fakeIssuer, "email": "a@example.test"})), http.DefaultClient).Sign(t.Context(), st)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "timestampVerificationData") {
		t.Error("a bundle signed without a timestamp authority carries timestamp data")
	}
	v, err := NewSigstoreVerifier(keylessPolicy(t, f, "a@example.test"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.VerifyBundle(b, subject); err != nil {
		t.Fatalf("the bundle does not verify: %v", err)
	}
}

// TestKeylessSignFailures: a refusing service or a token without a
// subject fails the signature, naming the service.
func TestKeylessSignFailures(t *testing.T) {
	st, err := SignatureStatement(revision.Sum([]byte("m")), nil)
	if err != nil {
		t.Fatal(err)
	}
	good := testToken(map[string]string{"iss": fakeIssuer, "email": "a@example.test"})
	for _, tc := range []struct {
		name, fail, token, want string
		noToken                 bool
	}{
		{name: "Fulcio refuses", fail: "fulcio", token: good, want: "Fulcio"},
		{name: "Rekor refuses", fail: "rekor", token: good, want: "Rekor"},
		{name: "the timestamp authority refuses", fail: "tsa", token: good, want: "timestamp authority"},
		{name: "a token without a subject", token: testToken(map[string]string{"iss": fakeIssuer}), want: "names no subject"},
		{name: "a token that is no JWT", token: "opaque", want: "no JWT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSigstore(t)
			if tc.fail != "" {
				f.fail[tc.fail] = true
			}
			_, err := NewKeylessSigner(f.services(), staticToken(tc.token), http.DefaultClient).Sign(t.Context(), st)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Sign = %v, want an error naming %q", err, tc.want)
			}
		})
	}
	_, err = NewKeylessSigner(Services{}, AmbientToken(func(string) (string, bool) { return "", false }, http.DefaultClient), http.DefaultClient).Sign(t.Context(), st)
	if !errors.Is(err, ErrNoToken) {
		t.Errorf("Sign without a token source = %v, want ErrNoToken", err)
	}
}

// TestAmbientToken takes SIGSTORE_ID_TOKEN first, then GitHub Actions'
// token for audience sigstore, sending its bearer token.
func TestAmbientToken(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("audience") != "sigstore" || r.URL.Query().Get("api-version") != "2.0" || r.Header.Get("Authorization") != "bearer req-token" {
			http.Error(w, "bad request", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"count":1,"value":"gh-oidc"}`))
	}))
	defer gh.Close()
	env := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	actions := map[string]string{envActionsTokenURL: gh.URL + "/token?api-version=2.0", envActionsToken: "req-token"}
	for _, tc := range []struct {
		name    string
		env     map[string]string
		want    string
		wantErr error
	}{
		{name: "SIGSTORE_ID_TOKEN", env: map[string]string{EnvSigstoreIDToken: "explicit", envActionsTokenURL: gh.URL, envActionsToken: "x"}, want: "explicit"},
		{name: "GitHub Actions", env: actions, want: "gh-oidc"},
		{name: "GitHub Actions with a wrong request token", env: map[string]string{envActionsTokenURL: actions[envActionsTokenURL], envActionsToken: "wrong"}, wantErr: ErrSigstoreService},
		{name: "no source", env: map[string]string{}, wantErr: ErrNoToken},
		{name: "an empty SIGSTORE_ID_TOKEN", env: map[string]string{EnvSigstoreIDToken: ""}, wantErr: ErrNoToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := AmbientToken(env(tc.env), http.DefaultClient)(t.Context())
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Errorf("AmbientToken = %q, %v; want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// TestParseSigningConfig selects the public-good instance's services, and
// refuses a configuration with no Rekor v1 log or no valid authority.
func TestParseSigningConfig(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	svc, err := ParseSigningConfig(PublicGoodSigningConfig(), at)
	if err != nil {
		t.Fatal(err)
	}
	if svc.Fulcio != "https://fulcio.sigstore.dev" || len(svc.Rekor) != 1 || svc.Rekor[0] != "https://rekor.sigstore.dev" ||
		len(svc.TSA) != 1 || svc.TSA[0] != "https://timestamp.sigstore.dev/api/v1/timestamp" {
		t.Errorf("the public-good services = %+v", svc)
	}
	service := func(u string, version int, start string) string {
		return fmt.Sprintf(`{"url":%q,"majorApiVersion":%d,"validFor":{"start":%q},"operator":"test"}`, u, version, start)
	}
	config := func(ca, rekor string) []byte {
		return []byte(`{"mediaType":"application/vnd.dev.sigstore.signingconfig.v0.2+json","caUrls":[` + ca + `],"oidcUrls":[],"rekorTlogUrls":[` + rekor +
			`],"tsaUrls":[],"rekorTlogConfig":{"selector":"ANY"},"tsaConfig":{"selector":"ANY"}}`)
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "only a Rekor v2 log", data: config(service("https://ca.test", 1, "2025-01-01T00:00:00Z"), service("https://log2025.test", 2, "2025-01-01T00:00:00Z"))},
		{name: "a certificate authority valid only later", data: config(service("https://ca.test", 1, "2027-01-01T00:00:00Z"), service("https://rekor.test", 1, "2025-01-01T00:00:00Z"))},
		{name: "no JSON", data: []byte("{")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseSigningConfig(tc.data, at); !errors.Is(err, ErrSigningConfig) {
				t.Errorf("ParseSigningConfig = %v, want ErrSigningConfig", err)
			}
		})
	}
}

// TestRekorAnswers refuses a Rekor answer that the bundle could not carry.
func TestRekorAnswers(t *testing.T) {
	leaf := &x509.Certificate{Raw: []byte{0x30, 0x00}}
	for _, tc := range []struct {
		name, answer string
		status       int
	}{
		{name: "no entry", answer: `{}`, status: http.StatusCreated},
		{name: "two entries", answer: `{"a":{},"b":{}}`, status: http.StatusCreated},
		{name: "no signed entry timestamp", answer: `{"a":{"body":"e30=","integratedTime":1,"logID":"` + strings.Repeat("00", 32) + `","logIndex":1}}`, status: http.StatusCreated},
		{name: "a conflict", answer: `{"code":409}`, status: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.answer))
			}))
			defer srv.Close()
			if _, err := (&RekorClient{URL: srv.URL, HTTP: http.DefaultClient}).AddDSSE(t.Context(), []byte(`{}`), leaf); !errors.Is(err, ErrSigstoreService) {
				t.Errorf("AddDSSE = %v, want ErrSigstoreService", err)
			}
		})
	}
}

// TestTimestampAnswers refuses an answer that is not DER or grants no
// timestamp.
func TestTimestampAnswers(t *testing.T) {
	rejection, err := asn1.Marshal(struct{ Status struct{ Status int } }{Status: struct{ Status int }{Status: 2}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		answer []byte
	}{
		{name: "a rejection", answer: rejection},
		{name: "no DER", answer: []byte{0x30, 0x80, 0x00, 0x00}},
		{name: "trailing bytes", answer: append(append([]byte(nil), rejection...), 0x00)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tc.answer) }))
			defer srv.Close()
			if _, err := (&TSAClient{URL: srv.URL, HTTP: http.DefaultClient}).Timestamp(t.Context(), []byte("sig")); !errors.Is(err, ErrSigstoreService) {
				t.Errorf("Timestamp = %v, want ErrSigstoreService", err)
			}
		})
	}
}

// TestFulcioAnswers refuses a chain that is empty or certifies another key.
func TestFulcioAnswers(t *testing.T) {
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1<<32, 0)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &other.PublicKey, other)
	if err != nil {
		t.Fatal(err)
	}
	otherPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	for _, tc := range []struct {
		name   string
		answer any
	}{
		{name: "no chain", answer: map[string]any{"signedCertificateEmbeddedSct": map[string]any{"chain": map[string]any{"certificates": []string{}}}}},
		{name: "another key's certificate", answer: map[string]any{"signedCertificateDetachedSct": map[string]any{"chain": map[string]any{"certificates": []string{otherPEM}}}}},
		{name: "no PEM", answer: map[string]any{"signedCertificateEmbeddedSct": map[string]any{"chain": map[string]any{"certificates": []string{"x"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(tc.answer)
			}))
			defer srv.Close()
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			_, err = (&FulcioClient{URL: srv.URL, HTTP: http.DefaultClient}).SigningCert(t.Context(), testToken(map[string]string{"email": "a@example.test"}), key)
			if !errors.Is(err, ErrSigstoreService) {
				t.Errorf("SigningCert = %v, want ErrSigstoreService", err)
			}
		})
	}
}

// TestServiceErrorsHideQueries: an error naming a service URL drops its
// query, which may carry a token.
func TestServiceErrorsHideQueries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusForbidden) }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL + "/token?secret=hidden")
	err := call(t.Context(), http.DefaultClient, http.MethodGet, u.String(), "", nil, nil, http.StatusOK, new(struct{}))
	if err == nil || strings.Contains(err.Error(), "hidden") {
		t.Errorf("call = %v, want an error without the query", err)
	}
}
