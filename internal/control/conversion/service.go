// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/crd"
	"github.com/ravindu-rev/ruralz/internal/kube"
)

// Port is the port of the webhook, on a replica and on its Service.
const Port = 8093

// The Services of a deployment of the Helm chart, by the end of their names:
// the one its replicas have their addresses of, and the webhook's.
const (
	peersSuffix   = "-control-peers"
	webhookSuffix = "-control-webhook"
)

// Service is the Kubernetes Service of a deployment's webhook.
type Service struct{ Namespace, Name string }

// ServiceOf returns the webhook's Service of the deployment that a replica
// with this advertised address is of, and whether it has one: the Helm chart
// gives the replicas addresses such as
// ruralz-control-0.ruralz-control-peers.gateways.svc:8092, beside which it
// has the Service ruralz-control-webhook of the namespace gateways. No
// Kubernetes API server calls a replica with an address of another form.
func ServiceOf(address string) (Service, bool) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return Service{}, false
	}
	labels := strings.Split(host, ".")
	if len(labels) != 4 || labels[3] != "svc" || labels[0] == "" || labels[2] == "" {
		return Service{}, false
	}
	deployment, ok := strings.CutSuffix(labels[1], peersSuffix)
	if !ok || deployment == "" {
		return Service{}, false
	}
	return Service{Namespace: labels[2], Name: deployment + webhookSuffix}, true
}

// Host is the name that the API server verifies the webhook's certificate
// for.
func (s Service) Host() string { return s.Name + "." + s.Namespace + ".svc" }

// String returns the Service as kubectl names it.
func (s Service) String() string { return s.Namespace + "/" + s.Name }

// webhook returns what a definition says of s, whose certificate verifies
// against cas.
func (s Service) webhook(cas []byte) *kube.ConversionWebhook {
	return &kube.ConversionWebhook{Namespace: s.Namespace, Service: s.Name, Path: Path, Port: Port, CABundle: cas, ReviewVersions: []string{"v1"}}
}

// AskTimeout bounds the wait for an answer to a question of the leader.
const AskTimeout = 5 * time.Second

// Dial connects to an address of the cluster's network.
type Dial func(ctx context.Context, network, address string) (net.Conn, error)

// caller calls webhooks as the API server does: it knows of one what a
// definition says of it.
type caller struct {
	dial Dial
	// now is the time that certificates are verified at.
	now func() time.Time
}

// ask has a webhook convert an object from each version, such as v1alpha1, to
// each other one, and returns what is wrong with its answers.
func (c caller) ask(ctx context.Context, w *kube.ConversionWebhook, versions []string) error {
	host := Service{Namespace: w.Namespace, Name: w.Service}.Host()
	address := net.JoinHostPort(host, strconv.Itoa(w.Port))
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(w.CABundle)
	client := &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true, DialContext: c.dial,
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: host, Time: c.now},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx, cancel := context.WithTimeout(ctx, AskTimeout)
	defer cancel()
	for _, target := range versions {
		if err := askFor(ctx, client, "https://"+address+w.Path, target, versions); err != nil {
			return fmt.Errorf("%s: %w", address, err)
		}
	}
	return nil
}

// question is the object the leader asks a webhook for.
type question struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	} `json:"metadata"`
	Spec struct{} `json:"spec"`
}

// askFor asks for an object of each other version in the version target.
func askFor(ctx context.Context, client *http.Client, address, target string, versions []string) error {
	uid := rand.Text()
	var objects []question
	for _, v := range versions {
		if v == target {
			continue
		}
		q := question{APIVersion: crd.Group + "/" + v, Kind: resources()[0].Kind}
		q.Metadata.Name, q.Metadata.UID = "conversion-check", uid
		objects = append(objects, q)
	}
	want := slices.Clone(objects)
	for i := range want {
		want[i].APIVersion = crd.Group + "/" + target
	}
	body, err := json.Marshal(map[string]any{
		"apiVersion": reviewVersion, "kind": reviewKind,
		"request": map[string]any{"uid": uid, "desiredAPIVersion": crd.Group + "/" + target, "objects": objects},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		// The caller names the address already.
		if u := (*url.Error)(nil); errors.As(err, &u) {
			err = u.Err
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(io.LimitReader(resp.Body, FirstText))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("it answers %s", resp.Status)
	}
	var answer struct {
		APIVersion, Kind string
		Response         struct {
			UID              string
			ConvertedObjects []question
			Result           struct{ Status, Message string }
		}
	}
	if err := json.Unmarshal(text, &answer); err != nil {
		return fmt.Errorf("its answer is no ConversionReview: %w", err)
	}
	r := answer.Response
	switch {
	case answer.APIVersion != reviewVersion || answer.Kind != reviewKind || r.UID != uid:
		return errors.New("its answer is no ConversionReview of the request")
	case r.Result.Status != "Success":
		return fmt.Errorf("it does not convert to %s: %s", target, clip(r.Result.Message, maxMessage))
	case !slices.Equal(r.ConvertedObjects, want):
		return fmt.Errorf("it answers with other objects than those asked for in %s", target)
	}
	return nil
}
