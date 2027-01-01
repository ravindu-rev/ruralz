// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The schema defaults of an event source (docs/architecture/07-multi-protocol.md "Topic
// ingress"). Stage G materializes them; the compiler applies them only to a field it
// finds absent.
const (
	defaultSourceMaxInFlight   = 1
	defaultSourceMaxFetchBytes = 16 << 20
	defaultSourceAttempts      = 5
)

// poisonOf returns what src does with a poison message, and the Upstream that dead
// letters go to, which is empty for any other action.
func poisonOf(src *v1alpha1.EventSource) (action v1alpha1.EventPoisonAction, letters string) {
	if src.OnPoison == nil {
		return v1alpha1.EventPoisonActionPause, ""
	}
	if src.OnPoison.Action == v1alpha1.EventPoisonActionDeadLetter {
		letters = src.OnPoison.Upstream
	}
	return src.OnPoison.Action, letters
}

// sourceUpstreams adds to ups, the Upstreams that some Route publishes to or calls, those
// of the event sources: where the dead letters go, and what the sources read from. It
// records in b.read which ones they read, and in b.readOnly which ones nothing publishes to.
func (b *build) sourceUpstreams(ups map[string]bool) {
	published := maps.Clone(ups)
	b.read, b.readOnly = map[string]bool{}, map[string]bool{}
	sources := b.gw.Spec.EventSources
	for i := range sources {
		from := sources[i].Upstream
		ups[from], b.read[from] = true, true
		if _, to := poisonOf(&sources[i]); to != "" {
			ups[to] = true
			published[to] = published[to] || !b.c.d.KeepsLetters
		}
	}
	for name := range ups {
		b.readOnly[name] = !published[name]
	}
}

// compileEventSources returns the event sources of the Gateway by name, with the defaults
// of their fields and the way to the brokers that each reads. The Upstream set of the
// snapshot is compiled.
func (b *build) compileEventSources() (map[string]*snapshot.EventSource, error) {
	sources := b.gw.Spec.EventSources
	out := make(map[string]*snapshot.EventSource, len(sources))
	for i := range sources {
		src := &sources[i]
		u, ok := b.b.Upstream(src.Upstream)
		if !ok {
			// The pipeline reports it (RZ-CFG-009).
			return nil, fmt.Errorf("compile: event source %q: the Revision has no Upstream %q", src.Name, src.Upstream)
		}
		handles := b.plan.Listener(src.Name)
		s := &snapshot.EventSource{
			Name: src.Name, Upstream: src.Upstream, Protocol: u.Spec.Protocol, Topics: slices.Compact(slices.Sorted(slices.Values(src.Topics))),
			Group: src.Group, Stream: src.Stream, Attempts: int(valueOr(src.Attempts, defaultSourceAttempts)), Requests: handles, Metrics: &handles.Source,
		}
		s.OnPoison, s.DeadLetters = poisonOf(src)
		if to, ok := b.b.Upstream(s.DeadLetters); ok {
			s.Returns = hub.SharesBroker(&u.Spec, &to.Spec)
		}
		if s.Protocol != v1alpha1.UpstreamProtocolMQTT {
			s.Start = cmp.Or(valueOr(src.Start, ""), v1alpha1.EventStartLatest)
		}
		if s.Protocol == v1alpha1.UpstreamProtocolKafka {
			s.MaxFetchBytes = int64(valueOr(src.MaxFetchBytes, defaultSourceMaxFetchBytes))
		} else {
			s.MaxInFlight = int(valueOr(src.MaxInFlight, defaultSourceMaxInFlight))
		}
		if s.Brokers, ok = b.set.SourceWay(src.Upstream); !ok {
			return nil, fmt.Errorf("compile: event source %q: no way to the brokers of Upstream %q", src.Name, src.Upstream)
		}
		out[s.Name] = s
	}
	return out, nil
}

// valueOr returns what p points to, or def for a field that is absent.
func valueOr[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}
