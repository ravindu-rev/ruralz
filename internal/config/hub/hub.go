// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package hub is the validated configuration model: the typed, normalized
// resources of one rendered Bundle, the effective Filter Chain of every
// Route, and the pipeline output a Node compiles and the CLI renders. The
// hub types are the ruralz/v1alpha1 types; a resource of another apiVersion
// converts into them through internal/config/convert. This package holds
// data only; internal/config/defaults (stage G) and
// internal/config/precedence (stage I) produce it.
package hub

import (
	"cmp"
	"maps"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ID identifies a resource by kind and metadata.name.
type ID = tree.ID

// KindOrder is the canonical order: Gateway, Upstream, Plugin, Policy,
// Consumer, AIProvider, AIModel, Route; unknown kinds sort last.
func KindOrder(k v1alpha1.Kind) int {
	i := slices.Index([]v1alpha1.Kind{
		v1alpha1.KindGateway, v1alpha1.KindUpstream, v1alpha1.KindPlugin,
		v1alpha1.KindPolicy, v1alpha1.KindConsumer, v1alpha1.KindAIProvider, v1alpha1.KindAIModel,
		v1alpha1.KindRoute,
	}, k)
	if i < 0 {
		return 99
	}
	return i
}

// CatalogOrder is the display order of the kind catalog: Gateway, Route,
// Upstream, Policy, Plugin, Consumer, AIProvider, AIModel.
func CatalogOrder(k v1alpha1.Kind) int {
	i := slices.Index([]v1alpha1.Kind{
		v1alpha1.KindGateway, v1alpha1.KindRoute, v1alpha1.KindUpstream,
		v1alpha1.KindPolicy, v1alpha1.KindPlugin, v1alpha1.KindConsumer, v1alpha1.KindAIProvider,
		v1alpha1.KindAIModel,
	}, k)
	if i < 0 {
		return 99
	}
	return i
}

// Source records where a resource came from; it is outside the digest.
type Source struct {
	// File is the base (or overlay-added) file, slash-separated; "" for
	// canonical content.
	File string
	// APIVersion is the apiVersion the resource was authored in.
	APIVersion string
	// Start is the document start.
	Start diag.Location
}

// Resource is one validated resource.
type Resource struct {
	ID
	// Labels are metadata.labels.
	Labels map[string]string
	// Annotations are metadata.annotations minus ruralz.io/conversion-data.
	Annotations map[string]string
	// Tree is the normalized envelope after stage G: defaults materialized
	// (StyleDefaulted), scalars and lists normalized, positions kept. The
	// canonical encoder and the diff engine read it.
	Tree *tree.Node
	// Object is the typed hub view: *v1alpha1.Gateway, *v1alpha1.Route,
	// *v1alpha1.Upstream, *v1alpha1.Policy, *v1alpha1.Consumer, and so on.
	Object any
	// Config is the typed Policy config (such as *v1alpha1.RateLimitConfig)
	// for a Policy; nil otherwise.
	Config any
	// Source is where it came from.
	Source Source
}

// Object returns r's typed view when it has type *T.
func Object[T any](r *Resource) (*T, bool) {
	if r == nil {
		return nil, false
	}
	t, ok := r.Object.(*T)
	return t, ok
}

// Bundle is the set of validated resources, sorted in canonical order
// (KindOrder, then name bytewise). It is immutable after NewBundle.
type Bundle struct {
	resources []*Resource
	byID      map[ID]*Resource
	// pinned holds the values of pinned content at hand (WithPinned).
	pinned map[PinnedKey]*pinnedValue
}

// NewBundle sorts rs and indexes them; a duplicate identity keeps the first.
func NewBundle(rs []*Resource) *Bundle {
	out := slices.Clone(rs)
	slices.SortStableFunc(out, func(a, b *Resource) int {
		return cmp.Or(cmp.Compare(KindOrder(a.Kind), KindOrder(b.Kind)), cmp.Compare(a.Name, b.Name))
	})
	b := &Bundle{byID: make(map[ID]*Resource, len(out))}
	for _, r := range out {
		if _, dup := b.byID[r.ID]; !dup {
			b.byID[r.ID] = r
			b.resources = append(b.resources, r)
		}
	}
	return b
}

// With returns a Bundle that holds rs in the place of b's resources of the same
// identities; every other resource and the values of pinned content stay. b is
// not changed.
func (b *Bundle) With(rs ...*Resource) *Bundle {
	given := make(map[ID]*Resource, len(rs))
	for _, r := range rs {
		given[r.ID] = r
	}
	out := *b
	out.resources, out.byID = slices.Clone(b.resources), maps.Clone(b.byID)
	for i, old := range out.resources {
		if r, ok := given[old.ID]; ok {
			out.resources[i], out.byID[r.ID] = r, r
		}
	}
	return &out
}

// Resources returns every resource in canonical order.
func (b *Bundle) Resources() []*Resource { return b.resources }

// Get returns the resource with id.
func (b *Bundle) Get(id ID) (*Resource, bool) {
	r, ok := b.byID[id]
	return r, ok
}

// Gateway returns the Gateway, or nil.
func (b *Bundle) Gateway() *v1alpha1.Gateway {
	for _, r := range b.resources {
		if g, ok := Object[v1alpha1.Gateway](r); ok {
			return g
		}
	}
	return nil
}

// Route returns the named Route.
func (b *Bundle) Route(name string) (*v1alpha1.Route, bool) {
	return typed[v1alpha1.Route](b, v1alpha1.KindRoute, name)
}

// Upstream returns the named Upstream.
func (b *Bundle) Upstream(name string) (*v1alpha1.Upstream, bool) {
	return typed[v1alpha1.Upstream](b, v1alpha1.KindUpstream, name)
}

// Policy returns the named Policy.
func (b *Bundle) Policy(name string) (*v1alpha1.Policy, bool) {
	return typed[v1alpha1.Policy](b, v1alpha1.KindPolicy, name)
}

// Consumer returns the named Consumer.
func (b *Bundle) Consumer(name string) (*v1alpha1.Consumer, bool) {
	return typed[v1alpha1.Consumer](b, v1alpha1.KindConsumer, name)
}

// Plugin returns the named Plugin.
func (b *Bundle) Plugin(name string) (*v1alpha1.Plugin, bool) {
	return typed[v1alpha1.Plugin](b, v1alpha1.KindPlugin, name)
}

// Routes returns every Route in name order.
func (b *Bundle) Routes() []*v1alpha1.Route { return all[v1alpha1.Route](b, v1alpha1.KindRoute) }

// Policies returns every Policy in name order.
func (b *Bundle) Policies() []*v1alpha1.Policy { return all[v1alpha1.Policy](b, v1alpha1.KindPolicy) }

// Consumers returns every Consumer in name order.
func (b *Bundle) Consumers() []*v1alpha1.Consumer {
	return all[v1alpha1.Consumer](b, v1alpha1.KindConsumer)
}

func typed[T any](b *Bundle, k v1alpha1.Kind, name string) (*T, bool) {
	r, ok := b.byID[ID{Kind: k, Name: name}]
	if !ok {
		return nil, false
	}
	return Object[T](r)
}

func all[T any](b *Bundle, k v1alpha1.Kind) []*T {
	var out []*T
	for _, r := range b.resources {
		if r.Kind == k {
			if t, ok := Object[T](r); ok {
				out = append(out, t)
			}
		}
	}
	return out
}

// Entry is one Policy in an effective chain.
type Entry struct {
	// Policy is the Policy metadata.name.
	Policy string
	// Type is spec.type.
	Type v1alpha1.PolicyType
	// Class is the Filter class (registry, or filterClass for plugin).
	Class phase.Class
	// Slot is the effective slot.
	Slot string
	// Scope is the attachment scope.
	Scope phase.Scope
	// Position is the zero-based index in that scope's spec.policies.
	Position int
	// FailureMode is the materialized failureMode.
	FailureMode v1alpha1.FailureMode
	// Overridable is the materialized spec.overridable.
	Overridable bool
	// Replaces names the Gateway Policy a Route Policy replaced, or "".
	Replaces string
	// Phases are the Phases the Policy runs in at this attachment.
	Phases phase.Set
	// Ref is the position of the attaching PolicyRef.
	Ref diag.Location
}

// FirstPhase returns the earliest Phase the entry runs in.
func (e Entry) FirstPhase() phase.Phase {
	p, _ := e.Phases.First()
	return p
}

// RemovalReason says why a Policy left a Route's chain.
type RemovalReason uint8

// Removal reasons.
const (
	// Replaced by a Route Policy in the same slot.
	Replaced RemovalReason = iota + 1
	// Excluded by spec.excludePolicies.
	Excluded
	// NotServed is a Policy of a type that reads one protocol, on a Route
	// that does not serve it: it never joined the chain.
	NotServed
	// SignedIn is the Policy by which the devices of a Route with match.topic
	// sign in when they connect, so that no message runs it once more.
	SignedIn
)

// Removed is a Policy absent from a Route's chain.
type Removed struct {
	// Policy is the removed Policy.
	Policy string
	// Slot is its slot.
	Slot string
	// By is the replacing Route Policy, or "" for any other reason.
	By string
	// Protocol is the one protocol whose requests a NotServed Policy
	// reads, or "" for any other reason.
	Protocol v1alpha1.UpstreamProtocol
	// Reason says why.
	Reason RemovalReason
	// Own is set for a Policy that the Route itself attaches, which only one
	// SignedIn can be; any other is the Gateway's.
	Own bool
}

// Leg is the upstream-leg chain of one Upstream a Route reaches.
type Leg struct {
	// Upstream is the Upstream name.
	Upstream string
	// Phases holds, per Phase, the Policies in execution order.
	Phases [phase.Count][]Entry
}

// Chain is the effective Filter Chain of one Route. Each Phase holds its
// Policies in execution order: class, scope, position; reversed for
// response Phases; request order for onLog. The data plane builds its
// per-Phase arrays from this value, so render --effective and runtime
// order cannot diverge.
type Chain struct {
	// Route is the Route name.
	Route string
	// Client holds the client-leg Phases.
	Client [phase.Count][]Entry
	// Legs are the upstream legs in first-appearance order.
	Legs []Leg
	// Removed lists the Policies that left the chain or never joined it: the
	// Gateway's, replaced, then excluded, then not served, then signed in, and
	// last the Route's own signed in one.
	Removed []Removed
}

// Leg returns the leg of upstream.
func (c *Chain) Leg(upstream string) (*Leg, bool) {
	for i := range c.Legs {
		if c.Legs[i].Upstream == upstream {
			return &c.Legs[i], true
		}
	}
	return nil, false
}

// SecretUse is one secretRef found at an x-ruralz-secret position.
type SecretUse struct {
	// Ref is the reference.
	Ref v1alpha1.SecretRef
	// Kind selects the Node's check.
	Kind secret.Kind
	// Resource and Path locate the field.
	Resource diag.ResourceID
	// Path is the key-aware path.
	Path diag.Path
	// Loc is the secretRef's source position; zero when unknown, such as
	// canonical re-entry.
	Loc diag.Location
	// Destination is where the Node transmits the resolved value
	// (secret-to-destination binding):
	// DestinationLocal for verification material that never leaves the
	// Node (TLS keys, CA bundles, CRLs, Consumer API keys, signing keys),
	// else the remote origin "https://host:port" (an OAuth2 clientSecret
	// or subjectToken: its tokenUrl; an AIProvider's apiKey or sigv4
	// sessionToken: its base URL), DestinationUpstreamPrefix and the
	// Upstreams an auth.upstream-sigv4 sessionToken is sent to,
	// DestinationBrokersPrefix and the brokers a password or a token of
	// messaging.credentials is sent to, or "state-store" (stateStore.url,
	// self-describing). One Ref used with two destinations is RZ-CFG-041
	// at stage H.
	Destination string
}

// DestinationLocal marks a secret that is never transmitted.
const DestinationLocal = "local"

// DestinationUpstreamPrefix starts the destination of an
// auth.upstream-sigv4 sessionToken: "upstream:" and the names of the
// Upstreams the Policy signs for, sorted and joined by commas.
const DestinationUpstreamPrefix = "upstream:"

// DestinationBrokersPrefix starts the destination of what signs a Node in to
// brokers, a password or a token of messaging.credentials: "brokers:" and the
// addresses of the Endpoints of its Upstream, sorted and joined by commas, so
// that the Upstreams of one broker cluster can share a secret.
const DestinationBrokersPrefix = "brokers:"

// DestinationStateStore is the destination of stateStore.url and
// stateStore.cache.url: the State Store the URL itself names, which the
// dialer alone connects to.
const DestinationStateStore = "state-store"

// PolicyCheck is the offline check of one Policy type's config. It runs at
// stage H in every binary on a Policy resource whose Config is decoded,
// and reports findings with RZ-CFG codes at key-aware paths under
// spec.config; loc maps such a path to its source location (the resource
// start when unknown). It never resolves secrets, compiles CEL (stage J
// does) or opens a connection. The checks of auth.upstream-sigv4 and
// auth.upstream-oauth2 also run on an AIProvider with credentials.sigv4 or
// credentials.oauth2 and on an Upstream with messaging.credentials.sigv4 or
// messaging.credentials.oauth2, which share their fields, and report at paths
// under spec.credentials and spec.messaging.credentials there.
type PolicyCheck func(r *Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic))

// ConfigSchemas compiles the JSON Schema documents that stage H reads beside
// the Policy that holds them: a Plugin configSchema, of which it refuses one no
// Node compiles and to which it holds the config of each plugin Policy
// (RZ-CFG-021), and a body schema that inputSchemaFrom of an ai.mcp tool merges
// with the captures of a path (RZ-CFG-005). Each binary passes
// internal/filter/builtin/checks.ConfigSchemas(), which compiles under the
// rules of validation.json-schema's schemas, so internal/config never
// imports internal/filter. Implementations are safe for concurrent use.
type ConfigSchemas interface {
	// Compile compiles doc, a body schema, or a configSchema whose marked
	// fields configschema.Waive set to true. It returns nil and the issues,
	// at JSON Pointers into doc, when doc does not compile.
	Compile(doc map[string]any) (ConfigSchema, []SchemaIssue)
}

// ConfigSchema is a compiled JSON Schema document, safe for concurrent use.
type ConfigSchema interface {
	// Validate validates v, a decoded config with json.Number numbers. On
	// failure it returns the JSON Pointer, into the compiled document, of
	// the keyword of the first failing leaf, "" for the root.
	Validate(v any) (keywordLocation string, ok bool)
	// Obstacle returns the JSON Pointer of a keyword that keeps the document,
	// whose root describes objects, from taking the members names as further
	// required properties: one that would judge them as members of what the
	// document describes, or a reference that would ask for them elsewhere too.
	// found is false when there is none.
	Obstacle(names []string) (keywordLocation string, found bool)
}

// SchemaIssue is one reason a document does not compile.
type SchemaIssue struct {
	// Pointer is the RFC 6901 JSON Pointer of the offending location in
	// the document; "" is the document itself.
	Pointer string
	// Message is one line of operator-facing text.
	Message string
}

// Checks maps a Policy type to its offline check; a type without one is
// absent. Each binary passes internal/filter/builtin/checks.Table() to the
// pipeline, so internal/config never imports internal/filter.
type Checks map[v1alpha1.PolicyType]PolicyCheck

// CELUse is one CEL expression at its site.
type CELUse struct {
	// Site is the place refined by the attachment.
	Site expr.Site
	// Expr is the source text.
	Expr string
	// Resource and Path locate the field.
	Resource diag.ResourceID
	// Path is the key-aware path.
	Path diag.Path
	// Loc is the scalar's source position.
	Loc diag.Location
}

// Validated is the output of the configuration pipeline for one
// Environment: what a Node compiles into a snapshot and what the CLI
// renders, builds and diffs.
type Validated struct {
	// Bundle holds the resources.
	Bundle *Bundle
	// Chains holds the effective chain of every Route, by Route name.
	Chains map[string]*Chain
	// Revision is the canonical content and its digest.
	Revision revision.Revision
	// Level is the lowest schema level of the hub's apiVersion that serves
	// every field and value the content writes and every variable that its
	// expressions read: a Node that serves less refuses it (RZ-CFG-024).
	Level int
	// Secrets lists every secretRef use.
	Secrets []SecretUse
	// CEL lists every expression with its site.
	CEL []CELUse
	// Engines holds the compiled engine of each authz.opa and authz.cedar
	// Policy some effective chain runs, by Policy name: from its inline
	// policies at stage J, and from its policy artifact at the online
	// stage. A Node compiles a bundle's engine at activation instead.
	Engines map[string]*CompiledEngine
	// PinnedFiles holds the content of every file the Bundle pins, once per
	// digest and in order of the digests: what travels beside the Revision.
	// A run that reads no pinned content (pinned.Unread) leaves it empty.
	PinnedFiles []PinnedFile
	// ImageBytes holds the size of the content of every image the Bundle
	// pins, by its PinnedName, once the online stage has fetched it.
	ImageBytes map[string]int64
}
