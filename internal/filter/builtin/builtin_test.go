// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builtin

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/basic"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/geoip"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/geoip/geoiptest"
	"github.com/ravindu-rev/ruralz/internal/filter/cache/revalidate"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/filter/quota"
	"github.com/ravindu-rev/ruralz/internal/filter/ratelimit"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// newTable returns New's table on a fake clock, failing the test on error.
func newTable(t *testing.T, o Options) *filter.Registry {
	t.Helper()
	if o.Clock == nil {
		o.Clock = clocktest.New(t0)
	}
	if o.Entropy == nil {
		o.Entropy = zeros{}
	}
	r, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestNewServesExactlyTheServedTypes: the table holds a Factory for every
// Policy type the registry serves in this release, so a Revision the serve
// check passes never meets a type without a Factory, and for no other type but
// one of the milestone in progress, which the serve check keeps from a release
// (RZ-CFG-040).
func TestNewServesExactlyTheServedTypes(t *testing.T) {
	tab := newTable(t, Options{})
	preview := registry.NewFor(milestone.Preview())
	for _, e := range registry.New().Entries() {
		f, ok := tab.Factory(e.Type)
		switch {
		case e.Served && (!ok || f == nil):
			t.Errorf("%s is served (Planned (%s)) but has no Factory", e.Type, e.Planned)
		case !preview.Served(e.Type) && ok:
			t.Errorf("%s is not served (Planned (%s)) but has a Factory", e.Type, e.Planned)
		}
	}
	if _, ok := tab.Factory("rateLimit"); ok {
		t.Error("an unregistered spelling has a Factory")
	}
}

// TestNewComponents: the Node-wide Components, each constructed once per
// New, in foundation pack section 10 row order of their types, the order
// the supervisor starts them, each running until its context ends and
// then returning nil.
func TestNewComponents(t *testing.T) {
	tab := newTable(t, Options{})
	cs := tab.Components()
	var names []string
	for _, c := range cs {
		names = append(names, c.Name())
	}
	want := []string{
		"jwks", basic.ComponentName, geoip.ComponentName, ratelimit.TableName, quota.CacheName,
		revalidate.ComponentName, upstreamcred.ComponentName, pluginhost.ComponentName,
	}
	if !slices.Equal(names, want) {
		t.Fatalf("Components = %q, want %q", names, want)
	}
	ctx, cancel := context.WithCancel(t.Context())
	errs := make(chan error, len(cs))
	for _, c := range cs {
		go func() { errs <- c.Run(ctx) }()
	}
	cancel()
	for range cs {
		if err := <-errs; err != nil {
			t.Errorf("Run after cancel = %v, want nil", err)
		}
	}
}

// TestNewTablesShareNothing: each New constructs its own Components, so
// two tables (two processes' worth) never share Node-wide state, and each
// table's Components list is a copy.
func TestNewTablesShareNothing(t *testing.T) {
	a, b := newTable(t, Options{}), newTable(t, Options{})
	for i, c := range a.Components() {
		if c == b.Components()[i] {
			t.Errorf("component %s is shared by two tables", c.Name())
		}
	}
	cs := a.Components()
	cs[0] = nil
	if a.Components()[0] == nil {
		t.Error("Components returns the table's own slice")
	}
}

// counterLookup records the Node-wide counters New looks up.
type counterLookup struct {
	mu   sync.Mutex
	seen []string
	fail string
}

func (l *counterLookup) counter(name string, values ...string) (emit.Counter, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := name + "{" + strings.Join(values, ",") + "}"
	l.seen = append(l.seen, key)
	if key == l.fail {
		return nil, errors.New("refused")
	}
	return nopCounter{}, nil
}

// nopCounter records nothing.
type nopCounter struct{}

func (nopCounter) Add(emit.Stripe, uint64) {}

// TestNewLooksUpNodeCounters: New takes the handles of
// ruralz_auth_basic_refusals_total for each cause and of
// ruralz_cache_revalidation_drops_total for each reason from
// Options.Counter, and fails, naming the metric, when it refuses one.
func TestNewLooksUpNodeCounters(t *testing.T) {
	l := &counterLookup{}
	newTable(t, Options{Counter: l.counter})
	var want []string
	for _, c := range catalog.BasicRefusalCauses() {
		want = append(want, catalog.AuthBasicRefusalsTotal+"{"+c+"}")
	}
	for _, r := range catalog.CacheRevalidationDropReasons() {
		want = append(want, catalog.CacheRevalidationDropsTotal+"{"+r+"}")
	}
	if !slices.Equal(l.seen, want) {
		t.Errorf("looked up %q, want %q", l.seen, want)
	}
	for _, fail := range []string{want[0], want[len(want)-1]} {
		_, err := New(Options{Clock: clocktest.New(t0), Entropy: zeros{}, Counter: (&counterLookup{fail: fail}).counter})
		metric, _, _ := strings.Cut(fail, "{")
		if err == nil || !strings.Contains(err.Error(), metric) {
			t.Errorf("Counter refusing %s: New error %v, want one naming %s", fail, err, metric)
		}
	}
}

// failingReader fails every read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

// TestNewFailsWithoutThrottleKey: a throttle key that cannot be read is
// New's error; no table is returned.
func TestNewFailsWithoutThrottleKey(t *testing.T) {
	tab, err := New(Options{Clock: clocktest.New(t0), Entropy: failingReader{}})
	if err == nil || tab != nil || !strings.Contains(err.Error(), "throttle key") {
		t.Fatalf("New = %v, %v, want the throttle key error", tab, err)
	}
}

// TestNewDefaults: a zero Options builds the whole table on the real
// clock, crypto/rand and the runtime generator, with no Status or
// counters.
func TestNewDefaults(t *testing.T) {
	tab, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range []v1alpha1.PolicyType{v1alpha1.PolicyTypeAuthJWT, v1alpha1.PolicyTypeCache, v1alpha1.PolicyTypeAuthBasic} {
		if _, ok := tab.Factory(typ); !ok {
			t.Errorf("%s: no Factory", typ)
		}
	}
}

// racySource is a rand.Source whose state a concurrent call would race on.
type racySource struct{ n uint64 }

func (s *racySource) Uint64() uint64 {
	s.n++
	return s.n
}

// TestLockedSourceSerializes: the Source of Options.Rand, shared by the
// cache Factory and the revalidation workers, is called one call at a
// time whatever the Source (the race detector checks it), and draws its
// values in order.
func TestLockedSourceSerializes(t *testing.T) {
	src := &lockedSource{src: &racySource{}}
	var wg sync.WaitGroup
	const goroutines, draws = 8, 100
	for range goroutines {
		wg.Go(func() {
			for range draws {
				src.Uint64()
			}
		})
	}
	wg.Wait()
	if got := src.Uint64(); got != goroutines*draws+1 {
		t.Errorf("next value = %d, want %d", got, goroutines*draws+1)
	}
	var _ rand.Source = src
}

// degradedStatus records the degraded reasons New's Components raise.
type degradedStatus struct {
	mu sync.Mutex
	on map[catalog.Reason]bool
}

func (s *degradedStatus) SetDegraded(r catalog.Reason, _ string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.on == nil {
		s.on = map[catalog.Reason]bool{}
	}
	s.on[r] = on
}

func (*degradedStatus) SetCleartextHops(catalog.Hop, int) {}

func (s *degradedStatus) raised(r catalog.Reason) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.on[r]
}

// TestNewReadsGeoIPDatabase: New reads Options.GeoIPDatabaseFile at once,
// so the first authz.geoip Filter its table builds already places
// addresses; a file New cannot use never fails New but raises
// geoip_database_stale, and without the option every authz.geoip request
// cannot decide.
func TestNewReadsGeoIPDatabase(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "country.mmdb")
	geoiptest.Write(t, good, geoiptest.New(geoiptest.Options{}).
		Insert("81.2.69.0/24", geoiptest.Country("GB")).Insert("2001:db8::/32", geoiptest.Country("DE")))
	bad := filepath.Join(dir, "bad.mmdb")
	if err := os.WriteFile(bad, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &v1alpha1.AuthzGeoIPConfig{Allow: []v1alpha1.CountryCode{"GB"}}
	decide := func(t *testing.T, tab *filter.Registry, addr string) filter.Outcome {
		t.Helper()
		fac, ok := tab.Factory(v1alpha1.PolicyTypeAuthzGeoIP)
		if !ok {
			t.Fatal("no authz.geoip Factory")
		}
		f, err := fac.Build(t.Context(), filter.BuildEnv{Config: cfg})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.(filter.Closer).Close() }()
		x := &filtertest.Exchange{SourceV: filter.Source{IP: netip.MustParseAddr(addr)}}
		return f.Handle(t.Context(), phase.OnRequestHeaders, x).Outcome
	}
	t.Run("valid file", func(t *testing.T) {
		st := &degradedStatus{}
		tab := newTable(t, Options{GeoIPDatabaseFile: good, Status: st})
		if got := decide(t, tab, "81.2.69.142"); got != filter.Continue {
			t.Errorf("a GB client: outcome %v, want Continue", got)
		}
		if got := decide(t, tab, "2001:db8::1"); got != filter.Respond {
			t.Errorf("a DE client: outcome %v, want Respond (403)", got)
		}
		if st.raised(catalog.ReasonGeoIPDatabaseStale) {
			t.Error("geoip_database_stale raised for a valid file")
		}
	})
	t.Run("unusable file", func(t *testing.T) {
		st := &degradedStatus{}
		tab := newTable(t, Options{GeoIPDatabaseFile: bad, Status: st})
		if !st.raised(catalog.ReasonGeoIPDatabaseStale) {
			t.Error("geoip_database_stale not raised for an unusable file")
		}
		if got := decide(t, tab, "81.2.69.142"); got != filter.CannotDecide {
			t.Errorf("outcome %v without a valid database, want CannotDecide", got)
		}
	})
	t.Run("no file", func(t *testing.T) {
		if got := decide(t, newTable(t, Options{}), "81.2.69.142"); got != filter.CannotDecide {
			t.Errorf("outcome %v without the setting, want CannotDecide", got)
		}
	})
}

// publishedCount is the ratelimit.NodeCount of a Control-mode Node.
type publishedCount int64

func (n publishedCount) Count() (int64, bool) { return int64(n), true }

func (publishedCount) Changed() <-chan struct{} { return nil }

// TestNewPassesTheNodeCount: the ratelimit type's table derives its per-Node
// ceilings from Options.NodeCount and reports to Options.Status: a
// Control-mode Node without a count raises node_count_unknown, one with a
// count and a file-mode Node do not.
func TestNewPassesTheNodeCount(t *testing.T) {
	cfg := &v1alpha1.RateLimitConfig{Limits: []v1alpha1.RateLimit{{Requests: 100, Window: v1alpha1.Duration(time.Second)}}}
	for _, tc := range []struct {
		name  string
		count ratelimit.NodeCount
		want  bool
	}{
		{"file mode", nil, false},
		{"Control mode without a count", publishedCount(0), true},
		{"Control mode with a count", publishedCount(3), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &degradedStatus{}
			fac, ok := newTable(t, Options{NodeCount: tc.count, Status: st}).Factory(v1alpha1.PolicyTypeRateLimit)
			if !ok {
				t.Fatal("no ratelimit Factory")
			}
			f, err := fac.Build(t.Context(), filter.BuildEnv{Config: cfg, Scope: phase.ScopeRoute, Phases: phase.Of(phase.OnRequestHeaders)})
			if err != nil {
				t.Fatal(err)
			}
			if got := st.raised(catalog.ReasonNodeCountUnknown); got != tc.want {
				t.Errorf("node_count_unknown raised = %v, want %v", got, tc.want)
			}
			if err := f.(filter.Closer).Close(); err != nil {
				t.Fatal(err)
			}
			if st.raised(catalog.ReasonNodeCountUnknown) {
				t.Error("node_count_unknown stays raised without a ratelimit Filter")
			}
		})
	}
}

// statePlugins is an artifact source of one guest, whose
// rz_on_request_headers reads the state key "session" and continues.
type statePlugins struct{ bin []byte }

func (s statePlugins) Fetch(context.Context, string, revision.Digest) ([]byte, error) {
	return s.bin, nil
}

// TestPluginsKeepStateInTheCurrentEnvironment: a plugin Filter's State Store
// keys carry the Environment the Node has when the Filter is built, so a
// Control-mode Node's Plugins use its Environment once it enrolled, and
// none without Options.Environment.
func TestPluginsKeepStateInTheCurrentEnvironment(t *testing.T) {
	g := ht.NewGuest("state_get")
	g.Phase("rz_on_request_headers", nil, g.Call("state_get", g.Str("session"), ht.I32Const(int32(ht.Scratch)), ht.I32Const(64)), ht.Op(ht.OpDrop), ht.I32Const(0))
	bin := g.Encode()
	plugin := &v1alpha1.Plugin{
		Metadata: v1alpha1.ObjectMeta{Name: pluginName},
		Spec: v1alpha1.PluginSpec{
			Image: "registry.example/pl@" + revision.Sum(bin).String(), ABI: v1alpha1.PluginABIV1,
			Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}, Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityStateRead},
		},
	}
	config := v1alpha1.PluginConfig{}
	pol := &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: policyName}, Spec: v1alpha1.PolicySpec{Type: v1alpha1.PolicyTypePlugin, Plugin: pluginName}}
	b := hub.NewBundle([]*hub.Resource{
		{ID: hub.ID{Kind: v1alpha1.KindGateway, Name: "edge"}, Object: &v1alpha1.Gateway{Metadata: v1alpha1.ObjectMeta{Name: "edge"}}},
		{ID: hub.ID{Kind: v1alpha1.KindPlugin, Name: pluginName}, Object: plugin},
		{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: policyName}, Object: pol, Config: &config},
	})
	// read builds the Filter, runs it and returns the key it read.
	read := func(tab *filter.Registry) string {
		t.Helper()
		var key string
		store := &filtertest.Store{ReadFn: func(calls []*statestore.Call) {
			for _, c := range calls {
				c.Done, key = true, c.Plugin.Key
			}
		}}
		fac, ok := tab.Factory(v1alpha1.PolicyTypePlugin)
		if !ok {
			t.Fatal("no plugin Factory")
		}
		f, err := fac.Build(t.Context(), filter.BuildEnv{
			Policy: pol, Config: &config, Scope: phase.ScopeRoute, Phases: phase.Of(phase.OnRequestHeaders), Bundle: b,
			StateStore: store, StateStoreTimeout: 50 * time.Millisecond, Clock: clocktest.New(t0), Logger: slog.New(slog.DiscardHandler), Shared: &memo{},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.(filter.Closer).Close() }()
		budget := statestore.NewRequestBudget(time.Second, 0)
		x := &filtertest.Exchange{ID: "0123456789abcdef0123456789abcdef", RouteV: &expr.Route{Name: "orders"}, Msg: &filtertest.Message{}, StateDeadline: &budget}
		if r := f.Handle(t.Context(), phase.OnRequestHeaders, x); r.Outcome != filter.Continue {
			t.Fatalf("Handle = %+v, want Continue", r)
		}
		return key
	}
	// running returns a table whose Plugin host runs until the test ends.
	running := func(environment func() string) *filter.Registry {
		tab := newTable(t, Options{PluginSource: statePlugins{bin}, Environment: environment})
		ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
		var wg sync.WaitGroup
		for _, c := range tab.Components() {
			if c.Name() == pluginhost.ComponentName {
				wg.Go(func() { _ = c.Run(ctx) })
			}
		}
		t.Cleanup(func() { cancel(); wg.Wait() })
		return tab
	}

	environment := ""
	tab := running(func() string { return environment })
	for _, environment = range []string{"", "staging", "prod"} {
		if got, want := read(tab), "rzplg:"+environment+":1:psession"; got != want {
			t.Errorf("in the Environment %q the Plugin read %q, want %q", environment, got, want)
		}
	}
	if got, want := read(running(nil)), "rzplg::1:psession"; got != want {
		t.Errorf("without Options.Environment the Plugin read %q, want %q", got, want)
	}
}

// TestSigV4SessionsFollowTheNodeID: a web-identity Filter names its AWS STS
// session after the node.id the Node has when it is built, so a re-enrolled
// Node fetches credentials of its own under the new one, and Filters built
// under one node.id share them.
func TestSigV4SessionsFollowTheNodeID(t *testing.T) {
	nodeID := "01JAB3"
	tab := newTable(t, Options{NodeID: func() string { return nodeID }})
	var creds *upstreamcred.Registry
	for _, c := range tab.Components() {
		if r, ok := c.(*upstreamcred.Registry); ok {
			creds = r
		}
	}
	fac, ok := tab.Factory(v1alpha1.PolicyTypeAuthUpstreamSigV4)
	if creds == nil || !ok {
		t.Fatal("the table holds no credential registry or no auth.upstream-sigv4 Factory")
	}
	cfg := &v1alpha1.AuthUpstreamSigV4Config{
		Region: "eu-west-1", Service: "execute-api", Credentials: v1alpha1.SigV4CredentialsWebIdentity, RoleARN: "arn:aws:iam::123456789012:role/edge",
	}
	pol := &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: policyName}, Spec: v1alpha1.PolicySpec{Type: v1alpha1.PolicyTypeAuthUpstreamSigV4}}
	for _, step := range []struct {
		nodeID  string
		entries int
	}{
		{"01JAB3", 1},
		{"01JAB3", 1},
		{"01JAB4", 2},
	} {
		nodeID = step.nodeID
		f, err := fac.Build(t.Context(), filter.BuildEnv{Policy: pol, Config: cfg, Scope: phase.ScopeRoute, Phases: phase.Of(phase.OnUpstreamRequest), Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.(filter.Closer).Close() }()
		if got := creds.Len(); got != step.entries {
			t.Errorf("%d credentials after a Filter of node.id %s, want %d", got, step.nodeID, step.entries)
		}
	}
}
