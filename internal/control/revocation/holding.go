// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Timings of the reader of Revision contents.
const (
	// holdingsSpacing spaces its looks at the recorded Revisions.
	holdingsSpacing = time.Second
	// holdingsRetry is when it tries a content it could not read again.
	holdingsRetry = 5 * time.Second
)

// credentials are the API keys and auth.basic users of a Revision's
// Consumers, sorted.
type credentials []credential

// has reports whether the Revision holds a credential.
func (c credentials) has(id credential) bool {
	_, ok := slices.BinarySearchFunc(c, id, compareCredentials)
	return ok
}

// compareCredentials orders credentials.
func compareCredentials(a, b credential) int { return bytes.Compare(a[:], b[:]) }

// holdings are the credentials of the Revisions that a revoked API key or
// user may be in: those recorded for an Environment one of whose Clusters
// has such an entry. While no Cluster has one there are none.
type holdings struct {
	mu   sync.RWMutex
	sets map[controlstore.Digest]credentials
	// failed are the Revisions whose content could not be read, so each is
	// logged once.
	failed map[controlstore.Digest]struct{}
}

// of returns the credentials of a Revision; false while they are not
// known.
func (h *holdings) of(d controlstore.Digest) (credentials, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.sets[d]
	return c, ok
}

// keep forgets every Revision but those of need, and returns the ones of
// them that are not known yet.
func (h *holdings) keep(need map[controlstore.Digest]struct{}) []controlstore.Digest {
	h.mu.Lock()
	defer h.mu.Unlock()
	unneeded := func(d controlstore.Digest) bool { _, ok := need[d]; return !ok }
	maps.DeleteFunc(h.sets, func(d controlstore.Digest, _ credentials) bool { return unneeded(d) })
	maps.DeleteFunc(h.failed, func(d controlstore.Digest, _ struct{}) bool { return unneeded(d) })
	var missing []controlstore.Digest
	for d := range need {
		if _, ok := h.sets[d]; !ok {
			missing = append(missing, d)
		}
	}
	return missing
}

// put records the credentials of a Revision. Most Revisions of an
// Environment hold the same ones, and then share them.
func (h *holdings) put(d controlstore.Digest, c credentials) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sets == nil {
		h.sets = map[controlstore.Digest]credentials{}
	}
	for _, other := range h.sets {
		if slices.Equal(other, c) {
			c = other
			break
		}
	}
	h.sets[d] = c
	delete(h.failed, d)
}

// fail records that a Revision could not be read, and reports whether that
// is news.
func (h *holdings) fail(d controlstore.Digest) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failed == nil {
		h.failed = map[controlstore.Digest]struct{}{}
	}
	_, known := h.failed[d]
	h.failed[d] = struct{}{}
	return !known
}

// readHoldings is a step of Run that reads the Revisions Covering and the
// collection of entries may ask about.
func (s *Service) readHoldings(ctx context.Context) bool {
	need, err := s.neededRevisions()
	if err != nil {
		s.log.WarnContext(ctx, "the recorded Revisions cannot be read", slog.String(catalog.KeyError, err.Error()))
		return false
	}
	learned := false
	for _, d := range s.holdings.keep(need) {
		c, err := s.readRevision(ctx, d)
		if ctx.Err() != nil {
			return false
		}
		if err != nil {
			if s.holdings.fail(d) {
				s.log.WarnContext(ctx, "a Revision's credentials cannot be read; until they are, a Node is served it only once it holds every revocation entry",
					slog.String(catalog.KeyDigest, d.String()), slog.String(catalog.KeyError, err.Error()))
			}
			continue
		}
		s.holdings.put(d, c)
		learned = true
	}
	if learned {
		// Covering may answer an earlier sequence now.
		s.notify()
	}
	return false
}

// neededRevisions returns the Revisions recorded for the Environments of
// the Clusters whose feeds revoke an API key or a user.
func (s *Service) neededRevisions() (map[controlstore.Digest]struct{}, error) {
	need := map[controlstore.Digest]struct{}{}
	var failed error
	err := s.o.Store.View(func(v controlstore.View) {
		done := map[string]bool{}
		for cluster, f := range *s.feeds.Load() {
			if len(f.credentials) == 0 {
				continue
			}
			c, _, ok, err := fleet.Get[fleet.Cluster](v, fleet.BucketClusters, cluster)
			if err != nil {
				failed = errors.Join(failed, err)
			}
			if !ok || done[c.Spec.Environment] {
				continue
			}
			done[c.Spec.Environment] = true
			for _, r := range v.Revisions(c.Spec.Environment) {
				need[r.Digest] = struct{}{}
			}
		}
	})
	return need, errors.Join(err, failed)
}

// readRevision reads the credentials of a Revision's Consumers from its
// content.
func (s *Service) readRevision(ctx context.Context, d controlstore.Digest) (credentials, error) {
	o, err := s.o.Store.Content(ctx, d)
	if err != nil {
		return nil, err
	}
	return consumersOf(o.Data)
}

// consumerSpec is what this package reads of a Consumer.
type consumerSpec struct {
	Credentials struct {
		APIKeys []struct {
			Hash string `json:"hash"`
		} `json:"apiKeys"`
		Basic []struct {
			Username string `json:"username"`
		} `json:"basic"`
	} `json:"credentials"`
}

// consumersOf returns the credentials of the Consumers in a Revision's
// ruralz.canonical.v1 content, reading one resource at a time.
func consumersOf(content []byte) (credentials, error) {
	dec := json.NewDecoder(bytes.NewReader(content))
	if err := enter(dec, json.Delim('{')); err != nil {
		return nil, err
	}
	var out credentials
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if name != "resources" {
			var other json.RawMessage
			if err := dec.Decode(&other); err != nil {
				return nil, err
			}
			continue
		}
		if err := enter(dec, json.Delim('[')); err != nil {
			return nil, err
		}
		for dec.More() {
			var r struct {
				Kind v1alpha1.Kind   `json:"kind"`
				Spec json.RawMessage `json:"spec"`
			}
			if err := dec.Decode(&r); err != nil {
				return nil, err
			}
			if r.Kind != v1alpha1.KindConsumer {
				continue
			}
			var c consumerSpec
			if err := json.Unmarshal(r.Spec, &c); err != nil {
				return nil, fmt.Errorf("a Consumer: %w", err)
			}
			for _, k := range c.Credentials.APIKeys {
				out = append(out, credentialOf(revocation.Item{Type: revocation.TypeAPIKey, Hash: strings.ToLower(k.Hash)}))
			}
			for _, u := range c.Credentials.Basic {
				out = append(out, credentialOf(revocation.Item{Type: revocation.TypeBasic, Username: u.Username}))
			}
		}
		if err := enter(dec, json.Delim(']')); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(out, compareCredentials)
	return slices.Clip(slices.Compact(out)), nil
}

// enter reads one delimiter.
func enter(dec *json.Decoder, want json.Delim) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	if t != want {
		return fmt.Errorf("found %v, want %v", t, want)
	}
	return nil
}

// coverage remembers what Covering worked out from one feed's entries.
type coverage struct {
	mu  sync.Mutex
	seq map[controlstore.Digest]uint64
}

// newCoverage returns a coverage that knows nothing.
func newCoverage() *coverage { return &coverage{seq: map[controlstore.Digest]uint64{}} }

// Covering returns the revocation sequence a Node acknowledges before it is
// served a Revision: the last one that revokes an API key or an auth.basic
// user the Revision holds, zero for none. While the Revision's credentials
// are not read yet it is the feed's last sequence, and before this replica
// has read the feed no Node covers it.
func (s *Service) Covering(cluster string, d controlstore.Digest) uint64 {
	if !s.loaded.Load() {
		return math.MaxUint64
	}
	f := (*s.feeds.Load())[cluster]
	switch {
	case f == nil:
		return 0
	case f.err != nil:
		return math.MaxUint64
	case len(f.credentials) == 0:
		return 0
	}
	held, ok := s.holdings.of(d)
	if !ok {
		return f.head.Sequence
	}
	f.coverage.mu.Lock()
	defer f.coverage.mu.Unlock()
	if seq, ok := f.coverage.seq[d]; ok {
		return seq
	}
	var seq uint64
	for _, c := range slices.Backward(f.credentials) {
		if held.has(c.id) {
			seq = c.seq
			break
		}
	}
	f.coverage.seq[d] = seq
	return seq
}
