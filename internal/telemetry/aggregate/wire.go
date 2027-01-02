// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"slices"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// The wire functions map a family's handles onto the emit metric structs;
// the enumeration index of each array matches the catalog label order
// (emit constants).

// wireListener stores the handles of a listener of kind k. An event source and a listener
// of devices have one protocol, so their handles leave the label protocol out.
func wireListener(m *emit.ListenerMetrics, name string, k listenerKind, hs handleSet) {
	switch name {
	case catalog.HTTPListenerRequestsTotal:
		m.Requests = hs.listenerReq()
	case catalog.HTTPGatewayDurationSeconds:
		m.GatewayDuration = hs.hist(0)
	case catalog.HTTPRequestBodyBytes:
		m.RequestBody = hs.hist(0)
	case catalog.HTTPResponseBodyBytes:
		m.ResponseBody = hs.hist(0)
	case catalog.HTTPActiveRequests:
		m.Active = hs.gauge(0)
	case catalog.ListenerOpenConnections:
		for p := range m.OpenConns {
			m.OpenConns[p] = hs.gauge(p)
		}
	case catalog.ListenerConnectionsTotal:
		for p := range m.Conns {
			for r := range m.Conns[p] {
				m.Conns[p][r] = hs.counter(p*emit.NumConnResults + r)
			}
		}
	case catalog.ListenerTLSHandshakeDurationSeconds:
		m.TLSHandshake = hs.hist(0)
	case catalog.HTTPSessionDurationSeconds:
		for p := range m.Sessions {
			m.Sessions[p] = hs.hist(p)
		}
	case catalog.MQTTConnections:
		for v := range m.Devices.Connections {
			m.Devices.Connections[v] = hs.gauge(v)
		}
	case catalog.MQTTConnectsTotal:
		for v := range m.Devices.Connects {
			for r := range m.Devices.Connects[v] {
				m.Devices.Connects[v][r] = hs.counter(v*emit.NumConnectResults + r)
			}
		}
	case catalog.MQTTDisconnectsTotal:
		for r := range m.Devices.Disconnects {
			m.Devices.Disconnects[r] = hs.counter(r)
		}
	case catalog.IngressMessagesTotal:
		ends := &m.Devices.Messages
		if k.isSource() {
			ends = &m.Source.Messages
		}
		for r := range ends {
			ends[r] = hs.counter(protocolIndex(k)*emit.NumIngressResults + r)
		}
	case catalog.IngressLagMessages:
		if i := slices.Index(catalog.LagProtocols(), k.messages()); i >= 0 {
			m.Source.Lag = hs.gauge(i)
		}
	case catalog.IngressHoldsTotal:
		m.Source.Holds = hs.counter(protocolIndex(k))
	case catalog.IngressHeldMessages:
		m.Source.Held = hs.gauge(protocolIndex(k))
	case catalog.IngressPausedPartitions:
		m.Source.Paused = hs.gauge(protocolIndex(k))
	case catalog.IngressHoldExpiriesTotal:
		m.Source.HoldExpiries = hs.counter(0)
	}
}

// protocolIndex returns where the protocol of the messages that a listener of kind k takes
// stands in catalog.MessageProtocols.
func protocolIndex(k listenerKind) int { return slices.Index(catalog.MessageProtocols(), k.messages()) }

func wireRoute(m *emit.RouteMetrics, name string, hs handleSet) {
	switch name {
	case catalog.HTTPRequestsTotal:
		m.Requests = hs.status()
	case catalog.HTTPRequestDurationSeconds:
		m.Duration = hs.hist(0)
	case catalog.CacheRequestsTotal:
		for i := range m.Cache {
			m.Cache[i] = hs.counter(i)
		}
	case catalog.CacheRevalidationsTotal:
		for i := range m.Revalidations {
			m.Revalidations[i] = hs.counter(i)
		}
	case catalog.SSEBufferedTotal:
		m.SSEBuffered = hs.counter(0)
	case catalog.GraphQLSessionOperationsTotal:
		for i := range m.Operations.Results {
			m.Operations.Results[i] = hs.counter(i)
		}
	case catalog.GraphQLSessionOperationSeconds:
		for i := range m.Operations.Durations {
			m.Operations.Durations[i] = hs.hist(i)
		}
	case catalog.AISemanticCacheRequestsTotal:
		for i := range m.AI.SemanticCache {
			m.AI.SemanticCache[i] = hs.counter(i)
		}
	case catalog.AISemanticCacheStoreSkippedTotal:
		for i := range m.AI.StoreSkipped {
			m.AI.StoreSkipped[i] = hs.counter(i)
		}
	}
}

func wireMirror(m *emit.MirrorMetrics, name string, hs handleSet) {
	if name == catalog.UpstreamMirrorsTotal {
		for i := range m.Results {
			m.Results[i] = hs.counter(i)
		}
	}
}

func wireUpstream(m *emit.UpstreamMetrics, name string, hs handleSet) {
	switch name {
	case catalog.UpstreamAttemptsTotal:
		m.Attempts = hs.attempts()
	case catalog.UpstreamAttemptDurationSeconds:
		m.AttemptDuration = hs.hist(0)
	case catalog.UpstreamRetriesTotal:
		m.Retries = hs.counter(0)
	case catalog.UpstreamRetryBudgetExhaustedTotal:
		m.RetryBudgetExhausted = hs.counter(0)
	case catalog.UpstreamHedgesTotal:
		for i := range m.Hedges {
			m.Hedges[i] = hs.counter(i)
		}
	case catalog.UpstreamBreakerStateInfo:
		for i := range m.BreakerState {
			m.BreakerState[i] = hs.gauge(i)
		}
	case catalog.UpstreamEjectionsTotal:
		for i := range m.Ejections {
			m.Ejections[i] = hs.counter(i)
		}
	case catalog.UpstreamHealthyEndpoints:
		m.HealthyEndpoints = hs.gauge(0)
	case catalog.UpstreamProbesSkippedTotal:
		m.ProbesSkipped = hs.counter(0)
	case catalog.UpstreamDegradedInfo:
		for i := range m.Degraded {
			m.Degraded[i] = hs.gauge(i)
		}
	case catalog.UpstreamCELErrorsTotal:
		for i := range m.CELErrors {
			m.CELErrors[i] = hs.counter(i)
		}
	case catalog.UpstreamPoolConnections:
		for i := range m.PoolConnections {
			m.PoolConnections[i] = hs.gauge(i)
		}
	case catalog.UpstreamUnconfirmedMessages:
		m.Unconfirmed = hs.gauge(0)
	case catalog.UpstreamSignInAgeSeconds:
		m.Credential.Age = hs.gauge(0)
	case catalog.UpstreamRefreshFailuresTotal:
		for i := range m.Credential.Failures {
			m.Credential.Failures[i] = hs.counter(i)
		}
	}
}

func wirePolicy(m *emit.PolicyMetrics, name string, ph int8, hs handleSet) {
	switch name {
	case catalog.FilterDurationSeconds:
		m.Duration[ph] = hs.hist(0)
	case catalog.FilterShortCircuitsTotal:
		m.ShortCircuits[ph] = hs.status()
	case catalog.FilterFailuresTotal:
		for k := range m.Failures[ph] {
			m.Failures[ph][k] = hs.counter(k)
		}
	case catalog.AuthDecisionsTotal:
		m.Auth = hs.auth()
	case catalog.AuthJWKSAgeSeconds:
		m.JWKSAge = hs.gauge(0)
	case catalog.AuthUpstreamTokenAgeSeconds:
		m.UpstreamTokenAge = hs.gauge(0)
	case catalog.AuthUpstreamRefreshFailuresTotal:
		m.UpstreamRefreshes = hs.counter(0)
	case catalog.RateLimitDecisionsTotal:
		for i := range m.RateLimit {
			m.RateLimit[i] = hs.counter(i)
		}
	case catalog.RateLimitBucketEvictionsTotal:
		for i := range m.BucketEvictions {
			m.BucketEvictions[i] = hs.counter(i)
		}
	case catalog.QuotaDecisionsTotal:
		for i := range m.Quota {
			m.Quota[i] = hs.counter(i)
		}
	case catalog.CacheStoreSkippedTotal:
		for i := range m.StoreSkipped {
			m.StoreSkipped[i] = hs.counter(i)
		}
	case catalog.PluginCallDurationSeconds:
		m.Plugin.CallDuration[ph] = hs.hist(0)
	case catalog.PluginCallOverheadSeconds:
		m.Plugin.CallOverhead[ph] = hs.hist(0)
	case catalog.PluginPoolWaitSeconds:
		m.Plugin.PoolWait = hs.hist(0)
	case catalog.PluginFailuresTotal:
		m.Plugin.Failures = hs.codes()
	case catalog.PluginPoolInstances:
		for i := range m.Plugin.Instances {
			m.Plugin.Instances[i] = hs.gauge(i)
		}
	case catalog.PluginGuestEventsTotal:
		m.Plugin.GuestEvents = hs.events()
	case catalog.PluginGuestLogsTotal:
		for i := range m.Plugin.GuestLogs {
			m.Plugin.GuestLogs[i] = hs.counter(i)
		}
	case catalog.AIBudgetDecisionsTotal:
		for i := range m.AI.Budget {
			m.AI.Budget[i] = hs.counter(i)
		}
	case catalog.AIGuardrailDecisionsTotal:
		for i := range m.AI.Guardrail[ph] {
			m.AI.Guardrail[ph][i] = hs.counter(i)
		}
	case catalog.AIMCPMessagesTotal:
		for method := range m.AI.MCP.Messages {
			for version := range m.AI.MCP.Messages[method] {
				m.AI.MCP.Messages[method][version] = hs.counter(method*emit.NumAIMCPVersions + version)
			}
		}
	case catalog.AIMCPRPCErrorsTotal:
		for i := range m.AI.MCP.Errors {
			m.AI.MCP.Errors[i] = hs.counter(i)
		}
	}
}

// wireTool stores the handles of one tool of an MCP Server.
func wireTool(m *emit.AIMCPToolMetrics, name string, hs handleSet) {
	switch name {
	case catalog.AIMCPToolDurationSeconds:
		m.Duration = hs.hist(0)
	case catalog.AIMCPToolErrorsTotal:
		m.Errors = hs.counter(0)
	}
}

// wirePlugin stores the handles of a Plugin's family into the metrics of
// one Policy that names the Plugin.
func wirePlugin(m *emit.PolicyMetrics, name string, hs handleSet) {
	if name == catalog.PluginMemoryReservedBytes {
		m.Plugin.MemoryReserved = hs.gauge(0)
	}
}
