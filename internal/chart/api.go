// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/control/join"
)

const (
	// apiTimeout bounds one REST call to one replica.
	apiTimeout = 30 * time.Second
	// maxAnswer bounds an answer.
	maxAnswer = 1 << 20
	// aliveWindow is how old the last status report of a running replica may
	// be: six reports of the 5 s cadence.
	aliveWindow = 30 * time.Second
)

// errNoReplica reports that no replica's port 8090 can be told from
// another server's yet.
var errNoReplica = errors.New("no ruralz-control pod has an address and a known 8090 key")

// restAPI calls Ruralz Control's REST API on the replicas' port 8090 (docs/architecture/04-control-plane-and-gitops.md
// "API summary"), whose followers forward to the leader. It sends the
// credential only to a peer it verified (package documentation "What a Job
// trusts").
type restAPI struct {
	p *program
	// credential is the bearer credential.
	credential string
	// serverCA is the pinned fingerprint of the server CA, "" before the
	// fingerprint ConfigMap exists.
	serverCA string
	// pods are the replicas, the ready ones first.
	pods []replicaPod
}

// problemError is a failure the REST API answered.
type problemError struct {
	status int
	code   string
	detail string
}

func (e *problemError) Error() string {
	text := fmt.Sprintf("Ruralz Control answered %d", e.status)
	// The detail of an error with a code starts with it.
	if e.code != "" && !strings.HasPrefix(e.detail, e.code) {
		text += " " + e.code
	}
	if e.detail != "" {
		text += ": " + e.detail
	}
	return text
}

// hasStatus reports whether err is an answer of the REST API with status.
func hasStatus(err error, status int) bool {
	var pe *problemError
	return errors.As(err, &pe) && pe.status == status
}

// apiRequest is one request of the REST API.
type apiRequest struct {
	method, path string
	// in is the JSON document it sends, nil for none.
	in any
	// out takes the JSON document that answers it; nil reads none.
	out any
}

// send sends the request with the credential over transport to the server at
// base, its https address without a path, and reads the answer. It follows no
// redirect, which is an answer like any other failure.
func (r apiRequest) send(ctx context.Context, transport *http.Transport, base, credential string) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	var body []byte
	if r.in != nil {
		var err error
		if body, err = json.Marshal(r.in); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, r.method, base+r.path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	req.Header.Set("Accept", "application/json")
	if r.in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return withoutCredential(err, credential)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := readAnswer(ctx, resp.Body)
	if err != nil {
		return err
	}
	if len(b) > maxAnswer {
		return fmt.Errorf("the answer to %s %s is over %d bytes", r.method, r.path, maxAnswer)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var doc struct {
			Code   string `json:"code"`
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(b, &doc)
		return &problemError{status: resp.StatusCode, code: redact(doc.Code, credential), detail: redact(doc.Detail, credential)}
	}
	if r.out == nil {
		return nil
	}
	if err := json.Unmarshal(b, r.out); err != nil {
		return fmt.Errorf("the answer to %s %s: %w", r.method, r.path, err)
	}
	return nil
}

// redact takes the credential out of a server's text, which goes to the log: a
// server may send back what it was sent.
func redact(text, credential string) string {
	return strings.ReplaceAll(text, credential, "(the credential)")
}

// withoutCredential returns err, or its text alone when that holds the
// credential.
func withoutCredential(err error, credential string) error {
	if text := err.Error(); strings.Contains(text, credential) {
		return errors.New(redact(text, credential))
	}
	return err
}

// call sends one request to a replica and decodes its answer into out,
// when out is not nil. It asks the next replica when one cannot be
// reached, is not verified or has no leader to forward to.
func (a *restAPI) call(ctx context.Context, method, path string, out any) error {
	var errs []error
	for _, pod := range a.pods {
		if pod.IP == "" || pod.Deleting || (pod.report.APIKey == "" && a.serverCA == "") {
			continue
		}
		err := a.callPod(ctx, pod, apiRequest{method: method, path: path, out: out})
		var pe *problemError
		if err == nil || (errors.As(err, &pe) && pe.status != http.StatusServiceUnavailable) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		errs = append(errs, fmt.Errorf("pod %s: %w", pod.Name, err))
	}
	if len(errs) == 0 {
		return errNoReplica
	}
	return errors.Join(errs...)
}

// callPod sends one request to pod.
func (a *restAPI) callPod(ctx context.Context, pod replicaPod, r apiRequest) error {
	return r.send(ctx, transport(a.p.dialReplica, a.tls(pod)), "https://"+net.JoinHostPort(pod.IP, portAPI), a.credential)
}

// transport returns the transport of one call over dial: a server is reached
// directly, whatever proxy variables say.
func transport(dial func(ctx context.Context, network, address string) (net.Conn, error), cfg *tls.Config) *http.Transport {
	return &http.Transport{Proxy: nil, DialContext: dial, TLSClientConfig: cfg, DisableKeepAlives: true, MaxResponseHeaderBytes: 64 << 10}
}

// readAnswer returns an answer that came before ctx ended, up to a byte over
// maxAnswer. A server that sees its client leave may still answer with an
// empty 200, which would pass for the success of a call that reads no
// document, such as the removal of a replica.
func readAnswer(ctx context.Context, body io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(body, maxAnswer+1))
	if err == nil {
		err = ctx.Err()
	}
	return b, err
}

// tls returns the client configuration of a dial of pod: TLS 1.3 to a peer
// whose public key pod's volume container reported, or whose chain holds
// the pinned server CA.
func (a *restAPI) tls(pod replicaPod) *tls.Config {
	var pins []string
	if a.serverCA != "" {
		pins = []string{a.serverCA}
	}
	cfg := capin.Client(func() []string { return pins }, a.p.clock.Now)
	pinned := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) > 0 && pod.report.APIKey != "" && fingerprint(cs.PeerCertificates[0].RawSubjectPublicKeyInfo) == pod.report.APIKey {
			return nil
		}
		if err := pinned(cs); err != nil {
			return fmt.Errorf("port %s does not serve the key pod %s reported: %w", portAPI, pod.Name, err)
		}
		return nil
	}
	return cfg
}

// trust is what GET /api/v1/trust answers of the two fingerprints that pin
// a Node's first dial.
type trust struct {
	TrustRoot string `json:"trustRootFingerprint"`
	ServerCA  string `json:"serverCaFingerprint"`
}

// trust reads the fingerprints of the trust root and the server CA.
func (a *restAPI) trust(ctx context.Context) (trust, error) {
	var t trust
	err := a.call(ctx, http.MethodGet, "/api/v1/trust", &t)
	return t.checked(err)
}

// checked returns t, which a call that ended with err read, when both
// fingerprints are there.
func (t trust) checked(err error) (trust, error) {
	if err != nil {
		return trust{}, fmt.Errorf("reading the trust fingerprints: %w", err)
	}
	if !isFingerprint(t.TrustRoot) || !isFingerprint(t.ServerCA) {
		return trust{}, fmt.Errorf("the deployment has no trust root or server CA yet: it reports %q and %q", t.TrustRoot, t.ServerCA)
	}
	return t, nil
}

// member is a member or pending member of the Control Store.
type member struct {
	ServerID   string     `json:"serverId"`
	Address    string     `json:"address"`
	Membership string     `json:"membership"`
	LastReport *time.Time `json:"lastReport"`
}

// alive reports whether the member runs, although the pod at its address
// waits on an empty volume since the time since: it reported its status to
// the leader after that and lately. The replica that lost the volume
// stopped before. With the zero time it reports whether the member runs at all.
func (m member) alive(since, now time.Time) bool {
	return m.LastReport != nil && m.LastReport.After(since) && now.Sub(*m.LastReport) < aliveWindow
}

// members lists the members and pending members.
func (a *restAPI) members(ctx context.Context) ([]member, error) {
	var out struct {
		Replicas []member `json:"replicas"`
	}
	if err := a.call(ctx, http.MethodGet, "/api/v1/replicas", &out); err != nil {
		return nil, fmt.Errorf("listing the replicas: %w", err)
	}
	return out.Replicas, nil
}

// remove removes the member id; one that is gone already is no failure.
func (a *restAPI) remove(ctx context.Context, id string) error {
	err := a.call(ctx, http.MethodDelete, "/api/v1/replicas/"+url.PathEscape(id), nil)
	if err != nil && !hasStatus(err, http.StatusNotFound) {
		return fmt.Errorf("removing replica %s: %w", id, err)
	}
	return nil
}

// mint mints a join token and returns its record for pod.
func (a *restAPI) mint(ctx context.Context, pod replicaPod) (joinRecord, error) {
	var out struct {
		Token string `json:"token"`
	}
	if err := a.call(ctx, http.MethodPost, "/api/v1/replicas", &out); err != nil {
		return joinRecord{}, fmt.Errorf("minting a join token for pod %s: %w", pod.Name, err)
	}
	t, err := join.ParseToken(out.Token)
	if err != nil {
		return joinRecord{}, fmt.Errorf("minting a join token for pod %s: %w", pod.Name, err)
	}
	return joinRecord{Token: out.Token, PodUID: pod.UID, JoinRestarts: pod.join.Run, Expires: t.Expires}, nil
}

// isFingerprint reports whether s is sha256: and 64 lower-case hex digits.
func isFingerprint(s string) bool {
	h, ok := strings.CutPrefix(s, "sha256:")
	return ok && len(h) == 64 && strings.Trim(h, "0123456789abcdef") == ""
}
