// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kubeapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// webhookTimeout is the time the API server gives a webhook for an
	// answer, all of it.
	webhookTimeout = 30 * time.Second
	// webhookRetries is how often it follows a Retry-After.
	webhookRetries = 10
)

// Conversion is a call of a definition's conversion webhook.
type Conversion struct {
	// Namespace and Service name the webhook's Service.
	Namespace, Service string
	// Object is the kind and the name of the object, and From and To the
	// apiVersions it had and was wanted in.
	Object, From, To string
	// Err is why it failed, "" for an object that was converted.
	Err string
}

// Conversions returns the calls of conversion webhooks so far, but for those
// whose client left before the answer, which say nothing of the webhook.
func (s *Server) Conversions() []Conversion {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Get returns a custom object as "kubectl get" of the resource in a group and
// version does, such as ruralz.io/v1beta1: converted, if it is stored in
// another version. The error is the API server's answer.
func (s *Server) Get(ctx context.Context, apiVersion, plural, namespace, name string) (map[string]any, error) {
	s.mu.Lock()
	k, ok := s.kinds[apiVersion+"/"+plural]
	if k.Cluster {
		namespace = ""
	}
	o, exists := s.objects[k.in(namespace)][name]
	s.mu.Unlock()
	switch {
	case !ok:
		return nil, fail(http.StatusNotFound, "the server could not find the requested resource")
	case !exists:
		return nil, fail(http.StatusNotFound, "%s.%s %q not found", plural, k.Group, name)
	}
	return s.convert(ctx, k, o)
}

// convert returns o, a stored object, in the version of k, as its definition
// has the API server do it. The caller does not hold mu.
func (s *Server) convert(ctx context.Context, k Kind, o map[string]any) (map[string]any, error) {
	if o["apiVersion"] == k.apiVersion() {
		return copied(o), nil
	}
	s.mu.Lock()
	d, err := read(s.objects[Definitions][k.Plural+"."+k.Group])
	s.mu.Unlock()
	if err != nil || d.Spec.Conversion == nil {
		return nil, fail(http.StatusInternalServerError, "no definition of %s converts to %s", k.Plural, k.apiVersion())
	}
	if d.Spec.Conversion.Strategy != "Webhook" {
		out := copied(o)
		out["apiVersion"] = k.apiVersion()
		return out, nil
	}
	out, err := s.webhook(ctx, d.Spec.Conversion, k.apiVersion(), o)
	call := Conversion{Object: fmt.Sprintf("%v %v", o["kind"], field(o, "metadata")["name"]), From: fmt.Sprint(o["apiVersion"]), To: k.apiVersion()}
	if svc := d.Spec.Conversion.Webhook.ClientConfig.Service; svc != nil {
		call.Namespace, call.Service = svc.Namespace, svc.Name
	}
	if err != nil {
		group, version, _ := strings.Cut(call.From, "/")
		err = fail(http.StatusInternalServerError, "conversion webhook for %s/%s, Kind=%v failed: %v", group, version, o["kind"], err)
		call.Err = err.Error()
	}
	if err != nil && ctx.Err() != nil {
		return nil, err
	}
	s.mu.Lock()
	s.calls = append(s.calls, call)
	s.mu.Unlock()
	return out, err
}

// webhook asks the webhook of c for o in another version, and holds the
// answer to what the API server holds it to.
func (s *Server) webhook(ctx context.Context, c *conversion, target string, o map[string]any) (map[string]any, error) {
	client := c.Webhook.ClientConfig
	if client.Service == nil {
		return nil, errors.New("this server calls webhooks of a Service only")
	}
	if !slices.Contains(c.Webhook.ConversionReviewVersions, "v1") {
		return nil, errors.New("no supported conversion review versions")
	}
	if s.services == nil {
		return nil, fmt.Errorf("no route to the service %s/%s", client.Service.Namespace, client.Service.Name)
	}
	port, path := 443, ""
	if client.Service.Port != nil {
		port = *client.Service.Port
	}
	if client.Service.Path != nil {
		path = *client.Service.Path
	}
	host := client.Service.Name + "." + client.Service.Namespace + ".svc"
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(client.CABundle)
	tr := &http.Transport{
		DisableKeepAlives: true,
		// The API server verifies the Service's name against the bundle and
		// nothing else, shows no certificate, and speaks HTTP/1.1.
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}, Time: s.now},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return s.services(ctx, client.Service.Namespace, client.Service.Name, port)
		},
	}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, webhookTimeout)
	defer cancel()
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	uid := hex.EncodeToString(b)
	review, err := json.Marshal(map[string]any{
		"kind": "ConversionReview", "apiVersion": definitionsVersion,
		"request":  map[string]any{"uid": uid, "desiredAPIVersion": target, "objects": []any{o}},
		"response": map[string]any{"uid": "", "convertedObjects": nil, "result": map[string]any{}},
	})
	if err != nil {
		return nil, err
	}
	url := "https://" + net.JoinHostPort(host, strconv.Itoa(port)) + path + "?timeout=30s"
	body, err := post(ctx, tr, url, review)
	if err != nil {
		return nil, err
	}
	var answer struct {
		APIVersion, Kind string
		Response         *struct {
			UID              string
			ConvertedObjects []json.RawMessage
			Result           struct{ Status, Message string }
		}
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, err
	}
	switch r := answer.Response; {
	case answer.APIVersion != definitionsVersion || answer.Kind != "ConversionReview":
		return nil, fmt.Errorf("expected webhook response of %s, Kind=ConversionReview, got %s, Kind=%s", definitionsVersion, answer.APIVersion, answer.Kind)
	case r == nil:
		return nil, errors.New("no response provided")
	case r.UID != uid:
		return nil, fmt.Errorf("expected response.uid=%q, got %q", uid, r.UID)
	case r.Result.Status != "Success" && r.Result.Message != "":
		return nil, errors.New(r.Result.Message)
	case r.Result.Status != "Success":
		return nil, fmt.Errorf("response.result.status was '%s', not 'Success'", r.Result.Status)
	case len(r.ConvertedObjects) != 1:
		return nil, fmt.Errorf("returned %d objects, expected 1", len(r.ConvertedObjects))
	default:
		out, err := decode(r.ConvertedObjects[0])
		if err != nil {
			return nil, err
		}
		return restored(o, out, target)
	}
}

// post sends a review and returns the body of an answer of status 200. An
// error answer with Retry-After is tried again.
func post(ctx context.Context, tr http.RoundTripper, url string, review []byte) ([]byte, error) {
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(review))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, */*")
		req.Header.Set("User-Agent", "kube-apiserver-admission")
		resp, err := tr.RoundTrip(req)
		if err != nil {
			return nil, fmt.Errorf("Post %q: %w", url, err) //nolint:staticcheck // client-go's error starts with the method.
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			return body, nil
		}
		wait, noWait := strconv.Atoi(resp.Header.Get("Retry-After"))
		if noWait != nil || try == webhookRetries || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500) {
			return nil, fmt.Errorf("the server answered %s: %s", resp.Status, strings.TrimSpace(string(body)))
		}
		select {
		case <-time.After(time.Duration(wait) * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// restored returns out, what a webhook made of in, with the metadata of in
// but for the labels and annotations, or what is wrong with it.
func restored(in, out map[string]any, target string) (map[string]any, error) {
	if out["apiVersion"] != target {
		return nil, fmt.Errorf("returned invalid object at index 0: invalid groupVersion (expected %s, received %v)", target, out["apiVersion"])
	}
	if out["kind"] != in["kind"] {
		return nil, fmt.Errorf("returned invalid object at index 0: invalid kind (expected %v, received %v)", in["kind"], out["kind"])
	}
	was, is := field(in, "metadata"), field(out, "metadata")
	for _, key := range []string{"name", "namespace", "uid"} {
		if was[key] != is[key] {
			return nil, fmt.Errorf("returned invalid object: must have the same %s: %v != %v", key, was[key], is[key])
		}
	}
	if is == nil {
		return nil, errors.New("returned invalid metadata: missing metadata in converted object")
	}
	meta := field(copied(in), "metadata")
	for _, key := range []string{"labels", "annotations"} {
		delete(meta, key)
		if is[key] == nil {
			continue
		}
		m := field(is, key)
		for name, v := range m {
			if _, ok := v.(string); !ok {
				return nil, fmt.Errorf("returned invalid metadata: invalid metadata.%s[%s] of type %T in converted object", key, name, v)
			}
		}
		if m == nil {
			return nil, fmt.Errorf("returned invalid metadata: invalid metadata.%s of type %T in converted object", key, is[key])
		}
		meta[key] = m
	}
	out["metadata"] = meta
	return out, nil
}

// reconciled returns the managed fields of an object that is written in the
// version of k. As the API server does, it takes the object before and after
// to the version of every other manager, so one that does not convert keeps
// the object from being written, and drops the managers of a version that is
// no longer served.
func (s *Server) reconciled(ctx context.Context, k Kind, managers any, before, after map[string]any) ([]any, error) {
	list, _ := managers.([]any)
	s.mu.Lock()
	kinds := s.kinds
	s.mu.Unlock()
	var out []any
	done := map[string]bool{k.apiVersion(): true}
	for _, v := range list {
		entry, _ := v.(map[string]any)
		apiVersion, _ := entry["apiVersion"].(string)
		at, served := kinds[apiVersion+"/"+k.Plural]
		if !served {
			continue
		}
		if out = append(out, v); done[apiVersion] {
			continue
		}
		done[apiVersion] = true
		for _, o := range []map[string]any{before, after} {
			if _, err := s.convert(ctx, at, o); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
