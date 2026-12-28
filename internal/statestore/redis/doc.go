// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package redis is the redis State Store driver, the only rueidis importer
// (docs/architecture/11-scalability-and-distributed-state.md "State client
// and RZ-STS error codes"; the stateStore fields of
// docs/architecture/02-configuration-model.md; ADR-0008).
//
// # Configuration
//
// Open validates the connection's URL (stateStore.url or
// stateStore.cache.url) and builds its TLS block's configuration
// (stateStore.tls or stateStore.cache.tls) without dialing. It takes the
// rueidis URL form: redis:// or rediss:// (valkey:// and valkeys:// are
// the same), standalone with one endpoint and an optional /db, cluster
// with seeds as addr parameters, sentinel with sentinel seeds as addr
// parameters and master_set. A URL
// that does not parse or fit the topology (addr under standalone, a
// database under cluster, master_set outside sentinel, sentinel without
// it) is RZ-CFG-026. A URL the transport rules refuse is RZ-CFG-042:
// another scheme; a parameter rueidis does not read; the parameters that
// would break a design rule (skip_verify, client_cache other than 0,
// protocol other than 3, max_retries other than 0); conflicting ones (a
// parameter rueidis reads once given twice, a database in both the path
// and db); a cleartext scheme beside the connection's TLS block; a URL
// naming a host other than a loopback literal without a user name or a
// password. No error carries the URL or a parameter name from it.
// dial_timeout, write_timeout and client_name pass to rueidis.
//
// # State client
//
// One rueidis client per driver, created off the request path: standalone
// with ForceSingleClient, cluster reading the slot map from any seed and
// refreshing it every 10 s, after a redirect and after a closed
// connection, sentinel asking the sentinels for the master set's primary
// at start, on +switch-master and when its sentinel connection closes.
// Every 10 s the driver asks the sentinel seeds itself, in order until
// one answers, each ask within the admin timeout on a connection of its
// own, and only when they name a primary other than the one the client
// sends to does it close the client's sentinel connections, so the client
// asks again: the client never checks the primary it holds with ROLE on a
// schedule, which under its lock would let a frozen primary hold up a
// failover the sentinels announce. The URL's credentials authenticate to
// the primary and to the sentinels, in HELLO, and its database is the
// primary's; sentinels get no script load. The primary is one shard
// whatever its address. Commands always go through the auto-pipelined connections
// (2 per shard, rueidis PipelineMultiplex 1), whose rings together hold
// the Node's 8,192 calls in flight (ringScaleOf); the dedicated connections
// of a shard are those of the vector client ("Semantic Cache"). rueidis
// dials a pipelined connection only when the first command is routed to
// it, so the maintenance goroutine opens every pipelined connection of a
// shard once, when the shard first serves (warm), and no call waits for a
// first dial within its deadline; a connection that closes later redials
// on demand. rueidis knows no primary that joined the cluster until a command
// is redirected there, so the goroutine first sends one for a slot of each
// that the driver's slot map names and rueidis does not know (introduce). It
// tells the pipelined connections by the IDs that a HELLO returns, not by how
// many are open: rueidis dials every seed of a cluster at once and closes the
// connection of one that answers late.
// Client-side caching and retries are off: no call makes a second round
// trip, and a cluster command follows at most MaxRedirects MOVED or ASK
// replies.
// rediss:// verifies every server, cluster node and sentinel for the host
// it dials, against its TLS block's CA and presenting its client
// certificate (tlsconf.StateStoreClient, which follows rotations until
// Close), else against the system roots (tlsconf.StateStore). Status
// reports a redis:// URL as a cleartext hop and a loopback URL without
// credentials as unauthenticated; logs name shards ss-<8 hex>, never an
// address or the URL.
//
// The driver's dialer opens every connection, to the URL's hosts and the
// servers their cluster or sentinels announce: it paces the dials of a
// shard, at most 4 a second, each server address backing off after its
// own connect failures (full jitter, base 100 ms, cap 5 s), so a dial to
// the primary the sentinels name after a failover never waits out the
// dead primary's backoff, and the sentinel dials together; a dial the
// pacer refuses fails at once without touching the network; then, within
// the dial timeout, it connects, runs the TLS handshake and, except on a
// sentinel, sends AUTH and SCRIPT LOAD before rueidis takes the
// connection. Each dial, TLS or load I/O failure counts toward the shard
// breaker's 5 consecutive connect failures, and a sentinel dial's toward
// the primary's while no client exists.
//
// A READONLY reply, from a primary a failover demoted, closes the shard's
// connections, at most once per minRefreshGap: standalone redials reach
// the endpoint's new primary, a cluster's closes request a slot map
// refresh, and under sentinel the sentinel connections close too, so the
// client asks the sentinels again.
//
// # Calls
//
// Consume, Read and Write each make one round trip, which holds one slot
// of the Node's in-flight ceiling (8,192, statestore.InFlight) from its
// send until its reply or a connection reset, never its caller's timeout:
// a goroutine waits for rueidis while the caller waits for the smaller of
// its timeout and the per-request deadline. The pre-call checks run in
// this order: a command set the shard lacks (RZ-STS-005), the per-request
// deadline or a zero timeout (RZ-STS-004), a closed driver (RZ-STS-002),
// an open breaker (RZ-STS-003, no call), a full in-flight ceiling
// (RZ-STS-004). A round trip that misses its timeout is RZ-STS-001; a
// connection error, an error reply such as NOSCRIPT or OOM, and an
// unparsable reply are RZ-STS-002.
//
// Each round trip's duration in ruralz_state_call_duration_seconds
// carries a zone label: the driver looks up the host of the server the
// round trip goes to, the standalone endpoint, the cluster shard's primary
// in the slot map or the primary the sentinels named last, in the
// connection's zone map (statestore.Config.Zones, keyed by
// netaddr.CanonicalHost) and compares its zone with the Node's RURALZ_ZONE
// (statestore.Deps.Zone): same, cross, or unknown for a host without an
// entry, a slot without a known owner or a Node without a zone. A slot map
// change labels the slot's next call by its new primary; under sentinel,
// every dial of the primary the sentinels named moves the primary shard to
// that server's zone at once, before the ROLE check after which the client
// sends there. A maintenance pass that finds the client sending to another
// server moves the shard to that server's zone only when the next pass
// finds the same dial still unconfirmed, as after a failed ROLE check or a
// redial of the previous primary, so a pass racing a switch never takes
// the shard back to the old primary. A pipelined round trip over several
// servers is cross when any of them is, else unknown when any of them is.
// SetZones replaces the zone map, which a Hot Reload may change without
// reopening the driver, and touches no connection.
//
// Consume merges the longest prefix of calls sharing a hash slot into one
// EVALSHA of the ruralz_v1.lua library (script_multi when longer than one).
// Read pipelines a GET of the generation key and an HMGET of the partition
// per lookup. Write pipelines one EVALSHA per refund, Token Budget
// settlement, store, refresh, end-stale, invalidation and Plugin
// increment, and SET NX PX 5000 per revalidation lease take. GCRA, Quota
// and Token Budget outcomes come from the TATs, counts and windows the
// script returns and the server's TIME, with the arithmetic of the memory
// driver, so both drivers decide identically.
//
// The Token Budgets of one script reserve together or not at all, and
// each leaves a record, rz:tr:<id>:{<digest>}, of what it added to which
// of the Node's two candidate windows. Its settlement names the record and
// moves the counters by the difference, once: the script deletes the
// record. A call whose reply was lost may have reserved, so its Budget
// keeps the candidates it offered (statestore.Budget.Offered) and a
// release is exact either way.
//
// # Semantic Cache
//
// SetSemantic hands the driver the indexes the live snapshots use. The first
// opens the vector client and an empty list closes it: a second State client
// to the same deployment, with the same dialer, topology, TLS and zones, but
// with breakers, dial pacing and a slot map of its own (its shards' ids end
// in -v). So nothing the Semantic Cache does delays a limit script or opens
// its breaker. Per shard it holds the 8 dedicated connections: one pipelined
// one, for its stores and its own commands, and 7 lanes, each carrying one
// lookup at a time. They open at 4 dials a second, off the request path: one
// lane, then the pipelined connection, and each other lane once that one
// answered. They send a PING after 10 s without a command.
//
// Its dialer asks each server what it is (identify): Redis 8.4.6 and Valkey
// 9.0.1 with valkey-search 1.2, or newer, by the versions INFO gives and by
// whether the server knows the command of a lookup and this user may run it.
// A new connection asks again, and one opens once the last has ended, so a
// failover to another server is noticed with it. A server without vector
// search is asked again every 10 s; until then its lookups and stores are
// RZ-STS-005.
//
// A lookup waits, within its timeout, for the server's answer, for the index
// on valkey-search and for a lane; the eighth at once on a shard is
// RZ-STS-004. It sends one VSIM or FT.SEARCH and a TIME. A lane whose
// caller left keeps waiting for the reply up to Limits.SemanticTimeout and is
// then replaced, as a reply may still come on it. A store is one EVALSHA on
// the pipelined connection and waits for nothing.
//
// On valkey-search the vector client creates each index on every primary
// (index.go), and keeps the registry of indexes in rz:sc:indexes, through
// which the Nodes agree on dropping an index nothing uses.
//
// With an entry MAC key the server only proposes a hit (witness.go): the Node
// computes the similarity itself, from the hash's own vector on valkey-search
// and from a sealed copy at 8 bits a value on Vector Sets.
//
// # Entry MAC
//
// With a MAC key the tag of a cache entry covers when its response arrived or
// its completion ended, and a lookup holds the time beside the entry against
// it (statestore.Timely), so that nobody without the key makes an old answer
// look fresh. The Node's clock and the server's have to agree within
// statestore.ClockSkew: a lookup reads the server's, and until the next one a
// store goes by that reading (inTime). A Node whose clock is further off
// serves and stores no entry of either cache.
//
// # Scripts
//
// The dialer loads the library on every new connection before its first
// EVALSHA, which covers connect, reconnect and failover. A NOSCRIPT reply,
// from a server that lost its scripts while the connection lived, fails
// its round trip and schedules a reload, single-flight per shard; the call
// is never retried with EVAL. A shard whose SCRIPT LOAD answers that the
// command is unknown or not permitted lacks the script command set:
// Supports reports it, its script calls and writes are RZ-STS-005 without
// a call, and the load is retried at each memory reading until it
// succeeds.
//
// # Breakers
//
// Each shard has a breaker (internal/statestore/breaker): a well-formed
// reply, a denial included, is a success; a timeout, connection error,
// error reply or unparsable reply is a failure. A half-open breaker that
// sees no request probe for 1 s is probed with PING, bounded by the
// Gateway's stateStore.timeout. In a cluster, a slot whose owner is not
// known yet uses the unmapped shard, whose probe is a client creation or
// slot map refresh. A round trip reads the slot map once: another map that
// arrives meanwhile changes neither which breakers admit the trip nor which
// ones count its outcome. A timeout is recorded at the timeout, before the
// caller hands the round trip to its goroutine.
//
// # Memory readings
//
// Every 10 s, or every 1 s above 50% of maxmemory, the driver reads INFO
// memory per shard off the request path. AdmitStoreBytes skips a store
// before a shard's first reading, above 70% of maxmemory, while the shard
// grew over 10% of maxmemory between readings until growth falls under 2%,
// and beyond min(2% of maxmemory per 10 s / N_c, 4 MiB per second) bytes
// between readings, N_c being, at the reading, the published Node count
// (statestore.Deps.NodeCount), without one stateStore.nodes
// (statestore.NodeSetter), and without either 1,000. A shard whose
// maxmemory is 0 admits no store. The readings also give Status its
// eviction policy. AdmitSemanticBytes holds Semantic Cache stores to the same
// rules on stateStore.cache as on the main connection, where both caches draw
// on the bytes that one reading admits.
package redis
