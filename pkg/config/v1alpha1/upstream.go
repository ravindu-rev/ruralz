// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

// UpstreamProtocol is the protocol an Upstream speaks.
type UpstreamProtocol string

// Upstream protocols.
const (
	// UpstreamProtocolHTTP uses HTTP/1.1 in cleartext and HTTP/2 by ALPN over TLS.
	UpstreamProtocolHTTP UpstreamProtocol = "http"
	// UpstreamProtocolGRPC serves gRPC methods.
	UpstreamProtocolGRPC UpstreamProtocol = "grpc"
	// UpstreamProtocolGraphQL serves GraphQL operations.
	UpstreamProtocolGraphQL UpstreamProtocol = "graphql"
	// UpstreamProtocolWebSocket serves WebSocket sessions.
	UpstreamProtocolWebSocket UpstreamProtocol = "websocket"
	// UpstreamProtocolKafka publishes to a topic of a Kafka cluster.
	UpstreamProtocolKafka UpstreamProtocol = "kafka"
	// UpstreamProtocolNATS publishes to a subject of a NATS system.
	UpstreamProtocolNATS UpstreamProtocol = "nats"
	// UpstreamProtocolMQTT publishes to a topic of an MQTT broker.
	UpstreamProtocolMQTT UpstreamProtocol = "mqtt"
	// UpstreamProtocolAI serves the models of AIModel resources.
	UpstreamProtocolAI UpstreamProtocol = "ai"
)

// UpstreamHTTPVersion is the HTTP version of the connections to an
// Upstream.
type UpstreamHTTPVersion string

// Upstream HTTP versions.
const (
	// UpstreamHTTPVersionAuto is HTTP/1.1 in cleartext and what ALPN picks over TLS, HTTP/2 or HTTP/1.1.
	UpstreamHTTPVersionAuto UpstreamHTTPVersion = "auto"
	// UpstreamHTTPVersionH2C is HTTP/2 in cleartext with prior knowledge; not with tls.
	UpstreamHTTPVersionH2C UpstreamHTTPVersion = "h2c"
	// UpstreamHTTPVersionHTTP3 is HTTP/3 without a fallback to TCP; it needs tls.
	UpstreamHTTPVersionHTTP3 UpstreamHTTPVersion = "http3"
)

// UpstreamSpec is the spec of an Upstream. Endpoints are required unless
// discovery is set or protocol is ai.
// +ruralz:atMostOneOf=endpoints,discovery
type UpstreamSpec struct {
	// Protocol is the protocol the Upstream speaks.
	// +ruralz:required
	Protocol UpstreamProtocol `json:"protocol"`
	// HTTPVersion is the HTTP version of the connections to an http or graphql Upstream: auto, h2c or http3.
	// +ruralz:default=auto
	// +ruralz:impact=traffic
	// +ruralz:since=2
	HTTPVersion *UpstreamHTTPVersion `json:"httpVersion,omitempty"`
	// Endpoints are static addresses.
	// +ruralz:list=map,key=address
	// +ruralz:impact=routing
	Endpoints []Endpoint `json:"endpoints,omitempty"`
	// Discovery finds Endpoints instead of listing them.
	// +ruralz:impact=routing
	Discovery *Discovery `json:"discovery,omitempty"`
	// LoadBalancing selects an Endpoint per attempt.
	// +ruralz:impact=traffic
	LoadBalancing *LoadBalancing `json:"loadBalancing,omitempty"`
	// HealthCheck configures active and passive health checks; passive ejection runs even without it.
	// +ruralz:impact=traffic
	HealthCheck *HealthCheck `json:"healthCheck,omitempty"`
	// Retries configures retries.
	// +ruralz:impact=traffic
	Retries *Retries `json:"retries,omitempty"`
	// CircuitBreaker configures the circuit breaker and the in-flight ceiling.
	// +ruralz:impact=traffic
	CircuitBreaker *CircuitBreaker `json:"circuitBreaker,omitempty"`
	// TLS configures TLS to the Endpoints; without it the Upstream is a cleartext hop.
	// +ruralz:impact=security
	TLS *UpstreamTLS `json:"tls,omitempty"`
	// ConnectTimeout bounds the dial of a new connection to an Endpoint, shared by every address the Endpoint resolves to; when it expires the attempt fails with error kind connect.
	// +ruralz:default=1s
	// +ruralz:impact=traffic
	ConnectTimeout *Duration `json:"connectTimeout,omitempty"`
	// Timeout is the per-leg deadline; default the Route's timeout.
	// +ruralz:impact=traffic
	Timeout *Duration `json:"timeout,omitempty"`
	// GRPC holds the protobuf descriptors of a grpc Upstream, or of an http one that gRPC clients call.
	// +ruralz:impact=routing
	// +ruralz:since=2
	GRPC *UpstreamGRPC `json:"grpc,omitempty"`
	// WebSocket configures the sessions of a websocket Upstream.
	// +ruralz:impact=traffic
	// +ruralz:since=2
	WebSocket *UpstreamWebSocket `json:"websocket,omitempty"`
	// GraphQL says how a graphql Upstream serves subscriptions.
	// +ruralz:impact=traffic
	// +ruralz:since=2
	GraphQL *UpstreamGraphQL `json:"graphql,omitempty"`
	// Messaging says what a request becomes as a message of a kafka, nats or mqtt Upstream, and how a Node signs in to its brokers.
	Messaging *Messaging `json:"messaging,omitempty"`
	// AI applies to protocol ai only; its models replace endpoints.
	// +ruralz:impact=ai
	AI *UpstreamAI `json:"ai,omitempty"`
	// Policies attaches upstream-leg Policies in authored order.
	// +ruralz:list=orderedMap,key=name
	Policies []PolicyRef `json:"policies,omitempty"`
}

// UpstreamGRPC configures a grpc Upstream, or an http one that gRPC clients
// call.
type UpstreamGRPC struct {
	// Descriptors is a binary protobuf FileDescriptorSet, pinned by digest: it tells the Node which methods are unary and carries the google.api.http annotations of transcoding. A Route that transcodes to an Upstream without usable descriptors is RZ-CFG-061. Mirrors of a match.grpc Route to an Upstream without them miss calls (RZ-CFG-066, a warning).
	// +ruralz:since=2
	Descriptors *PinnedContent `json:"descriptors,omitempty"`
}

// WebSocketMode is how client sessions reach a websocket Upstream.
type WebSocketMode string

// WebSocket modes.
const (
	// WebSocketModeDirect dials one Upstream connection per client session.
	WebSocketModeDirect WebSocketMode = "direct"
	// WebSocketModeMultiplex carries many client sessions over few Upstream connections.
	WebSocketModeMultiplex WebSocketMode = "multiplex"
)

// UpstreamWebSocket configures the sessions of a websocket Upstream. claims
// without mode multiplex and a zero writeTimeout are RZ-CFG-005.
type UpstreamWebSocket struct {
	// Mode is direct or multiplex.
	// +ruralz:default=direct
	// +ruralz:since=2
	Mode *WebSocketMode `json:"mode,omitempty"`
	// Claims are the auth claims copied into the envelope that opens a session; multiplex only.
	// +ruralz:list=set
	// +ruralz:impact=security
	// +ruralz:since=2
	Claims []string `json:"claims,omitempty"`
	// WriteTimeout bounds one blocked message write; it is not zero.
	// +ruralz:default=30s
	// +ruralz:since=2
	WriteTimeout *Duration `json:"writeTimeout,omitempty"`
	// Compression negotiates permessage-deflate on both hops.
	// +ruralz:default=false
	// +ruralz:since=2
	Compression *bool `json:"compression,omitempty"`
	// Subprotocols are those the Node speaks for this Upstream: a client gets the first one it offers that is among them; multiplex only.
	// +ruralz:list=set
	// +ruralz:since=3
	Subprotocols []string `json:"subprotocols,omitempty"`
}

// GraphQLSubscriptions is the transport on which a graphql Upstream serves
// subscriptions.
type GraphQLSubscriptions string

// GraphQL subscription transports.
const (
	// GraphQLSubscriptionsWebSocket is graphql-transport-ws over a WebSocket of its own per operation.
	GraphQLSubscriptionsWebSocket GraphQLSubscriptions = "websocket"
	// GraphQLSubscriptionsSSE is GraphQL over Server-Sent Events, one POST per operation.
	GraphQLSubscriptionsSSE GraphQLSubscriptions = "sse"
)

// UpstreamGraphQL configures a graphql Upstream.
type UpstreamGraphQL struct {
	// Subscriptions is the transport on which the service serves subscriptions: websocket or sse.
	// +ruralz:default=websocket
	// +ruralz:since=2
	Subscriptions *GraphQLSubscriptions `json:"subscriptions,omitempty"`
}

// Endpoint is one static address.
type Endpoint struct {
	// Address is host:port.
	// +ruralz:required
	Address string `json:"address"`
	// Weight is the relative load-balancing weight.
	// +ruralz:default=1
	// +ruralz:minimum=0
	Weight *int32 `json:"weight,omitempty"`
}

// DiscoveryType selects a service discovery mechanism.
type DiscoveryType string

// Discovery types.
const (
	// DiscoveryTypeDNS resolves DNS names.
	DiscoveryTypeDNS DiscoveryType = "dns"
	// DiscoveryTypeKubernetes watches the EndpointSlices of a Service.
	DiscoveryTypeKubernetes DiscoveryType = "kubernetes"
)

// Discovery finds Endpoints.
type Discovery struct {
	// Type is dns or kubernetes.
	// +ruralz:required
	Type DiscoveryType `json:"type"`
	// Service is the DNS name to look up for dns, and the name of the Service for kubernetes.
	Service string `json:"service,omitempty"`
	// Namespace is the namespace of the Kubernetes Service, the Node's own by default; dns does not use it.
	Namespace string `json:"namespace,omitempty"`
	// Port is the port number the Endpoints listen on, or a name: for dns an SRV service, for kubernetes a port of the Service.
	Port *IntOrString `json:"port,omitempty"`
}

// LoadBalancingAlgorithm selects an Endpoint.
type LoadBalancingAlgorithm string

// Load-balancing algorithms.
const (
	// LoadBalancingRoundRobin cycles through Endpoints by weight.
	LoadBalancingRoundRobin LoadBalancingAlgorithm = "round-robin"
	// LoadBalancingLeastRequest picks the less loaded of two random candidates.
	LoadBalancingLeastRequest LoadBalancingAlgorithm = "least-request"
	// LoadBalancingRingHash hashes hashKey onto a ring.
	LoadBalancingRingHash LoadBalancingAlgorithm = "ring-hash"
	// LoadBalancingRandom picks a random Endpoint.
	LoadBalancingRandom LoadBalancingAlgorithm = "random"
)

// LoadBalancing selects an Endpoint per attempt. algorithm ring-hash
// without hashKey is RZ-CFG-005.
// +ruralz:requiredIf=hashKey,algorithm=ring-hash
type LoadBalancing struct {
	// Algorithm is round-robin, least-request, ring-hash or random.
	// +ruralz:default=least-request
	Algorithm *LoadBalancingAlgorithm `json:"algorithm,omitempty"`
	// HashKey is the ring-hash key; required when algorithm is ring-hash.
	// +ruralz:cel=request,source,route,consumer,auth,now,region:string
	// +ruralz:celSince=region:4
	HashKey string `json:"hashKey,omitempty"`
}

// HealthCheck configures health checks.
type HealthCheck struct {
	// Active probes Endpoints.
	Active *ActiveHealthCheck `json:"active,omitempty"`
	// Passive ejects Endpoints that fail requests.
	Passive *PassiveHealthCheck `json:"passive,omitempty"`
	// StallTimeout is how long an attempt may wait for response headers before it is stalled; an Endpoint holding a stalled attempt that has sent no response headers for as long is suspect until it does, so selection skips it while another Endpoint remains and an attempt timeout on it ejects it.
	// +ruralz:default=1s
	StallTimeout *Duration `json:"stallTimeout,omitempty"`
	// PingTimeout is how long the ping an HTTP/2 connection to an Endpoint gets after 1 s of silence may go unanswered before the connection is closed and its streams reset.
	// +ruralz:default=5s
	PingTimeout *Duration `json:"pingTimeout,omitempty"`
}

// ActiveHealthCheck probes Endpoints; its presence turns probing on. A probe
// is GET path, and a status of 200 to 399 within timeout succeeds; on a grpc
// Upstream it is a grpc.health.v1 check of service, and path stays at its
// default.
type ActiveHealthCheck struct {
	// Path is the probe path.
	// +ruralz:default=/
	Path *string `json:"path,omitempty"`
	// Service is the service a grpc.health.v1 check of a grpc Upstream names; default the whole server.
	// +ruralz:since=2
	Service string `json:"service,omitempty"`
	// Interval is the time between probes.
	// +ruralz:default=10s
	Interval *Duration `json:"interval,omitempty"`
	// Timeout is the probe deadline.
	// +ruralz:default=2s
	Timeout *Duration `json:"timeout,omitempty"`
	// HealthyThreshold is the consecutive successes that mark an Endpoint healthy.
	// +ruralz:default=2
	// +ruralz:minimum=1
	HealthyThreshold *int32 `json:"healthyThreshold,omitempty"`
	// UnhealthyThreshold is the consecutive failures that mark an Endpoint unhealthy.
	// +ruralz:default=3
	// +ruralz:minimum=1
	UnhealthyThreshold *int32 `json:"unhealthyThreshold,omitempty"`
}

// PassiveHealthCheck ejects Endpoints that fail requests.
type PassiveHealthCheck struct {
	// ConsecutiveErrors matching circuitBreaker.failureWhen eject an Endpoint.
	// +ruralz:default=5
	// +ruralz:minimum=1
	ConsecutiveErrors *int32 `json:"consecutiveErrors,omitempty"`
	// EjectionTime is multiplied by the Endpoint's ejection count.
	// +ruralz:default=30s
	EjectionTime *Duration `json:"ejectionTime,omitempty"`
}

// Retries configures retries.
type Retries struct {
	// Attempts counts retries after the first attempt.
	// +ruralz:default=1
	// +ruralz:minimum=0
	Attempts *int32 `json:"attempts,omitempty"`
	// PerTryTimeout is the deadline of each attempt; default the leg time left divided by the retries left plus one.
	PerTryTimeout *Duration `json:"perTryTimeout,omitempty"`
	// RetryOn decides whether an attempt is retried; default a method-dependent rule over connect and reset errors and status 503, under which a GraphQL query and a unary call to a grpc method that the descriptors call idempotent count as a GET.
	// +ruralz:cel=request,response,error,attempt,upstream:bool
	RetryOn string `json:"retryOn,omitempty"`
	// Backoff bounds the wait before each retry, a random time up to its bound.
	// +ruralz:since=4
	Backoff *RetryBackoff `json:"backoff,omitempty"`
	// Budget bounds the retries and hedges in flight to the Upstream on each Node.
	// +ruralz:since=4
	Budget *RetryBudget `json:"budget,omitempty"`
	// HedgeDelay is how long the first attempt may go without response headers before the Node sends the request to another Endpoint too and takes the answer that comes first; unset, it never does. Only for requests that may be sent twice: http, queries of graphql and the grpc methods whose descriptors call them idempotent.
	// +ruralz:since=4
	HedgeDelay *Duration `json:"hedgeDelay,omitempty"`
}

// RetryBackoff bounds the wait before a retry: base before the first one,
// twice as much before each further one, and never more than max.
type RetryBackoff struct {
	// Base is the bound of the wait before the first retry.
	// +ruralz:default=25ms
	// +ruralz:since=4
	Base *Duration `json:"base,omitempty"`
	// Max is the bound that no wait passes.
	// +ruralz:default=250ms
	// +ruralz:since=4
	Max *Duration `json:"max,omitempty"`
}

// RetryBudget bounds the retries and hedges that the requests of one Node
// may have in flight to an Upstream, waits included.
type RetryBudget struct {
	// Percent is their share of the first attempts in flight.
	// +ruralz:default=20
	// +ruralz:minimum=0
	// +ruralz:maximum=100
	// +ruralz:since=4
	Percent *int32 `json:"percent,omitempty"`
	// Min is how many are always allowed, whatever the share.
	// +ruralz:default=3
	// +ruralz:minimum=0
	// +ruralz:since=4
	Min *int32 `json:"min,omitempty"`
}

// CircuitBreaker configures the circuit breaker and the bulkhead of an
// Upstream, each kept per Upstream per Node.
type CircuitBreaker struct {
	// MaxConnections caps in-flight attempts per Upstream per Node, HTTP/2 streams included; an attempt takes a slot before it is sent and holds it until its response body closes.
	// +ruralz:default=1024
	// +ruralz:minimum=1
	MaxConnections *int32 `json:"maxConnections,omitempty"`
	// MaxPendingRequests caps attempts waiting for an in-flight slot; when the queue is full an attempt gets 503 RZ-UP-006 at once.
	// +ruralz:default=256
	// +ruralz:minimum=0
	MaxPendingRequests *int32 `json:"maxPendingRequests,omitempty"`
	// ConsecutiveFailures is the run of failed legs that opens the breaker, once a rolling 10 s window also holds at least 20 legs and at least half of them failed.
	// +ruralz:default=5
	// +ruralz:minimum=1
	ConsecutiveFailures *int32 `json:"consecutiveFailures,omitempty"`
	// OpenDuration is how long the breaker stays open, jittered by 20% either way, before it lets one probe leg through; 3 consecutive probe successes close it and a failed probe reopens it.
	// +ruralz:default=30s
	OpenDuration *Duration `json:"openDuration,omitempty"`
	// FailureWhen decides whether an attempt or leg counts as a failure; default any error, or status 502, 503 or 504.
	// +ruralz:cel=request,response,error,upstream:bool
	FailureWhen string `json:"failureWhen,omitempty"`
}

// UpstreamTLS configures the client side of the TLS connections to an
// Upstream's Endpoints: TLS 1.2 or newer, the server certificate always
// verified. Set clientCertificate and clientKey together, or neither.
type UpstreamTLS struct {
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
	// HandshakeTimeout bounds the TLS handshake of a new connection; when it expires the attempt fails with error kind tls.
	// +ruralz:default=2s
	HandshakeTimeout *Duration `json:"handshakeTimeout,omitempty"`
}

// MessagingAcks is what a broker confirms before a publish counts as done.
type MessagingAcks string

// Acknowledgments of a publish.
const (
	// MessagingAcksAll waits until every in-sync replica of a Kafka partition, a JetStream stream or an MQTT broker, at QoS 1, has the message.
	MessagingAcksAll MessagingAcks = "all"
	// MessagingAcksLeader waits for the leader of a Kafka partition alone; kafka only.
	MessagingAcksLeader MessagingAcks = "leader"
	// MessagingAcksNone waits for nothing, so an answer says that the message was sent, not that a broker has it: core NATS, and QoS 0 of MQTT.
	MessagingAcksNone MessagingAcks = "none"
)

// MessagingCompression is the codec of the record batches of a kafka
// Upstream.
type MessagingCompression string

// Record batch codecs.
const (
	// MessagingCompressionNone sends batches as they are.
	MessagingCompressionNone MessagingCompression = "none"
	// MessagingCompressionGzip is gzip.
	MessagingCompressionGzip MessagingCompression = "gzip"
	// MessagingCompressionSnappy is Snappy.
	MessagingCompressionSnappy MessagingCompression = "snappy"
	// MessagingCompressionLZ4 is LZ4.
	MessagingCompressionLZ4 MessagingCompression = "lz4"
	// MessagingCompressionZstd is Zstandard.
	MessagingCompressionZstd MessagingCompression = "zstd"
)

// MessagingPartitioner is how a kafka Upstream spreads records over the
// partitions of a topic.
type MessagingPartitioner string

// Partitioners.
const (
	// MessagingPartitionerKeyHash keeps the records of one key on one partition and spreads those without a key.
	MessagingPartitionerKeyHash MessagingPartitioner = "key-hash"
	// MessagingPartitionerRoundRobin takes the partitions in turn, whatever the key.
	MessagingPartitionerRoundRobin MessagingPartitioner = "round-robin"
)

// Messaging configures a kafka, nats or mqtt Upstream. A Route that
// publishes to one needs topic or topicExpression, and a field that the
// protocol has no use for is RZ-CFG-005. Its expressions read the request
// as the Policies of the Upstream left it, with the JSON of its body as
// request.body, such as string(request.body.orderId).
// +ruralz:atMostOneOf=topic,topicExpression
type Messaging struct {
	// Topic is the topic of Kafka or MQTT, or the subject of NATS, that every message goes to.
	Topic string `json:"topic,omitempty"`
	// TopicExpression computes the topic or subject of each message instead. A result that is empty, begins with $, or holds a wildcard or another character that the protocol does not allow answers 502.
	// +ruralz:cel=request,source,route,consumer,auth,now,region:string
	// +ruralz:impact=routing
	// +ruralz:since=4
	TopicExpression string `json:"topicExpression,omitempty"`
	// Key computes the record key, and an empty result gives a record without one; kafka only.
	// +ruralz:cel=request,source,route,consumer,auth,now,region:string
	// +ruralz:celSince=region:4
	Key string `json:"key,omitempty"`
	// Headers maps the name of a message header to the CEL expression that computes its value, at most 64: record headers of Kafka, message headers of NATS and user properties of MQTT 5, beside the trace context, which the Node writes.
	// +ruralz:cel=request,source,route,consumer,auth,now,region:string
	// +ruralz:since=4
	Headers map[string]string `json:"headers,omitempty"`
	// MessageID computes the ID by which a consumer knows a message that came twice; without it, or where its result is empty, the trace ID and the span ID of the request joined with a hyphen. Every attempt of one request has the same: the header Nats-Msg-Id of NATS, by which a stream drops the second one itself, the header ruralz-message-id of Kafka and the user property ruralz-message-id of MQTT 5.
	// +ruralz:cel=request,source,route,consumer,auth,now,region:string
	// +ruralz:since=4
	MessageID string `json:"messageId,omitempty"`
	// Acks is what a broker confirms before the client gets its answer: all, leader or none.
	// +ruralz:default=all
	// +ruralz:impact=traffic
	// +ruralz:since=4
	Acks *MessagingAcks `json:"acks,omitempty"`
	// MaxValueBytes bounds the value of a message; a larger request body is 413 RZ-RT-003. The broker has a limit of its own.
	// +ruralz:default=1Mi
	// +ruralz:impact=traffic
	// +ruralz:since=4
	MaxValueBytes *ByteSize `json:"maxValueBytes,omitempty"`
	// Compression is the codec of record batches: none, gzip, snappy, lz4 or zstd; kafka only.
	// +ruralz:default=none
	// +ruralz:impact=traffic
	// +ruralz:since=4
	Compression *MessagingCompression `json:"compression,omitempty"`
	// Partitioner spreads records over the partitions of a topic: key-hash or round-robin; kafka only.
	// +ruralz:default=key-hash
	// +ruralz:impact=traffic
	// +ruralz:since=4
	Partitioner *MessagingPartitioner `json:"partitioner,omitempty"`
	// Stream is the JetStream stream that takes the subject: a publish that another stream would store, or none, is refused; nats only.
	// +ruralz:impact=routing
	// +ruralz:since=4
	Stream string `json:"stream,omitempty"`
	// Retain asks the broker to keep the message for clients that subscribe later; mqtt only.
	// +ruralz:default=false
	// +ruralz:since=4
	Retain *bool `json:"retain,omitempty"`
	// Credentials sign a Node in to the brokers; without them a Node has no more than the client certificate of tls.
	// +ruralz:impact=security
	// +ruralz:since=4
	Credentials *MessagingCredentials `json:"credentials,omitempty"`
}

// MessagingCredentials sign a Node in to the brokers of an Upstream in
// exactly one way. Beside a cleartext connection they are RZ-CFG-037 unless
// every Endpoint is on the loopback interface.
// +ruralz:exactlyOneOf=basic,oauth2,sigv4,token,nkey,jwt
type MessagingCredentials struct {
	// Basic signs in with a user name and a password: SASL of Kafka, a user of NATS or the CONNECT packet of MQTT.
	// +ruralz:impact=security
	// +ruralz:since=4
	Basic *MessagingBasicCredentials `json:"basic,omitempty"`
	// OAuth2 signs in with an access token by SASL OAUTHBEARER, obtained under the config fields and rules of auth.upstream-oauth2; kafka only.
	// +ruralz:impact=security
	// +ruralz:since=4
	OAuth2 *MessagingOAuth2 `json:"oauth2,omitempty"`
	// SigV4 signs in to Amazon MSK by SASL AWS_MSK_IAM; kafka only.
	// +ruralz:impact=security
	// +ruralz:since=4
	SigV4 *AISigV4 `json:"sigv4,omitempty"`
	// Token is the token of a NATS server; nats only.
	// +ruralz:secret
	// +ruralz:impact=security
	// +ruralz:since=4
	Token *SecretValue `json:"token,omitempty"`
	// NKey is the seed of a NATS NKey, which signs the server's challenge and never leaves the Node; nats only.
	// +ruralz:secret
	// +ruralz:impact=security
	// +ruralz:since=4
	NKey *SecretValue `json:"nkey,omitempty"`
	// JWT is a NATS credentials file: the JWT of a user with the seed of its NKey, which never leaves the Node; nats only.
	// +ruralz:secret
	// +ruralz:impact=security
	// +ruralz:since=4
	JWT *SecretValue `json:"jwt,omitempty"`
}

// MessagingOAuth2 signs a Node in to Kafka brokers with an access token,
// which it obtains under the config fields and rules of
// auth.upstream-oauth2.
type MessagingOAuth2 struct {
	AuthUpstreamOAuth2Config
	// Extensions are the SASL extensions (RFC 7628) that go to the brokers beside the token at each sign-in, such as logicalCluster and identityPoolId, which Confluent Cloud reads: at most 16. A name is letters of the alphabet and not auth, and a value is 1 to 1024 bytes of printable ASCII, tab, CR and LF. They are no secrets and take no secretRef.
	// +ruralz:impact=security
	// +ruralz:since=4
	Extensions map[string]string `json:"extensions,omitempty"`
}

// MessagingMechanism is the SASL mechanism by which a Kafka broker checks a
// password.
type MessagingMechanism string

// SASL mechanisms.
const (
	// MessagingMechanismPlain sends the password itself.
	MessagingMechanismPlain MessagingMechanism = "plain"
	// MessagingMechanismSCRAMSHA256 proves the password by SCRAM-SHA-256.
	MessagingMechanismSCRAMSHA256 MessagingMechanism = "scram-sha-256"
	// MessagingMechanismSCRAMSHA512 proves the password by SCRAM-SHA-512.
	MessagingMechanismSCRAMSHA512 MessagingMechanism = "scram-sha-512"
)

// MessagingBasicCredentials are a user name and a password.
type MessagingBasicCredentials struct {
	// Username is the user name.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:since=4
	Username string `json:"username"`
	// Password is the password.
	// +ruralz:required
	// +ruralz:secret
	// +ruralz:impact=security
	// +ruralz:since=4
	Password SecretValue `json:"password"`
	// Mechanism is the SASL mechanism of the brokers: plain, scram-sha-256 or scram-sha-512; kafka only, and required there.
	// +ruralz:impact=security
	// +ruralz:since=4
	Mechanism MessagingMechanism `json:"mechanism,omitempty"`
}

// AISurface is the API surface an ai Upstream exposes.
type AISurface string

// AI surfaces.
const (
	// AISurfaceOpenAI is the OpenAI-compatible facade.
	AISurfaceOpenAI AISurface = "openai"
	// AISurfaceNative is native provider passthrough.
	AISurfaceNative AISurface = "native"
)

// UpstreamAI configures an ai Upstream.
type UpstreamAI struct {
	// Surface is openai or native.
	Surface *AISurface `json:"surface,omitempty"`
	// Models are the AIModels this Upstream serves.
	// +ruralz:list=map,key=name
	Models []AIModelRef `json:"models,omitempty"`
}

// AIModelRef names an AIModel.
type AIModelRef struct {
	// Name is the metadata.name of an AIModel.
	// +ruralz:required
	// +ruralz:ref=AIModel
	Name string `json:"name"`
}
