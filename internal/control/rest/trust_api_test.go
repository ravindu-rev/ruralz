// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// handle runs one operation's handler for root, past authorization, and
// returns the answer or the problem document.
func handle(t *testing.T, s *Server, name string) *httptest.ResponseRecorder {
	t.Helper()
	i := slices.IndexFunc(Operations(), func(o Operation) bool { return o.Name == name })
	if i < 0 {
		t.Fatalf("no operation %s", name)
	}
	op := Operations()[i]
	req := &request{
		r: httptest.NewRequestWithContext(t.Context(), op.Method, op.Path, http.NoBody), op: op, source: "192.0.2.1:5000",
		principal: access.Principal{Kind: access.KindSession, User: "root"},
	}
	rec := httptest.NewRecorder()
	if err := handlers(s)[name](rec, req); err != nil {
		s.problem(rec, "rid", 0, err)
	}
	return rec
}

// signerKey returns an external signer with a fresh key.
func signerKey(t *testing.T) signed.Signer {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signed.KeySigner{Key: k}
}

// TestRotateWithAnExternalSigner: rotating records the key the signer
// names, 201; asked again it answers that key, 200, while no anchor set
// lists it; and once an anchor set left it out it is refused, since the
// operator creates the next key in the signer.
func TestRotateWithAnExternalSigner(t *testing.T) {
	clk := clocktest.New(time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC))
	store := controlstoretest.New(clk)
	kek, err := keys.NewKEK(make([]byte, keys.KEKSize))
	if err != nil {
		t.Fatal(err)
	}
	server := func(ext signed.Signer) *Server {
		c, err := keys.New(keys.Options{Store: store, KEK: kek, External: ext, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		return &Server{o: Options{Clock: clk, Logger: discard(), Trust: Trust{Keys: c}}}
	}
	first := signerKey(t)
	s := server(first)
	for i, want := range []int{http.StatusCreated, http.StatusOK} {
		rec := handle(t, s, "trust.rotate")
		var k onlineKeyView
		if err := json.Unmarshal(rec.Body.Bytes(), &k); err != nil {
			t.Fatal(err)
		}
		if id, _ := signed.KeyID(first.Public()); rec.Code != want || k.KeyID != id || !k.External || k.State != keys.KeyNew {
			t.Errorf("rotation %d = %d %s, want %d with the signer's key", i+1, rec.Code, rec.Body, want)
		}
	}

	next := server(signerKey(t))
	if rec := handle(t, next, "trust.rotate"); rec.Code != http.StatusCreated {
		t.Errorf("a rotation after the signer named its next key = %d %s", rec.Code, rec.Body)
	}
	rec := handle(t, s, "trust.rotate")
	var doc problemDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict || doc.Code != access.CodeInvalid || !strings.Contains(doc.Detail, "create the next key in the signer") {
		t.Errorf("a rotation to the superseded key = %d %+v, want 409 naming what to do", rec.Code, doc)
	}
}

// TestTrustWithoutKeyCustody: a server without key custody answers
// RZ-CP-014 on every trust operation.
func TestTrustWithoutKeyCustody(t *testing.T) {
	s := &Server{o: Options{Clock: clocktest.New(time.Unix(1, 0)), Logger: discard()}}
	for _, op := range trustResource().operations {
		rec := handle(t, s, op.Name)
		var doc problemDoc
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusServiceUnavailable || doc.Code != keys.CodeKeyUnavailable {
			t.Errorf("%s = %d %s, want 503 %s", op.Name, rec.Code, doc.Code, keys.CodeKeyUnavailable)
		}
	}
}
