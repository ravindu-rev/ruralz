// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/relaycert"
	"github.com/ravindu-rev/ruralz/internal/relayref"
)

// relayNames returns the URI SANs of a regional relay that serves clusters.
func relayNames(clusters ...string) []*url.URL {
	return relaycert.Relay{ServerID: "01J9ZK3M7Q8R2T4V6X8Y0A1B2D", Clusters: clusters}.URIs()
}

// counting serves every call, the stream until its Hello, and counts them.
func counting(calls *atomic.Int64, cluster string) handlerFuncs {
	return handlerFuncs{
		enroll: func(context.Context, string, *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
			calls.Add(1)
			return &controlv1.EnrollResponse{Cluster: cluster}, nil
		},
		stream: func(_ context.Context, _ Peer, s ServerStream) error {
			calls.Add(1)
			if _, err := s.Receive(); err != nil {
				return err
			}
			return s.Send(&controlv1.StreamResponse{})
		},
	}
}

// TestRelayServesItsClusters: on none of its connections does a Node take a
// regional relay whose certificate does not name the Node's own Cluster, and the
// relay hears nothing of it. It takes one that names the Cluster, and any replica.
func TestRelayServesItsClusters(t *testing.T) {
	for name, tc := range map[string]struct {
		names  []*url.URL
		serves bool
	}{
		"a replica":                     {nil, true},
		"a relay of the Cluster":        {relayNames("prod"), true},
		"a relay of several Clusters":   {relayNames("test", "prod"), true},
		"a relay of another Cluster":    {relayNames("test", "prod-eu"), false},
		"a relay that names no Cluster": {relayNames(), false},
	} {
		t.Run(name, func(t *testing.T) {
			calls := new(atomic.Int64)
			s := serve(t, counting(calls, "prod"), tc.names...)
			s.mux.HandleFunc("GET "+relayref.Base, func(http.ResponseWriter, *http.Request) { calls.Add(1) })
			c := s.client(t, s.nodeCertificate(t))
			cluster := "prod"
			c.o.Cluster = func() string { return cluster }
			ways := map[string]func() error{
				"Enroll": func() error {
					_, err := c.Enroll(t.Context(), &controlv1.EnrollRequest{})
					return err
				},
				"a stream": func() error {
					st, err := c.Open(t.Context(), &controlv1.Hello{})
					if err != nil {
						return err
					}
					defer st.Close()
					_, err = st.Receive()
					return err
				},
				"the question whether it serves": func() error { return c.Serves(t.Context()) },
				"a pull": func() error {
					tr := c.Transport()
					defer tr.CloseIdleConnections()
					req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+s.addr+relayref.Base+"blob", http.NoBody)
					if err != nil {
						return err
					}
					resp, err := tr.RoundTrip(req)
					if err != nil {
						return err
					}
					return resp.Body.Close()
				},
			}
			for way, reach := range ways {
				before := calls.Load()
				err := reach()
				if served := calls.Load() > before; served != tc.serves || (err == nil) != tc.serves {
					t.Errorf("%s: %v, and the server was called: %t, want %t", way, err, served, tc.serves)
				}
				if code, coded := errcode.CodeOf(err); err != nil && (coded || !errors.Is(err, relaycert.ErrCluster)) {
					t.Errorf("%s: %v (%s), want ErrCluster and no code, as Ruralz Control said nothing", way, err, code)
				}
			}

			// A Node that enrolled anew may be of another Cluster, which the next
			// connection goes by.
			cluster = "staging"
			for way, reach := range ways {
				if err := reach(); (err == nil) != (tc.names == nil) {
					t.Errorf("%s of a Node of another Cluster: %v", way, err)
				}
			}
		})
	}
}

// TestEnrollLearnsTheCluster: a Node with a service account token hears from the
// answer which Cluster is its own. It takes no answer from a regional relay whose
// certificate does not name that Cluster, and what the relay refuses stays the
// relay's word.
func TestEnrollLearnsTheCluster(t *testing.T) {
	for name, tc := range map[string]struct {
		names  []*url.URL
		serves bool
	}{
		"a replica":                     {nil, true},
		"a relay of the Cluster":        {relayNames("test", "prod"), true},
		"a relay of another Cluster":    {relayNames("test"), false},
		"a relay that names no Cluster": {relayNames(), false},
	} {
		t.Run(name, func(t *testing.T) {
			s := serve(t, counting(new(atomic.Int64), "prod"), tc.names...)
			resp, err := s.client(t, nil).Enroll(t.Context(), &controlv1.EnrollRequest{})
			if tc.serves && (err != nil || resp.GetCluster() != "prod") {
				t.Errorf("Enroll = %v, %v, want the answer", resp, err)
			}
			if _, coded := errcode.CodeOf(err); !tc.serves && (resp != nil || coded || !errors.Is(err, relaycert.ErrCluster)) {
				t.Errorf("Enroll = %v, %v, want ErrCluster without a code", resp, err)
			}
			if err := s.client(t, s.nodeCertificate(t)).Serves(t.Context()); tc.names != nil && !errors.Is(err, relaycert.ErrCluster) {
				t.Errorf("a relay serves a Node that does not know its Cluster: %v", err)
			}
		})
	}
	s := serve(t, handlerFuncs{enroll: func(context.Context, string, *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
		return nil, errcode.Errorf(CodeNoLeader, "the relay does not serve this Cluster")
	}}, relayNames("test")...)
	_, err := s.client(t, nil).Enroll(t.Context(), &controlv1.EnrollRequest{})
	if code, _ := errcode.CodeOf(err); code != CodeNoLeader || !strings.Contains(err.Error(), "does not serve this Cluster") {
		t.Errorf("Enroll that the relay refuses = %v, want what it says with %s", err, CodeNoLeader)
	}
}
