// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package deployment tells the deployment of the Helm chart that a replica of
// Ruralz Control is of, by the address the chart gives the replica, and names
// the Services beside it (docs/operations/01-deployment-topologies.md "Chart
// objects").
package deployment

import (
	"net"
	"strings"
)

// WebhookSuffix ends the name of the Service that leads to the conversion
// webhook, port 8093.
const WebhookSuffix = "-control-webhook"

// The ends of the names of the other Services: the one that the replicas have
// their addresses of, and the one that leads to port 8090.
const (
	peersSuffix = "-control-peers"
	apiSuffix   = "-control-api"
)

// Service is a Kubernetes Service.
type Service struct{ Namespace, Name string }

// Host is the name of s inside its Kubernetes cluster.
func (s Service) Host() string { return s.Name + "." + s.Namespace + ".svc" }

// String returns s as kubectl names it.
func (s Service) String() string { return s.Namespace + "/" + s.Name }

// Deployment is an installed release of the chart.
type Deployment struct{ namespace, release string }

// Of returns the deployment that a replica with this advertised address is of,
// and whether it is of one: the chart gives the replicas addresses such as
// ruralz-control-0.ruralz-control-peers.gateways.svc:8092, for the release
// ruralz in the namespace gateways. An address of another form is none of the
// chart's.
func Of(address string) (Deployment, bool) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return Deployment{}, false
	}
	labels := strings.Split(host, ".")
	if len(labels) != 4 || labels[3] != "svc" || labels[0] == "" || labels[2] == "" {
		return Deployment{}, false
	}
	release, ok := strings.CutSuffix(labels[1], peersSuffix)
	if !ok || release == "" {
		return Deployment{}, false
	}
	return Deployment{namespace: labels[2], release: release}, true
}

// API returns the Service that leads to port 8090 of the replicas.
func (d Deployment) API() Service {
	return Service{Namespace: d.namespace, Name: d.release + apiSuffix}
}

// Webhook returns the Service that leads to the conversion webhook of the
// replicas.
func (d Deployment) Webhook() Service {
	return Service{Namespace: d.namespace, Name: d.release + WebhookSuffix}
}
