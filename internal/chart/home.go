// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// homeDialTimeout bounds a TCP dial of another Region (target).
const homeDialTimeout = 10 * time.Second

// Keys of the Secret with which the replacement Job of a release of relays calls
// the home Region.
const (
	secretToken = "token"
	secretCA    = "ca.crt"
)

// homeAPI calls the home Region's REST API at the one address that
// control.relay.home.api names. It sends the credential only to a server whose
// certificate names that address and comes from the authority beside the
// credential (package documentation "What a Job trusts").
type homeAPI struct {
	p *program
	// base is the address, https://HOST or https://HOST:PORT.
	base string
	// credential is the bearer credential, and secret the name of the Secret it
	// comes from.
	credential, secret string
	roots              *x509.CertPool
}

// homeAddress reads the address of the home Region's REST API. Its error does
// not repeat s, where an operator may have written a password.
func homeAddress(s string) (string, error) {
	if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
		base := (&url.URL{Scheme: "https", Host: u.Host}).String()
		if strings.TrimSuffix(s, "/") == base {
			return base, nil
		}
	}
	return "", usagef("--home: want https://HOST or https://HOST:PORT")
}

// home returns the home Region's REST API at base, and false while the Secret
// that a call takes does not exist. One that lacks half of it is an error.
func (j *job) home(base, caFile string) (api *homeAPI, exists bool, err error) {
	credential, err := j.credential()
	if err != nil {
		return nil, false, err
	}
	ca, err := os.ReadFile(caFile) //nolint:gosec // the chart's own mount.
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false, fmt.Errorf("the home Region's certificate authority: %w", err)
	}
	roots := x509.NewCertPool()
	switch {
	case credential == "" && len(ca) == 0:
		return nil, false, nil
	case credential == "":
		return nil, false, fmt.Errorf("the Secret %s has no key %s, the API token for the home Region", j.o.standing, secretToken)
	case !roots.AppendCertsFromPEM(ca):
		return nil, false, fmt.Errorf("the key %s of the Secret %s holds no PEM certificate: it takes the authority of the home Region's REST API", secretCA, j.o.standing)
	}
	return &homeAPI{p: j.p, base: base, credential: credential, secret: j.o.standing, roots: roots}, true, nil
}

// call sends r.
func (a *homeAPI) call(ctx context.Context, r apiRequest) error {
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: a.roots, Time: a.p.clock.Now}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		return a.p.dialWithin(ctx, homeDialTimeout, network, address)
	}
	err := r.send(ctx, transport(dial, cfg), a.base, a.credential)
	var answer *problemError
	var unverified *tls.CertificateVerificationError
	switch {
	case errors.As(err, &answer):
		return fmt.Errorf("%s: %w%s", a.base, err, a.advice(answer.status))
	case errors.As(err, &unverified):
		return fmt.Errorf("%w; the key %s of the Secret %s takes the authority of the server's certificate, which has to be valid and to name the host of control.relay.home.api", err, secretCA, a.secret)
	}
	return err
}

// advice says what the operator can do about an answer of status, if the status
// alone tells.
func (a *homeAPI) advice(status int) string {
	switch {
	case status < http.StatusBadRequest:
		return "; control.relay.home.api has to name the REST API itself, since no redirect is followed"
	case status == http.StatusUnauthorized:
		return fmt.Sprintf("; the API token in the Secret %s expired, was revoked or is another deployment's", a.secret)
	case status == http.StatusForbidden:
		return fmt.Sprintf("; the API token in the Secret %s has to be one of an admin of the whole deployment, for the operations trust.get, replicas.list, replicas.create and replicas.delete", a.secret)
	}
	return ""
}

// trust reads the fingerprints of the trust root and the server CA.
func (a *homeAPI) trust(ctx context.Context) (trust, error) {
	var t trust
	err := a.call(ctx, apiRequest{method: http.MethodGet, path: "/api/v1/trust", out: &t})
	return t.checked(err)
}

// membershipRelay tells a relay from the members in the list of the home Region's
// replicas and relays.
const membershipRelay = "relay"

// relays lists the deployment's relays, those of every Region.
func (a *homeAPI) relays(ctx context.Context) ([]member, error) {
	var out struct {
		Replicas []member `json:"replicas"`
	}
	if err := a.call(ctx, apiRequest{method: http.MethodGet, path: "/api/v1/replicas", out: &out}); err != nil {
		return nil, fmt.Errorf("listing the relays: %w", err)
	}
	return slices.DeleteFunc(out.Replicas, func(m member) bool { return m.Membership != membershipRelay }), nil
}

// remove removes the relay id; one that is gone already is no failure.
func (a *homeAPI) remove(ctx context.Context, id string) error {
	err := a.call(ctx, apiRequest{method: http.MethodDelete, path: "/api/v1/replicas/" + url.PathEscape(id)})
	if err != nil && !hasStatus(err, http.StatusNotFound) {
		return fmt.Errorf("removing relay %s: %w", id, err)
	}
	return nil
}

// relayTokenRequest asks for a relay's join token.
type relayTokenRequest struct {
	Role     role     `json:"role"`
	Clusters []string `json:"clusters"`
}

// mint mints the join token of a relay of clusters and returns its record for
// pod. A release that has no relays answers with a replica's token, which
// reaches no pod: the relay's volume would become that of a replica.
func (a *homeAPI) mint(ctx context.Context, pod replicaPod, clusters []string) (joinRecord, error) {
	var out struct {
		Token string `json:"token"`
	}
	err := a.call(ctx, apiRequest{method: http.MethodPost, path: "/api/v1/replicas", in: relayTokenRequest{Role: roleRelay, Clusters: clusters}, out: &out})
	if hasStatus(err, http.StatusNotFound) {
		err = fmt.Errorf("%w; each Cluster of control.config.relay.clusters has to be defined there", err)
	}
	var t tokenContent
	if err == nil {
		t, err = readToken(out.Token)
	}
	if err == nil && (t.Role != roleRelay || t.lacks(clusters) != "") {
		err = errors.New("the home Region answered with a token that admits no relay of these Clusters, as a release without relays does: upgrade its replicas first")
	}
	if err != nil {
		return joinRecord{}, fmt.Errorf("minting a join token for pod %s: %w", pod.Name, err)
	}
	return joinRecord{Token: out.Token, PodUID: pod.UID, JoinRestarts: pod.join.Run, Expires: t.Expires}, nil
}
