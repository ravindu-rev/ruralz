// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package builtin is the explicit table of the built-in Filters: the
// Factory of every Policy type this release serves and the Node-wide
// Components those Factories share (filter.Registry). ruralzd builds it
// once per process with New and injects it into the snapshot compiler,
// which builds every Policy some Route's effective Filter Chain runs with
// its type's Factory, once per attachment
// (docs/architecture/03-data-plane.md "Configuration snapshots and hot
// reload"); the ruralzd supervisor runs every Component of
// filter.Registry.Components on a goroutine it owns before the first
// activation and cancels it at shutdown after the last snapshot retired.
//
// The table maps each served type of foundation pack section 10 to the
// package its name maps to (docs/engineering/02-repository-layout-and-
// conventions.md "Where Go code goes"). A type of a later milestone has no
// Factory. One of the milestone in progress has its own before the Policy type
// registry (internal/config/registry) serves the type: until then a Node of a
// release refuses it before compiling (RZ-CFG-040), and a preview build runs it.
//
// The offline checks every binary links are the separate table of
// internal/filter/builtin/checks: this package links the Filters'
// runtimes, jwx among them, so only ruralzd imports it.
package builtin

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/mcp"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/semanticcache"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/tokenbudget"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/apikey"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/basic"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/jwt"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/jwt/jwks"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/jwtsign"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/mtls"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamoauth2"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamsigv4"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/cedar"
	authzcel "github.com/ravindu-rev/ruralz/internal/filter/authz/cel"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/geoip"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/ip"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/opa"
	"github.com/ravindu-rev/ruralz/internal/filter/cache"
	"github.com/ravindu-rev/ruralz/internal/filter/cache/revalidate"
	"github.com/ravindu-rev/ruralz/internal/filter/cors"
	"github.com/ravindu-rev/ruralz/internal/filter/header"
	"github.com/ravindu-rev/ruralz/internal/filter/quota"
	"github.com/ravindu-rev/ruralz/internal/filter/ratelimit"
	"github.com/ravindu-rev/ruralz/internal/filter/transform/request"
	"github.com/ravindu-rev/ruralz/internal/filter/transform/response"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/graphql"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/jsonschema"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CounterFunc looks up the handle of one label set of a Node-wide counter
// by metric name and label values in catalog order: the telemetry
// registry's aggregate.Registry.Counter in ruralzd.
type CounterFunc func(name string, values ...string) (emit.Counter, error)

// Options configure New. Every field may be left zero.
type Options struct {
	// Clock is the clock of every Component and Factory: JWKS refreshes,
	// token lifetimes, throttle and rate-limit buckets, cache holds and
	// leases, embedding calls, GeoIP database polls; nil uses clock.Real().
	Clock clock.Clock
	// Logger receives the Components' logs (JWKS and token fetch failures
	// and recoveries, failed revalidation jobs, cache bypasses, GeoIP
	// database loads and unusable files); nil discards them.
	Logger *slog.Logger
	// Status receives the Components' degraded reasons, jwks_stale,
	// cache_revalidation_saturated, geoip_database_stale and
	// node_count_unknown; nil reports none.
	Status emit.NodeStatus
	// NodeCount is the Node count Ruralz Control publishes, which derived
	// per-Node Rate Limit ceilings and the first-seen budget read; nil is
	// file mode, which has none.
	NodeCount ratelimit.NodeCount
	// Counter supplies the Node-wide handles of
	// ruralz_auth_basic_refusals_total and
	// ruralz_cache_revalidation_drops_total, looked up once by New; nil
	// records neither.
	Counter CounterFunc
	// OnCollect registers a function every metric collection calls first:
	// the telemetry registry's aggregate.Registry.OnCollect in ruralzd. The
	// Plugin host sets the gauges of its pools there; nil leaves them unset.
	OnCollect func(func())
	// Guard is the egress guard of jwksUrl, tokenUrl, AWS STS and IMDSv2
	// fetches (egress.FromEnv, RURALZ_FETCH_ALLOW); nil applies the
	// default deny table alone.
	Guard *egress.Guard
	// TLS is the client configuration of jwksUrl, tokenUrl and AWS STS
	// fetches; nil uses tlsconf.IdentityProvider(). It is cloned, and
	// verification is never disabled.
	TLS *tls.Config
	// Revoker is consulted by every client authentication type and on
	// every JWKS key load, and followed by the JWKS manager when it is an
	// identity.KeyRevoker; nil means identity.NopRevoker.
	Revoker identity.Revoker
	// Entropy supplies the auth.basic throttle's per-process HMAC key; nil
	// uses crypto/rand.
	Entropy io.Reader
	// Rand draws the Response Cache's generation and fill lease tokens; nil
	// uses the math/rand/v2 runtime generator. New serializes its calls,
	// so any Source will do.
	Rand rand.Source
	// GeoIPDatabaseFile is RURALZ_GEOIP_DATABASE_FILE, the MaxMind-format
	// database of authz.geoip, which New reads at once; "" means none, so
	// every authz.geoip Policy cannot decide.
	GeoIPDatabaseFile string
	// PluginSource fetches Plugin artifacts by digest, verified; nil fails
	// every Plugin with RZ-CFG-028 (artifact unavailable).
	PluginSource pluginhost.Source
	// CEL compiles the x-ruralz-validations rules of Plugin configSchemas,
	// which every plugin Policy's resolved config meets before
	// rz_configure; nil refuses a configSchema with rules.
	CEL expr.Compiler
	// Environment returns the name of the Node's Environment, the rzplg:
	// namespace of its Plugins' State Store keys, and NodeID its node.id,
	// which names the AWS STS sessions of auth.upstream-sigv4 web-identity
	// credentials (ruralz-<node.id>); nil is "". Each Filter takes what they
	// return when it is built: a Control-mode Node learns its Environment
	// when it enrolls, and enrolls again under another node.id.
	Environment, NodeID func() string
	// RateLimitTable and QuotaDenials size the rate-limit key table and the
	// quota denial cache, which take their whole room at once; zero fields
	// take the target sizes. Only tests change them (builtintest).
	RateLimitTable ratelimit.TableOptions
	QuotaDenials   quota.CacheOptions
}

// New returns the table of the built-in Filters: a Factory for every
// Policy type this release serves and the Node-wide Components, each
// constructed once here and shared by the Factories that use it, in
// foundation pack section 10 row order of their types, the order the
// supervisor starts them: the JWKS manager (auth.jwt), the auth.basic
// throttle, the GeoIP database (authz.geoip), the rate-limit key table
// (ratelimit), the quota denial cache, the Response Cache revalidation
// workers (cache), the upstream credential registry (auth.upstream-oauth2
// and auth.upstream-sigv4) and, once the release serves the plugin type,
// the Plugin host (plugin).
// The GeoIP database reads Options.GeoIPDatabaseFile here: a file that
// cannot be read or is not valid leaves the Node without a database and
// raises geoip_database_stale, never an error. New fails when the
// throttle key cannot be read from Options.Entropy, when Options.Counter
// refuses a label set, or when a Component or Factory cannot be built;
// nothing has started then.
func New(o Options) (*filter.Registry, error) {
	revoker := o.Revoker
	if revoker == nil {
		revoker = identity.NopRevoker{}
	}
	var src rand.Source
	if o.Rand != nil {
		src = &lockedSource{src: o.Rand}
	}
	var refusals [basic.NumRefusalCauses]emit.Counter
	var drops [revalidate.NumDropReasons]emit.Counter
	if o.Counter != nil {
		var err error
		if refusals, err = basic.RefusalCounters(o.Counter); err != nil {
			return nil, fmt.Errorf("builtin: %w", err)
		}
		if drops, err = revalidate.DropCounters(o.Counter); err != nil {
			return nil, fmt.Errorf("builtin: %w", err)
		}
	}

	keys := jwks.New(jwks.Options{
		Guard: o.Guard, TLS: o.TLS, Clock: o.Clock, Logger: o.Logger, Status: o.Status, Revoker: revoker,
	})
	throttle, err := basic.NewThrottle(basic.Options{Clock: o.Clock, Rand: o.Entropy, Refusals: refusals})
	if err != nil {
		return nil, fmt.Errorf("builtin: %w", err)
	}
	o.RateLimitTable.Status = o.Status
	limits, err := ratelimit.NewTable(o.Clock, o.NodeCount, o.RateLimitTable)
	if err != nil {
		return nil, fmt.Errorf("builtin: %w", err)
	}
	denials, err := quota.NewCache(o.QuotaDenials)
	if err != nil {
		return nil, fmt.Errorf("builtin: %w", err)
	}
	workers := revalidate.New(revalidate.Options{Clock: o.Clock, Rand: src, Logger: o.Logger, Drops: drops, Status: o.Status})
	creds := upstreamcred.NewRegistry(upstreamcred.Options{Clock: o.Clock, Logger: o.Logger})
	aws := func(env filter.BuildEnv) (upstreamsigv4.CredentialSource, error) {
		return upstreamsigv4.Sources{Registry: creds, Guard: o.Guard, TLS: o.TLS, NodeID: text(o.NodeID)}.For(env)
	}
	plugins := pluginhost.NewEngine(pluginhost.Options{Clock: o.Clock, Logger: o.Logger, Status: o.Status, Source: o.PluginSource})

	jwtFactory, err := jwt.NewFactory(keys, revoker)
	if err != nil {
		return nil, fmt.Errorf("builtin: %w", err)
	}
	basicFactory, err := basic.NewFactory(throttle, revoker)
	if err != nil {
		return nil, fmt.Errorf("builtin: %w", err)
	}
	cacheFactory, err := cache.NewFactory(workers, cache.Options{Clock: o.Clock, Rand: src, Logger: o.Logger})
	if err != nil {
		return nil, fmt.Errorf("builtin: %w", err)
	}
	// Read last, once nothing else can fail: a database never fails New.
	geo := geoip.NewDatabase(geoip.DatabaseOptions{
		Path: o.GeoIPDatabaseFile, Clock: o.Clock, Logger: o.Logger, Status: o.Status,
	})

	factories := map[v1alpha1.PolicyType]filter.Factory{
		v1alpha1.PolicyTypeAuthJWT:              jwtFactory,
		v1alpha1.PolicyTypeAuthAPIKey:           apikey.NewFactory(revoker),
		v1alpha1.PolicyTypeAuthBasic:            basicFactory,
		v1alpha1.PolicyTypeAuthMTLS:             mtls.NewFactory(revoker),
		v1alpha1.PolicyTypeAuthJWTSign:          jwtsign.Factory{},
		v1alpha1.PolicyTypeAuthzCEL:             authzcel.Factory{},
		v1alpha1.PolicyTypeAuthzOPA:             opa.Factory{Clock: o.Clock},
		v1alpha1.PolicyTypeAuthzCedar:           cedar.Factory{},
		v1alpha1.PolicyTypeAuthzIP:              ip.Factory{},
		v1alpha1.PolicyTypeAuthzGeoIP:           geoip.Factory{Database: geo},
		v1alpha1.PolicyTypeRateLimit:            ratelimit.Factory{Table: limits},
		v1alpha1.PolicyTypeQuota:                quota.Factory{Cache: denials},
		v1alpha1.PolicyTypeValidationJSONSchema: jsonschema.Factory{},
		v1alpha1.PolicyTypeValidationGraphQL:    graphql.Factory{},
		v1alpha1.PolicyTypeCORS:                 cors.Factory{},
		v1alpha1.PolicyTypeCache:                cacheFactory,
		v1alpha1.PolicyTypeHeaders:              header.Factory{},
		v1alpha1.PolicyTypeTransformRequest:     request.Factory{},
		v1alpha1.PolicyTypeTransformResponse:    response.Factory{},
		v1alpha1.PolicyTypeAuthUpstreamOAuth2:   upstreamoauth2.Factory{Registry: creds, Guard: o.Guard, TLS: o.TLS},
		v1alpha1.PolicyTypeAuthUpstreamSigV4:    upstreamsigv4.Factory{Credentials: aws},
		v1alpha1.PolicyTypePlugin:               pluginFactory{Factory: pluginhost.Factory{Engine: plugins, CEL: o.CEL}, environment: o.Environment},
		v1alpha1.PolicyTypeAIMCP:                mcp.Factory{},
		v1alpha1.PolicyTypeAITokenBudget:        tokenbudget.Factory{},
		v1alpha1.PolicyTypeAIGuardrail:          guardrail.Factory{},
		v1alpha1.PolicyTypeAISemanticCache:      semanticcache.NewFactory(semanticcache.Options{Clock: o.Clock, Logger: o.Logger}),
	}
	if o.OnCollect != nil {
		o.OnCollect(plugins.PublishMetrics)
	}
	components := []filter.Component{keys, throttle, geo, limits, denials, workers, creds, plugins}
	return filter.NewRegistry(factories, components...), nil
}

// text returns what f does, "" without one.
func text(f func() string) string {
	if f == nil {
		return ""
	}
	return f()
}

// pluginFactory is the plugin type's Factory in the namespace of the
// Environment the Node has when it builds a Filter.
type pluginFactory struct {
	pluginhost.Factory
	environment func() string
}

// Build implements filter.Factory.
func (f pluginFactory) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	f.Environment = text(f.environment)
	return f.Factory.Build(ctx, env)
}

// lockedSource serializes the calls of a rand.Source that the cache
// Factory and the revalidation workers share: the workers draw from
// several goroutines.
type lockedSource struct {
	mu  sync.Mutex
	src rand.Source
}

// Uint64 returns the next value of the wrapped Source.
func (s *lockedSource) Uint64() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.src.Uint64()
}
