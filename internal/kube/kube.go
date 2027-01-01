// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package kube is the Kubernetes API client of a Node and of Ruralz Control
// (docs/architecture/08-security-and-identity.md "Secrets",
// docs/adr/0016-kubernetes-helm-and-crds.md): in-cluster configuration
// only, the API server verified against the service account's CA and
// authenticated with its projected token, which client-go reads again as
// the kubelet rotates it, and clients of the API groups the two read.
// client-go is confined to this package (depguard), and its klog output
// goes to the process's slog logger.
//
// # Secrets
//
// Secrets serves the secretRef provider kubernetes on the Secrets of the
// Node's namespace, its service account's. Read gets one Secret by name,
// each request within RequestTimeout and its body within MaxBodyBytes.
// Follow watches that one name from the resourceVersion its read returned,
// through the field selector metadata.name, and never lists, so a Role
// granting get and watch limited by resourceNames is enough. Each change
// the watch reports is observed; a deleted Secret is observed as a
// failure, its last value kept by the resolver. A watch the server ends is
// opened again from the last resourceVersion seen, and one whose
// resourceVersion expired reads the Secret again first. A failure to read
// or watch is observed and retried with a delay doubling from RetryInitial
// to RetryMax; an API server outage so leaves the last values serving.
//
// # List and watch
//
// Whole collections are followed by listing them once and watching them
// from the list's resourceVersion (follow.go), as client-go's informers
// do, without their object cache: the caller keeps only what it uses. A
// watch that ends is opened again from the last resourceVersion seen,
// which bookmarks move along while nothing changes, so a restarted API
// server costs no list; an expired resourceVersion (410 Gone) lists again.
// Each request is answered within RequestTimeout, lists are read in pages
// of MaxBodyBytes at most, and a watch is replaced after 5 to 10 minutes,
// or sooner when client-go's HTTP/2 pings find its connection dead. A
// failure is told to the observer and tried again after the caller's
// backoff.
//
// # EndpointSlices
//
// EndpointSlices follows the EndpointSlices of one Service at a time, those
// whose label kubernetes.io/service-name names it, for kubernetes
// discovery. It needs list and watch on endpointslices.discovery.k8s.io in
// the Service's namespace, nothing on the Service itself. The first list
// may be answered from the API server's watch cache.
//
// # Custom objects
//
// Objects follows the objects of one kind in one namespace, or one
// cluster-scoped kind, for the CRD sources of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "CRD sources"), and
// writes their status conditions. It needs list and watch on the kind and
// patch on its status subresource, and no right on anything else. Every
// list is of the latest state, as the watch cache of another API server may
// be behind what an earlier leader saw. Of an object it keeps what its
// author wrote, its conditions, and what tells who changed it when: the
// field managers the API server recorded, which name themselves; the API
// server keeps no user's name. At most four pages are decoded at a time,
// and a kind past the caller's limit is listed no further. A condition is
// written by a server-side apply under the client's user agent, held to the
// resourceVersion the condition is about.
//
// # Versions of custom objects
//
// Of the versions the caller reads, a Follow reads in the one that the API
// server stores the objects in, which takes no conversion (versions.go).
// Before each list and each watch it asks which one that is, at most once a
// second for all of them: a definition that changes ends the watches of its
// objects, and the next watch goes on from the same resourceVersion, so a
// change of the stored version is none of the objects. The answer is a hash of
// the version in the API server's discovery, /apis/<group>/<version>, which
// every service account may read by default; where that names no version the
// caller reads, the newest one takes the place of the stored one.
//
// An object stays stored as it was written, so a definition may store in one
// version and hold objects of another, which the API server converts. A version
// that it does not serve, fails to list or to watch, or does not answer for
// within RequestTimeout is therefore followed at once by the next one, newest
// first, and the observer hears of a failure only once every version failed.
// Conditions are written in the stored version.
//
// # Definitions
//
// Definitions reads CustomResourceDefinitions by name and writes their
// spec.conversion, which names the conversion webhook of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Conversion webhook"). It
// needs get and patch on those definitions, which a ClusterRole can grant by
// their names. The write is a server-side apply under a field manager of its
// own, and a merge patch where it takes the webhook out, held to the
// resourceVersion of the definition it was decided on.
// Objects.Reads tells whether the API server reads an object in a version,
// for which it calls that webhook unless the object is stored in it.
//
// # Token issuer
//
// TokenIssuer is the API server as the issuer of its cluster's service
// account tokens, which Ruralz Control verifies when a Node of that cluster
// enrolls (docs/architecture/04-control-plane-and-gitops.md "Enrollment and
// mTLS"). The API server publishes its key set to service accounts only by
// default, so Ruralz Control asks it as its own; the issuer's name is the
// one in that service account's token.
package kube

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// Defaults and limits (docs/architecture/08-security-and-identity.md
// "Secrets").
const (
	// ServiceAccountDir holds the token, CA bundle and namespace the
	// kubelet projects for the Pod's service account.
	ServiceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
	// RequestTimeout bounds each API request but a watch: 5 s (target).
	RequestTimeout = 5 * time.Second
	// MaxBodyBytes caps each response body but a watch stream's, whose
	// objects the API server bounds: 4 MiB, the resolver's value cap.
	MaxBodyBytes = 4 << 20
	// RetryInitial and RetryMax bound the delay before a failed read or
	// watch is tried again, doubling from one to the other.
	RetryInitial = 500 * time.Millisecond
	RetryMax     = 10 * time.Second
	// watchSeconds asks the API server to end each watch of a Secret after
	// 5 minutes, so a connection that silently died is replaced.
	watchSeconds = 300
	// defaultQPS and defaultBurst limit the requests a client sends (target).
	// client-go's own 5 a second would take a Node that follows hundreds of
	// Services minutes to start; the API server's priority and fairness
	// protects it from the sum of its clients.
	defaultQPS   = 50
	defaultBurst = 100
	// userAgent names the process to the API server by default.
	userAgent = "ruralzd"
)

// In-cluster environment variables the kubelet sets in every container.
const (
	envServiceHost = "KUBERNETES_SERVICE_HOST"
	envServicePort = "KUBERNETES_SERVICE_PORT"
)

// ErrNotInCluster reports a process outside a Kubernetes Pod: the
// in-cluster environment variables are unset.
var ErrNotInCluster = errors.New("kube: not running in a Kubernetes Pod (" + envServiceHost + " and " + envServicePort + " unset)")

// errBodyTooLarge reports a response body over MaxBodyBytes.
var errBodyTooLarge = fmt.Errorf("kube: response body exceeds %d bytes", MaxBodyBytes)

// Options configure a Client; every field may be left zero.
type Options struct {
	// LookupEnv reads the process environment; nil selects os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// ServiceAccountDir replaces ServiceAccountDir (tests).
	ServiceAccountDir string
	// Clock drives the timeouts and retry delays; nil selects clock.Real().
	Clock clock.Clock
	// Logger receives client-go's own logs and the client's; nil discards
	// them.
	Logger *slog.Logger
	// UserAgent names the process to the API server; "" is ruralzd.
	UserAgent string
	// QPS limits the requests a second, in bursts of twice as many; zero is
	// 50 and a negative value disables the limit (tests).
	QPS float32
}

// Client is the Kubernetes API client of the Pod the process runs in.
type Client struct {
	cfg       *rest.Config
	namespace string
	clock     clock.Clock
	log       *slog.Logger
}

// NewInCluster returns the client of the Pod the process runs in: the API
// server at KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT over
// https, verified against the service account's ca.crt and authenticated
// with its token, in the namespace of its namespace file. Outside a Pod it
// fails with ErrNotInCluster; an unreadable CA bundle or namespace file is
// an error naming it. It makes no request.
func NewInCluster(o Options) (*Client, error) {
	lookup := o.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	host, hostOK := lookup(envServiceHost)
	port, portOK := lookup(envServicePort)
	if !hostOK || !portOK || host == "" || port == "" {
		return nil, ErrNotInCluster
	}
	dir := o.ServiceAccountDir
	if dir == "" {
		dir = ServiceAccountDir
	}
	caFile := filepath.Join(dir, "ca.crt")
	ca, err := os.ReadFile(caFile) //nolint:gosec // G304: the service account directory the kubelet projects
	if err != nil {
		return nil, fmt.Errorf("kube: service account CA bundle: %w", err)
	}
	ns, err := os.ReadFile(filepath.Join(dir, "namespace")) //nolint:gosec // G304: the service account directory the kubelet projects
	if err != nil {
		return nil, fmt.Errorf("kube: service account namespace: %w", err)
	}
	namespace := strings.TrimSpace(string(ns))
	if namespace == "" {
		return nil, errors.New("kube: the service account namespace file is empty")
	}
	logger := o.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	klog.SetSlogLogger(logger)
	clk := o.Clock
	if clk == nil {
		clk = clock.Real()
	}
	agent := o.UserAgent
	if agent == "" {
		agent = userAgent
	}
	qps, burst := o.QPS, int(2*o.QPS)
	if qps == 0 {
		qps, burst = defaultQPS, defaultBurst
	}
	cfg := &rest.Config{
		Host:            "https://" + net.JoinHostPort(host, port),
		TLSClientConfig: rest.TLSClientConfig{CAData: ca},
		BearerTokenFile: filepath.Join(dir, "token"),
		UserAgent:       agent,
		QPS:             qps,
		Burst:           burst,
		WarningHandler:  rest.NoWarnings{},
		WrapTransport:   func(rt http.RoundTripper) http.RoundTripper { return capped{next: rt} },
	}
	return &Client{cfg: cfg, namespace: namespace, clock: clk, log: logger}, nil
}

// Namespace returns the namespace of the Pod.
func (c *Client) Namespace() string { return c.namespace }

// capped caps the body of every response but a watch stream's at
// MaxBodyBytes: reading past it fails.
type capped struct{ next http.RoundTripper }

// RoundTrip implements http.RoundTripper.
func (c capped) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.next.RoundTrip(req)
	if err != nil || resp.Body == nil {
		return resp, err
	}
	if w := req.URL.Query().Get("watch"); w == "true" || w == "1" {
		return resp, nil
	}
	resp.Body = &limitedBody{rc: resp.Body, left: MaxBodyBytes}
	return resp, nil
}

// limitedBody reads at most left bytes of rc, then fails.
type limitedBody struct {
	rc   io.ReadCloser
	left int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		var one [1]byte
		if n, _ := b.rc.Read(one[:]); n > 0 {
			return 0, errBodyTooLarge
		}
		return 0, io.EOF
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.rc.Read(p)
	b.left -= int64(n)
	return n, err
}

func (b *limitedBody) Close() error { return b.rc.Close() }
