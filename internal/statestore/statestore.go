// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package statestore is the driver-neutral State Store contract
// (docs/architecture/11-scalability-and-distributed-state.md, foundation
// pack section 8.7): typed operations, the Store every stateful Filter
// calls, the per-request deadline, the five RZ-STS failures and the
// post-commit queue interface. Drivers live in internal/statestore/memory
// and internal/statestore/redis (the only rueidis importer); the Manager
// that owns them across Hot Reloads lives in internal/statestore/manager.
package statestore

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// DriverKind selects the implementation (pack section 7: memory and redis).
type DriverKind uint8

// Drivers.
const (
	DriverMemory DriverKind = iota + 1
	DriverRedis
)

// Topology is the redis deployment shape.
type Topology uint8

// Topologies: one endpoint that follows the primary, a Redis Cluster seed
// list, or a Redis Sentinel seed list naming a master set.
const (
	TopologyStandalone Topology = iota + 1
	TopologyCluster
	TopologySentinel
)

// Role says which connection of a Gateway a driver serves.
type Role uint8

// Roles: the main State Store and the optional Response Cache connection,
// stateStore.cache (docs/architecture/11-scalability-and-distributed-state.md
// "Distributed caches").
const (
	RoleMain Role = iota + 1
	RoleCache
)

// Source records where the configuration came from.
type Source uint8

// Sources.
const (
	SourceGateway  Source = iota + 1 // Gateway spec.stateStore
	SourceEnv                        // RURALZ_STATE_STORE_URL
	SourceFallback                   // neither: memory, state_store_memory_fallback
)

// DefaultTimeout applies when Gateway spec.stateStore.timeout is unset.
const DefaultTimeout = 50 * time.Millisecond

// Config is the resolved configuration of one driver. URL is a resolved
// secret: never logged, rendered or put in an error.
type Config struct {
	Role     Role
	Driver   DriverKind
	Topology Topology
	URL      string
	// TLS is the connection's TLS block: Gateway spec.stateStore.tls for
	// the main connection, spec.stateStore.cache.tls for the cache; nil
	// without it.
	TLS *TLS
	// Zones is the connection's zone map: Gateway spec.stateStore.zones
	// for the main connection, spec.stateStore.cache.zones for the cache;
	// nil without entries. It is not part of a driver's identity: a Hot
	// Reload that changes only the zone map keeps the driver
	// (ZoneSetter).
	Zones Zones
	// Nodes is Gateway spec.stateStore.nodes, how many Nodes share the State
	// Store and that of cache; 0 without it, for the fallback URL and for
	// the memory driver, also where the cache connection beside it has the
	// number. Like the zone map it is not part of a driver's identity
	// (NodeSetter).
	Nodes          int64
	DefaultTimeout time.Duration
	Source         Source
}

// Zones maps the server hosts of one redis connection, each in the
// canonical form of netaddr.CanonicalHost, to their failure zones, names
// of 1 to 63 characters from [a-z0-9-]
// (docs/architecture/02-configuration-model.md "Gateway"). The State
// client looks up the host of the server each call went to (the
// standalone endpoint, the cluster shard's primary in the slot map or the
// primary the sentinels name) and compares its zone with the Node's
// (Deps.Zone, RURALZ_ZONE) to label the call's duration (ZoneLabel). A
// Zones value is never modified once built.
type Zones map[string]string

// ZoneLabel returns the zone label index of
// ruralz_state_call_duration_seconds (the emit.StateZone* constants) of a
// call from a Node in zone node to a server in zone server: same when they
// are equal, cross when they differ, and unknown when either is empty,
// which is a Node without RURALZ_ZONE or a server whose host has no entry
// in its connection's zone map
// (docs/architecture/11-scalability-and-distributed-state.md "State client
// and RZ-STS error codes").
func ZoneLabel(node, server string) int {
	switch {
	case node == "" || server == "":
		return emit.StateZoneUnknown
	case node == server:
		return emit.StateZoneSame
	default:
		return emit.StateZoneCross
	}
}

// ZoneSetter is a Driver whose calls carry the zone label (the redis
// driver). A Hot Reload keeps a driver whose connection's driver,
// topology, URL and TLS block references are unchanged, and a changed zone
// map labels its calls from the swap on: the Manager hands such a driver
// the newer Revision's zone map of its connection at the first call
// through the newer snapshot. The memory driver has no server zones
// (stateStore.zones beside driver memory is RZ-CFG-005) and does not
// implement it.
type ZoneSetter interface {
	// SetZones replaces the zone map later calls are labeled by. It is
	// safe for concurrent use with calls.
	SetZones(z Zones)
}

// NodeSetter is a Driver whose shards every Node of a Cluster writes to (the
// redis driver), so each Node takes only its part of the bytes the caches
// may write: it divides them by the published Node count (Deps.NodeCount)
// and, without one, by Config.Nodes. A Hot Reload that changes only
// stateStore.nodes keeps the driver, and the Manager hands it the newer
// number when it hands it the zone map (ZoneSetter). A memory store has one
// writer, its own Node, so the memory driver does not implement it: beside it
// stateStore.nodes counts for the cache connection alone, and is RZ-CFG-005
// without one.
type NodeSetter interface {
	// SetNodes replaces Config.Nodes, 0 for none. It is safe for
	// concurrent use with calls.
	SetNodes(n int64)
}

// TLS is the client TLS setting of one redis connection, Gateway
// spec.stateStore.tls or spec.stateStore.cache.tls: references converted
// by secret.RefOf, each nil when unset, and the Revision's resolved
// values. A driver builds its TLS
// configuration from them at Open and follows their rotations, which reach
// new connections only.
type TLS struct {
	CACertificate     *secret.Ref
	ClientCertificate *secret.Ref
	ClientKey         *secret.Ref
	// Secrets holds the resolved values; nil fails Open.
	Secrets secret.Store
}

// Digest is the SHA-256 of a key value (config.key result).
type Digest [sha256.Size]byte

// DigestOf hashes s.
func DigestOf(s string) Digest { return sha256.Sum256([]byte(s)) }

// OpKind is one operation; String returns the ruralz_state_* op label.
type OpKind uint8

// Operations: those of ratelimit, quota and cache, then the Plugin
// operations (a guest's state_get and state_incr on its rzplg: keys), then
// those of ai.token-budget, the reservation and its settlement, then those
// of ai.semantic-cache, the lookup and the store.
const (
	OpGCRA OpKind = iota + 1
	OpQuota
	OpCacheGet
	OpCacheSet
	OpCacheInvalidate
	OpRefund
	OpPluginGet
	OpPluginIncr
	OpBudget
	OpSettle
	OpSemanticGet
	OpSemanticSet
)

// String returns the op label.
func (o OpKind) String() string {
	switch o {
	case OpGCRA:
		return "gcra"
	case OpQuota:
		return "quota"
	case OpCacheGet:
		return "cache_get"
	case OpCacheSet:
		return "cache_set"
	case OpCacheInvalidate:
		return "cache_invalidate"
	case OpRefund:
		return "refund"
	case OpPluginGet:
		return "plugin_get"
	case OpPluginIncr:
		return "plugin_incr"
	case OpBudget:
		return "budget"
	case OpSettle:
		return "settle"
	case OpSemanticGet:
		return "semantic_get"
	case OpSemanticSet:
		return "semantic_set"
	default:
		return ""
	}
}

// Label returns the op's index in emit.StateMetrics (the emit.StateOp*
// constants, catalog.Ops order), or -1 for an unknown op. OpKind values
// are not label indexes: catalog.Ops places script_multi and pipeline
// before cache_set.
func (o OpKind) Label() int {
	switch o {
	case OpGCRA:
		return emit.StateOpGCRA
	case OpQuota:
		return emit.StateOpQuota
	case OpCacheGet:
		return emit.StateOpCacheGet
	case OpCacheSet:
		return emit.StateOpCacheSet
	case OpCacheInvalidate:
		return emit.StateOpCacheInvalidate
	case OpRefund:
		return emit.StateOpRefund
	case OpPluginGet:
		return emit.StateOpPluginGet
	case OpPluginIncr:
		return emit.StateOpPluginIncr
	case OpBudget:
		return emit.StateOpBudget
	case OpSettle:
		return emit.StateOpSettle
	case OpSemanticGet:
		return emit.StateOpSemanticGet
	case OpSemanticSet:
		return emit.StateOpSemanticSet
	default:
		return -1
	}
}

// WriteLabel returns the index of a post-commit write in
// emit.StateMetrics.WritesDropped (catalog.WriteKinds order), or -1 for an
// op that is not a post-commit write.
func (o OpKind) WriteLabel() int {
	switch o {
	case OpRefund:
		return emit.WriteRefund
	case OpCacheSet:
		return emit.WriteCacheSet
	case OpCacheInvalidate:
		return emit.WriteCacheInvalidate
	case OpPluginIncr:
		return emit.WritePluginIncr
	case OpSettle:
		return emit.WriteSettle
	case OpSemanticSet:
		return emit.WriteSemanticSet
	default:
		return -1
	}
}

// RoundTrip labels one round trip: a single op, script_multi or pipeline.
type RoundTrip uint8

// Round trip labels beyond single ops.
const (
	TripSingle RoundTrip = iota
	TripScriptMulti
	TripPipeline
)

// Label returns the op label index of a round trip: script_multi, pipeline,
// or single's own label for TripSingle.
func (t RoundTrip) Label(single OpKind) int {
	switch t {
	case TripScriptMulti:
		return emit.StateOpScriptMulti
	case TripPipeline:
		return emit.StateOpPipeline
	default:
		return single.Label()
	}
}

// Result is the ruralz_state_calls_total result label; its values are the
// emit.StateResult* indexes.
type Result uint8

// Results.
const (
	ResultOK      Result = emit.StateResultOK
	ResultError   Result = emit.StateResultError
	ResultTimeout Result = emit.StateResultTimeout
	ResultSkipped Result = emit.StateResultSkipped
)

// GCRALimit is one ratelimit limits[] entry; tau = Burst*Window/Requests.
type GCRALimit struct {
	Requests int64
	Window   time.Duration
	// Burst is used as given: tau = Burst × Window / Requests, so 0 means
	// no burst tolerance (after the first admission, one per emission
	// interval T). Drivers never default it. The ratelimit Filter sets
	// Burst = Requests when config.limits[].burst is unset; v1alpha1 Burst
	// is *int64 with no schema default.
	Burst int64
}

// Cost returns the units a GCRA or Quota call charges and a Refund
// returns: c, or 1 for 0; ok is false for a negative c, which drivers
// answer with RZ-STS-002.
func Cost(c int64) (cost int64, ok bool) {
	switch {
	case c < 0:
		return 0, false
	case c == 0:
		return 1, true
	default:
		return c, true
	}
}

// GCRAOutcome is one limit's state after the decision.
type GCRAOutcome struct {
	Remaining  int64
	ResetAfter time.Duration
}

// GCRA is one ratelimit Policy's call: every limit in one script, all or
// nothing, with the server's clock.
type GCRA struct {
	Policy string
	Digest Digest
	Limits []GCRALimit
	// Cost is the request's config.cost, the emission intervals the call
	// charges every limit: a limit conforms when TAT - now is at most
	// τ - (Cost - 1) × T, so all Cost units would conform, and an allow
	// advances each TAT by Cost × T. 0 counts as 1; a negative Cost is an
	// error reply (RZ-STS-002).
	Cost int64
	// Out is caller-provided with len(Limits).
	Out []GCRAOutcome

	Allowed    bool
	Denied     int // index of the limit setting RetryAfter; -1 when allowed
	RetryAfter time.Duration
	ServerNow  time.Time
}

// Quota reserves Cost units of one Consumer quota window: the fixed,
// epoch-aligned Window, or the UTC calendar month when Month is set
// (docs/architecture/09-traffic-management-and-resilience.md "Quotas").
// The server's clock picks the window from the Node's two candidates
// (QuotaCandidates).
type Quota struct {
	Name   string
	Window time.Duration
	// Month counts the UTC calendar month instead of Window, which is
	// then ignored.
	Month bool
	Limit int64
	// Cost is the units the call reserves: a window whose count plus Cost
	// is at most Limit admits it and reserves all of them, otherwise it
	// denies it and reserves nothing. 0 counts as 1; a negative Cost is
	// an error reply (RZ-STS-002).
	Cost   int64
	Digest Digest

	Allowed     bool
	WindowStart time.Time
	// WindowEnd is when the charged window closes.
	WindowEnd time.Time
	// Used is the window's count after the decision: Cost included on an
	// admission, as found on a denial.
	Used int64
	// RetryAfter is the time to WindowEnd on a denial, 0 otherwise.
	RetryAfter time.Duration
	ServerNow  time.Time
}

// QuotaWindow is one Quota window, [Start, End) in Unix milliseconds.
type QuotaWindow struct{ Start, End int64 }

// QuotaWindowOf returns the window holding ms: the epoch-aligned window of
// length w, or with month the UTC calendar month, which starts at 00:00 UTC
// on its first day. w is at least 1 ms unless month is set.
func QuotaWindowOf(ms int64, w time.Duration, month bool) QuotaWindow {
	if month {
		t := time.UnixMilli(ms).UTC()
		start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
		return QuotaWindow{Start: start.UnixMilli(), End: start.AddDate(0, 1, 0).UnixMilli()}
	}
	wm := w.Milliseconds()
	start := ms / wm * wm
	if ms%wm < 0 {
		start -= wm
	}
	return QuotaWindow{Start: start, End: start + wm}
}

// QuotaCandidates returns the windows a Node offers a Quota call for its
// clock reading nodeMs: its own window A and the nearer neighbor B, the
// window before A when nodeMs lies in A's first half (2 × (nodeMs -
// A.Start) < A.End - A.Start), else the one after. The server charges the
// candidate holding its own clock, so Node clock skew up to half a window,
// half the shorter month for a calendar month, does not matter.
func QuotaCandidates(nodeMs int64, w time.Duration, month bool) (a, b QuotaWindow) {
	a = QuotaWindowOf(nodeMs, w, month)
	if 2*(nodeMs-a.Start) < a.End-a.Start {
		return a, QuotaWindowOf(a.Start-1, w, month)
	}
	return a, QuotaWindowOf(a.End, w, month)
}

// CacheKey locates a Response Cache partition: SHA-256 of the URI and of
// the partition value.
type CacheKey struct{ URI, Partition Digest }

// Token is a Response Cache generation token
// (docs/architecture/11-scalability-and-distributed-state.md "Response
// Cache layout"): 128 random bits the Node draws for each creation and
// each bump of a URI's generation key, which holds them as 32 lowercase
// hex characters. Every entry records the token it was written under, and
// a lookup hits only while the generation key holds it, so an entry never
// outlives an invalidation, an eviction or an expiry of its key. A counter
// or a time could repeat once the key is gone; 128 random bits do not. The
// Node never draws the zero Token, which therefore means "none".
type Token [16]byte

// IsZero reports the zero Token.
func (t Token) IsZero() bool { return t == Token{} }

// CacheLookup is the pipelined lookup of one variant: a GET of the URI's
// generation key, an HMGET of the partition's names n, the variant's store
// time t:<V> and its entry e:<V>, and TIME on the partition's shard; read
// only, so it never runs a script.
type CacheLookup struct {
	Key     CacheKey
	Variant Digest
	// SkipToken leaves the generation key unread: the Node's hot-entry
	// layer holds its token, read within the last second, in Token and
	// HasToken, which the driver keeps.
	SkipToken bool

	// HasToken reports that the generation key exists and Token is the
	// token it holds.
	Token    Token
	HasToken bool
	// Partition reports that the partition exists (it holds n), and Names
	// is n: the Vary names the partition was stored under, "" without
	// Vary.
	Partition bool
	Names     string
	// Found reports the variant's entry. Entry is opaque and MAC-verified,
	// with a key its time t:<V> too (Deps.MACKey); valid until the Call is
	// reused.
	Found bool
	Entry []byte
	// Resident is how long the variant has been stored, on the State
	// Store's clock: the partition shard's TIME minus t:<V>, never
	// negative, so Node clock skew never changes an age.
	Resident time.Duration
}

// PluginState is one Plugin State Store operation on a guest key
// (docs/architecture/05-wasm-plugin-system.md "Host Function rules", State
// Store): OpPluginGet reads the key's value; OpPluginIncr adds Delta to
// the key's integer, which takes TTL as its expiry when it has none, so a
// key the increment creates expires TTL after it, and returns the new
// value. Guests write only through increments, so values are decimal
// integers of at most 20 bytes.
type PluginState struct {
	// Key is the full rzplg: key (pluginhost.StateKey).
	Key string
	// Delta and TTL are an increment's.
	Delta int64
	TTL   time.Duration

	// Found and Value are a read's result; N is an increment's new value.
	Found bool
	Value []byte
	N     int64
}

// Call is one Policy's blocking operation and outcome; callers own it.
// Exactly one operation field is used, selected by Kind.
type Call struct {
	Kind    OpKind
	Timeout time.Duration
	GCRA    GCRA
	Quota   Quota
	Lookup  CacheLookup
	// Plugin is the operation of OpPluginGet (a Read call) and
	// OpPluginIncr (a Consume call).
	Plugin PluginState
	// Budget is the reservation of OpBudget (a Consume call).
	Budget Budget
	// Semantic is the Semantic Cache lookup of OpSemanticGet (a Read call).
	Semantic *SemanticLookup

	// Done is true when the store decided (false after an earlier deny).
	Done bool
	// Err is nil when the store answered, else one of the sentinels.
	Err *Error
	// Elapsed is the round-trip time; 0 when not attempted or memory.
	Elapsed time.Duration
	// Batch is the index of the call whose span records a shared round
	// trip, or -1.
	Batch int
	// Trip labels the round trip.
	Trip RoundTrip
}

// Refund returns a reservation's units to the window it charged, never
// taking the count below 0 and never creating a key.
type Refund struct {
	Name   string
	Window time.Duration
	// Month names a UTC calendar month window, as Quota.Month does.
	Month       bool
	WindowStart time.Time
	// Units is the reserved Cost to return; 0 counts as 1, and a negative
	// Units is an error reply (RZ-STS-002).
	Units  int64
	Digest Digest
}

// CacheStore stores one variant under the partition's fill lease, in two
// steps, each one script: the generation step on the generation key's
// shard, then, only when it applied, the partition step on the partition's
// shard. The generation step checks that the URI's generation key still
// holds Generation and refreshes its 26 h TTL, or, with Create, creates
// the key holding Generation (SET NX) and fails when a key appeared
// meanwhile; the partition step takes the 1 s fill lease (SET NX PX) and
// writes only under it. The two keys hash to different Redis Cluster slots,
// so one script cannot hold both; since an entry hits only while the
// generation key holds the token it records, an invalidation between the
// steps leaves the new entry unservable, never stale. Applied reports that
// both steps applied.
type CacheStore struct {
	Key     CacheKey
	Names   string
	Variant Digest
	// Generation is the token the entry is written under: the one the
	// store's lookup read, or, with Create, a fresh one.
	Generation Token
	// Create reports that the store's lookup found no generation key: the
	// generation step creates it holding Generation.
	Create bool
	TTL    time.Duration
	Entry  []byte
	// Received is when the response arrived, on the Node clock: the
	// partition step records t:<V> as its script's TIME minus the time the
	// write waited since then, which the driver passes. With a MAC key the
	// entry's tag covers Received itself.
	Received time.Time
	// Token is the fill lease holder's value.
	Token uint64
}

// LeaseMode selects a revalidation lease operation.
type LeaseMode uint8

// Lease modes.
const (
	LeaseTake LeaseMode = iota + 1
	LeaseRefresh
	LeaseEndStale
)

// CacheLease takes, uses or ends the partition's revalidation lease.
// LeaseRefresh and LeaseEndStale act only while the lease holds Token and
// the URI's generation key holds Generation, the token the entry was
// written under, and neither releases the lease, which expires after its
// 5 s. Like a store, each runs a generation step (a check, which a refresh
// follows with the key's 26 h TTL) on the generation key's shard, then,
// only when it applied, the lease step on the partition's shard.
type CacheLease struct {
	// Key is the partition the lease guards.
	Key CacheKey
	// Variant is the variant LeaseRefresh rewrites and LeaseEndStale
	// deletes; LeaseTake ignores it.
	Variant Digest
	// Mode selects the operation.
	Mode LeaseMode
	// Token identifies the holder: LeaseTake stores it, and LeaseRefresh
	// and LeaseEndStale act only while the lease still holds it.
	Token uint64
	// Generation is the token the variant's entry was written under;
	// LeaseTake ignores it.
	Generation Token
	// Entry is the variant's new entry, LeaseRefresh only: the stored
	// response freshened by a 304, or a full response that replaces it.
	Entry []byte
	// TTL applies only to LeaseRefresh, where it extends the partition as
	// CacheStore.TTL does (the larger of the remaining TTL and the entry
	// TTL, capped at 25 h). LeaseTake ignores it, because the revalidation
	// lease is fixed at 5 s (SET NX PX 5000); LeaseEndStale ignores it
	// too.
	TTL time.Duration
	// Received is when the 304 or the full response arrived, on the Node
	// clock, LeaseRefresh only: t:<V> becomes the script's TIME minus the
	// time the write waited since then.
	Received time.Time
}

// Write is one post-commit write.
type Write struct {
	Kind OpKind // OpRefund, OpSettle, OpCacheSet, OpCacheInvalidate, OpPluginIncr, OpSemanticSet
	// Timeout is the effective stateStoreTimeout of the Policy that
	// enqueued the write (the per-request RequestBudget does not apply).
	// The enqueuing Filter sets it from BuildEnv.StateStoreTimeout: quota
	// refunds, Token Budget settlements, cache stores and invalidations,
	// revalidation lease writes, Semantic Cache stores.
	// Zero means the write is not attempted, and drivers answer it with
	// ErrNotAttempted, RZ-STS-004. The post-commit queue passes it
	// unchanged.
	Timeout time.Duration
	Refund  Refund
	// Cache is the store of an OpCacheSet, and Lease the lease operation of
	// one instead. A write with neither fails with RZ-STS-002.
	Cache      *CacheStore
	Lease      *CacheLease
	Invalidate Digest // URI digest for OpCacheInvalidate
	// Plugin is the onLog state_incr of a Plugin (OpPluginIncr); its
	// result is discarded.
	Plugin PluginState
	// Settle is the settlement of OpSettle. Applied is false when no
	// reservation waited for it: one settled already, never made or expired.
	Settle *Settlement
	// Semantic is the store of OpSemanticSet. Applied is true when the entry
	// was stored; the store's Outcome says why it was not.
	Semantic *SemanticStore
	// Bump is the fresh token OpCacheInvalidate sets the URI's generation
	// key to (SET with the 26 h TTL), so no entry written under an earlier
	// token hits again.
	Bump Token

	Err     *Error
	Applied bool
}

// ReceiptDelay returns how long a write has waited since its response
// arrived at received, on the Node clock now: the delay a store, refresh
// or replacement passes so its script records t:<V> as its TIME minus it.
// A zero received, or a clock that went back, is no delay.
func ReceiptDelay(received, now time.Time) time.Duration {
	if received.IsZero() {
		return 0
	}
	return max(now.Sub(received), 0)
}

// WriteClass is a post-commit queue class.
type WriteClass uint8

// Queue classes in writer turn order.
const (
	ClassSettle WriteClass = iota + 1 // Quota refunds and Token Budget settlements
	ClassInvalidate
	ClassStore
	ClassPlugin   // Plugin onLog writes: a sub-queue that never displaces settlement
	ClassSemantic // Semantic Cache stores: a sub-queue with a writer of its own
)

// Enqueuer is the bounded post-commit queue. Enqueue never blocks and
// never allocates on the drop path; false means dropped and counted.
type Enqueuer interface {
	Enqueue(class WriteClass, w *Write) bool
}

// Capability is a command set a Policy may need (RZ-STS-005).
type Capability uint8

// Capabilities.
const (
	CapScripts Capability = 1 << iota
	CapVectorSets
	CapValkeySearch
)

// Store is what Filters use. Implementations are safe for concurrent use
// and never block beyond the computed timeouts.
type Store interface {
	// Consume runs, as one round trip, the longest prefix of calls whose
	// keys share a hash slot (one script; script_multi when longer than
	// one), in order, stopping at the first deny. It returns how many calls
	// it took (at least 1); calls after a deny stay !Done.
	Consume(ctx context.Context, rb *RequestBudget, calls []*Call) int
	// Read runs independent read-only calls as one pipelined batch. A
	// Semantic Cache lookup among them is a round trip of its own on a
	// dedicated connection, after the batch's.
	Read(ctx context.Context, rb *RequestBudget, calls []*Call)
	// Write sends one batch of writes off the request path: a post-commit
	// queue writer's batch, or a Response Cache revalidation worker's lease
	// take, refresh or end-stale write, which needs its answer within the
	// lease and so never queues.
	Write(ctx context.Context, batch []*Write)
	// AdmitStoreBytes applies the Response Cache memory rules to key's shard.
	AdmitStoreBytes(key CacheKey, n int) bool
	// Supports reports whether the deployment offers c. Scripts count as
	// offered until a shard refuses them, and vector search only once every
	// shard was found to offer it, which may be later than the first answers.
	Supports(c Capability) bool
	// RoundTrips is false for memory: its time stays gateway-added.
	RoundTrips() bool
}

// Status feeds degraded reasons and the cleartext gauge.
type Status struct {
	BreakerNotClosed bool
	// EvictionPolicy reports maxmemory-policy noeviction. Yes: every
	// shard's latest INFO memory reading reports noeviction. No: any shard
	// reports another policy; state_store_eviction_policy is raised while
	// a ratelimit or quota Policy uses this store. Unknown: no shard
	// reports another policy, but some reading lacks the field or has not
	// arrived; no reason is raised and the driver logs one WARN. The
	// precedence is No, then Unknown, then Yes. The memory driver reports
	// Yes.
	EvictionPolicy Tristate
	// CacheEvictionPolicy reports a maxmemory-policy a Response Cache
	// connection tolerates, noeviction or volatile-ttl
	// (docs/architecture/09-traffic-management-and-resilience.md "Response
	// caching"): Yes when every shard's latest reading reports one of them,
	// No when any shard reports another policy, and Unknown otherwise, with
	// EvictionPolicy's precedence; state_store_eviction_policy is raised
	// while a cache Policy uses a store reporting No. The memory driver
	// reports Yes.
	CacheEvictionPolicy Tristate
	// SemanticSearch reports whether the deployment offers the vector
	// commands of the Semantic Cache
	// (docs/architecture/11-scalability-and-distributed-state.md "Semantic
	// Cache layout"): Yes when every shard was found to, No when any shard
	// was found not to, and Unknown otherwise; semantic_cache_unsupported is
	// raised while a snapshot uses the Semantic Cache of a store reporting
	// No. The memory driver, which searches by itself, reports Yes. A driver
	// that SetSemantic gave no index has not looked and reports Unknown.
	SemanticSearch  Tristate
	Cleartext       bool
	Unauthenticated bool
}

// Tristate is yes, no or unknown.
type Tristate uint8

// Tristate values.
const (
	Unknown Tristate = iota
	Yes
	No
)

// Driver is a live Store with a lifecycle, owned by the Manager.
type Driver interface {
	Store
	Status() Status
	Close(ctx context.Context) error
}

// Failure classifies an unanswered call.
type Failure uint8

// Failures.
const (
	FailTimeout      Failure = iota + 1 // RZ-STS-001, result timeout
	FailError                           // RZ-STS-002, result error
	FailBreakerOpen                     // RZ-STS-003, result skipped
	FailNotAttempted                    // RZ-STS-004, result skipped
	FailUnsupported                     // RZ-STS-005, result skipped
)

// Error is a State Store failure; the five sentinels are the only values,
// so failures never allocate. Causes are logged, never shown to clients.
type Error struct{ failure Failure }

// Sentinel failures.
var (
	ErrTimeout      = &Error{FailTimeout}
	ErrFailed       = &Error{FailError}
	ErrBreakerOpen  = &Error{FailBreakerOpen}
	ErrNotAttempted = &Error{FailNotAttempted}
	ErrUnsupported  = &Error{FailUnsupported}
)

// Error returns the code and meaning.
func (e *Error) Error() string { return e.Code() + ": state store call failed" }

// Failure returns the classification.
func (e *Error) Failure() Failure { return e.failure }

// Code returns RZ-STS-001 to RZ-STS-005.
func (e *Error) Code() string {
	switch e.failure {
	case FailTimeout:
		return "RZ-STS-001"
	case FailError:
		return "RZ-STS-002"
	case FailBreakerOpen:
		return "RZ-STS-003"
	case FailNotAttempted:
		return "RZ-STS-004"
	default:
		return "RZ-STS-005"
	}
}

// Result returns the metric result label.
func (e *Error) Result() Result {
	switch e.failure {
	case FailTimeout:
		return ResultTimeout
	case FailError:
		return ResultError
	default:
		return ResultSkipped
	}
}

// RequestBudget is pack 8.7 rule 2's per-request deadline: how long one
// request may wait for the State Store before commit, in all, which is the
// Route's largest stateStoreTimeout. A driver spends the time of each round
// trip on it (Spend), so the budget holds what the request waited for the
// State Store and nothing else: a body that arrives slowly, or the declared
// remote call of a Policy (pack 8.7 rule 6), between two calls costs the
// second one none of its time. Policies of one request run sequentially, so
// it needs no lock. It also carries the request's metric stripe, which
// drivers use for emit.StateMetrics, and the clock that leaves its round
// trips out of what the gateway adds (Measure). The zero value means no State
// Store Policy.
type RequestBudget struct {
	max    time.Duration
	spent  time.Duration
	stripe emit.Stripe
	// clock marks each round trip, and begun is when the one on its way
	// began, zero while there is none.
	clock emit.Excluder
	begun time.Time
}

// NewRequestBudget returns a budget of routeMax (compile-time RouteMax)
// for a request recorded on stripe s.
func NewRequestBudget(routeMax time.Duration, s emit.Stripe) RequestBudget {
	return RequestBudget{max: routeMax, stripe: s}
}

// Stripe returns the request's metric stripe.
func (b *RequestBudget) Stripe() emit.Stripe { return b.stripe }

// CallTimeout returns min(policy, budget left, ctx deadline left) for a
// call at now; ok is false when nothing is left (RZ-STS-004).
func (b *RequestBudget) CallTimeout(ctx context.Context, now time.Time, policy time.Duration) (time.Duration, bool) {
	t := min(policy, b.max-b.spent)
	if d, ok := ctx.Deadline(); ok {
		t = min(t, d.Sub(now))
	}
	return t, t > 0
}

// Measure has clock mark each round trip of the request, whose time is none
// that the gateway adds (docs/architecture/10-observability.md
// "Gateway-added time").
func (b *RequestBudget) Measure(clock emit.Excluder) { b.clock = clock }

// Begin says that a round trip began at now, for the clock of the request. The
// driver that makes the round trip calls it once and then Spend, which ends it;
// a driver without round trips calls neither.
func (b *RequestBudget) Begin(now time.Time) {
	if b.clock != nil {
		b.clock.Enter(now)
		b.begun = now
	}
}

// Spend takes waited, the time one round trip took or the timeout it ran
// into, from the budget, and ends the round trip that Begin began. The driver
// that made the round trip calls it once; round trips that ran at the same
// time spend the longest of them.
func (b *RequestBudget) Spend(waited time.Duration) {
	waited = max(waited, 0)
	b.spent += waited
	if !b.begun.IsZero() {
		b.clock.Leave(b.begun.Add(waited))
		b.begun = time.Time{}
	}
}

// RouteMax returns the largest effective stateStoreTimeout of the Route's
// State Store Policies: ratelimit, quota, ai.token-budget, cache,
// ai.semantic-cache, and plugin with a Plugin that holds state.read or
// state.write.
func RouteMax(timeouts []time.Duration) time.Duration {
	var m time.Duration
	for _, t := range timeouts {
		m = max(m, t)
	}
	return m
}

// Limits are the fixed bounds (OQ-scalability-and-distributed-state-4 (a));
// only tests override them.
type Limits struct {
	InFlight                       int
	PipelinedPerShard              int
	DedicatedPerShard              int
	BreakerWindow                  time.Duration
	BreakerMinCalls                int
	BreakerFailureRatio            float64
	BreakerConnectFailures         int
	BreakerOpenMin, BreakerOpenMax time.Duration
	BreakerCloseAfter              int
	ReconnectBase, ReconnectCap    time.Duration
	ConnectsPerSecond              int
	ShardsRefresh                  time.Duration
	MemoryPollSlow, MemoryPollFast time.Duration
	// SemanticTimeout is how long a dedicated connection waits for a vector
	// command before the driver closes it. A caller waits no longer than its
	// own timeout.
	SemanticTimeout time.Duration
	// SemanticPartitionEntries, SemanticPrincipalEntries and
	// SemanticPrincipalBytes are the caps the store script enforces, and
	// SemanticTrim is how many expired entries one store removes
	// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache", Storage).
	SemanticPartitionEntries, SemanticPrincipalEntries int64
	SemanticPrincipalBytes                             int64
	SemanticTrim                                       int
}

// DefaultLimits returns the target values of the scalability document.
func DefaultLimits() Limits {
	return Limits{
		InFlight: 8192, PipelinedPerShard: 2, DedicatedPerShard: 8,
		BreakerWindow: 5 * time.Second, BreakerMinCalls: 20, BreakerFailureRatio: 0.5, BreakerConnectFailures: 5,
		BreakerOpenMin: time.Second, BreakerOpenMax: 3 * time.Second, BreakerCloseAfter: 3,
		ReconnectBase: 100 * time.Millisecond, ReconnectCap: 5 * time.Second, ConnectsPerSecond: 4,
		ShardsRefresh: 10 * time.Second, MemoryPollSlow: 10 * time.Second, MemoryPollFast: time.Second,
		SemanticTimeout: time.Second, SemanticPartitionEntries: 10_000, SemanticPrincipalEntries: 20_000,
		SemanticPrincipalBytes: 128 << 20, SemanticTrim: 64,
	}
}

// Deps are shared by drivers.
type Deps struct {
	Clock   clock.Clock
	Metrics *emit.StateMetrics
	Status  emit.NodeStatus
	NodeID  string
	Limits  Limits
	// MACKey is the optional entry MAC key read from
	// RURALZ_STATE_STORE_MAC_KEY_FILE (at least 32 bytes); nil stores and
	// accepts only entries marked untagged. A wrong or missing tag, and
	// an entry marked for the other key setting, is a miss. With a key the
	// tag also covers an entry's time: one beside another time (Timely) is a
	// miss, and a Node whose clock is off the State Store's (ClocksAgree)
	// serves and stores no entry.
	MACKey []byte
	// Logger is from internal/telemetry; shards appear as ss-<8 hex>, never
	// as the URL.
	Logger *slog.Logger
	// InFlight is the Node's in-flight ceiling, shared by every driver the
	// Manager opens; nil makes a driver keep its own of Limits.InFlight.
	InFlight *InFlight
	// Zone is the Node's failure zone, the RURALZ_ZONE process setting
	// (internal/gateway/setting): 1 to 63 characters from [a-z0-9-], or
	// empty, which labels every call's duration unknown (ZoneLabel).
	Zone string
	// NodeCount returns the Node count Ruralz Control publishes for the
	// Node's Cluster, 0 without one; nil is file mode, which has none. The
	// memory rules of the caches divide each shard's store bytes by it, or
	// by Config.Nodes while it is 0, and the Manager's memory driver reasons
	// follow it alone.
	NodeCount func() int64
	// Fault hears of a panic on a goroutine that works for no single call,
	// which ends that goroutine; the Manager sets it. Nil raises the fault again
	// where it happened.
	Fault func(goroutine.Fault)
}

// Faulted hands f, the fault of a goroutine that works for no single call, to
// Fault.
func (d Deps) Faulted(f goroutine.Fault) {
	if d.Fault == nil {
		f.Raise()
	}
	d.Fault(f)
}

// Nodes returns the published Node count, 0 without one.
func (d Deps) Nodes() int64 {
	if d.NodeCount == nil {
		return 0
	}
	return max(d.NodeCount(), 0)
}

// InFlight is the Node-wide ceiling on State Store calls in flight
// (Limits.InFlight, 8,192): a call holds one slot from its send until its
// reply or a connection reset, not until its caller's timeout. The slots
// in use are the ruralz_state_inflight_calls gauge
// (docs/architecture/10-observability.md "Ruralz Gateway metrics"), which
// plateaus at the ceiling: a taken slot adds one to it and a released slot
// takes one away, so it never drifts from Len. It is safe for concurrent
// use.
type InFlight struct {
	n     atomic.Int64
	limit int64
	// gauge is ruralz_state_inflight_calls; nil without metrics.
	gauge emit.Gauge
}

// NewInFlight returns a ceiling of limit slots whose use the InFlight
// gauge of m reports; limit 0 or below takes DefaultLimits().InFlight, and
// a nil m, or one without that gauge, reports nothing.
func NewInFlight(limit int, m *emit.StateMetrics) *InFlight {
	if limit <= 0 {
		limit = DefaultLimits().InFlight
	}
	g := &InFlight{limit: int64(limit)}
	if m != nil {
		g.gauge = m.InFlight
	}
	return g
}

// TryAcquire takes a slot; false means the ceiling is full and the call is
// skipped (RZ-STS-004).
func (g *InFlight) TryAcquire() bool {
	for {
		n := g.n.Load()
		if n >= g.limit {
			return false
		}
		if g.n.CompareAndSwap(n, n+1) {
			if g.gauge != nil {
				g.gauge.Add(0, 1)
			}
			return true
		}
	}
}

// Release returns a slot TryAcquire took. The gauge drops before the slot
// is free, as TryAcquire raises it only after taking one, so the gauge
// counts each slot within the time the slot is held and never reads above
// the ceiling: a release that freed the slot first let another call take
// it while the gauge still counted the old one, reading one above.
func (g *InFlight) Release() {
	if g.gauge != nil {
		g.gauge.Add(0, -1)
	}
	g.n.Add(-1)
}

// Len returns the slots in use.
func (g *InFlight) Len() int { return int(g.n.Load()) }

// Opener constructs a driver without dialing synchronously; it fails only
// for an invalid configuration: a URL that does not fit its topology or a
// TLS value that does not resolve (RZ-CFG-026), a URL the transport rules
// refuse (RZ-CFG-042), or a client certificate without its key
// (RZ-CFG-005).
type Opener func(ctx context.Context, cfg Config, deps Deps) (Driver, error)
