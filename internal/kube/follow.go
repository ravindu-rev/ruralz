// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Bounds of a list-and-watch (docs/architecture/09-traffic-management-and-resilience.md
// "Service discovery"), every one a target. CRD sources read the same way.
const (
	// pageObjects is how many objects a page of a list asks for. A page
	// over MaxBodyBytes is asked for again with half as many.
	pageObjects = 500
	// watchMin and watchMax bound the time after which the API server is
	// asked to end a watch, drawn for each one so the clients of a Cluster
	// do not open theirs again together.
	watchMin = 5 * time.Minute
	watchMax = 10 * time.Minute
	// watchSettle is how long a watch without an event stays open before
	// it counts as following the collection: one that ends sooner told
	// nothing.
	watchSettle = time.Second
)

// Reasons a list or watch failed that no API status carries.
var (
	// ErrTimeout is a request the API server did not answer within
	// RequestTimeout.
	ErrTimeout = errors.New("the request timed out")
	// errNoVersion is a list without a resourceVersion to watch from.
	errNoVersion = errors.New("the API server answered a list without a resourceVersion")
	// errWatchEnds is a watch the API server ends as soon as it opens, for
	// the second time in a row.
	errWatchEnds = errors.New("the API server ends the watch as soon as it opens")
	// errExpired is a resourceVersion the API server no longer keeps
	// changes from (410 Gone), so the collection is listed again.
	errExpired = errors.New("the resourceVersion expired")
)

// causeDecoding is the status cause client-go gives a watch whose stream
// it could not read on: no answer of the API server.
const causeDecoding = metav1.CauseType("ClientWatchDecoding")

// msgFollowRetry is the debug record of each list or watch tried again.
const msgFollowRetry = "kubernetes list or watch retried"

// Start is where a Follow begins; the zero Start lists first.
type Start struct {
	// State is the state a list returned: the watch starts there. "" lists
	// the collection first.
	State string
	// Latest makes the first list read the latest state, not the API
	// server's watch cache, which may be behind what the caller knows.
	Latest bool
	// Failures is how many lists failed in a row before the Follow: its
	// first one waits for the backoff after them.
	Failures int
}

// observer receives what a follower learns of a collection, one call at a
// time on the follower's goroutine. Every call but failed means that the
// API server answers and that the objects the observer knows are the
// collection's.
type observer[T any] interface {
	// listed replaces every object known with items, the collection at one
	// moment in name order; more reports that the follower stopped reading
	// at its bound and the collection holds others.
	listed(items []T, more bool)
	// changed is an object created or changed since.
	changed(item T)
	// deleted is an object deleted since, in its last state.
	deleted(item T)
	// current reports that nothing changed: a watch opened and stays open,
	// or the API server said so in a bookmark.
	current()
	// failed reports a list or watch that failed; the follower tries again
	// after its backoff, and the objects known stay the last good ones.
	failed(err error)
}

// collection is one API collection, as its typed or dynamic client reads
// it, with the selectors applied.
type collection[T any] struct {
	// id names the collection in logs.
	id string
	// begin, when set, runs before each list and before each watch that no
	// list goes before.
	begin func(ctx context.Context)
	list  func(ctx context.Context, o metav1.ListOptions) ([]T, metav1.ListInterface, error)
	watch func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error)
	// decode returns the object a watch event carries; false for another
	// kind of object.
	decode func(obj runtime.Object) (T, bool)
	// gate, when set, holds a place for every page that is read and decoded
	// at one time.
	gate chan struct{}
	// failure names the collection and the reason of a failure. It returns nil
	// where the follower is to go on at once, as the next list or watch reads
	// the collection in another way.
	failure func(ctx context.Context, err error) error
	// custom is set for custom objects, whose definition can change. A change
	// expires every resourceVersion from before it, so that of a new list may be
	// refused once without a failure. And the API server opens no watch in a
	// version in which it cannot read the objects, and does not say why, so a
	// list goes after a watch that it failed: the list tells, or does without
	// what the watch waits for.
	custom bool
	// enough reports that items hold as many objects as the caller keeps:
	// no further page is read.
	enough func(items []T) bool
}

// read lists the collection, page by page, each within RequestTimeout and
// MaxBodyBytes, and returns its objects with the resourceVersion to watch
// from. cached lets the API server answer from its watch cache, which
// spares etcd when many Nodes start together and may be a little behind;
// otherwise the list is the latest state. more reports that the pages end
// before the collection does (enough).
func (col *collection[T]) read(ctx context.Context, c *Client, cached bool) (items []T, state string, more bool, err error) {
	o := metav1.ListOptions{Limit: pageObjects}
	if cached {
		o.ResourceVersion = "0"
	}
	for {
		page, m, err := col.page(ctx, c, o)
		if errors.Is(err, errBodyTooLarge) && o.Limit > 1 {
			// The cache answers every object at once whatever the limit, so
			// smaller pages are read from the latest state.
			o.ResourceVersion = ""
			o.Limit /= 2
			continue
		}
		if err != nil {
			return nil, "", false, err
		}
		items = append(items, page...)
		if state = m.GetResourceVersion(); state == "" {
			return nil, "", false, errNoVersion
		}
		o.Continue = m.GetContinue()
		if o.Continue == "" {
			return items, state, false, nil
		}
		if col.enough(items) {
			return items, state, true, nil
		}
		o.ResourceVersion = ""
	}
}

// page reads one page within RequestTimeout, once the gate has a place.
func (col *collection[T]) page(ctx context.Context, c *Client, o metav1.ListOptions) ([]T, metav1.ListInterface, error) {
	if col.gate != nil {
		select {
		case col.gate <- struct{}{}:
			defer func() { <-col.gate }()
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	rctx, cancel := c.withTimeout(ctx)
	defer cancel()
	items, m, err := col.list(rctx, o)
	if err != nil {
		return nil, nil, cause(rctx, err)
	}
	return items, m, nil
}

// withTimeout bounds one request by RequestTimeout on the client's clock.
func (c *Client) withTimeout(ctx context.Context) (context.Context, func()) {
	rctx, cancel := context.WithCancelCause(ctx)
	t := c.clock.AfterFunc(RequestTimeout, func() { cancel(ErrTimeout) })
	return rctx, func() {
		t.Stop()
		cancel(nil)
	}
}

// cause returns ErrTimeout for an error of a request RequestTimeout ended,
// and err itself otherwise.
func cause(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), ErrTimeout) {
		return ErrTimeout
	}
	return err
}

// follow keeps o informed of the collection until ctx ends. It lists
// unless from holds a state, then watches from there; a watch that ends is
// opened again from the last resourceVersion seen, so nothing is missed
// and nothing listed again. An expired resourceVersion lists again at
// once. A failure is told to o and tried again after backoff(n), n
// counting the failures since a watch last stayed open. cached is read's,
// for the first list alone and unless from asks for the latest state: a
// cache may be behind what is known.
func (col *collection[T]) follow(ctx context.Context, c *Client, from Start, cached bool, backoff func(failures int) time.Duration, o observer[T]) {
	state, failures := from.State, from.Failures
	cached = cached && state == "" && !from.Latest
	if state == "" && failures > 0 && c.clock.Sleep(ctx, backoff(failures)) != nil {
		return
	}
	retry := func(err error) bool {
		if col.custom && failed(err) {
			state = ""
		}
		if err = col.failure(ctx, err); err == nil {
			return true
		}
		failures++
		o.failed(err)
		c.log.DebugContext(ctx, msgFollowRetry, slog.String(catalog.KeyReference, col.id), slog.String(catalog.KeyError, err.Error()))
		return c.clock.Sleep(ctx, backoff(failures)) == nil
	}
	// fresh is set while no watch stayed open since the last list, refused
	// once the resourceVersion of such a list was, and ended once a watch
	// ended before it told anything.
	fresh, refused, ended := false, false, false
	for ctx.Err() == nil {
		if col.begin != nil {
			col.begin(ctx)
		}
		if state == "" {
			items, next, more, err := col.read(ctx, c, cached)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if !retry(err) {
					return
				}
				continue
			}
			state, cached, fresh = next, false, true
			o.listed(items, more)
		}
		settled, err := col.stream(ctx, c, &state, o)
		if ctx.Err() != nil {
			return
		}
		if settled {
			failures, fresh, refused, ended = 0, false, false, false
		}
		switch {
		case errors.Is(err, errExpired):
			state = ""
			// A list whose own resourceVersion is refused is a failure, or
			// the two would chase each other without a pause.
			if fresh && (refused || !col.custom) && !retry(err) {
				return
			}
			refused = fresh
		case err != nil:
			if !retry(err) {
				return
			}
		case !settled && ended:
			if !retry(errWatchEnds) {
				return
			}
		case !settled:
			// A server that shuts down ends the watches it just opened: the
			// next one opens at once, elsewhere.
			ended = true
		}
	}
}

// stream watches the collection from *state until the watch ends, telling
// o every change and moving *state along. settled reports that the watch
// told something or stayed open for watchSettle; what ends such a watch is
// left to the next one to find. The error is errExpired, or why the watch
// did not open or settle.
func (col *collection[T]) stream(ctx context.Context, c *Client, state *string, o observer[T]) (settled bool, err error) {
	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	limit := watchMin + rand.N(watchMax-watchMin) //nolint:gosec // G404: spreads the ends of watches, not a secret.
	seconds := int64(limit / time.Second)
	opening := c.clock.AfterFunc(RequestTimeout, func() { cancel(ErrTimeout) })
	w, err := col.watch(wctx, metav1.ListOptions{ResourceVersion: *state, AllowWatchBookmarks: true, TimeoutSeconds: &seconds})
	if !opening.Stop() && err == nil {
		// An answer past RequestTimeout opens nothing: a server that sees
		// its client leave may still answer with an empty 200.
		w.Stop()
		err = ErrTimeout
	}
	if err != nil {
		if expired(err) {
			return false, errExpired
		}
		return false, cause(wctx, err)
	}
	defer w.Stop()
	// The timer fires first at watchSettle, then past the time the API
	// server was asked to end the watch: the connection of one still open
	// died without a word.
	timer := c.clock.NewTimer(watchSettle)
	defer timer.Stop()
	last := false
	for {
		select {
		case <-ctx.Done():
			return settled, nil
		case <-timer.C():
			if last {
				return true, nil
			}
			last = true
			timer.Reset(limit + RequestTimeout)
			if !settled {
				settled = true
				o.current()
			}
		case ev, ok := <-w.ResultChan():
			if !ok {
				return settled, nil
			}
			if ev.Type == watch.Error {
				err := apierrors.FromObject(ev.Object)
				switch {
				case expired(err):
					return settled, errExpired
				case settled:
					return true, nil
				default:
					return false, err
				}
			}
			settled = true
			col.observe(ev, state, o)
		}
	}
}

// observe tells o one watch event and moves *state to its resourceVersion.
func (col *collection[T]) observe(ev watch.Event, state *string, o observer[T]) {
	m, err := meta.Accessor(ev.Object)
	if err != nil || m.GetResourceVersion() == "" {
		return
	}
	*state = m.GetResourceVersion()
	if ev.Type == watch.Bookmark {
		o.current()
		return
	}
	obj, ok := col.decode(ev.Object)
	switch {
	case !ok:
		o.current()
	case ev.Type == watch.Deleted:
		o.deleted(obj)
	default:
		o.changed(obj)
	}
}

// expired reports an answer that says the resourceVersion is too old.
func expired(err error) bool {
	return apierrors.IsResourceExpired(err) || apierrors.IsGone(err)
}

// describe returns the reason err gives for failing to read or write, the
// verb, what: the API status, never the response's own text, or the
// transport's error. needs is the permission it takes.
func describe(verb, what, needs string, err error) error {
	var st apierrors.APIStatus
	switch {
	case apierrors.IsForbidden(err):
		return fmt.Errorf("the service account may not %s %s (it needs %s)", verb, what, needs)
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("the API server refused the service account token for %s", what)
	case apierrors.HasStatusCause(err, causeDecoding):
		return fmt.Errorf("the watch of %s broke off", what)
	case errors.As(err, &st):
		code := int(st.Status().Code)
		return fmt.Errorf("the API server answered %d %s for %s", code, http.StatusText(code), what)
	default:
		return fmt.Errorf("%s: %w", what, err)
	}
}
