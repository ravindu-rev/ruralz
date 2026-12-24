// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/watch"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Failures of Secrets; their messages name the Secret, never a value.
var (
	// ErrSecretDeleted is a followed Secret the API server reports
	// deleted.
	ErrSecretDeleted = errors.New("the Secret was deleted")
)

// msgWatchRetry is the debug record of each retried watch.
const msgWatchRetry = "kubernetes secret watch retried"

// Secrets reads and follows the Secrets of the Node's namespace: the
// secretRef provider kubernetes (package documentation "Secrets").
type Secrets struct {
	c    *Client
	core corev1client.CoreV1Interface
}

var _ secret.Remote = (*Secrets)(nil)

// Secrets returns the Secrets of the Node's namespace.
func (c *Client) Secrets() (*Secrets, error) {
	core, err := corev1client.NewForConfig(c.cfg)
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	return &Secrets{c: c, core: core}, nil
}

// Read implements secret.Remote: it gets the Secret name within
// RequestTimeout. Its State is the Secret's resourceVersion.
func (s *Secrets) Read(ctx context.Context, name string) (secret.Entries, error) {
	rctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	obj, err := s.core.Secrets(s.c.namespace).Get(rctx, name, metav1.GetOptions{})
	if err != nil {
		return secret.Entries{}, s.failure(name, err)
	}
	return entriesOf(obj), nil
}

// Follow implements secret.Remote (package documentation "Secrets").
func (s *Secrets) Follow(ctx context.Context, name string, from secret.Entries, observe func(secret.Entries, error)) {
	rv, _ := from.State.(string)
	delay := time.Duration(0)
	quick := 0
	for ctx.Err() == nil {
		if rv == "" {
			e, err := s.Read(ctx, name)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				observe(secret.Entries{}, err)
				if !s.wait(ctx, &delay) {
					return
				}
				continue
			}
			rv, _ = e.State.(string)
			observe(e, nil)
		}
		start := s.c.clock.Now()
		next, events, err := s.watch(ctx, name, rv, observe)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			// The watch could not be opened or the server ended it with an
			// error: read again after the delay, observing the read.
			s.c.log.DebugContext(ctx, msgWatchRetry, slog.String(catalog.KeyReference, name), slog.String(catalog.KeyError, err.Error()))
			rv = ""
			if !s.wait(ctx, &delay) {
				return
			}
		case next == "":
			// The resourceVersion expired: read again at once.
			rv, delay, quick = "", 0, 0
		case events == 0 && s.c.clock.Now().Sub(start) < time.Second:
			quick++
			rv = next
			if quick > 1 && !s.wait(ctx, &delay) {
				return
			}
		default:
			rv, delay, quick = next, 0, 0
		}
	}
}

// wait sleeps the retry delay, doubling it from RetryInitial to RetryMax;
// false when ctx ended first.
func (s *Secrets) wait(ctx context.Context, delay *time.Duration) bool {
	if *delay == 0 {
		*delay = RetryInitial
	} else {
		*delay = min(2**delay, RetryMax)
	}
	return s.c.clock.Sleep(ctx, *delay) == nil
}

// watch watches the Secret name from rv until the server ends the watch,
// observing every change, and returns the last resourceVersion seen and
// the number of events; "" when rv expired, so the Secret is read again.
// An error is a watch that could not be opened or that the server ended
// with another error.
func (s *Secrets) watch(ctx context.Context, name, rv string, observe func(secret.Entries, error)) (string, int, error) {
	timeout := int64(watchSeconds)
	w, err := s.core.Secrets(s.c.namespace).Watch(ctx, metav1.ListOptions{
		FieldSelector:       fields.OneTermEqualSelector("metadata.name", name).String(),
		ResourceVersion:     rv,
		AllowWatchBookmarks: true,
		TimeoutSeconds:      &timeout,
	})
	if err != nil {
		if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
			return "", 0, nil
		}
		return rv, 0, s.failure(name, err)
	}
	defer w.Stop()
	events := 0
	for {
		select {
		case <-ctx.Done():
			return rv, events, nil
		case ev, ok := <-w.ResultChan():
			if !ok {
				return rv, events, nil
			}
			events++
			switch ev.Type {
			case watch.Added, watch.Modified:
				if obj, ok := ev.Object.(*corev1.Secret); ok && obj.Name == name {
					rv = obj.ResourceVersion
					observe(entriesOf(obj), nil)
				}
			case watch.Deleted:
				if obj, ok := ev.Object.(*corev1.Secret); ok && obj.Name == name {
					rv = obj.ResourceVersion
					observe(secret.Entries{}, fmt.Errorf("kubernetes Secret %s/%s: %w", s.c.namespace, name, ErrSecretDeleted))
				}
			case watch.Bookmark:
				if m, err := meta.Accessor(ev.Object); err == nil && m.GetResourceVersion() != "" {
					rv = m.GetResourceVersion()
				}
			case watch.Error:
				st := apierrors.FromObject(ev.Object)
				if apierrors.IsResourceExpired(st) || apierrors.IsGone(st) {
					return "", events, nil
				}
				return rv, events, s.failure(name, st)
			default:
			}
		}
	}
}

// entriesOf returns the entries of obj: its data, whose values the decoder
// made for obj alone, and its resourceVersion.
func entriesOf(obj *corev1.Secret) secret.Entries {
	values := make(map[string][]byte, len(obj.Data))
	for k, v := range obj.Data {
		values[k] = v
	}
	return secret.Entries{Values: values, State: obj.ResourceVersion}
}

// failure names the Secret and a fixed reason for err: the API status and
// its reason, never the response, or the transport's error.
func (s *Secrets) failure(name string, err error) error {
	id := s.c.namespace + "/" + name
	var st apierrors.APIStatus
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Errorf("kubernetes Secret %s not found", id)
	case apierrors.IsForbidden(err):
		return fmt.Errorf("the Node's service account may not read kubernetes Secret %s (it needs get and watch)", id)
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("the API server refused the Node's service account token for kubernetes Secret %s", id)
	case errors.As(err, &st):
		code := int(st.Status().Code)
		return fmt.Errorf("the API server answered %d %s for kubernetes Secret %s", code, http.StatusText(code), id)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("kubernetes Secret %s: the request timed out", id)
	default:
		return fmt.Errorf("kubernetes Secret %s: %w", id, err)
	}
}
