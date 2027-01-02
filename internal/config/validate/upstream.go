// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// upstream checks the Upstream rules the Upstream layer would otherwise
// refuse at activation (Traffic management "Service discovery"), each
// RZ-CFG-005: an Endpoint source, Endpoint addresses, dns and kubernetes
// discovery, the client TLS pair, retries and the fields that belong to some
// protocols only (protocolFields). The address, name and port rules are
// internal/netaddr's, which the Upstream layer applies too. ring-hash
// without hashKey is the schema's (stage F). An Upstream of a message broker
// also keeps the rules of broker, and one of protocol ai those of aiUpstream.
func (u *unit) upstream() {
	up, ok := hub.Object[v1alpha1.Upstream](u.r)
	if !ok || up == nil {
		return
	}
	sp := &up.Spec
	broker := brokermsg.IsBroker(sp.Protocol)
	if sp.Discovery == nil && len(sp.Endpoints) == 0 && sp.Protocol != v1alpha1.UpstreamProtocolAI {
		needs := "an Upstream needs endpoints unless it sets discovery or has protocol ai"
		if broker {
			needs = "an Upstream of protocol " + string(sp.Protocol) + " needs endpoints, the addresses of its brokers"
		}
		u.report(CodeSchema, specPath(diag.Field("endpoints")), needs, "", nil)
	}
	for _, e := range sp.Endpoints {
		u.w.charge(1)
		if _, err := netaddr.ParseHostPort(e.Address); err != nil {
			u.report(CodeSchema, specPath(diag.Field("endpoints"), diag.Keyed("address", e.Address), diag.Field("address")),
				"endpoint address "+quote(e.Address)+": "+err.Error(), "", nil)
		}
	}
	if d := sp.Discovery; d != nil && !broker {
		switch d.Type {
		case v1alpha1.DiscoveryTypeDNS:
			u.dns(d)
		case v1alpha1.DiscoveryTypeKubernetes:
			u.kubernetes(d)
		}
	}
	if sp.TLS != nil {
		u.clientPair(specPath(diag.Field("tls")), sp.TLS.ClientCertificate, sp.TLS.ClientKey)
	}
	u.protocolFields(sp)
	u.broker(sp)
	u.aiUpstream(sp)
	u.retries(up)
}

// dns checks dns discovery: a service DNS name and a port that is a
// number from 1 to 65535 or an SRV service name.
func (u *unit) dns(d *v1alpha1.Discovery) {
	base := specPath(diag.Field("discovery"))
	if err := netaddr.CheckName(d.Service); err != nil {
		u.report(CodeSchema, base.Append(diag.Field("service")), "dns discovery needs a service DNS name: "+err.Error(), "", nil)
	}
	u.discoveryPort(d, netaddr.CheckPortName)
}

// kubernetes checks kubernetes discovery: the name of a Service, that of
// its namespace unless it is the Node's own, and a port that is a number
// from 1 to 65535 or the name of a port of the Service.
func (u *unit) kubernetes(d *v1alpha1.Discovery) {
	base := specPath(diag.Field("discovery"))
	if err := netaddr.CheckLabel(d.Service); err != nil {
		u.report(CodeSchema, base.Append(diag.Field("service")), "kubernetes discovery needs the name of a Service: "+err.Error(), "", nil)
	}
	if d.Namespace != "" {
		if err := netaddr.CheckLabel(d.Namespace); err != nil {
			u.report(CodeSchema, base.Append(diag.Field("namespace")), "discovery.namespace "+quote(d.Namespace)+": "+err.Error(), "", nil)
		}
	}
	u.discoveryPort(d, netaddr.CheckServicePort)
}

// discoveryPort checks discovery.port: a number from 1 to 65535 or a name
// that name accepts.
func (u *unit) discoveryPort(d *v1alpha1.Discovery, name func(string) error) {
	at := specPath(diag.Field("discovery"), diag.Field("port"))
	switch p := d.Port; {
	case p == nil:
		u.report(CodeSchema, at, string(d.Type)+" discovery needs a port number or name", "", nil)
	case p.IsString:
		if err := name(p.Str); err != nil {
			u.report(CodeSchema, at, "discovery.port "+quote(p.Str)+": "+err.Error(), "", nil)
		}
	default:
		if err := netaddr.CheckPort(int64(p.Int)); err != nil {
			u.report(CodeSchema, at, "discovery.port "+strconv.FormatInt(int64(p.Int), 10)+": "+err.Error(), "", nil)
		}
	}
}
