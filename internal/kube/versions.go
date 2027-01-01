// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiversion "k8s.io/apimachinery/pkg/version"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// ErrFailed is a request for custom objects that the API server took and
// failed, or did not answer within RequestTimeout. What converts the objects
// may be the reason, so the same request may do well in another version.
var ErrFailed = errors.New("the API server failed to read or to write custom objects")

// storedFor is how long an answer about the stored versions holds, so that
// watches that end together, as those of a changed definition do, ask once
// (target).
const storedFor = time.Second

// Records of the versions that custom objects are read in.
const (
	msgStored        = "kubernetes objects are stored in this version"
	msgStoredUnknown = "the version that kubernetes objects are stored in is not known"
	msgStoredUnread  = "the version that kubernetes objects are stored in was not read"
	msgNextVersion   = "kubernetes objects not read in this version, another one is tried"
)

// versions are the versions of a group in which custom objects are read, and
// what the API server says of them.
type versions struct {
	c     *Client
	group string
	// known are the versions that the caller reads, such as v1beta1, newest
	// first, as Kubernetes orders them.
	known  []string
	client *http.Client
	// turn is held by the one that asks the API server, and asked is when the
	// last one did, which belongs to whoever holds the turn.
	turn  chan struct{}
	asked time.Time

	mu sync.Mutex
	// stored is the version that the objects of a kind are stored in, as the
	// API server said last, "" where it named none of the known ones, and read
	// the one they were read in last, both by the plural name of the kind.
	stored, read map[string]string
}

func (c *Client) versions(group string, known []string) (*versions, error) {
	if len(known) == 0 {
		return nil, errors.New("kube: no version of " + group + " to read objects in")
	}
	hc, err := rest.HTTPClientFor(c.cfg)
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	return &versions{
		c: c, group: group, known: slices.SortedFunc(slices.Values(known), func(a, b string) int { return apiversion.CompareKubeAwareVersionStrings(b, a) }),
		client: &http.Client{
			Transport:     hc.Transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		turn: make(chan struct{}, 1), stored: map[string]string{}, read: map[string]string{},
	}, nil
}

// learn asks the API server which version it stores the objects of each kind
// in, unless its last answer still holds. Without an answer, what it said
// before stays.
func (v *versions) learn(ctx context.Context) {
	if len(v.known) == 1 {
		return
	}
	select {
	case v.turn <- struct{}{}:
		defer func() { <-v.turn }()
	case <-ctx.Done():
		return
	}
	if !v.asked.IsZero() && v.c.clock.Since(v.asked) < storedFor {
		return
	}
	stored, err := v.ask(ctx)
	if ctx.Err() != nil {
		// The answer is lost with its caller, and the next one asks again.
		return
	}
	v.asked = v.c.clock.Now()
	if err != nil {
		v.c.log.DebugContext(ctx, msgStoredUnread, slog.String(catalog.KeyReference, v.group), slog.String(catalog.KeyError, err.Error()))
		return
	}
	v.mu.Lock()
	was := v.stored
	v.stored = stored
	v.mu.Unlock()
	names := map[string][]string{}
	for _, plural := range slices.Sorted(maps.Keys(stored)) {
		version := stored[plural]
		if before, ok := was[plural]; !ok || before != version {
			names[version] = append(names[version], plural+"."+v.group)
		}
	}
	for _, version := range slices.Sorted(maps.Keys(names)) {
		kinds := slog.String(catalog.KeyResourceName, strings.Join(names[version], ", "))
		if version == "" {
			v.c.log.InfoContext(ctx, msgStoredUnknown, slog.String(catalog.KeyReference, v.group), kinds)
			continue
		}
		v.c.log.InfoContext(ctx, msgStored, slog.String(catalog.KeyReference, v.group+"/"+version), kinds)
	}
}

// servedKind is a kind, or a subresource of one, as the API server lists it
// among those of a version.
type servedKind struct {
	// Name is the plural name of the kind, for a subresource with a slash and
	// its own name after it.
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Hash stands for the version that the objects are stored in, and is the
	// same in every version of the group.
	Hash string `json:"storageVersionHash"`
}

// ask returns the stored version of every kind that the API server serves in
// a known version, "" where it names none of these, by the plural name of the
// kind.
func (v *versions) ask(ctx context.Context) (map[string]string, error) {
	stored := map[string]string{}
	for _, version := range v.known {
		kinds, err := v.kinds(ctx, version)
		if err != nil {
			return nil, err
		}
		for _, k := range kinds {
			if strings.Contains(k.Name, "/") {
				continue
			}
			stored[k.Name] = ""
			if i := slices.IndexFunc(v.known, func(known string) bool { return k.Hash == storageVersionHash(v.group, known, k.Kind) }); i >= 0 {
				stored[k.Name] = v.known[i]
			}
		}
	}
	return stored, nil
}

// kinds returns the kinds that the API server serves in version, none for a
// version that it does not serve. Every service account may ask that by
// default (the ClusterRole system:discovery).
func (v *versions) kinds(ctx context.Context, version string) ([]servedKind, error) {
	rctx, cancel := v.c.withTimeout(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, v.c.cfg.Host+"/apis/"+v.group+"/"+version, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, cause(rctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, nil
	default:
		return nil, fmt.Errorf("the API server answered %s for the kinds of %s/%s", resp.Status, v.group, version)
	}
	var list struct {
		Resources []servedKind `json:"resources"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("the kinds of %s/%s: %w", v.group, version, cause(rctx, err))
	}
	return list.Resources, nil
}

// storageVersionHash is what an API server says of a kind whose objects are
// stored in version. To a client the text means nothing but that two of them
// are the same or not, and a later API server may make it in another way: then
// it is that of no version known here, and the stored version is not learned.
func storageVersionHash(group, version, kind string) string {
	sum := sha256.Sum256([]byte(group + "/" + version + "/" + kind))
	return base64.StdEncoding.EncodeToString(sum[:8])
}

// order returns the known versions in the order in which the objects of a kind
// are to be read: the stored one first, which takes no conversion, and then
// the others, newest first.
func (v *versions) order(plural string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	stored := v.stored[plural]
	if stored == "" {
		return v.known
	}
	return append([]string{stored}, slices.DeleteFunc(slices.Clone(v.known), func(version string) bool { return version == stored })...)
}

// readIn notes the version that the objects of a kind were read in.
func (v *versions) readIn(plural, version string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.read[plural] = version
}

// writes returns the version to write an object of a kind in: the stored one,
// as every write ends in that, or the one the objects were read in last where
// the stored one is not known.
func (v *versions) writes(plural string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return cmp.Or(v.stored[plural], v.read[plural], v.known[0])
}

// reader reads the objects of one Follow in the version they are stored in,
// and where that fails in another one: an object that was written before the
// stored version changed is still stored in the earlier one, and takes no
// conversion there.
type reader struct {
	o         *Objects
	res       Resource
	namespace string
	// version is the one it reads in, and others are those left to try.
	version string
	others  []string
	// why is what to tell once no version is left.
	why unread
	// chosen is set by a failure that picked the version for the next turn.
	chosen bool
}

// unread is why objects were not read in a version.
type unread struct {
	reason error
	// missing is a version that is not served, and unconverted a conversion
	// that failed.
	missing, unconverted bool
}

// begin picks the version of the next list and watch. It learns first which
// one is stored now: a change of the definition ends the watches of its
// objects.
func (r *reader) begin(ctx context.Context) {
	if r.chosen {
		r.chosen = false
		return
	}
	r.o.versions.learn(ctx)
	order := r.o.versions.order(r.res.Plural)
	r.version, r.others, r.why = order[0], order[1:], unread{}
}

// list lists a page of the objects.
func (r *reader) list(ctx context.Context, o metav1.ListOptions) ([]Object, metav1.ListInterface, error) {
	l, err := r.o.of(r.res, r.version, r.namespace).List(ctx, o)
	if err != nil {
		return nil, nil, err
	}
	items := make([]Object, len(l.Items))
	for i := range l.Items {
		items[i] = objectOf(&l.Items[i])
		// The page's tree is many times its text: what is kept of an object
		// holds none of it.
		l.Items[i].Object = nil
	}
	r.why = unread{}
	r.o.versions.readIn(r.res.Plural, r.version)
	return items, l, nil
}

// watch opens a watch of the objects.
func (r *reader) watch(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
	w, err := r.o.of(r.res, r.version, r.namespace).Watch(ctx, o)
	if err == nil {
		r.o.versions.readIn(r.res.Plural, r.version)
	}
	return w, err
}

// failure picks the version to read in next after err, at once, and returns
// nil. It returns why the objects are not read when no version is left, or
// when err has nothing to do with the version. Of several reasons it returns
// the first one, but for a version that is not served, and a conversion that
// failed before any other.
func (r *reader) failure(ctx context.Context, err error) error {
	is := unread{reason: r.describe(err), missing: apierrors.IsNotFound(err), unconverted: conversionFailure(err) != ""}
	if r.why.reason == nil || r.why.missing || is.unconverted && !r.why.unconverted {
		r.why = is
	}
	if len(r.others) == 0 || !is.missing && !failed(err) {
		return r.why.reason
	}
	r.o.c.log.DebugContext(ctx, msgNextVersion, slog.String(catalog.KeyReference, r.res.String()+" in "+r.version), slog.String(catalog.KeyError, is.reason.Error()))
	r.version, r.others, r.chosen = r.others[0], r.others[1:], true
	return nil
}

// describe says why the objects are not read.
func (r *reader) describe(err error) error {
	what := r.res.in(r.namespace)
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("the API server does not serve %s: no CustomResourceDefinition of %s with the version %s is installed", what, r.res, strings.Join(r.o.versions.known, " or "))
	}
	return objectsFailure("read", what, "list and watch on "+r.res.String(), err)
}

// failed reports an error in which the API server took a request and failed
// it, or did not answer in time, rather than refused it or was not reached.
func failed(err error) bool {
	var st apierrors.APIStatus
	switch {
	case errors.Is(err, ErrTimeout):
		return true
	case apierrors.HasStatusCause(err, causeDecoding), !errors.As(err, &st):
		return false
	default:
		code := st.Status().Code
		return code >= http.StatusInternalServerError || code == http.StatusTooManyRequests
	}
}

// objectsFailure returns the reason err gives for failing to read or write,
// the verb, what: the API server's own text where a conversion failed, as only
// the API server knows why it does not reach the webhook, and what describe
// returns for any other. It is ErrFailed where the API server failed.
func objectsFailure(verb, what, needs string, err error) error {
	out := describe(verb, what, needs, err)
	if text := conversionFailure(err); text != "" {
		out = fmt.Errorf("the API server does not %s %s: %s", verb, what, text)
	}
	if failed(err) {
		return &failedError{out}
	}
	return out
}

// failedError is an error that is ErrFailed too.
type failedError struct{ error }

func (e *failedError) Unwrap() []error { return []error{e.error, ErrFailed} }
