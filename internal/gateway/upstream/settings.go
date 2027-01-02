// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"cmp"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/balance"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/health"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Codes Compile returns for an Upstream it cannot serve.
const (
	// codeSchema is a configuration shape validation normally rejects
	// first: an invalid Endpoint address or discovery port, ring-hash
	// without hashKey.
	codeSchema = "RZ-CFG-005"
	// codeUnserved is a feature this Node release does not serve: a
	// protocol other than http, websocket, grpc and graphql, and than that of a
	// broker for which the Node has a client.
	codeUnserved = "RZ-CFG-040"
)

// Config is one Upstream of a Revision as the snapshot compiler hands it to
// Manager.Compile.
type Config struct {
	// Upstream is the validated resource. Absent fields take the schema
	// defaults of docs/architecture/02-configuration-model.md "Upstream"
	// here, so a canonical form without materialized defaults compiles the
	// same.
	Upstream *v1alpha1.Upstream
	// Runtime is the name of the Upstream's runtime on the Node and in the
	// Set; "" means the resource's own name. Each candidate of an ai Upstream
	// has connections, health and a breaker of its own, so it is compiled as
	// an http Upstream with a Runtime of its own, while spans, Phases, CEL,
	// errors and metrics go by the one name of the resource, whose gauges
	// then hold the sum over its runtimes (shared).
	Runtime string
	// HashKey is the compiled loadBalancing.hashKey; required with
	// ring-hash.
	HashKey expr.Program
	// Repeatable says of a method at a grpc Upstream, by its path
	// "/<service>/<method>", whether the Upstream may get the same call twice, which a
	// hedge and the default of RetryOn ask: the Upstream's own descriptors tell. nil
	// means that it has none.
	Repeatable func(path string) bool
	// RetryOn is the compiled retries.retryOn; nil runs the native form of
	// expr.DefaultRetryOn (resilience.DefaultRetryOn), which
	// TestNativeDefaultsEqualCEL holds equal to the compiled default, and repeats a
	// unary call that the Upstream may get twice as well (legState.retryAsGet).
	RetryOn expr.Program
	// FailureWhen is the compiled circuitBreaker.failureWhen; nil runs the
	// native form of expr.DefaultFailureWhen, held equal the same way.
	FailureWhen expr.Program
	// Messaging are the compiled expressions of messaging; nil for an Upstream
	// without any.
	Messaging *Messaging
	// Read is set for a broker Upstream that an event source reads (Set.SourceWay), and
	// ReadOnly for one that nothing publishes to. That one needs no client which
	// publishes, whether it has a topic or not, so it is never broker_unreachable. A dead
	// letter still gets its message there where nobody publishes it (snapshot.Letter.Take).
	Read, ReadOnly bool
	// Metrics are the Upstream's handles from the Revision's admission
	// plan (emit.Plan.Upstream); nil records nothing.
	Metrics *emit.UpstreamMetrics
}

// settings is one Upstream's configuration in one snapshot: Upstream.spec
// converted, with the defaults applied.
type settings struct {
	name string
	// runtime is Config.Runtime, name when it is empty.
	runtime  string
	protocol v1alpha1.UpstreamProtocol
	scheme   string
	// version is httpVersion, auto when absent.
	version v1alpha1.UpstreamHTTPVersion
	source  discovery.Spec
	alg     balance.Algorithm
	res     resilience.Config
	passive health.PassivePolicy
	active  *health.ActivePolicy
	// ws is how attempts open the connection of a websocket Upstream; nil for
	// one of another protocol.
	ws *webSocket
	// sockets is how attempts open the connection of a subscription at a graphql
	// Upstream (socketsOf), and socketKey the poolKey of their pools, which are
	// others than those of its requests: only HTTP/1.1 switches protocols.
	sockets   *webSocket
	socketKey string
	// tls is the client TLS setting; nil for a cleartext Upstream.
	tls *tlsconf.ClientSpec
	// conn holds the connection bounds of the Upstream's pools.
	conn connBounds
	// poolKey is the part of the connection pool key that the Upstream sets
	// (docs/architecture/03-data-plane.md "Upstream layer": pools are keyed by
	// protocol, httpVersion, whether WebSocket sessions share a connection, TLS
	// settings, connection bounds and Endpoint).
	poolKey string
	// broker is set for an Upstream with a broker's protocol (parseBroker), which has
	// only name, runtime, protocol, res, tls and conn beside it.
	broker *brokerSettings
}

// key returns the key of the Upstream's runtime.
func (st *settings) key() runtimeKey { return runtimeKey{name: st.runtime, broker: st.broker != nil} }

// connBounds are the per-connection bounds of an Upstream's pools
// (docs/architecture/09-traffic-management-and-resilience.md "Deadlines"
// and "Health checking and outlier detection"): the dial (connectTimeout,
// whose expiry is error kind connect), the TLS handshake
// (tls.handshakeTimeout, error kind tls) and the ping of an HTTP/2 or HTTP/3
// connection (healthCheck.pingTimeout, which closes the connection), zero for a
// grpc Upstream, whose connections send none. The bounds are part of the pool
// key, since an http.Transport fixes its HTTP/2 ping timeout when it starts, and
// a QUIC connection its own.
type connBounds struct {
	connect   time.Duration
	handshake time.Duration
	ping      time.Duration
}

// Check reports whether Compile can serve c with secrets, without creating a
// runtime, a source, a pool or the client of a broker: the settings Compile
// converts (RZ-CFG-040 for an unserved feature, RZ-CFG-005 for a shape
// validation rejects first), the TLS client configuration it builds from
// secrets (the tlsconf codes, RZ-CFG-026 for a certificate or key that does
// not load) and the credentials for a broker. The snapshot compiler checks
// every Upstream so it reports each one Compile would refuse, not only the
// first.
func (m *Manager) Check(c *Config, secrets secret.Store) error {
	st, err := m.parse(c)
	if err != nil {
		return err
	}
	if st.broker != nil {
		a, err := m.lend(&st, secrets, nil)
		if err != nil {
			return fmt.Errorf("upstream %q: %w", st.name, err)
		}
		a.close()
		return nil
	}
	if st.tls == nil {
		return nil
	}
	cfg, err := tlsconf.Upstream(*st.tls, secrets)
	if err != nil {
		return fmt.Errorf("upstream %q: %w", st.name, err)
	}
	cfg.Close()
	return nil
}

// parseSettings converts one Config. Unserved features are RZ-CFG-040;
// shapes validation rejects first are RZ-CFG-005.
func parseSettings(c *Config) (settings, error) {
	u := c.Upstream
	if u == nil {
		return settings{}, errors.New("upstream: nil Upstream")
	}
	name := u.Metadata.Name
	sp := &u.Spec
	switch sp.Protocol {
	case v1alpha1.UpstreamProtocolHTTP, v1alpha1.UpstreamProtocolWebSocket, v1alpha1.UpstreamProtocolGRPC, v1alpha1.UpstreamProtocolGraphQL:
	default:
		return settings{}, errcode.Errorf(codeUnserved, "Upstream %q: protocol %q is not served by this release", name, sp.Protocol)
	}
	st := settings{name: name, runtime: cmp.Or(c.Runtime, name), protocol: sp.Protocol, scheme: "http", passive: health.PassivePolicy{}.WithDefaults(), ws: webSocketOf(sp)}
	var err error
	if st.version, err = httpVersion(name, sp); err != nil {
		return settings{}, err
	}
	src, err := sourceSpec(name, sp)
	if err != nil {
		return settings{}, err
	}
	st.source = src
	if st.alg, err = algorithm(sp.LoadBalancing); err != nil {
		return settings{}, errcode.Errorf(codeSchema, "Upstream %q: %w", name, err)
	}
	if st.alg == balance.RingHash && c.HashKey == nil {
		return settings{}, errcode.Errorf(codeSchema, "Upstream %q: ring-hash requires loadBalancing.hashKey", name)
	}
	st.res = resilienceConfig(sp, c)
	st.conn = connBounds{
		connect:   bound(sp.ConnectTimeout, resilience.DefaultConnectTimeout),
		handshake: resilience.DefaultHandshakeTimeout,
		ping:      health.DefaultPingTimeout,
	}
	if hc := sp.HealthCheck; hc != nil {
		if hc.Passive != nil {
			st.passive = passivePolicy(hc.Passive)
		}
		st.passive.StallTimeout = bound(hc.StallTimeout, health.DefaultStallTimeout)
		st.conn.ping = bound(hc.PingTimeout, health.DefaultPingTimeout)
		if hc.Active != nil {
			a := activePolicy(hc.Active)
			st.active = &a
		}
	}
	if sp.Protocol == v1alpha1.UpstreamProtocolGRPC {
		st.conn.ping = 0
	}
	if t := sp.TLS; t != nil {
		st.scheme = "https"
		st.tls = clientSpec(t)
		st.conn.handshake = bound(t.HandshakeTimeout, resilience.DefaultHandshakeTimeout)
	}
	st.poolKey = poolKey(sp.Protocol, st.version, st.ws, st.tls, st.conn)
	if st.sockets = socketsOf(sp); st.sockets != nil {
		st.socketKey = poolKey(v1alpha1.UpstreamProtocolWebSocket, v1alpha1.UpstreamHTTPVersionAuto, st.sockets, st.tls, st.conn)
	}
	return st, nil
}

// httpVersion returns spec.httpVersion, auto when absent. h2c is cleartext
// and http3 always encrypted (docs/architecture/07-multi-protocol.md "Upstream
// HTTP versions"), so h2c with tls and http3 without it are shapes validation
// rejects first.
func httpVersion(name string, sp *v1alpha1.UpstreamSpec) (v1alpha1.UpstreamHTTPVersion, error) {
	if sp.HTTPVersion == nil {
		return v1alpha1.UpstreamHTTPVersionAuto, nil
	}
	switch v := *sp.HTTPVersion; v {
	case v1alpha1.UpstreamHTTPVersionAuto:
		return v, nil
	case v1alpha1.UpstreamHTTPVersionH2C:
		if sp.TLS != nil {
			return "", errcode.Errorf(codeSchema, "Upstream %q: httpVersion h2c does not take tls", name)
		}
		return v, nil
	case v1alpha1.UpstreamHTTPVersionHTTP3:
		if sp.TLS == nil {
			return "", errcode.Errorf(codeSchema, "Upstream %q: httpVersion http3 requires tls", name)
		}
		return v, nil
	default:
		return "", errcode.Errorf(codeSchema, "Upstream %q: unknown httpVersion %q", name, v)
	}
}

// sourceSpec builds the Endpoint source: static endpoints with the weight
// default 1, or the discovery of its type.
func sourceSpec(name string, sp *v1alpha1.UpstreamSpec) (discovery.Spec, error) {
	var src discovery.Spec
	if d := sp.Discovery; d != nil {
		port, portName := discoveryPort(d.Port)
		switch d.Type {
		case v1alpha1.DiscoveryTypeDNS:
			src.DNS = &discovery.DNSSpec{Service: d.Service, Port: port, PortName: portName}
		case v1alpha1.DiscoveryTypeKubernetes:
			src.Kubernetes = &discovery.KubernetesSpec{Service: d.Service, Namespace: d.Namespace, Port: port, PortName: portName}
		default:
			return src, errcode.Errorf(codeSchema, "Upstream %q: unknown discovery type %q", name, d.Type)
		}
	} else {
		src.Static = make([]discovery.StaticEndpoint, 0, len(sp.Endpoints))
		for _, e := range sp.Endpoints {
			w := uint32(1)
			if e.Weight != nil {
				w = uint32(max(*e.Weight, 0))
			}
			src.Static = append(src.Static, discovery.StaticEndpoint{Address: e.Address, Weight: w})
		}
	}
	if err := src.Validate(); err != nil {
		return src, errcode.Errorf(codeSchema, "Upstream %q: %w", name, err)
	}
	return src, nil
}

// discoveryPort returns discovery.port as a number or a name; neither for
// an absent port or a number out of range, which the source refuses.
func discoveryPort(p *v1alpha1.IntOrString) (uint16, string) {
	switch {
	case p == nil:
		return 0, ""
	case p.IsString:
		return 0, p.Str
	case p.Int > 0 && p.Int <= 65535:
		return uint16(p.Int), ""
	default:
		return 0, ""
	}
}

// algorithm returns loadBalancing.algorithm, least-request when absent.
func algorithm(lb *v1alpha1.LoadBalancing) (balance.Algorithm, error) {
	if lb == nil || lb.Algorithm == nil {
		return balance.LeastRequest, nil
	}
	return balance.ParseAlgorithm(string(*lb.Algorithm))
}

// resilienceConfig converts timeout, retries and circuitBreaker, starting
// from resilience.DefaultConfig and overriding the fields present.
func resilienceConfig(sp *v1alpha1.UpstreamSpec, c *Config) resilience.Config {
	rc := resilience.DefaultConfig()
	rc.Timeout = duration(sp.Timeout, 0)
	if sp.Retries != nil {
		setRetries(&rc.Retry, sp.Retries)
	}
	rc.Retry.RetryOn = c.RetryOn
	if b := sp.CircuitBreaker; b != nil {
		rc.Bulkhead.MaxConnections = count(b.MaxConnections, rc.Bulkhead.MaxConnections)
		rc.Bulkhead.MaxPendingRequests = count(b.MaxPendingRequests, rc.Bulkhead.MaxPendingRequests)
		rc.Breaker.ConsecutiveFailures = count(b.ConsecutiveFailures, rc.Breaker.ConsecutiveFailures)
		rc.Breaker.OpenDuration = duration(b.OpenDuration, rc.Breaker.OpenDuration)
	}
	rc.Breaker.FailureWhen = c.FailureWhen
	rc.Normalize()
	return rc
}

// setRetries overrides rc, which holds the defaults, with the fields of r that are
// present. backoff, budget and hedgeDelay take their defaults one by one, so
// budget: {min: 10} keeps the 20 percent.
func setRetries(rc *resilience.RetryConfig, r *v1alpha1.Retries) {
	rc.Attempts = count(r.Attempts, rc.Attempts)
	rc.PerTryTimeout = duration(r.PerTryTimeout, rc.PerTryTimeout)
	if b := r.Backoff; b != nil {
		rc.Backoff.Base = duration(b.Base, rc.Backoff.Base)
		rc.Backoff.Max = duration(b.Max, rc.Backoff.Max)
	}
	if b := r.Budget; b != nil {
		rc.Budget.Percent = count(b.Percent, rc.Budget.Percent)
		rc.Budget.Min = count(b.Min, rc.Budget.Min)
	}
	rc.HedgeDelay = duration(r.HedgeDelay, rc.HedgeDelay)
}

// passivePolicy converts healthCheck.passive.
func passivePolicy(p *v1alpha1.PassiveHealthCheck) health.PassivePolicy {
	return health.PassivePolicy{
		ConsecutiveErrors: count(p.ConsecutiveErrors, 0),
		EjectionTime:      duration(p.EjectionTime, 0),
	}.WithDefaults()
}

// activePolicy converts healthCheck.active.
func activePolicy(a *v1alpha1.ActiveHealthCheck) health.ActivePolicy {
	p := health.ActivePolicy{
		Interval:           duration(a.Interval, 0),
		Timeout:            duration(a.Timeout, 0),
		HealthyThreshold:   count(a.HealthyThreshold, 0),
		UnhealthyThreshold: count(a.UnhealthyThreshold, 0),
		Service:            a.Service,
	}
	if a.Path != nil {
		p.Path = *a.Path
	}
	return p.WithDefaults()
}

// clientSpec converts Upstream.spec.tls.
func clientSpec(t *v1alpha1.UpstreamTLS) *tlsconf.ClientSpec {
	cs := &tlsconf.ClientSpec{SNI: t.SNI}
	ref := func(v *v1alpha1.SecretValue) *secret.Ref {
		if v == nil {
			return nil
		}
		r := secret.RefOf(v.SecretRef)
		return &r
	}
	cs.CACertificate = ref(t.CACertificate)
	cs.ClientCertificate = ref(t.ClientCertificate)
	cs.ClientKey = ref(t.ClientKey)
	return cs
}

// poolKey is the pool key part of an Upstream's settings: the protocol; whether
// WebSocket sessions share a connection; the HTTP version when it is not auto;
// for a TLS setting (cs not nil) its SNI, its references (never values) and its
// handshake bound; then the dial and ping bounds. A Hot Reload that keeps them
// keeps the pools and their connections.
func poolKey(p v1alpha1.UpstreamProtocol, v v1alpha1.UpstreamHTTPVersion, ws *webSocket, cs *tlsconf.ClientSpec, conn connBounds) string {
	var b strings.Builder
	b.WriteString(string(p))
	if ws.shares() {
		b.WriteString("|multiplex")
	}
	if v != v1alpha1.UpstreamHTTPVersionAuto {
		b.WriteByte('|')
		b.WriteString(string(v))
	}
	if cs != nil {
		b.WriteString("|tls|")
		b.WriteString(cs.SNI)
		for _, r := range []*secret.Ref{cs.CACertificate, cs.ClientCertificate, cs.ClientKey} {
			b.WriteByte('|')
			if r != nil {
				b.WriteString(r.String())
			}
		}
		b.WriteString("|handshake=")
		b.WriteString(conn.handshake.String())
	}
	b.WriteString("|connect=")
	b.WriteString(conn.connect.String())
	b.WriteString("|ping=")
	b.WriteString(conn.ping.String())
	return b.String()
}

// bound returns a connection bound or stall timeout: *d, or def when
// absent. A zero duration, which the schema admits, takes def too, since a
// zero bound would fail every dial, handshake or ping at once and stall
// every attempt.
func bound(d *v1alpha1.Duration, def time.Duration) time.Duration {
	if d == nil || *d <= 0 {
		return def
	}
	return time.Duration(*d)
}

// duration returns *d, or def when absent.
func duration(d *v1alpha1.Duration, def time.Duration) time.Duration {
	if d == nil {
		return def
	}
	return time.Duration(*d)
}

// count returns *n, or def when absent.
func count(n *int32, def int) int {
	if n == nil {
		return def
	}
	return int(*n)
}

// errUnknownUpstream is wrapped with filter.ErrNotAvailable when a leg
// names an Upstream the snapshot does not hold.
var errUnknownUpstream = errors.New("upstream: no such Upstream in the snapshot")

// unknownUpstream returns the error of RunLeg for a name the snapshot does
// not hold.
func unknownUpstream(name string, sentinel error) error {
	return fmt.Errorf("%w %q: %w", errUnknownUpstream, name, sentinel)
}
