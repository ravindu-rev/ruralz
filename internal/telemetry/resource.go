// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Service is the binary a Runtime serves; it is the resource's
// service.name.
type Service uint8

// Services.
const (
	// ServiceGateway is ruralzd, Ruralz Gateway.
	ServiceGateway Service = iota + 1
	// ServiceControl is ruralz-control, Ruralz Control; Planned (M2).
	ServiceControl
)

// Name returns the service.name: the binary name.
func (s Service) Name() string {
	switch s {
	case ServiceGateway:
		return "ruralzd"
	case ServiceControl:
		return "ruralz-control"
	default:
		return ""
	}
}

// Identity is who a Node is: what Enrollment decides about its telemetry.
type Identity struct {
	// NodeID is the service.instance.id and the node_id of every log line.
	NodeID string
	// Cluster and Environment are what the Node enrolled into; empty in
	// file mode and before Enrollment.
	Cluster, Environment string
}

// newResource returns the resource every provider shares: service.name,
// service.version and service.instance.id, in Control mode the Cluster and
// Environment, under the schema URL of the semantic conventions the SDK
// uses, and nothing else (no detectors, never the Revision;
// docs/architecture/10-observability.md "Telemetry pipeline").
func newResource(s Service, version string, id Identity) (*resource.Resource, error) {
	if s.Name() == "" {
		return nil, fmt.Errorf("telemetry: unknown service %d", s)
	}
	if id.NodeID == "" {
		return nil, fmt.Errorf("telemetry: %s has no instance ID", s.Name())
	}
	attrs := []attribute.KeyValue{
		semconv.ServiceName(s.Name()),
		semconv.ServiceVersion(version),
		semconv.ServiceInstanceID(id.NodeID),
	}
	if id.Cluster != "" {
		attrs = append(attrs, attribute.String(catalog.AttrCluster, id.Cluster))
	}
	if id.Environment != "" {
		attrs = append(attrs, attribute.String(catalog.AttrEnvironment, id.Environment))
	}
	return resource.NewWithAttributes(semconv.SchemaURL, attrs...), nil
}
