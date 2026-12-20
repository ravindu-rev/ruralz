// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// lease is a read secret's lease, the State of its Entries.
type lease struct {
	// id is the lease ID; "" for a secret without a lease.
	id string
	// renewable and extendable: Vault may renew the lease, and the last
	// renewal granted what it asked.
	renewable, extendable bool
	// duration is the duration last granted at granted.
	duration time.Duration
	granted  time.Time
	// gen is the generation of the token that read the secret.
	gen uint64
	// readBy, when set, is when the secret is read again: the lease can no
	// longer be extended. retryAt, when set, is when a failed action is
	// tried again, and tokenRetry when a failed token renewal is.
	readBy, retryAt, tokenRetry time.Time
	// last is when the last action on the secret ran.
	last time.Time
}

// end returns when the lease ends.
func (l *lease) end() time.Time { return l.granted.Add(l.duration) }

// Read implements secret.Remote: it reads the Vault API path name
// (package documentation "Reading"). Its State is the secret's lease.
func (c *Client) Read(ctx context.Context, name string) (secret.Entries, error) {
	p, err := c.apiPath(name)
	if err != nil {
		return secret.Entries{}, fmt.Errorf("vault path %s: %w", name, err)
	}
	what := "vault read " + name
	var env *envelope
	for attempt := range 2 {
		tok, err := c.current(ctx, attempt > 0)
		if err != nil {
			return secret.Entries{}, err
		}
		start := c.clock.Now()
		env, err = c.do(ctx, http.MethodGet, p, tok.value, nil, what)
		var se *statusError
		if errors.As(err, &se) && se.status == http.StatusForbidden && attempt == 0 {
			// The token may have ended early: log in again, or read the
			// token file again, and send the request once more.
			continue
		}
		if err != nil {
			return secret.Entries{}, err
		}
		values, err := valuesOf(env.Data)
		if err != nil {
			return secret.Entries{}, fmt.Errorf("%s: %w", what, err)
		}
		l := &lease{
			id: env.LeaseID, renewable: env.Renewable, extendable: true,
			duration: seconds(env.LeaseDuration), granted: start, gen: tok.gen, last: start,
		}
		if l.id != "" && !l.renewable {
			l.readBy = start.Add(l.duration - l.duration/3)
		}
		return secret.Entries{Values: values, State: l}, nil
	}
	return secret.Entries{}, fmt.Errorf("%s: %w", what, errMalformed)
}

// valuesOf returns the string members of a response's data, or of
// data.data for KV version 2.
func valuesOf(data map[string]json.RawMessage) (map[string][]byte, error) {
	if raw, ok := data["data"]; ok {
		if meta, ok := data["metadata"]; ok && isObject(meta) {
			if string(raw) == "null" {
				return nil, ErrDeletedVersion
			}
			if isObject(raw) {
				var inner map[string]json.RawMessage
				if err := json.Unmarshal(raw, &inner); err != nil {
					return nil, errMalformed
				}
				data = inner
			}
		}
	}
	values := make(map[string][]byte, len(data))
	for k, raw := range data {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			values[k] = []byte(s)
		}
	}
	return values, nil
}

// isObject reports a JSON object.
func isObject(raw json.RawMessage) bool {
	for _, b := range raw {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return true
		default:
			return false
		}
	}
	return false
}

// actions of Follow.
type action uint8

const (
	actToken action = iota // renew or replace the login token
	actRenew               // renew the lease
	actRead                // read the secret again
)

// Follow implements secret.Remote (package documentation "Lifetimes").
func (c *Client) Follow(ctx context.Context, name string, from secret.Entries, observe func(secret.Entries, error)) {
	l, _ := from.State.(*lease)
	delay, tokenDelay := time.Duration(0), time.Duration(0)
	for ctx.Err() == nil {
		if l == nil {
			e, err := c.Read(ctx, name)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				observe(secret.Entries{}, err)
				if !c.sleep(ctx, c.clock.Now().Add(backoff(&delay))) {
					return
				}
				continue
			}
			l, _ = e.State.(*lease)
			delay = 0
			observe(e, nil)
			continue
		}
		at, act := c.next(l)
		if !c.sleep(ctx, at) {
			return
		}
		now := c.clock.Now()
		l.last = now
		switch act {
		case actToken:
			if _, err := c.current(ctx, false); err != nil {
				c.log.WarnContext(ctx, "vault token renewal failed", slog.String(catalog.KeyError, err.Error()))
				l.tokenRetry = now.Add(backoff(&tokenDelay))
				continue
			}
			tokenDelay, l.tokenRetry = 0, time.Time{}
		case actRenew:
			if err := c.renewLease(ctx, l, now); err != nil {
				c.log.WarnContext(ctx, "vault lease renewal failed",
					slog.String(catalog.KeyReference, name), slog.String(catalog.KeyError, err.Error()))
				l.retryAt = now.Add(backoff(&delay))
				if !l.retryAt.Before(l.end()) {
					l.readBy, l.retryAt = l.end(), time.Time{}
				}
				continue
			}
			delay, l.retryAt = 0, time.Time{}
		case actRead:
			e, err := c.Read(ctx, name)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				observe(secret.Entries{}, err)
				l.retryAt = now.Add(backoff(&delay))
				continue
			}
			nl, _ := e.State.(*lease)
			if nl != nil {
				l = nl
			}
			delay = 0
			observe(e, nil)
		}
	}
}

// next returns when the next action on l is due, and which: a retry of a
// failed action first, at its backoff delay, then the earliest of the
// re-read once the lease cannot be extended or its token ends, the lease
// renewal and the token renewal, never sooner than MinInterval after the
// last action.
func (c *Client) next(l *lease) (time.Time, action) {
	floor := l.last.Add(MinInterval)
	if !l.retryAt.IsZero() {
		act := actRead
		if l.id != "" && l.renewable && l.extendable && l.readBy.IsZero() {
			act = actRenew
		}
		return l.retryAt, act
	}
	var at time.Time
	act := actRead
	switch {
	case l.id == "":
		at = l.granted.Add(KVInterval)
	case !l.readBy.IsZero():
		at = l.readBy
	case l.renewable && l.extendable:
		at, act = l.granted.Add(l.duration-l.duration/3), actRenew
	default:
		at = l.granted.Add(l.duration - l.duration/3)
	}
	if e, ok := c.finalEnd(l.gen); ok && l.id != "" {
		// The token that holds the lease ends for good first: read again
		// at two thirds of what the token had left when that was known.
		left := e.at.Sub(e.known)
		if by := e.known.Add(left - left/3); e.at.Before(l.end()) && by.Before(at) {
			at, act = by, actRead
		}
	}
	if t := c.tokenDue(); !t.IsZero() && later(t, l.tokenRetry).Before(at) {
		at, act = later(t, l.tokenRetry), actToken
	}
	return later(at, floor), act
}

// renewLease renews l for its duration again; a shorter grant, or a lease
// no longer renewable, sets its re-read at two thirds of what is left.
func (c *Client) renewLease(ctx context.Context, l *lease, now time.Time) error {
	tok, err := c.current(ctx, false)
	if err != nil {
		return err
	}
	asked := l.duration
	env, err := c.do(ctx, http.MethodPut, "sys/leases/renew", tok.value,
		map[string]any{"lease_id": l.id, "increment": int64(asked / time.Second)}, "vault lease renewal")
	if err != nil {
		return err
	}
	l.duration, l.granted, l.renewable = seconds(env.LeaseDuration), now, env.Renewable
	if l.duration < asked || !l.renewable {
		l.extendable = false
		l.readBy = now.Add(l.duration - l.duration/3)
	}
	return nil
}

// sleep waits until at; false when ctx ended first.
func (c *Client) sleep(ctx context.Context, at time.Time) bool {
	d := at.Sub(c.clock.Now())
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := c.clock.NewTimerAt(at)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C():
		return true
	}
}

// backoff returns the next retry delay, doubling from RetryInitial to
// RetryMax.
func backoff(delay *time.Duration) time.Duration {
	if *delay == 0 {
		*delay = RetryInitial
	} else {
		*delay = min(2**delay, RetryMax)
	}
	return *delay
}

// later returns the later of a and b.
func later(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}
