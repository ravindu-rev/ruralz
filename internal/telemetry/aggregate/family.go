// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// role is how a family's label sets are keyed and admitted.
type role uint8

const (
	// roleNode families carry enumeration labels only: one group per
	// family, created with the registry, never folded.
	roleNode role = iota + 1
	// roleListener families are keyed by listener; admitted first, never
	// folded.
	roleListener
	// roleRoute, roleUpstream, rolePolicy and rolePlugin families are
	// keyed by a resource name and fold into _overflow.
	roleRoute
	roleUpstream
	rolePolicy
	rolePlugin
	// roleAIModel and roleAIProvider families are keyed by an AIModel, or by
	// an AIProvider or a model of one, and fold like those.
	roleAIModel
	roleAIProvider
)

// layout is the shape of one group's label sets.
type layout uint8

const (
	// layoutValues: the mixed-radix product of the enumeration labels.
	layoutValues layout = iota + 1
	// layoutStatus: five status classes behind one StatusCounter handle.
	layoutStatus
	// layoutListenerRequests: protocol x status_class x origin behind one
	// ListenerRequests handle.
	layoutListenerRequests
	// layoutAttempts: five status classes with error="none" plus the other
	// errors with status_class="5xx".
	layoutAttempts
	// layoutResultCode: the first result value without a code, the second
	// result value with lazily created code label sets.
	layoutResultCode
	// layoutCode: code label sets only, created on first record: every
	// registered code of a Node-wide family, the codes a Plugin call can
	// fail with of a Policy family.
	layoutCode
	// layoutEvents: the label sets of the event names a Policy's guest
	// gives, at most guestEventNames, each created by its first record;
	// the _overflow group holds one, named _overflow too.
	layoutEvents
	// layoutRevisionInfo: ruralz_config_revision_info (at most two series).
	layoutRevisionInfo
	// layoutInfo: an info gauge of one series whose labels are free
	// values, such as ruralz_control_config_info{digest}, set by SetInfo.
	layoutInfo
	// layoutComputed: values computed at collection (runtime metrics,
	// folded label sets, series counts).
	layoutComputed
	// layoutNamed: label sets that come and go with the resource their
	// first label names, recorded through Named.
	layoutNamed
	// layoutMoney: one label set that adds up an amount of money, whose
	// currency is its last label.
	layoutMoney
)

// Label names the aggregates treat specially.
const (
	labelPhase       = "phase"
	labelListener    = "listener"
	labelProtocol    = "protocol"
	labelStatusClass = "status_class"
	labelError       = "error"
	labelCode        = "code"
	labelResult      = "result"
	labelRevision    = "revision"
	labelRole        = "role"
	labelInstrument  = "instrument"
	labelState       = "state"
	labelName        = "name"
	labelCurrency    = "currency"
)

// Resource labels by admission class.
const (
	labelRoute    = "route"
	labelUpstream = "upstream"
	labelPolicy   = "policy"
	labelPlugin   = "plugin"
	labelAIModel  = "aimodel"
	labelProvider = "provider"
	labelModel    = "model"
	labelTier     = "tier"
	labelFrom     = "from"
	labelTo       = "to"
	labelTool     = "tool"
)

// labelSep separates the values of the labels in a key; no label value
// holds it.
const labelSep = "\x00"

// Reserved resource label values. Resource names are DNS labels, so
// values starting with "_" never collide with them.
const (
	// Overflow is the label value folded label sets record into.
	Overflow = "_overflow"
	// Unmatched is the route label value of requests no Route matched.
	Unmatched = "_unmatched"
)

// Policy types whose Policies record type-specific families. The strings
// are pkg/config/v1alpha1 PolicyType values (checked by a test); this
// package may not import the configuration types.
const (
	typeAuthPrefix     = "auth."
	typeAuthzPrefix    = "authz."
	typeUpstreamPrefix = "auth.upstream-"
	typeAuthJWT        = "auth.jwt"
	typeRateLimit      = "ratelimit"
	typeQuota          = "quota"
	typeCache          = "cache"
	typePlugin         = "plugin"
	typeTokenBudget    = "ai.token-budget"
	typeGuardrail      = "ai.guardrail"
	typeMCP            = "ai.mcp"
)

// Phase indexes the aggregates need (phase.Phase values; checked by a test).
const (
	phaseOnRequestBody     = 1
	phaseOnUpstreamRequest = 3 // the last Phase that can short-circuit
	phaseOnResponse        = 6
	phaseOnLog             = 7
	phaseOnChunk           = 8
)

// Histogram word layout: 13 bucket counts, +Inf, the integer sum and one
// padding word, 128 bytes per label set and stripe.
const (
	numBounds  = 13
	numBuckets = numBounds + 1
	sumWord    = numBuckets
	histWords  = 16
	// histSeries is the series count of one histogram label set: 13
	// buckets, +Inf, _sum and _count.
	histSeries = 16
)

// numClasses is the number of status classes (1xx to 5xx).
const numClasses = 5

// family is one catalog family with its registry state.
type family struct {
	idx    int
	cat    catalog.Family
	role   role
	layout layout
	hist   bool
	gauge  bool
	// optional is set for a gauge whose label sets are exported only while they have a
	// value (emit.OptionalGauge).
	optional bool
	// labels are the labels a group's label sets have in common, which lead
	// the family's: those that name the listener or the resources they
	// belong to, one of keyLabels. A Node-wide family has none.
	labels []string
	// folded is the key of the _overflow group: _overflow for each of labels.
	folded string
	// phase is the phase label's enumeration when the family is keyed by
	// Phase as well as by resource.
	phase []string
	// enums are the enumeration labels of the group layout (layoutValues,
	// layoutStatus, layoutListenerRequests), in catalog order.
	enums []catalog.Label
	// n is the number of fixed label sets per group.
	n int
	// kinds are the label sets that a listener of each kind has of a listener
	// family, and byKind says that they differ.
	kinds  [numListenerKinds]listenerSets
	byKind bool
	bounds *histBounds
	// result is the result enumeration of layoutResultCode families.
	result []string

	// overflowStriped and unmatchedStriped are fixed by New: whether the
	// family's _overflow and _unmatched groups are striped.
	overflowStriped  bool
	unmatchedStriped bool

	// Registry state, guarded by Registry.mu.
	groups map[groupKey]*group
	fixed  []*group
	// overflow are the _overflow groups by the key overflowKey returns.
	overflow  map[groupKey]*group
	unmatched *group
	sorted    []*group
	dirty     bool
	// hidden marks a leader-only family outside a leadership term, which
	// exports nothing (guarded by Registry.mu).
	hidden bool
	// named are the label sets of a layoutNamed family by their joined
	// values, read passes them at each collection instead, and dropped
	// reports that one was refused and logged (guarded by Registry.mu).
	named         map[string]*namedSet
	read          GaugeReader
	dropped       bool
	activeFolded  int
	ceilingFolded int
}

// foldable reports whether the family's label sets can fold.
func (f *family) foldable() bool {
	switch f.role {
	case roleRoute, roleUpstream, rolePolicy, rolePlugin, roleAIModel, roleAIProvider:
		return true
	case roleNode, roleListener:
	}
	return false
}

// perMirror reports whether the label sets of a Route family belong to its
// mirrors, one per emit.Shape.Mirrors.
func (f *family) perMirror() bool {
	return f.role == roleRoute && len(f.labels) > 1 && f.labels[1] == labelUpstream
}

// perCall reports whether the label sets of a Route family belong to the
// provider calls it makes, for its AIModels and its Policies.
func (f *family) perCall() bool {
	return f.role == roleRoute && len(f.labels) > 1 && f.labels[1] == labelAIModel
}

// perTool reports whether the label sets of a Policy family belong to its tools,
// one per emit.PolicyShape.Tools.
func (f *family) perTool() bool {
	return f.role == rolePolicy && len(f.labels) > 1 && f.labels[1] == labelTool
}

// perCredential reports whether the label sets of an AIProvider family belong
// to the token or the credentials that the Node fetches for the AIProvider,
// not to one of its models.
func (f *family) perCredential() bool {
	return f.role == roleAIProvider && len(f.labels) == 1
}

// overflowKey returns the key of the _overflow group that the label sets of
// key fold into. Every label they have in common reads _overflow, except the
// currency of an amount of money: two currencies have no sum.
func (f *family) overflowKey(key groupKey) groupKey {
	out := groupKey{res: f.folded, phase: key.phase}
	if f.layout == layoutMoney {
		out.res = strings.TrimSuffix(f.folded, Overflow) + key.res[strings.LastIndex(key.res, labelSep)+1:]
	}
	return out
}

// overflowKeys returns the keys of the _overflow groups the family can fold
// into: one for each Phase of a per-Phase family, for each of currencies of
// an amount of money, and one for any other family.
func (f *family) overflowKeys(currencies []string) []groupKey {
	if f.layout != layoutMoney {
		phases := f.overflowPhases()
		out := make([]groupKey, len(phases))
		for i, ph := range phases {
			out[i] = groupKey{res: f.folded, phase: ph}
		}
		return out
	}
	out := make([]groupKey, len(currencies))
	for i, c := range currencies {
		out[i] = f.overflowKey(groupKey{res: c, phase: -1})
	}
	return out
}

// seriesPerSet is the series count of one label set: 16 for a
// histogram, else 1.
func (f *family) seriesPerSet() int {
	if f.hist {
		return histSeries
	}
	return 1
}

// errCatalog reports a catalog family this package cannot aggregate.
var errCatalog = errors.New("aggregate: unsupported catalog family")

// specialLayouts are the families whose layout is not the enumeration
// product.
func specialLayout(name string) (layout, bool) {
	switch name {
	case catalog.HTTPRequestsTotal, catalog.FilterShortCircuitsTotal:
		return layoutStatus, true
	case catalog.HTTPListenerRequestsTotal:
		return layoutListenerRequests, true
	case catalog.UpstreamAttemptsTotal:
		return layoutAttempts, true
	case catalog.AuthDecisionsTotal, catalog.ConfigActivationsTotal:
		return layoutResultCode, true
	case catalog.HTTPNodeResponsesTotal, catalog.PluginFailuresTotal:
		return layoutCode, true
	case catalog.PluginGuestEventsTotal:
		return layoutEvents, true
	case catalog.AICostTotal:
		return layoutMoney, true
	case catalog.ConfigRevisionInfo:
		return layoutRevisionInfo, true
	case catalog.ControlConfigInfo:
		return layoutInfo, true
	case catalog.RuntimeGoroutines, catalog.RuntimeHeapBytes, catalog.RuntimeGCCyclesTotal,
		catalog.RuntimeGCCPUSecondsTotal, catalog.RuntimeAllocationsTotal,
		catalog.TelemetryFoldedLabelSets, catalog.TelemetrySeries:
		return layoutComputed, true
	default:
		return 0, false
	}
}

// isOptional reports whether a gauge has a series only while somebody knows its value.
func isOptional(name string) bool { return name == catalog.IngressLagMessages }

// keyLabels returns the lists of labels that the families of a role can
// start with, the longest first: what the label sets of a group have in
// common.
func keyLabels(r role) [][]string {
	switch r {
	case roleListener:
		return [][]string{{labelListener}}
	case roleRoute:
		return [][]string{
			{labelRoute, labelAIModel, labelProvider, labelModel, labelTier, labelCurrency},
			{labelRoute, labelAIModel, labelProvider, labelModel},
			{labelRoute, labelUpstream},
			{labelRoute},
		}
	case roleUpstream:
		return [][]string{{labelUpstream}}
	case rolePolicy:
		return [][]string{{labelPolicy, labelTool}, {labelPolicy}}
	case rolePlugin:
		return [][]string{{labelPlugin}}
	case roleAIModel:
		return [][]string{{labelAIModel, labelProvider, labelModel}, {labelAIModel, labelFrom, labelTo}}
	case roleAIProvider:
		return [][]string{{labelProvider, labelModel}, {labelProvider}}
	case roleNode:
	}
	return nil
}

// setKeyLabels sets the labels of the family: the first list of keyLabels
// that it starts with. Such a label takes names, never an enumeration.
func (f *family) setKeyLabels() error {
	var names []string
	for _, l := range f.cat.Labels {
		if l.Values != nil || l.Code {
			break
		}
		names = append(names, l.Name)
	}
	lists := keyLabels(f.role)
	for _, l := range lists {
		if len(l) <= len(names) && slices.Equal(names[:len(l)], l) {
			f.labels = l
			f.folded = strings.Repeat(Overflow+labelSep, len(l)-1) + Overflow
			return nil
		}
	}
	if len(lists) > 0 {
		return fmt.Errorf("%w: %s starts with the labels %q, want one of %q", errCatalog, f.cat.Name, names, lists)
	}
	return nil
}

// newFamily classifies one catalog family.
func newFamily(idx int, c catalog.Family) (*family, error) {
	f := &family{
		idx:      idx,
		cat:      c,
		hist:     c.Kind == catalog.Histogram,
		gauge:    c.Kind == catalog.Gauge,
		optional: isOptional(c.Name),
		groups:   make(map[groupKey]*group),
		overflow: make(map[groupKey]*group),
	}
	switch c.Class {
	case catalog.ClassRoute:
		f.role = roleRoute
	case catalog.ClassUpstream:
		f.role = roleUpstream
	case catalog.ClassPolicy:
		f.role = rolePolicy
	case catalog.ClassPlugin:
		f.role = rolePlugin
	case catalog.ClassAIModel:
		f.role = roleAIModel
	case catalog.ClassAIProvider:
		f.role = roleAIProvider
	case catalog.ClassListener:
		f.role = roleNode
		if len(c.Labels) > 0 && c.Labels[0].Name == labelListener {
			f.role = roleListener
		}
	case catalog.ClassNamed:
		f.role, f.layout = roleNode, layoutNamed
	default:
		return nil, fmt.Errorf("%w: %s has admission class %d", errCatalog, c.Name, c.Class)
	}
	if err := f.setKeyLabels(); err != nil {
		return nil, err
	}
	if f.hist {
		b, err := newHistBounds(c.Bounds)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.Name, err)
		}
		f.bounds = b
	}
	if f.layout == layoutNamed {
		return f, f.checkNamed()
	}
	special, isSpecial := specialLayout(c.Name)
	for _, l := range c.Labels[len(f.labels):] {
		switch {
		case l.Name == labelPhase && f.role == rolePolicy:
			f.phase = l.Values
		case l.Code, l.Values == nil:
			if !isSpecial {
				return nil, fmt.Errorf("%w: %s label %q is not an enumeration", errCatalog, c.Name, l.Name)
			}
		default:
			f.enums = append(f.enums, l)
		}
	}
	f.n = 1
	for _, l := range f.enums {
		f.n *= len(l.Values)
	}
	f.layout = layoutValues
	if isSpecial {
		f.layout = special
	}
	if err := f.checkLayout(); err != nil {
		return nil, err
	}
	if f.role == roleListener {
		for k := range numListenerKinds {
			f.kinds[k] = f.listenerSets(k)
			f.byKind = f.byKind || f.kinds[k].lacks != nil
		}
	}
	return f, nil
}

// listenerKind tells the listeners of a Shape apart by the label sets that they
// have.
type listenerKind int8

const (
	// requestListener is an http or https listener.
	requestListener listenerKind = iota
	// deviceListener is an mqtt or mqtts listener (emit.Shape.DeviceListeners).
	deviceListener
	// kafkaSource, natsSource and mqttSource are event sources
	// (emit.Shape.EventSources), by the protocol of their messages.
	kafkaSource
	natsSource
	mqttSource
	numListenerKinds
)

// sourceKind returns the kind of an event source whose messages have protocol, an
// index of emit, and false for a protocol that no broker speaks.
func sourceKind(protocol int) (listenerKind, bool) {
	switch protocol {
	case emit.ProtoKafka:
		return kafkaSource, true
	case emit.ProtoNATS:
		return natsSource, true
	case emit.ProtoMQTT:
		return mqttSource, true
	default:
		return requestListener, false
	}
}

// isSource reports whether k is an event source.
func (k listenerKind) isSource() bool { return k == kafkaSource || k == natsSource || k == mqttSource }

// results returns how a message may end that comes in at a listener of kind k, some of
// catalog.IngressResults.
func (k listenerKind) results() []string {
	switch {
	case k == deviceListener:
		return catalog.DeviceResults()
	case k.isSource():
		return catalog.EventSourceResults()
	default:
		return nil
	}
}

// messages returns the protocol value of the messages that a listener of kind k
// takes, "" for one that takes requests.
func (k listenerKind) messages() string {
	switch k {
	case deviceListener, mqttSource:
		return catalog.ProtocolMQTT
	case kafkaSource:
		return catalog.ProtocolKafka
	case natsSource:
		return catalog.ProtocolNATS
	default:
		return ""
	}
}

// listenerSets are the label sets that a listener has of a family: n of them.
// lacks marks the others, nil where it has all.
type listenerSets struct {
	n     int
	lacks []bool
}

// listenerSets returns the label sets that a listener of kind k has of f.
func (f *family) listenerSets(k listenerKind) listenerSets {
	s := listenerSets{n: f.n}
	for i := range f.n {
		if k.has(f, i) {
			continue
		}
		if s.lacks == nil {
			s.lacks = make([]bool, f.n)
		}
		s.lacks[i] = true
		s.n--
	}
	return s
}

// has reports whether a listener of kind k has label set i of family f. What
// devices do is that of a device listener alone, the messages that wait or stop their
// source are those of an event source, and that has no connections of clients. What takes
// messages has the protocol of these, and every other listener has those of no message.
// The messages of devices do not end as those of an event source do.
func (k listenerKind) has(f *family, i int) bool {
	switch f.cat.Name {
	case catalog.MQTTConnections, catalog.MQTTConnectsTotal, catalog.MQTTDisconnectsTotal:
		return k == deviceListener
	case catalog.IngressLagMessages, catalog.IngressHoldsTotal, catalog.IngressHeldMessages, catalog.IngressPausedPartitions, catalog.IngressHoldExpiriesTotal:
		if !k.isSource() {
			return false
		}
	case catalog.ListenerOpenConnections, catalog.ListenerConnectionsTotal, catalog.ListenerTLSHandshakeDurationSeconds:
		if k.isSource() {
			return false
		}
	}
	for e, v := range f.labelValues(i) {
		switch f.enums[e].Name {
		case labelProtocol:
			if message := v == catalog.ProtocolMQTT || v == catalog.ProtocolKafka || v == catalog.ProtocolNATS; message && v != k.messages() || !message && k != requestListener {
				return false
			}
		case labelResult:
			if f.cat.Name == catalog.IngressMessagesTotal && !slices.Contains(k.results(), v) {
				return false
			}
		}
	}
	return true
}

// checkLayout verifies the label shapes the special layouts rely on.
func (f *family) checkLayout() error {
	names := make([]string, 0, len(f.enums))
	for _, l := range f.enums {
		names = append(names, l.Name)
	}
	bad := func(want string) error {
		return fmt.Errorf("%w: %s enumeration labels %v, want %s", errCatalog, f.cat.Name, names, want)
	}
	switch f.layout {
	case layoutStatus:
		if len(f.enums) != 1 || f.enums[0].Name != labelStatusClass || f.n != numClasses {
			return bad("[status_class]")
		}
	case layoutListenerRequests:
		if f.n != emit.NumRequestProtocols*numClasses*emit.NumOrigins || len(f.enums) != 3 || f.enums[1].Name != labelStatusClass {
			return bad("[protocol status_class origin]")
		}
	case layoutAttempts:
		if len(f.enums) != 2 || f.enums[0].Name != labelStatusClass || f.enums[1].Name != labelError {
			return bad("[status_class error]")
		}
	case layoutResultCode:
		if len(f.enums) != 1 || f.enums[0].Name != labelResult || len(f.enums[0].Values) != 2 {
			return bad("[result] with two values")
		}
		f.result = f.enums[0].Values
		f.enums = nil
		f.n = 1
	case layoutCode:
		if len(f.enums) != 0 {
			return bad("[]")
		}
		f.n = 0
	case layoutEvents:
		if len(f.enums) != 0 || f.role != rolePolicy || len(f.cat.Labels) != 2 || f.cat.Labels[1].Name != labelName {
			return bad("[] on a Policy family with the label name")
		}
		f.n = 0
	case layoutInfo:
		if !f.gauge || len(f.enums) != 0 || len(f.cat.Labels) == 0 {
			return bad("[] on a gauge with free labels")
		}
		f.n = 0
	case layoutMoney:
		if f.hist || f.gauge || len(f.enums) != 0 || len(f.labels) == 0 || f.labels[len(f.labels)-1] != labelCurrency {
			return bad("[] on a counter that ends with the label currency")
		}
	case layoutRevisionInfo, layoutComputed, layoutNamed:
		f.n = 0
	case layoutValues:
	}
	return nil
}

// labelValues returns the enumeration values of layout index i.
func (f *family) labelValues(i int) []string {
	out := make([]string, len(f.enums))
	for k := len(f.enums) - 1; k >= 0; k-- {
		vs := f.enums[k].Values
		out[k] = vs[i%len(vs)]
		i /= len(vs)
	}
	return out
}

// index returns the layout index of values, or false when a value is not
// in its enumeration.
func (f *family) index(values []string) (int, bool) {
	if len(values) != len(f.enums) {
		return 0, false
	}
	i := 0
	for k, v := range values {
		vs := f.enums[k].Values
		j := slices.Index(vs, v)
		if j < 0 {
			return 0, false
		}
		i = i*len(vs) + j
	}
	return i, true
}

// policyApplies reports whether the Policy p records family f.
func policyApplies(f *family, p emit.PolicyShape) bool {
	typ := p.Type
	switch f.cat.Name {
	case catalog.FilterDurationSeconds, catalog.FilterShortCircuitsTotal, catalog.FilterFailuresTotal:
		return true
	case catalog.AuthDecisionsTotal:
		// Every auth- and authz-class decision; the upstream-auth
		// class records no decisions.
		return (strings.HasPrefix(typ, typeAuthPrefix) && !strings.HasPrefix(typ, typeUpstreamPrefix)) ||
			strings.HasPrefix(typ, typeAuthzPrefix)
	case catalog.AuthJWKSAgeSeconds:
		return typ == typeAuthJWT
	case catalog.AuthUpstreamTokenAgeSeconds, catalog.AuthUpstreamRefreshFailuresTotal:
		return p.Fetches
	case catalog.RateLimitDecisionsTotal, catalog.RateLimitBucketEvictionsTotal:
		return typ == typeRateLimit
	case catalog.QuotaDecisionsTotal:
		return typ == typeQuota
	case catalog.CacheStoreSkippedTotal:
		return typ == typeCache
	case catalog.AIBudgetDecisionsTotal:
		return typ == typeTokenBudget
	case catalog.AIGuardrailDecisionsTotal:
		return typ == typeGuardrail
	case catalog.AIMCPMessagesTotal, catalog.AIMCPRPCErrorsTotal, catalog.AIMCPToolDurationSeconds, catalog.AIMCPToolErrorsTotal:
		return typ == typeMCP
	case catalog.PluginCallDurationSeconds, catalog.PluginCallOverheadSeconds, catalog.PluginPoolWaitSeconds,
		catalog.PluginFailuresTotal, catalog.PluginPoolInstances, catalog.PluginGuestEventsTotal, catalog.PluginGuestLogsTotal:
		return typ == typePlugin
	default:
		return false
	}
}

// overflowPhases returns the Phases the family's _overflow groups cover:
// {-1} without a phase label, else every Phase phaseApplies admits.
func (f *family) overflowPhases() []int8 {
	if f.phase == nil {
		return []int8{-1}
	}
	out := make([]int8, 0, len(f.phase))
	for i := range f.phase {
		if phaseApplies(f, i) {
			out = append(out, int8(i))
		}
	}
	return out
}

// hasUnmatched reports whether the family records requests no Route
// matched (route="_unmatched"): the Route request counter and duration
// histogram, never what only some Routes record.
func (f *family) hasUnmatched() bool {
	return f.cat.Name == catalog.HTTPRequestsTotal || f.cat.Name == catalog.HTTPRequestDurationSeconds
}

// hotSets is the number of label sets in a group's striped block: the
// status classes of error="none" for attempts (the error series stay
// unsharded), the allow set of a result-code family (codes are
// unsharded), every fixed label set otherwise.
func (f *family) hotSets() int {
	if f.layout == layoutAttempts {
		return numClasses
	}
	return f.n
}

// phaseApplies reports whether a per-Phase Policy family has a label set
// for Phase p.
func phaseApplies(f *family, p int) bool {
	switch f.cat.Name {
	case catalog.FilterShortCircuitsTotal:
		// Only request-side Phases can short-circuit (phase.CanShortCircuit).
		return p <= phaseOnUpstreamRequest
	case catalog.FilterFailuresTotal:
		// onLog is read-only; failureMode never applies there.
		return p != phaseOnLog
	case catalog.AIGuardrailDecisionsTotal:
		// The Phases that see a prompt or an answer
		// (docs/architecture/06-ai-llm-gateway.md "Guardrail hooks").
		return p == phaseOnRequestBody || p == phaseOnResponse || p == phaseOnChunk
	default:
		return true
	}
}
