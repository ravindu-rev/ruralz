// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// What a replica says of the ports that wait for a certificate.
const (
	noCertificates      = "the leader has issued no certificate for 8090 and 8091 yet"
	noCertificateOf8091 = "the leader has issued no certificate for 8091 yet"
)

// unready returns why /readyz says that the replica is not ready, nothing when it
// is ready.
func (n *node) unready(t *testing.T) []adminapi.ReadyReason {
	t.Helper()
	code, body := n.admin(t, "/readyz", false)
	var rz adminapi.Readyz
	if err := json.Unmarshal([]byte(body), &rz); err != nil || (code == http.StatusOK) != (len(rz.Reasons) == 0) {
		t.Fatalf("/readyz = %d %s", code, body)
	}
	return rz.Reasons
}

// expectUnissued checks that the replica is not ready for one reason, which is that
// of the ports in detail.
func (n *node) expectUnissued(t *testing.T, detail string) {
	t.Helper()
	want := []adminapi.ReadyReason{{Reason: adminapi.ReasonListenersUnbound, Detail: detail}}
	if got := n.unready(t); !slices.Equal(got, want) {
		t.Errorf("a replica without its certificates gives the reasons %+v, want %+v", got, want)
	}
}

// becomesReady waits until the replica is ready.
func (n *node) becomesReady(t *testing.T) {
	t.Helper()
	waitFor(t, "the replica to be ready", func() bool {
		n.h.walk(controlstore.ReportInterval)
		return len(n.unready(t)) == 0
	})
}

// reaches returns why a client that trusts roots gets no TLS connection to the
// replica's listener i, nil when it gets one.
func (n *node) reaches(t *testing.T, roots *x509.CertPool, i int) error {
	t.Helper()
	d := &tls.Dialer{Config: &tls.Config{RootCAs: roots, ServerName: n.host(), NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13, Time: n.h.clk.Now}}
	conn, err := d.DialContext(t.Context(), "tcp", n.r.lns[i].Addr().String())
	if err != nil {
		return err
	}
	return conn.Close()
}

// withheld has the replicas that start next give the others no certificates, as a
// leader that starts does, until give is called.
func (h *harness) withheld() (give func()) {
	var given atomic.Bool
	h.onStatus(func(answer controlstore.StatusHandler) controlstore.StatusHandler {
		return func(ctx context.Context, from controlstore.PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error) {
			if kind == statusCertificates && !given.Load() {
				return nil, errcode.Errorf(controlstore.CodeNoLeader, "the leader is starting")
			}
			return answer(ctx, from, kind, payload)
		}
	})
	return func() { given.Store(true) }
}

// withoutCredential starts a first replica that cannot store its bootstrap
// credential, as bootstrap.adminCredentialFile goes away after the start checked it.
// It returns the credential, and what puts the file back.
func (h *harness) withoutCredential(extra string) (n *node, cred string, put func()) {
	h.t.Helper()
	cred, err := access.NewBootstrapCredential(rand.Reader)
	if err != nil {
		h.t.Fatal(err)
	}
	file := filepath.Join(h.t.TempDir(), "credential")
	put = func() {
		h.t.Helper()
		if err := os.WriteFile(file, []byte(cred+"\n"), 0o600); err != nil {
			h.t.Fatal(err)
		}
	}
	put()
	n = h.newNode(extra + "bootstrap:\n  adminCredentialFile: " + file + "\n")
	n.env[EnvAdvertise] = n.advertise()
	h.tweak = func(o *Options) {
		bind := o.Listen
		o.Listen = func(ctx context.Context, port int, loopback bool) (net.Listener, error) {
			_ = os.Remove(file)
			return bind(ctx, port, loopback)
		}
	}
	n.start()
	h.tweak = nil
	waitFor(h.t, "the CAs to wait for the credential", func() bool {
		return strings.Contains(n.out.String(), "the bootstrap credential is not stored yet")
	})
	return n, cred, put
}

// TestReadyWithItsCertificates: a new replica is not ready while 8090 or 8091 has no
// certificate, as every handshake there fails, and says which. It is ready once the
// leader issued them, and has them from then on, so a later start needs no leader.
func TestReadyWithItsCertificates(t *testing.T) {
	for name, tc := range map[string]struct {
		operators bool // whether 8090 has the operator's certificate
		want      string
		closed    []int // the listeners without one
	}{
		"both of the leader":      {want: noCertificates, closed: []int{0, 1}},
		"8090 has the operator's": {operators: true, want: noCertificateOf8091, closed: []int{1}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newGroup(t)
			give := h.withheld()
			first := h.firstServe("")
			roots, settings := first.serverRoots(t), ""
			if tc.operators {
				settings, _, _ = operatorCertificate(t)
			}
			n := h.another(t, first, settings)
			for range 3 {
				n.expectUnissued(t, tc.want)
				for _, i := range tc.closed {
					if n.reaches(t, roots, i) == nil {
						t.Errorf("listener %d takes connections without a certificate", i)
					}
				}
				h.walk(controlstore.ReportInterval)
				pause()
			}

			give()
			n.becomesReady(t)
			serves := func(when string) {
				t.Helper()
				for _, i := range tc.closed {
					if err := n.reaches(t, roots, i); err != nil {
						t.Errorf("listener %d %s: %v", i, when, err)
					}
				}
			}
			serves("once it is ready")

			first.stop()
			n.stop()
			n.start()
			n.becomesReady(t)
			serves("after a start without the other replica")
		})
	}
}

// TestReadyWithItsBootstrapCredential: once the first replica is ready the deployment
// has its bootstrap credential, so whoever waits for that can use it at once. 8090
// serves from the start here, with the operator's certificate.
func TestReadyWithItsBootstrapCredential(t *testing.T) {
	h := newHarness(t)
	settings, _, _ := operatorCertificate(t)
	n, cred, put := h.withoutCredential(settings)
	n.expectUnissued(t, noCertificateOf8091)
	if _, err := n.r.access.AuthenticateBearer(cred); err == nil {
		t.Error("the deployment admits a bootstrap credential that it has not stored")
	}
	put()
	n.becomesReady(t)
	if _, err := n.r.access.AuthenticateBearer(cred); err != nil {
		t.Errorf("the bootstrap credential of a deployment that is ready: %v", err)
	}
}

// TestNotifyCertificates: what the service manager shows of a new replica names the
// ports that wait for a certificate, until the leader issued them.
func TestNotifyCertificates(t *testing.T) {
	h, m := newGroup(t), newManager(t)
	give := h.withheld()
	first := h.firstServe("")
	h.tweak = func(o *Options) {
		getenv := o.Getenv
		o.Getenv = func(k string) string {
			if k == "NOTIFY_SOCKET" {
				return m.path
			}
			return getenv(k)
		}
	}
	h.another(t, first, "")
	shows := func(status string) {
		t.Helper()
		waitFor(t, "STATUS="+status, func() bool {
			h.walk(controlstore.ReportInterval)
			s, err := m.read(250 * time.Millisecond)
			return err == nil && strings.HasSuffix(s, "STATUS="+status)
		})
	}
	shows("not ready: " + adminapi.ReasonListenersUnbound + " " + noCertificates)
	give()
	shows("ready")
}
