// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"net/http"
	"path/filepath"

	"github.com/ravindu-rev/ruralz/internal/control/relay"
	"github.com/ravindu-rev/ruralz/internal/control/stream"
)

// componentRelay logs the Plugin pull relay.
const componentRelay = "relay"

// relayDir holds the relay's cache in the data directory, which any replica
// fills from the registries anew.
const relayDir = "relay"

// relayService is the Plugin pull relay, which serves the Nodes the
// artifacts of their Revisions on 8091
// (docs/architecture/04-control-plane-and-gitops.md "Plugin pull relay"). It
// admits a Node as the Control Stream does, says for it whether that would
// keep a stream now, and comes after the sources, whose registry client it
// pulls with.
func (r *replica) relayService() (service, error) {
	s, err := relay.New(relay.Options{
		Store: r.store, Admit: stream.Admit, Serving: r.serving, Registry: r.sources.registries.Repository,
		Dir: filepath.Join(r.dir.Root, relayDir), Meter: r.rt.Meter(), Clock: r.clk, Logger: r.rt.Logger(componentRelay),
	})
	if err != nil {
		return service{}, err
	}
	return service{name: "Plugin pull relay", run: s.Run, stream: map[string]http.Handler{relay.Prefix: s}}, nil
}
