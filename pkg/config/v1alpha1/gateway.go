// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

// GatewaySpec is the spec of a Gateway.
// +ruralz:atLeastOneOf=listeners,eventSources
type GatewaySpec struct {
	// Listeners are the client listeners. A Gateway has at least one, unless it has eventSources.
	// +ruralz:minItems=1
	// +ruralz:list=map,key=name
	// +ruralz:impact=routing
	Listeners []Listener `json:"listeners,omitempty"`
	// TrustedProxies are CIDRs whose forwarding headers set source.ip; default empty.
	// +ruralz:list=set
	// +ruralz:impact=security
	TrustedProxies []string `json:"trustedProxies,omitempty"`
	// Admin configures the admin listener.
	// +ruralz:impact=security
	Admin *Admin `json:"admin,omitempty"`
	// Telemetry configures OTLP export, trace sampling and the access log.
	// +ruralz:impact=metadata
	Telemetry *Telemetry `json:"telemetry,omitempty"`
	// Limits are Node-wide limits.
	// +ruralz:impact=traffic
	Limits *Limits `json:"limits,omitempty"`
	// StateStore is the State Store connection. Without it a Node reads RURALZ_STATE_STORE_URL, else uses memory.
	// +ruralz:impact=traffic
	StateStore *StateStore `json:"stateStore,omitempty"`
	// Policies attaches Gateway-scoped Policies in authored order.
	// +ruralz:list=orderedMap,key=name
	Policies []PolicyRef `json:"policies,omitempty"`
	// EventSources are the topics whose messages start requests, on the Routes that name the source. Planned (M4: Event ingress).
	// +ruralz:list=map,key=name
	// +ruralz:impact=routing
	// +ruralz:since=4
	// +ruralz:planned=M4:event-ingress
	EventSources []EventSource `json:"eventSources,omitempty"`
}

// ListenerProtocol is the protocol a Gateway listener terminates.
type ListenerProtocol string

// Listener protocols.
const (
	// ListenerProtocolHTTP serves HTTP/1.1 and h2c.
	ListenerProtocolHTTP ListenerProtocol = "http"
	// ListenerProtocolHTTPS serves HTTP/1.1 and HTTP/2 over TLS.
	ListenerProtocolHTTPS ListenerProtocol = "https"
	// ListenerProtocolMQTT takes the messages that clients publish by MQTT 5 or 3.1.1. Planned (M4: Event ingress).
	// +ruralz:since=4
	// +ruralz:planned=M4:event-ingress
	ListenerProtocolMQTT ListenerProtocol = "mqtt"
	// ListenerProtocolMQTTS does so over TLS. Planned (M4: Event ingress).
	// +ruralz:since=4
	// +ruralz:planned=M4:event-ingress
	ListenerProtocolMQTTS ListenerProtocol = "mqtts"
)

// Listener is one client listener.
// +ruralz:requiredIf=mqtt,protocol=mqtt
// +ruralz:requiredIf=mqtt,protocol=mqtts
type Listener struct {
	// Name identifies the listener; Routes select listeners by name.
	// +ruralz:required
	Name string `json:"name"`
	// Protocol is http, https, mqtt or mqtts.
	// +ruralz:required
	Protocol ListenerProtocol `json:"protocol"`
	// Port is the TCP port.
	// +ruralz:required
	// +ruralz:minimum=1
	// +ruralz:maximum=65535
	Port int32 `json:"port"`
	// HTTP3 adds HTTP/3 on UDP on the same port; https only, and not beside proxyProtocol: true; refused in FIPS 140-3 mode.
	HTTP3 *bool `json:"http3,omitempty"`
	// HTTP3AdvertisedPort is the UDP port clients reach, which Alt-Svc advertises where a balancer maps another UDP port to the listener's; default port. Only with http3: true.
	// +ruralz:since=2
	// +ruralz:minimum=1
	// +ruralz:maximum=65535
	HTTP3AdvertisedPort *int32 `json:"http3AdvertisedPort,omitempty"`
	// ProxyProtocol, when true, requires PROXY protocol v2 on this listener; not beside http3: true.
	// +ruralz:default=false
	// +ruralz:impact=security
	ProxyProtocol *bool `json:"proxyProtocol,omitempty"`
	// Hostnames limits the listener to these host names; http and https only.
	// +ruralz:list=set
	Hostnames []string `json:"hostnames,omitempty"`
	// TLS configures TLS termination; required for https and mqtts.
	// +ruralz:impact=security
	TLS *ListenerTLS `json:"tls,omitempty"`
	// MQTT configures an mqtt or mqtts listener, and is required there. Planned (M4: Event ingress).
	// +ruralz:impact=security,traffic
	// +ruralz:since=4
	// +ruralz:planned=M4:event-ingress
	MQTT *ListenerMQTT `json:"mqtt,omitempty"`
}

// ListenerMQTT configures the connections of an mqtt or mqtts listener.
// Clients publish, and each message is a request on the match.topic Route
// that takes its topic; the Node refuses subscriptions and keeps no message
// and no session.
type ListenerMQTT struct {
	// Authentication names the Policy that decides on a connection: auth.jwt and auth.api-key read their credential from its password, auth.basic reads user name and password, and auth.mtls the client certificate of an mqtts listener. The requests of the connection have the Consumer it finds.
	// +ruralz:required
	// +ruralz:ref=Policy
	// +ruralz:impact=security
	// +ruralz:since=4
	Authentication string `json:"authentication"`
	// MaxConnections bounds the connections of the listener on each Node; one past it is closed.
	// +ruralz:default=10000
	// +ruralz:minimum=1
	// +ruralz:impact=traffic
	// +ruralz:since=4
	MaxConnections *int32 `json:"maxConnections,omitempty"`
	// MaxKeepAlive is the longest keep alive of a client, at most 65,535 s: one that asks for more, or for none, is held to it. A connection is closed once it was silent for one and a half times its keep alive.
	// +ruralz:default=30m
	// +ruralz:impact=traffic
	// +ruralz:since=4
	MaxKeepAlive *Duration `json:"maxKeepAlive,omitempty"`
	// ReceiveMaximum is how many messages of QoS 1 a connection may have waiting for their acknowledgment.
	// +ruralz:default=16
	// +ruralz:minimum=1
	// +ruralz:maximum=65535
	// +ruralz:impact=traffic
	// +ruralz:since=4
	ReceiveMaximum *int32 `json:"receiveMaximum,omitempty"`
}

// EventStart is where a group without a position begins to read.
type EventStart string

// Start positions.
const (
	// EventStartEarliest is the oldest message that the broker still has.
	EventStartEarliest EventStart = "earliest"
	// EventStartLatest is the first message after the group began.
	EventStartLatest EventStart = "latest"
)

// EventSource reads topics of a kafka, nats or mqtt Upstream, whose
// addresses, TLS and credentials it uses. Each message becomes a request
// POST /<topic> on the Route that names the source and matches the topic,
// and is confirmed to the broker once that request has succeeded. The Nodes
// of a Cluster share the messages. A field that the protocol has no use for
// is RZ-CFG-005.
type EventSource struct {
	// Name identifies the source; Routes name it in eventSources.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:since=4
	Name string `json:"name"`
	// Upstream is the metadata.name of a kafka, nats or mqtt Upstream.
	// +ruralz:required
	// +ruralz:ref=Upstream
	// +ruralz:since=4
	Upstream string `json:"upstream"`
	// Topics are the topics of Kafka, the subjects of NATS, * and > included, or the topic filters of MQTT, + and # included.
	// +ruralz:required
	// +ruralz:minItems=1
	// +ruralz:list=set
	// +ruralz:since=4
	Topics []string `json:"topics"`
	// Group is what the Nodes share the messages by: a consumer group of Kafka, a durable consumer of JetStream or a shared subscription of MQTT 5.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:maxLength=255
	// +ruralz:since=4
	Group string `json:"group"`
	// Stream is the JetStream stream that holds the subjects; nats only, and required there.
	// +ruralz:since=4
	Stream string `json:"stream,omitempty"`
	// Start is where a group without a position begins: earliest or latest; kafka and nats only.
	// +ruralz:default=latest
	// +ruralz:since=4
	Start *EventStart `json:"start,omitempty"`
	// MaxInFlight is how many messages each Node works on at a time; nats and mqtt only. Of Kafka a Node works on one message of each partition.
	// +ruralz:default=1
	// +ruralz:minimum=1
	// +ruralz:maximum=1000
	// +ruralz:impact=traffic
	// +ruralz:since=4
	MaxInFlight *int32 `json:"maxInFlight,omitempty"`
	// MaxFetchBytes bounds what all records of the source take on a Node, at work and before that, as they came and decompressed; kafka only.
	// +ruralz:default=16Mi
	// +ruralz:impact=traffic
	// +ruralz:since=4
	MaxFetchBytes *ByteSize `json:"maxFetchBytes,omitempty"`
	// Attempts is how often a message is tried before it is poison.
	// +ruralz:default=5
	// +ruralz:minimum=1
	// +ruralz:impact=traffic
	// +ruralz:since=4
	Attempts *int32 `json:"attempts,omitempty"`
	// OnPoison says what becomes of a message that can never succeed; default the action pause.
	// +ruralz:impact=routing
	// +ruralz:since=4
	OnPoison *EventPoison `json:"onPoison,omitempty"`
}

// EventPoisonAction is what becomes of a message that no Route takes, that a
// Policy or the Upstream refuses for good, or that failed on every attempt.
type EventPoisonAction string

// Poison actions.
const (
	// EventPoisonActionPause stops the partition or the consumer at the message, and tries it again every 60 s and with each new Revision.
	EventPoisonActionPause EventPoisonAction = "pause"
	// EventPoisonActionDeadLetter publishes the message to upstream and goes on.
	EventPoisonActionDeadLetter EventPoisonAction = "dead-letter"
	// EventPoisonActionSkip counts the message and goes on.
	EventPoisonActionSkip EventPoisonAction = "skip"
)

// EventPoison says what becomes of a message that can never succeed.
// +ruralz:requiredIf=upstream,action=dead-letter
type EventPoison struct {
	// Action is pause, dead-letter or skip.
	// +ruralz:required
	// +ruralz:impact=routing
	// +ruralz:since=4
	Action EventPoisonAction `json:"action"`
	// Upstream is the metadata.name of the kafka, nats or mqtt Upstream that takes dead letters, with the reason in their headers; with action dead-letter only, and required there.
	// +ruralz:ref=Upstream
	// +ruralz:impact=routing
	// +ruralz:since=4
	Upstream string `json:"upstream,omitempty"`
}

// TLSVersion is a minimum TLS protocol version.
type TLSVersion string

// TLS versions.
const (
	// TLSVersion12 is TLS 1.2.
	TLSVersion12 TLSVersion = "1.2"
	// TLSVersion13 is TLS 1.3.
	TLSVersion13 TLSVersion = "1.3"
)

// ListenerTLS configures TLS on a listener.
type ListenerTLS struct {
	// MinVersion is the lowest accepted TLS version.
	// +ruralz:default="1.3"
	MinVersion *TLSVersion `json:"minVersion,omitempty"`
	// Certificates are the served certificates; required for https.
	// +ruralz:list=map,key=name
	Certificates []Certificate `json:"certificates,omitempty"`
}

// Certificate is one served certificate and its private key.
type Certificate struct {
	// Name identifies the certificate.
	// +ruralz:required
	Name string `json:"name"`
	// Certificate is the PEM certificate chain.
	// +ruralz:required
	// +ruralz:secret
	// +ruralz:impact=security
	Certificate SecretValue `json:"certificate"`
	// PrivateKey is the PEM private key.
	// +ruralz:required
	// +ruralz:secret
	// +ruralz:impact=security
	PrivateKey SecretValue `json:"privateKey"`
}

// Admin configures the admin listener.
type Admin struct {
	// Port is the admin TCP port.
	// +ruralz:default=9901
	// +ruralz:minimum=1
	// +ruralz:maximum=65535
	Port *int32 `json:"port,omitempty"`
}

// Telemetry configures OpenTelemetry export, trace sampling and the access
// log.
type Telemetry struct {
	// OTLP configures OTLP export.
	OTLP *OTLP `json:"otlp,omitempty"`
	// TraceSampling is the head sampling ratio, 0 to 1.
	// +ruralz:default=0.01
	// +ruralz:minimum=0
	// +ruralz:maximum=1
	TraceSampling *float64 `json:"traceSampling,omitempty"`
	// AccessLog configures the access log.
	AccessLog *AccessLog `json:"accessLog,omitempty"`
}

// OTLP configures OTLP export over gRPC.
type OTLP struct {
	// Endpoint is the OTLP/gRPC collector URL: http or https, a host and an optional port (default 4317), without path, user information, query or fragment. Unset, the Node exports nothing over OTLP.
	// +ruralz:pattern=^https?://[^/?#@\s]+/?$
	Endpoint string `json:"endpoint,omitempty"`
	// TLS configures the client side of an https endpoint: server name, trust anchors and a client certificate. Without it an https endpoint is verified against the system roots.
	// +ruralz:impact=security
	TLS *OTLPTLS `json:"tls,omitempty"`
}

// OTLPTLS configures the client side of the TLS connection to the OTLP
// collector, with the Upstream tls fields sni, caCertificate,
// clientCertificate and clientKey: TLS 1.2 or newer, the server certificate
// always verified. Set clientCertificate and clientKey together, or
// neither.
type OTLPTLS struct {
	// SNI is the server name sent in the TLS handshake and verified in the server certificate.
	SNI string `json:"sni,omitempty"`
	// CACertificate is a PEM bundle that verifies the server instead of the system roots.
	// +ruralz:secret
	// +ruralz:impact=security
	CACertificate *SecretValue `json:"caCertificate,omitempty"`
	// ClientCertificate is the PEM client certificate chain for mTLS.
	// +ruralz:secret
	// +ruralz:impact=security
	ClientCertificate *SecretValue `json:"clientCertificate,omitempty"`
	// ClientKey is the PEM client private key for mTLS.
	// +ruralz:secret
	// +ruralz:impact=security
	ClientKey *SecretValue `json:"clientKey,omitempty"`
}

// AccessLog configures the access log.
type AccessLog struct {
	// When writes an entry only when the expression is true.
	// +ruralz:cel=request,source,route,consumer,auth,now,response,upstream,duration,region:bool
	// +ruralz:celSince=region:4
	When string `json:"when,omitempty"`
}

// Limits are Node-wide limits. Limits count bytes after content decoding.
type Limits struct {
	// MaxRequestBodyBytes caps a request body; above it the request gets 413 RZ-RT-003.
	// +ruralz:default=10Mi
	MaxRequestBodyBytes *ByteSize `json:"maxRequestBodyBytes,omitempty"`
	// MaxRequestHeaderBytes caps a request header block; above it the request gets 431 RZ-RT-002.
	// +ruralz:default=64Ki
	MaxRequestHeaderBytes *ByteSize `json:"maxRequestHeaderBytes,omitempty"`
	// MaxResponseBodyBytes caps one buffered response, and a Route's step bodies together.
	// +ruralz:default=10Mi
	MaxResponseBodyBytes *ByteSize `json:"maxResponseBodyBytes,omitempty"`
	// MaxCompositionSteps caps composition.steps per Route.
	// +ruralz:default=16
	// +ruralz:minimum=1
	MaxCompositionSteps *int32 `json:"maxCompositionSteps,omitempty"`
	// MaxBufferedBytes is the Node-wide budget for all buffered bodies, decoded values included.
	// +ruralz:default=512Mi
	MaxBufferedBytes *ByteSize `json:"maxBufferedBytes,omitempty"`
	// MaxChunkBytes caps one chunk of a stream: a Server-Sent Event, a WebSocket or gRPC message, a GraphQL event or an LLM chunk. A value set is at least 32Ki and at most 25% of maxBufferedBytes; the default is lowered to that share.
	// +ruralz:since=2
	// +ruralz:default=1Mi
	MaxChunkBytes *ByteSize `json:"maxChunkBytes,omitempty"`
	// MaxLongLivedPercent is the share of the Node's in-flight units that WebSocket sessions, gRPC streams, Server-Sent Events responses and GraphQL subscriptions may hold together.
	// +ruralz:since=2
	// +ruralz:default=50
	// +ruralz:minimum=1
	// +ruralz:maximum=100
	MaxLongLivedPercent *int32 `json:"maxLongLivedPercent,omitempty"`
	// MaxPluginMemoryBytes caps aggregate Plugin memory per Node.
	// +ruralz:default=2Gi
	MaxPluginMemoryBytes *ByteSize `json:"maxPluginMemoryBytes,omitempty"`
}

// StateStoreDriver selects the State Store implementation.
type StateStoreDriver string

// State Store drivers.
const (
	// StateStoreDriverMemory keeps state in one Node; Rate Limits multiply by the Node count.
	StateStoreDriverMemory StateStoreDriver = "memory"
	// StateStoreDriverRedis uses Redis, Valkey or Dragonfly over RESP3.
	StateStoreDriverRedis StateStoreDriver = "redis"
)

// StateStoreTopology is the Redis deployment shape.
type StateStoreTopology string

// State Store topologies.
const (
	// StateStoreTopologyStandalone is one endpoint that follows the primary through failover.
	StateStoreTopologyStandalone StateStoreTopology = "standalone"
	// StateStoreTopologyCluster is a Redis Cluster seed list.
	StateStoreTopologyCluster StateStoreTopology = "cluster"
	// StateStoreTopologySentinel is a Redis Sentinel seed list and the master_set whose primary the sentinels name.
	StateStoreTopologySentinel StateStoreTopology = "sentinel"
)

// StateStore is the State Store connection. driver redis without url is
// RZ-CFG-005.
// +ruralz:requiredIf=url,driver=redis
type StateStore struct {
	// Driver is memory or redis.
	// +ruralz:default=memory
	Driver *StateStoreDriver `json:"driver,omitempty"`
	// Topology applies to redis only.
	// +ruralz:default=standalone
	Topology *StateStoreTopology `json:"topology,omitempty"`
	// URL is the rueidis connection URL; it may carry credentials. Required with driver redis.
	// +ruralz:secret
	// +ruralz:impact=security
	URL *SecretValue `json:"url,omitempty"`
	// TLS configures the client side of this connection's TLS: trust anchors and a client certificate. Without it a rediss:// server is verified against the system roots; beside a cleartext url a Node refuses it (RZ-CFG-042).
	// +ruralz:impact=security
	TLS *StateStoreTLS `json:"tls,omitempty"`
	// Timeout is the default of every Policy spec.stateStoreTimeout; 0 means no State Store call is attempted (RZ-STS-004).
	// +ruralz:default=50ms
	Timeout *Duration `json:"timeout,omitempty"`
	// Zones maps the server hosts of this connection to failure zones, which the Node compares with its RURALZ_ZONE to label each State Store call's duration same, cross or unknown. Driver redis only. A host the connection never dials has no effect, and a server whose host has no entry is unknown.
	// +ruralz:list=map,key=host
	Zones []StateStoreZone `json:"zones,omitempty"`
	// Nodes is how many Nodes share this State Store and that of cache. The caches size what one Node may write by it. A Node of a Cluster learns the number from Ruralz Control and does not read it; without either, a Node counts with 1000. Refused where neither driver redis nor cache names a server.
	// +ruralz:minimum=1
	// +ruralz:since=3
	Nodes *int32 `json:"nodes,omitempty"`
	// Cache is a second connection that serves only the caches: the Response Cache and the Semantic Cache. Without it they share this connection under the State Store memory protection rules, and with driver redis a Node warns at each activation when they share it with limit Policies.
	Cache *StateStoreCache `json:"cache,omitempty"`
}

// StateStoreTLS configures the client side of one State Store connection's
// TLS (stateStore.tls, stateStore.cache.tls): its rediss:// or valkeys://
// servers, cluster nodes and sentinels. The server is always verified for
// the host the Node dials. Set clientCertificate and clientKey together,
// or neither.
type StateStoreTLS struct {
	// CACertificate is a PEM bundle that verifies every State Store server instead of the system roots.
	// +ruralz:secret
	// +ruralz:impact=security
	CACertificate *SecretValue `json:"caCertificate,omitempty"`
	// ClientCertificate is the PEM client certificate chain the Node presents to State Store servers.
	// +ruralz:secret
	// +ruralz:impact=security
	ClientCertificate *SecretValue `json:"clientCertificate,omitempty"`
	// ClientKey is the PEM private key of clientCertificate.
	// +ruralz:secret
	// +ruralz:impact=security
	ClientKey *SecretValue `json:"clientKey,omitempty"`
}

// StateStoreCache is the State Store connection of the Response Cache and
// the Semantic Cache: a redis deployment separate from the main State Store,
// so cache entries never evict Rate Limit, Quota or Token Budget keys. Cache
// Policies still default their stateStoreTimeout to the main connection's
// timeout.
type StateStoreCache struct {
	// Topology is the redis deployment shape.
	// +ruralz:default=standalone
	Topology *StateStoreTopology `json:"topology,omitempty"`
	// URL is the rueidis connection URL of the cache deployment; it may carry credentials.
	// +ruralz:required
	// +ruralz:secret
	// +ruralz:impact=security
	URL SecretValue `json:"url"`
	// TLS configures the client side of the cache connection's TLS, as stateStore.tls does the main connection's; the cache connection never uses stateStore.tls. Beside a cleartext url a Node refuses it (RZ-CFG-042).
	// +ruralz:impact=security
	TLS *StateStoreTLS `json:"tls,omitempty"`
	// Zones maps the server hosts of the cache connection to failure zones, as stateStore.zones does the main connection's; the cache connection never uses stateStore.zones.
	// +ruralz:list=map,key=host
	Zones []StateStoreZone `json:"zones,omitempty"`
}

// StateStoreZone maps one server host of a State Store connection
// (stateStore.zones, stateStore.cache.zones) to its failure zone. Hosts
// compare case-insensitively and IP literals in canonical form, so one
// host is named once per connection.
type StateStoreZone struct {
	// Host is a hostname or an IP literal, written as the URL names it or the topology announces it: the standalone endpoint, a cluster shard's primary in the slot map, or the primary the sentinels name.
	// +ruralz:required
	Host string `json:"host"`
	// Zone is the server's failure zone, in the form of RURALZ_ZONE: 1 to 63 characters from [a-z0-9-].
	// +ruralz:required
	// +ruralz:pattern=^[a-z0-9-]+$
	// +ruralz:minLength=1
	// +ruralz:maxLength=63
	Zone string `json:"zone"`
}
