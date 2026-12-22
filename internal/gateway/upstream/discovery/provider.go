// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"context"
	"time"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Provider produces one Upstream's Endpoint set for the Upstream layer. It
// is safe for concurrent use.
type Provider interface {
	// Spec returns the Endpoint source it serves.
	Spec() Spec
	// Dynamic reports whether the Endpoints can change: Refresh and Run
	// have something to do.
	Dynamic() bool
	// Current returns the published Set; it never blocks and never
	// returns nil.
	Current() *Set
	// Refresh asks the source once, publishes the resulting Set and returns
	// it with the delay until the Provider asks again on its own; 0 when it
	// does not wait for a set time.
	Refresh(ctx context.Context) (*Set, time.Duration)
	// Run keeps the Set up to date until ctx ends, calling onChange (when
	// non-nil) after every change of the Endpoints.
	Run(ctx context.Context, onChange func(*Set))
	// SetMetrics switches to a newly activated snapshot's Upstream handles.
	SetMetrics(m *emit.UpstreamMetrics)
	// Close releases the degraded reasons and watches the Provider holds.
	Close()
}

var (
	_ Provider = (*Source)(nil)
	_ Provider = (*ServiceSource)(nil)
)

// NewProvider returns the Provider of spec: a ServiceSource for
// discovery.type kubernetes, a Source for the others. It asks nothing and
// writes no gauge.
func NewProvider(spec Spec, o Options) (Provider, error) {
	if spec.Kubernetes != nil {
		s, err := NewServiceSource(spec, o)
		if err != nil {
			return nil, err
		}
		return s, nil
	}
	s, err := New(spec, o)
	if err != nil {
		return nil, err
	}
	return s, nil
}
