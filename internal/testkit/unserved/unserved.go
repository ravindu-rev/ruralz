// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package unserved gives tests a build that does not serve some features,
// whatever the release of this source serves. The served-feature table of the
// release loses its rows as their tracks exit; a test about what becomes of a
// Bundle that uses what a build does not serve takes its registry here, and says
// the same under every release
// (docs/engineering/03-testing-and-quality-strategy.md "apiVersions in tests").
package unserved

import (
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Registry returns the registry of a build that serves what s says. Its
// served-feature table has what two tracks of M4 deliver: with Event publishing
// the protocols kafka, nats and mqtt and the messaging of an Upstream, and with
// Event ingress the event sources and the MQTT listeners of a Gateway and the
// Routes for their messages. A build of M3 serves none of them, and one of M4 all.
// The Policy types are those of every registry.
func Registry(s milestone.Serving) *registry.Registry {
	events := milestone.Item{Milestone: 4, Track: milestone.EventPublishing}
	ingress := milestone.Item{Milestone: 4, Track: milestone.EventIngress}
	return registry.NewWith([]registry.Feature{
		{Kind: v1alpha1.KindGateway, Path: "spec.eventSources", Planned: ingress},
		{Kind: v1alpha1.KindGateway, Path: "spec.listeners[].mqtt", Planned: ingress},
		{Kind: v1alpha1.KindGateway, Path: "spec.listeners[].protocol", Value: "mqtt", Planned: ingress},
		{Kind: v1alpha1.KindGateway, Path: "spec.listeners[].protocol", Value: "mqtts", Planned: ingress},
		{Kind: v1alpha1.KindRoute, Path: "spec.eventSources", Planned: ingress},
		{Kind: v1alpha1.KindRoute, Path: "spec.match.topic", Planned: ingress},
		{Kind: v1alpha1.KindUpstream, Path: "spec.messaging", Planned: events},
		{Kind: v1alpha1.KindUpstream, Path: "spec.protocol", Value: "kafka", Planned: events},
		{Kind: v1alpha1.KindUpstream, Path: "spec.protocol", Value: "nats", Planned: events},
		{Kind: v1alpha1.KindUpstream, Path: "spec.protocol", Value: "mqtt", Planned: events},
	}, s)
}
