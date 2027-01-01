# WASM Plugin System

## Summary

This document designs differentiator (1), the WASM plugin system: how Ruralz Gateway runs sandboxed Plugins on wazero under Plugin ABI v1 (`ruralz.plugin.v1`). It fixes Host Functions, Capabilities, limits, packaging, hot-swap, PDKs, the Plugin threat model and the proxy-wasm stance, for Plugin authors, contributors, architects and security engineers. The proxy-wasm adapter is Planned (M4: Traffic and Plugins).

## Scope and non-goals

In scope: the Summary's topics, the `RZ-PLG` registry ([foundation pack](../_meta/foundation-pack.md) section 8.6) and the default of Gateway `limits.maxPluginMemoryBytes` (pack section 8.11).

Non-goals:

- Fields, owned by [Configuration model](02-configuration-model.md#plugin); other knobs are Open questions.
- Filter Chain execution ([Data plane](03-data-plane.md)) and trust policy names ([Security and identity](08-security-and-identity.md), [ADR-0017](../adr/0017-artifact-signing.md)).
- Hostile third-party code: Plugins are operator-installed; the sandbox bounds faults and over-reach.
- Outbound network, filesystem and environment access; the WebAssembly component model.
- A Revington-hosted marketplace: Plugins live in any OCI registry (P1).

## Goals and prior art

### Goals

| ID | Goal | Principle |
|---|---|---|
| WG-1 | Custom logic in any Phase, including `onChunk`, without Go plugins or Lua ([ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)) | P6, P7 |
| WG-2 | A faulty Plugin fails only its own Policy | P6, P9 |
| WG-3 | Pure Go host that builds with `CGO_ENABLED=0` ([ADR-0001](../adr/0001-implementation-language-go.md)) | P4 |
| WG-4 | Deny-by-default Capabilities | P6 |
| WG-5 | Plugins pinned by digest inside the Revision | P5 |
| WG-6 | Hot Reload and Rollouts swap Plugins without dropping requests | P9 |
| WG-7 | Several PDK languages over one sandboxed ABI | P6 |
| WG-8 | A pooled Phase call costs 50 µs or less at p99 (target) | P10 |

### Prior art Ruralz builds on

| Basis | What Ruralz takes | Design consequence |
|---|---|---|
| wazero ([ADR-0004](../adr/0004-wasm-runtime-wazero.md)) | A pure Go WebAssembly runtime | The host keeps `CGO_ENABLED=0` (WG-3) |
| Extism PDK conventions ([source](https://extism.org/docs/concepts/pdk)) | Guest-side conventions for eight languages | Reuse guest conventions, not the stale go-sdk ([source](https://github.com/extism/go-sdk)); every PDK, the engine of the [TypeScript PDK](#typescript-pdk) included, is built by Ruralz |
| The proxy-wasm ABI ([source](https://github.com/proxy-wasm/spec)) | An existing filter ABI with a module corpus | An adapter, never the primary contract ([proxy-wasm stance](#proxy-wasm-stance)) |

Three design rules follow from Ruralz's own goals. A stable, versioned ABI avoids coupling Plugins to the Go toolchain, so Go plugins and Lua are not offered (WG-1). One sandboxed extension path, rather than several language runtimes, keeps the attack surface small (WG-4). An import the host does not implement fails activation loudly instead of trapping at request time (RZ-CFG-028).

## Runtime

### wazero on every Node

The runtime is wazero, module `github.com/tetratelabs/wazero` ([ADR-0004](../adr/0004-wasm-runtime-wazero.md)): pure Go, compiler mode on amd64 and arm64 only, interpreter often ten times slower ([source](https://github.com/wazero/wazero/blob/main/README.md); [tech stack](../engineering/01-tech-stack-and-libraries.md#static-builds)). Elsewhere a Node runs no Plugin: it refuses a Revision that holds one, `RZ-CFG-028`, and reports `plugin_compiler_missing`. The `ruralz` CLI links the same host. Rules:

1. **Compile once per digest.** A digest runs one runtime, whatever the `limits.memoryBytes` of its pools, with an in-memory compilation cache of its own ([source](https://github.com/wazero/wazero/blob/main/cache.go)), so the digest compiles once, and both close with the digest's last pool ([wazero study](#wazero-study)).
2. **Compiled code in memory only.** A persisted wazero cache would run native code no signature covers, so restarts recompile verified artifacts.
3. **Pools per configuration.** `api.Function.Call` is not goroutine-safe ([source](https://github.com/wazero/wazero/blob/main/api/wasm.go)), so each call takes its own instance of shared compiled code ([source](https://github.com/wazero/wazero/blob/main/runtime.go)). Policies with equal digest, canonical `config` and limits share a pool.
4. **Memory limit per instance.** `limits.memoryBytes` in 64 KiB WebAssembly pages, held by the instance's own memory allocator ([source](https://github.com/wazero/wazero/blob/main/experimental/memory.go)): reserved whole at instantiation, so `memory.grow` never copies, a grow past it refused and recorded, so a call that traps after one is `RZ-PLG-003` however far below the limit the grow started. The runtime's page limit stays at wazero's default, the wasm32 maximum of 4 GiB ([source](https://github.com/wazero/wazero/blob/main/config.go)), since wazero refuses a grow past it before the allocator sees it; the artifact check refuses a declared minimum or maximum above `limits.memoryBytes` (RZ-CFG-028) ([wazero study](#wazero-study)).
5. **Deadlines, not fuel.** wazero has no metering ([source](https://github.com/wazero/wazero/issues/422)); close-on-context-done ([source](https://github.com/wazero/wazero/blob/main/config.go)) costs 10 to 20x on loop-heavy guests ([source](https://github.com/wazero/wazero/issues/2466)), and WG-8's target includes it. Per-call deadlines and host-side Host Function call budgets bound Plugin CPU.
6. **Instantiate off the request path.** A per-Node pool manager creates, refills and recycles instances, keeping idle at least max(1, 25% of busy) (target). Requests never compile or instantiate; they wait at most 1 ms (target).
7. **Per-Phase acquisition and parking.** An instance serves one Phase call, never the Upstream wait; per-request state stays in `context.use`. During its one State Store call the guest is parked, timer stopped, outside the compute reserve, which never depends on core count. Beyond the parked bound no call is attempted and `state_*` returns `ERR_LIMIT` (`RZ-PLG-010`); an open State client breaker skips the call (pack section 8.7) with `ERR_UNAVAILABLE` (`RZ-STS`).
8. **Discard after a fault.** Faulted instances are destroyed; their refills are rate-limited, and a fault breaker prevents instantiation loops.

### Default limits

`limits.memoryBytes` and `limits.timeout` are the only per-Plugin limit fields (P6); the rest are Node defaults (OQ-wasm-plugin-system-1).

| Limit | Default | Scope and bound | On breach |
|---|---|---|---|
| Linear memory per instance (`limits.memoryBytes`) | 16 MiB (target) | Proposed maximum 256 MiB (target), OQ-wasm-plugin-system-15 | A grow past it fails; a call that traps after one is `RZ-PLG-003` |
| Wall-clock time per call (`limits.timeout`) | 5 ms (target) | Stopped while parked; it holds inside Host Functions too ([Host Function rules](#host-function-table)); proposed maximum 1 s (target) | `RZ-PLG-002` |
| Fuel or instruction budget | None: no metering (OQ-wasm-plugin-system-10) | Substitute: 1,000 Host Function calls per call (target) | `ERR_BUDGET`, `RZ-PLG-006` |
| Instance pool size per pool per Node | N = floor(share / `limits.memoryBytes`); at most min(2 × `GOMAXPROCS`, N) computing; in `state.*` pools, compute reserve R = min(ceil(N/4), max(2, ceil(2 × 1-minute peak computing))), parked bound N − R; warm minimum 1 (target) | Share: 25% of the Node cap, 50% for `state.*` pools (target); `limits.memoryBytes` above it is RZ-CFG-052 | Wait up to 1 ms (target), then `RZ-PLG-005` |
| Pool manager | max(1, `GOMAXPROCS`/2) workers; fault refills at most 10/s per pool (target) | Per Node | `RZ-PLG-008` |
| Instantiate and configure | 100 ms, `rz_configure` included (target) | `rz_configure` may call only log, clock, random and crypto | Transient NACK, deterministic if the online stage reproduces it; at runtime `RZ-PLG-008` |
| Fault breaker | Faults above 50% of at least 200 calls in 10 s trip it for 5 s (target) | Per pool; half-open: 5% of calls (target) reach the guest | Others take `failureMode`: `RZ-PLG-009`, reason `plugin_pool_degraded` |
| Instance recycling | After 100,000 calls (target) or a fault | Per instance | Transparent |
| Node Plugin memory (Gateway `limits.maxPluginMemoryBytes`) | 2 GiB (target) | Instances reserve their full limit; 10% swap headroom (target); shared by the two processes of an in-place upgrade | New instance refused: `RZ-PLG-004` |
| Compiled code per Node | 512 MiB (target), accounted as 6 × Wasm bytes plus 128 KiB per distinct digest (target), the measured factor of the [wazero study](#wazero-study) | Active, retained and candidate snapshots | RZ-CFG-049 when the Revision's accounted code alone exceeds it, computed alike everywhere; transient RZ-CFG-049 while retained code blocks it or when the executable memory a Node measures passes it |
| Guest logs | 4 KiB per message, 16 KiB per call, 1 MiB/s, each line counting for at least 256 bytes of the last two (target) | Per Policy; the least is what a record holds beside its text, so an empty line counts too | Truncated or dropped, counted in `ruralz_plugin_guest_logs_total` |
| Per-request context | 4 KiB per Plugin Policy per request (target) | Freed after `onLog` | `ERR_LIMIT` |
| Artifact size and structure | 32 MiB; 100,000 functions, 50,000 locals each, 16 MiB data (target) | Before compiling | RZ-CFG-048 |
| Cold compilation | 30 s per artifact (target); one at a time, `WithCompilationWorkers` at most max(1, `GOMAXPROCS`/4) ([source](https://github.com/wazero/wazero/blob/main/experimental/compilationworkers.go)) | Uncancellable: at most 1 abandoned per Node (target), the interim rule of the [wazero study](#wazero-study) | Transient NACK, 2 retries (target); deterministic if the online stage reproduces it |

Full reservation makes the Node cap a hard bound on linear memory. The cap is in the Revision, so audit computes N offline. A Node activating a `state.*` pool whose guaranteed parked bound, N − ceil(N/4), is below 16 (target) logs it and reports `ruralz_node_degraded_info{reason="plugin_parked_bound_low"}` while the pool lives. A default 16 MiB pool parks at least 48, about 48,000 calls/s at a 1 ms round trip (hypothesis); busier Nodes need a larger cap.

Pools do not shrink when load falls: an idle instance keeps its memory until it is recycled, or until its pool is replaced or closed. During an in-place upgrade the old process also closes idle instances whose memory the new one may need, since the two share the cap ([In-place handover](../operations/02-zero-downtime-upgrades-and-hot-reload.md#in-place-handover)).

Compiled size varies with architecture and wazero version, so only accounted size decides the deterministic RZ-CFG-049. On Linux a Node also measures the anonymous executable mappings, the native code wazero maps, around each cold compile; a total above the limit is a transient RZ-CFG-049, logged with reason `plugin_compiled_code_over_estimate`.

### wazero study

The rules for compile cancellation, the early release of one digest's compiled code, compiled-code accounting, garbage collection during guest calls and linear memory rest on wazero v1.12.0's source and on measurements written as tests in `internal/pluginhost` (`study_test.go`, and on Linux `study_linux_test.go`, which reads the process's executable mappings), run on linux/amd64 and linux/arm64, so a wazero upgrade re-runs them:

| Concern | Measured behavior | Rule | Test |
|---|---|---|---|
| Compile cancellation | With 2 or more compilation workers wazero checks the compile context before each function and returns its error; with 1 worker it never checks, and a function in progress always runs to its end | The cold compilation limit cancels the compile's context; a compile past it is abandoned, at most 1 per Node (target), and the next waits for the compile slot while it runs | `TestStudyCompileChecksContextPerFunctionWithTwoWorkers` |
| Early release | `CompiledModule.Close` drops the cache's map entry, but the engine keeps compiled modules in a list sorted by code address and deletes by shifting the tail down without clearing the vacated slot, so the last module closed stays mapped for as long as its compilation cache lives; closing the cache frees everything at the next garbage collection | A compilation cache per digest, with the digest's one runtime; the digest's last pool closes both at retire, which frees its code at the next collection | `TestStudyCloseLeavesTheLastClosedModuleMappedUntilTheCacheCloses`, `TestStudyClosingADigestCacheFreesItsCode` |
| Closing under a compile | A compile that ends after its compilation cache closed panics in the goroutine it runs in, which ends the process | Whatever works in a digest's runtime or cache holds the digest: an activation or an online check from the moment it looks the digest up, a pool, a fill and an abandoned compile. The last to let go closes both, at shutdown too | `TestStudyCompileInAClosedCachePanics` |
| Accounting | Each compile maps its code and its entry preambles, each rounded up to pages; Rust, TinyGo, Zig and C binaries map up to 5.34 times their bytes on amd64 and arm64, 4.69 without the rounding of the smallest, so 4 times is passed by four of twelve; bulk memory fills and indirect calls map up to 32 times | 6 × Wasm bytes plus 128 KiB per distinct digest (target), the allowance covering the two mappings at 64 KiB pages; the measured mappings on Linux catch what expands more | `TestStudyCompiledCodePerWasmByte`, `TestStudyHostileShapesExceedTheAccountedCode` |
| Garbage collection | Under `WithCloseOnContextDone` every loop header leaves native code to check the module's exit code in Go, a preemption point, so a collection started while a guest loops forever completes without waiting for the call; loop-free code and one bulk memory instruction, at most `limits.memoryBytes` of copying, run to their end | `WithCloseOnContextDone` on every runtime, as ADR-0004 fixes; the Gateway-added p99 of 1 ms or less during collections stays the target ([Performance model](#performance-model)) | `TestStudyGuestLoopDoesNotHoldGarbageCollection` |
| Linear memory | With the runtime's page limit at the wasm32 maximum, a module declaring no maximum gets that maximum, and wazero hands every `memory.grow` up to the module's maximum to the instance's `experimental.MemoryAllocator`, whose refusal `memory.grow` returns as -1 with the memory unchanged, however far past the reservation the grow reaches; a grow past a declared maximum fails before the allocator. An allocator that reserves the whole limit at instantiation makes it one Go heap allocation, counted as live heap whether or not the guest touches it | Each instance's allocator holds `limits.memoryBytes` and records the grows it refuses, a trap after one being `RZ-PLG-003`; linear memory stays on the Go heap under `GOMEMLIMIT`, an off-heap allocator the fallback ([ADR-0004](../adr/0004-wasm-runtime-wazero.md)); a declared minimum or maximum above `limits.memoryBytes` is RZ-CFG-028 at the artifact check | `TestStudyLinearMemoryIsGoHeap`, `TestStudyAllocatorSeesEveryGrowUpToTheModuleMaximum` |

### Failure semantics and the RZ-PLG registry

A Plugin failure applies `failureMode` per pack section 8.10; auth and authz `plugin` Policies are closed only (RZ-CFG-029). A negative guest result uses `RZ-STS` only when its State Store call was attempted and failed or timed out, or the open breaker skipped it, returning `ERR_UNAVAILABLE`; after a parked-bound refusal it uses `RZ-PLG-010`, otherwise `RZ-PLG-011`. Traps and limits use `PLG` (pack section 8.6).

| Code | Meaning |
|---|---|
| `RZ-PLG-001` | Guest trap, or a host panic recovered at the boundary |
| `RZ-PLG-002` | Call exceeded its wall-clock deadline |
| `RZ-PLG-003` | Linear memory limit reached |
| `RZ-PLG-004` | No idle instance within the wait; the pool manager was refused at the Node cap or pool share |
| `RZ-PLG-005` | No idle instance within the wait |
| `RZ-PLG-006` | Host Function misuse, a sticky error whatever the guest returns: wrong Phase, exhausted budget, second blocking State Store call, `ERR_DENIED` |
| `RZ-PLG-007` | Invalid guest result, such as `RESPOND` without an accepted `response_send`, or a message that a Policy has made unfit for its protocol: a WebSocket text that is not UTF-8, or a [GraphQL result](07-multi-protocol.md#subscriptions) that is none any more |
| `RZ-PLG-008` | Background instantiation or `rz_configure` failure; pool marked degraded, never returned to a request |
| `RZ-PLG-009` | Fault breaker open; the guest was not called |
| `RZ-PLG-010` | Parked bound reached; State Store call not attempted, and the guest returned cannot-decide |
| `RZ-PLG-011` | Guest returned cannot-decide without a preceding `ERR_UNAVAILABLE` or parked-bound refusal |

Deterministic failures reproduce from the Revision and fail the gate at once (pack section 8.3), each kind with its code: a digest mismatch or disagreement with `Plugin.spec` RZ-CFG-028, a compile error RZ-CFG-047, size or structure limits RZ-CFG-048, the accounted compiled-code limit RZ-CFG-049, Capability excess RZ-CFG-050, a `config` rejection RZ-CFG-051, and pools that can never fit the cap RZ-CFG-052; bad signatures are RZ-CFG-033. Registry outages, a pull relay that does not serve the artifact, timeouts, an ABI level above the Node's and Node-local compiled-code pressure are transient: the `Nack` carries class `transient` beside its RZ code ([Control Stream](04-control-plane-and-gitops.md#control-stream)), so Ruralz Control retries the Node with backoff, then quarantines it as lagging (pack section 8.3); timeouts become deterministic only when the online stage (`ruralz bundle build`, `ruralz bundle validate --online`, ingest) reproduces them. That stage runs the host a Node runs: it compiles each Plugin, and instantiates it and runs `rz_configure` for each `plugin` Policy some effective chain runs, a key field holding the handle of a throwaway key of its declared algorithm, while a `config` that holds an `x-ruralz-secret` value configures only on the Node, which resolves it; every failure it meets is deterministic. RZ-CFG-049 counts the accounted code of the distinct digests of the Plugins those Policies run, alike in the online stage and on a Node, where the Build that passes the limit fails the activation.

## Plugin ABI v1

### Contract

Plugin ABI v1 is a capability-based contract with conventions modeled on Extism's PDKs ([source](https://extism.org/docs/concepts/pdk)) ([ADR-0005](../adr/0005-plugin-abi-v1.md)). It is frozen; additions are new Host Functions only (OQ-wasm-plugin-system-13).

| Element | Rule |
|---|---|
| Identifier | `ruralz.plugin.v1` names the ABI, the Host Function import module and the proto package in `api/proto/ruralz/plugin/v1/`, which defines the Host Function field identifiers, the return codes and the artifact config message; every PDK generates its constants from it, and no protobuf message crosses the ABI |
| Data passing | `(ptr i32, len i32)` buffers from `rz_alloc`; the host copies what outlives the call and never retains guest pointers |
| Returns | Every Host Function returns `i32`, negative only for errors; numbers are written at an `out` pointer |
| Output buffers | Writes to `(o, c)` return the full length; above `c`, nothing was written and the guest retries. Body and chunk reads return bytes written, 0 at the end |
| Required exports | `rz_abi_version() -> i32` (returns 1), `rz_alloc(len i32) -> i32`, `rz_free(ptr i32)`, `rz_configure(ptr i32, len i32) -> i32` |
| Initialization | A WASI reactor's `_initialize() -> ()`, when exported, runs once after instantiation and before `rz_abi_version`, within the instantiate limit and with `rz_configure`'s Host Functions (log, clock, random and crypto), so a runtime such as TinyGo's runs its package initializers; an `_initialize` of another signature, or a `_start` export, a WASI command's entry point, fails activation (RZ-CFG-028) |
| Phase exports | `rz_` plus each Phase in snake case; the set MUST equal `spec.phases` (RZ-CFG-028) |
| Phase result | `0` CONTINUE; `1` RESPOND after an accepted `response_send`; `2` END_STREAM in `onChunk`; negative: cannot decide, so `failureMode` applies |
| Error classes | Advisory, the guest may continue: `ERR_ABSENT`, `ERR_LIMIT`, `ERR_INVALID`, `ERR_UNAVAILABLE`. Sticky: after `ERR_PHASE`, `ERR_BUDGET` or `ERR_DENIED` the call fails with `RZ-PLG-006` whatever the guest returns |
| Configuration | `rz_configure` receives the schema-checked Policy `config` as canonical JSON, with each secret field's Node-resolved value in place of its reference ([Cryptography, keys and secrets](#host-function-table)); non-zero fails activation, or is `RZ-PLG-008` in a refill |
| Requested Capabilities | Derived from imports; a subset of `spec.capabilities`, re-checked with the Phase on every call |

The proto package defines the numeric constants below (errors, `level`, `alg`, field identifiers and directions), and each PDK generates its own from it ([API and protobuf definitions](../engineering/02-repository-layout-and-conventions.md#api-and-protobuf-definitions)): `api/proto/ruralz/plugin/v1/abi.proto` holds them as the enums `Err`, `Level`, `Alg`, `RequestInfoField`, `ConsumerInfoField` and `Direction`, at these numbers, and `artifact.proto` the artifact config message `ArtifactConfig`.

| Constant or encoding | Values |
|---|---|
| Errors | `-1` ERR_ABSENT, `-2` ERR_PHASE, `-3` ERR_BUDGET, `-4` ERR_LIMIT, `-5` ERR_UNAVAILABLE, `-6` ERR_INVALID, `-7` ERR_DENIED |
| `level` | 0 debug, 1 info, 2 warn, 3 error |
| `alg` | 1 SHA-256, 2 SHA-384, 3 SHA-512 |
| `request_info` field | 0 method, 1 scheme, 2 host, 3 path, 4 query, 5 source address, 6 Route |
| `consumer_info` field | 0 name, 1 Tier, 2 tags (JSON array), 3 auth method, 4 claims (JSON object); `ERR_ABSENT` without a Consumer |
| Header list | Repeated little-endian u32 name length, name, u32 value length, value; names lowercased |
| `chunk_read` direction | 0 client to Upstream, 1 Upstream to client |

### Host Function table

Every Host Function requires exactly one Capability, WASI imports follow the shim table, and nothing is ambient; `credentials.read` only widens what header reads return. `(p, l)` is a pointer and length, `(o, c)` an output buffer and capacity.

| Host Function | Parameters | Capability | Valid Phases |
|---|---|---|---|
| `log` | `(level i32, p, l)` | `log.write` | All |
| `clock_now` | `(out i32)`, Unix nanoseconds as i64 | `clock.read` | All |
| `random_bytes` | `(o, c)` | `random.read` | All |
| `request_info` | `(field i32, o, c)` | `request.metadata.read` | All |
| `request_header_get` | `(name p, l, o, c)` | `request.headers.read` | All |
| `request_headers_list` | `(o, c)` | `request.headers.read` | All |
| `request_header_set` | `(name p, l, value p, l)` | `request.headers.write` | `onRequestHeaders`, `onRequestBody`, `onUpstreamRequest` |
| `request_header_remove` | `(name p, l)` | `request.headers.write` | `onRequestHeaders`, `onRequestBody`, `onUpstreamRequest` |
| `request_body_read` | `(offset i64, o, c)` | `request.body.read` | `onRequestBody` |
| `request_body_replace` | `(p, l)` | `request.body.write` | `onRequestBody` |
| `consumer_info` | `(field i32, o, c)` | `consumer.read` | Phases after the auth Filter class |
| `response_header_get` | `(name p, l, o, c)` | `response.headers.read` | `onUpstreamResponseHeaders` onward |
| `response_header_set` | `(name p, l, value p, l)` | `response.headers.write` | `onUpstreamResponseHeaders` to `onResponse` |
| `response_body_read` | `(offset i64, o, c)` | `response.body.read` | `onUpstreamResponseBody` |
| `response_body_replace` | `(p, l)` | `response.body.write` | `onUpstreamResponseBody` |
| `response_send` | `(status i32, body p, l)` | `response.send` | `onRequestHeaders` to `onUpstreamRequest` |
| `chunk_read` | `(o, c, out i32)`, direction written at `out` | `stream.read` | `onChunk` |
| `chunk_replace` | `(p, l)` | `stream.write` | `onChunk` |
| `context_get` | `(key p, l, o, c)` | `context.use` | All |
| `context_set` | `(key p, l, value p, l)` | `context.use` | All except `onLog` |
| `state_get` | `(key p, l, o, c)` | `state.read` | Before commit, never `onChunk` |
| `state_incr` | `(key p, l, delta i64, ttlMillis i64, out i32)` | `state.write` | Before commit, writing the new value; `onLog`, asynchronously; never `onChunk` |
| `metric_add` | `(name p, l, value i64)` | `metrics.write` | All |
| `crypto_digest` | `(alg i32, in p, l, o, c)` | `crypto.use` | All |
| `crypto_hmac` | `(alg i32, key p, l, in p, l, o, c)` | `crypto.use` | All |
| `crypto_key_sign` | `(key i32, in p, l, o, c)`, the signature of the key's algorithm | `crypto.use` | All |
| `crypto_key_verify` | `(key i32, in p, l, sig p, l)`, 0 for a valid signature, else `ERR_INVALID` | `crypto.use` | All |
| `crypto_key_hmac` | `(key i32, in p, l, o, c)` | `crypto.use` | All |

Host Function rules:

- **Message writes.** Header names MUST be RFC 9110 tokens, values free of CR, LF and NUL; `Host`, pseudo-headers, hop-by-hop and framing headers are read-only; the host recomputes framing; `response_send` takes status 200 to 599. Violations return `ERR_INVALID`. A header value is at most 8 KiB (target), as in a [`headers` Policy](02-configuration-model.md#policy); a longer one is `ERR_LIMIT` and leaves the header as it was. A body that a guest writes and the body of a `response_send` are reserved from `limits.maxBufferedBytes` before the host copies them out of guest memory ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)); one that the buffer budget has no room for is `ERR_LIMIT` and changes nothing.
- **Deadline.** The runtime interrupts a guest, but not what the Node does for it, so the host looks at the deadline of the call itself: as each Host Function starts, and once per 1 MiB (target) of guest memory that the Host Functions of the call work through. That is the memory of random bytes, hashes, HMACs, signatures, bodies, chunks, responses, header names and values, of whatever a Host Function answers with, and of the vectors of an `fd_write`. Past the deadline the call ends there with `RZ-PLG-002`, and a body or response that was being copied goes with its reservation.
- **Single steps.** Three things run to their end once they start. The copy of a replaced chunk holds at most `limits.maxChunkBytes`, and the conversion of a replaced body that is a gRPC message at most the limit of that body. An EdDSA signature hashes its text in one step, so the host reads a text over 1 MiB once ahead of it. One that is too long for the deadline therefore ends the call before that step, which takes at most twice as long as the reading (hypothesis).
- **Bodies.** The host decodes no content coding. `request_body_read` returns the bytes the client sent, so a Plugin that looks for something in them checks `Content-Encoding`, which the client chose. A Plugin with `onUpstreamResponseBody` or `onChunk` in `phases` has the legs of its Routes ask for a whole response in no content coding ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)). What replaces a body is in none, and the host drops the field.
- **Credentials.** Credential headers are `authorization`, `proxy-authorization`, `cookie`, each `auth.api-key` Policy's `config.header` in the Revision, and response `set-cookie`. Without `credentials.read`, header gets return `ERR_ABSENT` for them and lists, proxy-wasm header maps included, omit them. Headers set by upstream-auth Filters stay hidden even with it. Guest logs redact known credentials.
- **State Store.** One blocking call per Plugin Policy per request before commit (pack section 8.7), in chain order; a second returns `ERR_BUDGET`. Keys are `rzplg:`, the Environment name as namespace, `:`, the length-prefixed Policy name and the guest key, apart from every built-in key (pack section 8.7 rule 7): the decimal byte length of the Policy name, `:`, the name, then the guest key, such as `rzplg:prod:17:geo-block-defaultAQ`. `state_incr` adds `delta` to the key's integer and gives a key without an expiry `ttlMillis`, so a key an increment creates expires `ttlMillis` after it; `state_get` returns the decimal text an increment left. The `onLog` write goes through the post-commit queue's own Plugin class, a sub-queue that never displaces Quota and Token Budget settlement writes (pack section 8.7 rule 4, [Post-commit write queue](11-scalability-and-distributed-state.md#post-commit-write-queue)). Limits (target): 256-byte keys, `ttlMillis` 1 ms to 24 h, 10,000 keys per Policy per Node per minute, one `onLog` write per request; beyond is `ERR_LIMIT`.
- **Metrics.** One family, `ruralz_plugin_guest_events_total{policy, name}`; `name` matches `^[a-z][a-z0-9_]{0,31}$`, else `ERR_INVALID`; a negative value or 17th name returns `ERR_LIMIT`.
- **Cryptography, keys and secrets.** Cryptography runs in the host: FIPS mode does not cover Wasm ([source](https://go.dev/doc/security/fips140)), so FIPS builds (Planned (M5)) offer approved algorithms only through `crypto.use` ([tech stack](../engineering/01-tech-stack-and-libraries.md#fips-build)). Keys are host-held: the Node resolves each key a `plugin` Policy references through `secretRef`, and the guest signs, verifies and computes HMACs with it through handle-based crypto Host Functions, so key bytes never enter guest memory: `crypto_key_sign`, `crypto_key_verify` and `crypto_key_hmac` take the handle `rz_configure` received, the key's declaration fixing its algorithm, and signatures take the JWS form (RFC 7518: PSS with a salt as long as the hash, ECDSA as fixed-size r and s); an unknown handle is `ERR_INVALID` and an operation the declaration lacks the sticky `ERR_DENIED`. A `configSchema` property marked `x-ruralz-key: {algorithm, operations}`, `algorithm` a JWA name (HS256, HS384, HS512, RS256, RS384, RS512, PS256, PS384, PS512, ES256, ES384, ES512 or EdDSA) and `operations` from `sign` and `verify`, or `hmac` for the HS algorithms, holds a `SecretValue` whose JWK or PEM key, or raw HMAC secret, the Node resolves; `rz_configure` receives the key's handle in its place, the handles numbered from 1 in path order. Other secrets, such as a token a Plugin sets on upstream requests, are fields marked `x-ruralz-secret: true`, each holding a `SecretValue`, whose Node-resolved value `rz_configure` alone receives in its place and guest logs redact; like every `secretRef` value, they never appear in a Revision, diff, `/config/dump` or log, and a literal in a marked field is RZ-CFG-012. Keys MUST NOT appear in plaintext `config`. JWT signing is the `auth.jwt-sign` built-in Policy type ([JWT signing](08-security-and-identity.md#jwt-signing)), and `auth.upstream-oauth2` covers GCP authentication ([Security and identity](08-security-and-identity.md#upstream-authentication)), so neither needs a Plugin.
- **Streams.** The `onChunk` calls of one request never overlap, those of both directions included, so they share what `context.use` holds without a race. `chunk_read` returns the chunk as the call got it, whatever `chunk_replace` put in its place meanwhile. The last replacement of a call stands, and an empty one is no event in an event stream and an empty message elsewhere. One over `limits.maxChunkBytes`, or that the buffer budget has no room for, is `ERR_LIMIT` and leaves the chunk as it was.
- **Excluded.** Outbound calls, timers and shared queues (pack section 8.7 rule 6; OQ-wasm-plugin-system-5).

The WASI shim serves `wasi_snapshot_preview1`:

| WASI import | Capability | Shim result |
|---|---|---|
| `args_*`, `environ_*` | None | Success, zero entries |
| `fd_write` to fd 1 or 2 | `log.write` | One guest log line |
| `clock_time_get`, `clock_res_get` | `clock.read` | Host clock |
| `random_get` | `random.read` | Host random source |
| `proc_exit` | None | Trap, `RZ-PLG-001` |
| Other `fd_*`; `path_*`, `sock_*`, `poll_oneoff` | None | `EBADF` for `fd_*`, else `ENOSYS` |

*Figure 1: the host and guest boundary, where every import passes the Capability gate.*

```mermaid
flowchart LR
    subgraph nodez["Node: Ruralz Gateway (ruralzd)"]
        fc["Filter Chain executor"]
        disp["Plugin host dispatcher"]
        pool["Instance pool per configuration"]
        mgr["Pool manager: background instantiation"]
        lim["Limits: memory pages, deadline, call budget"]
        gate{"Capability granted in Plugin spec?"}
        hreq["Host Functions: request, response, consumer; credential headers need credentials.read"]
        hstr["Host Functions: stream chunks"]
        hctx["Host Functions: per-request context"]
        hst["Host Functions: state, one blocking call"]
        hobs["Host Functions: log and metrics"]
        hcry["Host Functions and WASI shim: crypto, clock, random"]
        deny["Denied: import fails the online check"]
    end
    subgraph guest["Guest sandbox: one wazero instance"]
        exp["Phase export such as rz_on_request_headers"]
        code["Plugin code and Ruralz PDK"]
        mem["Linear memory up to limits.memoryBytes"]
    end
    ss["State Store"]
    otel["OpenTelemetry collector"]
    fc -->|"Phase call"| disp
    disp -->|"take idle, wait at most 1 ms"| pool
    mgr -.->|"create, refill, recycle"| pool
    lim -.-> pool
    pool -->|"call with deadline"| exp
    exp --> code
    code --- mem
    code -->|"import ruralz.plugin.v1 or WASI"| gate
    gate -->|"granted"| hreq
    gate -->|"granted"| hstr
    gate -->|"granted"| hctx
    gate -->|"granted"| hst
    gate -->|"granted"| hobs
    gate -->|"granted"| hcry
    gate -->|"not granted"| deny
    hst --> ss
    hobs --> otel
```

*Figure 2: the Filter Chain invoking a Plugin Phase through Plugin ABI v1.*

```mermaid
sequenceDiagram
    autonumber
    participant FC as Filter Chain executor
    participant PH as Plugin host
    participant PL as Instance pool
    participant PM as Pool manager
    participant G as Guest instance (wazero)
    participant SS as State Store
    PM-)PL: keep idle instances ahead of demand, in the background
    FC->>PH: onRequestHeaders for Policy geo-block-default
    PH->>PL: take an idle instance, wait at most 1 ms
    alt none idle within the wait
        PL-->>PH: none
        PH-->>FC: RZ-PLG-005, or RZ-PLG-004 if the pool manager hit the Node cap or pool share, then failureMode
    else instance taken
        PL-->>PH: instance
        PH->>PH: bind request, Policy, Capability set, call budget, start call timer
        PH->>G: call rz_on_request_headers
        G->>PH: request_header_get for the edge-set country header
        PH->>PH: check request.headers.read and the Phase
        PH-->>G: value copied into guest memory
        opt state.read granted
            G->>PH: state_get, the one blocking call
            PH->>SS: GET under the Plugin key prefix, instance parked, timer stopped
            SS-->>PH: value or timeout
            PH-->>G: value or ERR_UNAVAILABLE
        end
        alt denied country
            G->>PH: response_send 403, needs response.send
            G-->>PH: return RESPOND
            PH->>PL: release instance
            PH-->>FC: short-circuit with 403, skip to onResponse and onLog
        else allowed
            G-->>PH: return CONTINUE
            PH->>PL: release instance
            PH-->>FC: continue with the next Policy
        end
    end
    Note over PH,PM: a trap or timeout discards the instance, failureMode decides, and the pool manager refills at a bounded rate
```

## Capabilities and sandboxing

### Deny-by-default

Capabilities are deny-by-default: a Plugin calls only imports whose Capability is in `Plugin.spec.capabilities`; the online check rejects artifacts needing more (RZ-CFG-028).

| Capabilities | Risk | `ruralz bundle audit` finding |
|---|---|---|
| `credentials.read`, `request.body.read` | High | Credential exposure; `credentials.read` is always flagged |
| `request.headers.read` | Medium | None |
| `response.body.read`, `stream.read` | Medium | Payload exposure |
| `response.send` | Medium | Plugin can deny traffic |
| `state.read`, `state.write` | Medium | Adds a State Store round trip |
| `request.headers.write`, `request.body.write`, `consumer.read`, `response.headers.write`, `response.body.write`, `stream.write` | Medium | None |
| `log.write`, `metrics.write` | Low | Exfiltration path with a High-risk read or `state.write` |
| `clock.read`, `random.read`, `request.metadata.read`, `response.headers.read`, `context.use`, `crypto.use` | Low | None |

Additional rules:

- `ruralz bundle audit` also reports unused grants, key-like values in plaintext `config`, warm reservations above 50% of the Node cap (target), `state.*` pools with a guaranteed parked bound below 16 (target), and, as errors, `state.*` pools with N below 4 and enforcing Plugins (`response.send`, body or stream writes) set to `open`, which a fault breaker trip bypasses.
- `ruralz bundle diff` flags `capabilities` and `image` changes, a `credentials.read` grant included, with impact `plugin` and `security` ([Configuration model](02-configuration-model.md#diff-semantics)).
- `phases` fixes scope (RZ-CFG-020); Upstream-scoped Plugin Policies run only in their upstream leg (pack section 8.12).
- The runtime of a PDK can link more than its Plugin uses: the engine of the TypeScript PDK links every Host Function, and the runtime of a C# Plugin, Planned (M4: Traffic and Plugins), functions of WASI 0.2. `ruralz plugin build` puts an [import shim](#import-shim) in the place of what the Plugin does not declare, so no Plugin grants a Capability for its runtime's sake.

### Sandbox layers

| Layer | Isolation it provides |
|---|---|
| Memory | Bounds-checked linear memory per instance, checked accessors |
| Authority | No filesystem, sockets, environment or threads; every effect is a gated import |
| Resources | Page limit, deadline, budget, pool share, parked bound, fault breaker, Node cap |
| Data | No key bytes, TLS keys, upstream-auth credentials, or other Policies' state keys and secrets; a Plugin sees only its own Policy's secret fields, in `rz_configure`, and client credential headers only with `credentials.read`; reused instances may retain data (PT-11) |
| Faults | Traps become `RZ-PLG` results and the instance is discarded |

These layers realize TB-2 ([System overview](01-system-overview.md#trust-boundaries)).

## Packaging

### OCI artifact

A Plugin is an OCI artifact referenced by `Plugin.spec.image` with a required `@sha256:` digest (RZ-CFG-021), fetched with `oras-go` and verified with `sigstore-go` ([tech stack catalog](../engineering/01-tech-stack-and-libraries.md#library-catalog)). A file-mode Node pulls it from the registry the image names, as it pulls the policy artifacts of `authz.opa` and `authz.cedar` and each pinned `image` ([Content pinned by digest](02-configuration-model.md#content-pinned-by-digest)), since a Bundle names these registries: every connection goes through the egress guard, which refuses the addresses of [Secrets](08-security-and-identity.md#secrets) rule 6 unless `RURALZ_FETCH_ALLOW` holds them, and no credential goes to another host than its own; in Control mode only the hosts of Ruralz Control's `registries[]` allowlist serve pulls, and those its entries name for redirects. A registry, or a blob store it redirects to, of which the guard admits no address is a lasting RZ-CFG-028, RZ-CFG-054 for a policy artifact or RZ-CFG-063 for a pinned `image`: the Node rejects the Revision once and asks again only for a changed source, or after a restart with other settings. The manifest must have the layout below, exactly one layer of media type `application/wasm` over a config of media type `application/vnd.ruralz.plugin.config.v1+json`, else RZ-CFG-028; a layer above the 32 MiB artifact size limit is RZ-CFG-048 before it is fetched, and a signature that does not pass is RZ-CFG-033. The pull keeps the 64 MiB and 30 s fetch limits (target) of [OCI Revisions](08-security-and-identity.md#signed-revisions-and-plugin-artifacts). A Node caches the artifact by digest under `${RURALZ_DATA_DIR}/cache/oci/sha256/`, verifies every cached blob against its digest and its signature under the trust policy in force whenever it reads it, so a restarted Node boots Last-Known-Good while the registry is down, and after each activation keeps only the artifacts that the active Revision, the candidate and Last-Known-Good name ([Data plane](03-data-plane.md#durable-and-shared-state)).

In file mode a Node authenticates to registries with the credentials in the file `RURALZ_REGISTRY_AUTH_FILE` names ([Node process configuration](04-control-plane-and-gitops.md#node-process-configuration)), each sent only to its own host. In Control mode Nodes pull through Ruralz Control's [Plugin pull relay](04-control-plane-and-gitops.md#plugin-pull-relay), a pull-through disk cache that alone holds registry credentials, so pull fan-out ends at Ruralz Control; they verify every relayed artifact's digest and signature as they verify a registry pull.

A Control-mode Node dials the relay as it dials the Control Stream, with its current certificate, the server CA pinned and past the egress guard and any proxy, over one connection per pull, and sends no credential and follows no redirect. No answer, and an answer of 401, 403, 404, 429 or 5xx, is a transient RZ-CFG-028, RZ-CFG-054 for a policy artifact or RZ-CFG-063 for pinned content, since the relay may not have fetched the artifact yet or not know the Node's new certificate; a wrong layout, digest or signature is deterministic. A Plugin the Node already loaded is checked again when an activation finds another trust policy in force.

| Part | Media type (proposed) | Content |
|---|---|---|
| Manifest | OCI image manifest, artifact type `application/vnd.ruralz.plugin.v1` | One config and one layer |
| Config | `application/vnd.ruralz.plugin.config.v1+json` | The `ruralz.plugin.v1` artifact config message `ArtifactConfig` in its JSON encoding: ABI, Phases, Capabilities, `configSchema`, PDK version, as `abi`, `phases`, `capabilities`, `configSchema` and `pdkVersion` |
| Layer | `application/wasm` | The guest binary |
| Signature | OCI referrer holding a Sigstore bundle | Publisher identity, keyless OIDC or key |

The inline `Plugin.spec` stays authoritative over the config blob, which neither a Node nor the online stage fetches ([Configuration model](02-configuration-model.md#validation-and-diff-semantics)).

### Signing and verification

Publishers sign at `ruralz plugin push` with Sigstore, keyless or with a key, as an OCI referrer (pack section 8.14), and push verifies the signature under its trust policy before it uploads anything ([Plugin verbs in detail](../reference/01-cli-and-api-surface.md#plugin-verbs-in-detail)). Keyless signing takes an OIDC token from `SIGSTORE_ID_TOKEN` or GitHub Actions, a certificate from Fulcio for an ephemeral ECDSA P-256 key, a dsse 0.0.1 entry in each Rekor v1 log and a timestamp from each timestamp authority the signing configuration selects, through Ruralz's own clients ([Library catalog](../engineering/01-tech-stack-and-libraries.md#library-catalog)). The online stage and activation verify offline against local trust roots, the `plugins` policy of the trust policy file, or on a Control-mode Node the [Plugin trust policy of its anchor set](08-security-and-identity.md#signed-revisions-and-plugin-artifacts): `enforce` by default; `warn` in `ruralz dev run`, which gives the `ruralzd` it launches a copy of `RURALZ_TRUST_POLICY_FILE` with that mode, or a file holding only it ([CLI and API surface](../reference/01-cli-and-api-surface.md#plugin-ai-and-development-verbs)); `off` degraded (`plugin_signature_off`); failure is RZ-CFG-033. Referrers written by cosign should verify (hypothesis), checked in CI. Air-gapped installs copy artifacts and referrers by digest.

### Plugin commands

| Command | Role in packaging |
|---|---|
| `ruralz plugin init` | Scaffold a PDK project, `plugin.yaml` and tests, pinning this CLI's PDK version |
| `ruralz plugin build` | Compile with TinyGo or cargo, check the module as activation does, derive Phases and Capabilities; for TypeScript, bundle the script and link it to the PDK's engine behind the [import shim](#import-shim); for C#, Planned (M4: Traffic and Plugins), compile with the .NET SDK and put that shim in the place of the WASI functions its runtime imports |
| `ruralz plugin test` | Run `ruralz.plugintest.v1` cases on the same wazero host and limits as `ruralzd` |
| `ruralz plugin push` | Publish to an OCI registry with its `ArtifactConfig`, sign, verify, print the digest |
| `ruralz plugin inspect` | Show ABI, Phases, Capabilities, digest and signatures, flagging a module that disagrees with its `ArtifactConfig` |

The example Bundle's `geo-block` uses the Rust PDK, which needs no WASI. Its country header MUST come from a trusted edge that overwrites client values; otherwise use `authz.geoip`.

```yaml
apiVersion: ruralz/v1beta1
kind: Plugin
metadata:
  name: geo-block
spec:
  image: ghcr.io/acme/ruralz-plugins/geo-block:1.4.0@sha256:fc37c2971bb6e82aa12a871aed718818afcf45ab42bd093f0cf52f4ad8045435
  abi: ruralz.plugin.v1
  phases: [onRequestHeaders]
  capabilities: [request.headers.read, response.send, log.write]   # imports beyond these fail activation
  limits: {memoryBytes: 16Mi, timeout: 5ms}                        # the defaults, stated explicitly
  configSchema:
    type: object
    required: [denyCountries]
    properties:
      denyCountries: {type: array, items: {type: string, pattern: "^[A-Z]{2}$"}}
    x-ruralz-validations:
      - rule: "self.denyCountries.size() <= 50"
        message: "at most 50 countries"
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata:
  name: geo-block-default
spec:
  type: plugin
  plugin: geo-block
  filterClass: authz          # closed only: a trap or timeout rejects with 403
  failureMode: closed
  config:
    denyCountries: ["AQ"]
```

## Hot-swap lifecycle

A Plugin changes only through a new Revision, so every swap rides the Hot Reload of [Compile before swap](01-system-overview.md#compile-before-swap).

1. **Fetch.** From the artifact cache, or a pull by digest: from the registry in file mode, through Ruralz Control's relay in Control mode.
2. **Verify.** Digest and Sigstore signature, before compilation.
3. **Compile.** Once per digest, after the structure check.
4. **Warm.** Unchanged pools carry over ([Compile before swap](01-system-overview.md#compile-before-swap) step 3). Replacement pools warm to their predecessor's 1-minute peak busy count plus headroom (target), within share and swap headroom, auth and authz first; other new pools warm to 1, or 0 if they do not fit, never a NACK. Replaced pools trim idle instances to max(1, busy) (target). At boot `/readyz` turns 200 only after warming (pack section 8.5).
5. **Swap.** One atomic snapshot swap publishes the new Filter Chains.
6. **Serve pinned.** In-flight requests take later Phases, `onChunk` and `onLog` included, from their snapshot's pools, so none is dropped or sees two versions.
7. **Retire.** At zero pinned requests, or when the K = 2 retired-snapshot limit (target) closes pinned streams, the pools no live snapshot holds close, and with a digest's last pool its runtime and compilation cache, once no activation, fill or abandoned compile works in them any more, which frees its code at the next garbage collection; a rollback recompiles from the artifact cache.

Warm minimums that can never fit the cap are RZ-CFG-052, which validation reports; other failures before step 5 NACK per [Failure semantics](#failure-semantics-and-the-rz-plg-registry).

*Figure 3: Plugin lifecycle on one Node, from fetch to retire.*

```mermaid
stateDiagram-v2
    state "Fetching by digest" as Fetching
    state "Verifying digest and signature" as Verifying
    state "Compiling once per digest" as Compiling
    state "Warming pool and configure" as Warming
    state "Ready in candidate snapshot" as Ready
    state "Active in the active Revision" as Active
    state "Serving pinned requests" as Pinned
    state "Rejected, deterministic NACK" as Rejected
    state "Quarantined as lagging, transient NACK" as Quarantined
    [*] --> Fetching
    Fetching --> Fetching: registry unavailable, retry with backoff
    Fetching --> Verifying: artifact cached or pulled
    Verifying --> Compiling: digest and signature valid
    Verifying --> Rejected: digest mismatch or bad signature
    Compiling --> Compiling: compile timeout, retry with backoff
    Compiling --> Warming: structure, exports and imports match the Plugin spec
    Compiling --> Rejected: size, structure or compile error, Capability excess
    Warming --> Warming: configure timeout, retry with backoff
    Warming --> Ready: rz_configure accepted, pools warmed or deferred
    Warming --> Rejected: config rejected
    Fetching --> Quarantined: retries exhausted
    Compiling --> Quarantined: retries exhausted
    Warming --> Quarantined: retries exhausted
    Quarantined --> [*]: active Revision kept
    Ready --> Active: atomic snapshot swap
    Active --> Active: faulted or recycled instance replaced in the background
    Active --> Pinned: a newer Revision is active
    Pinned --> Retired: last pinned request done or snapshot limit reached
    Rejected --> [*]: active Revision kept
    Retired --> [*]: instances and compiled code closed, memory released
```

### Canary percentage

In Control mode a Plugin change follows the Cluster's `spec.rollout`: with `strategy: canary`, `canary.percent` of Nodes run it for `canary.bake` while gates (proposed: Plugin trap, timeout and pool-exhaustion rates) evaluate; `autoRollback: true` reverts per pack section 8.3. Gates read the per-Revision request, 5xx and rejection counters that Nodes report in heartbeats and, where a gate names one, an external metrics store ([Rollout plan, batches and gates](04-control-plane-and-gitops.md#rollout-plan-batches-and-gates)).

A per-request canary pairs two `plugin` Policies in separate slots with `when` expressions X and !(X), guarded with `has()` since an erroring `when` runs a `closed` Policy. Auth and authz classes MUST split on authenticated attributes, never client headers. Weighted splits need a field (OQ-wasm-plugin-system-2); file mode has no canary unless CI runs one ([System overview](01-system-overview.md#deployment-modes)).

## SDK matrix

Each PDK exports the four required functions, so a Plugin author exports only the Phases of `spec.phases`; wraps every Host Function in a typed call that returns its value and its error, a Go `(value, error)`, a Rust `Result`, in TypeScript a value or a thrown `HostError`, and in C# a value or a thrown `HostException`, the error carrying the ABI's `Err` constant; generates its constants from the `ruralz.plugin.v1` proto package; zeroes every buffer that held host data; and MUST pass the ABI conformance suite. PDKs are Apache-2.0 under `sdk/`, each published on a version of its own ([Publishing the PDKs](../engineering/04-release-versioning-and-compatibility.md#publishing-the-pdks)). One that needs an experimental toolchain, as C# does, is marked experimental here, in its package and in the output of `ruralz plugin`.

| Language | Toolchain target | PDK | Phases | Milestone | Notes |
|---|---|---|---|---|---|
| Rust | `wasm32-unknown-unknown` and `wasm32v1-none`, Rust 1.100.1 | `ruralz-pdk` crate | All, including `onChunk` | | Reference PDK: `no_std` with `alloc` and no dependencies, so no WASI; the `allocator` feature is a size-class allocator over the linear memory, `panic-handler` a panic handler that traps, and the `plugin!` macro emits the required exports, with an optional configure function; Phases are `#[unsafe(no_mangle)]` functions; 16 MiB suggested (hypothesis) |
| Go / TinyGo | TinyGo, verified at 0.45.0, as a WASI reactor (`-target=wasip1 -buildmode=c-shared`); standard Go is not supported | `github.com/ravindu-rev/ruralz/sdk/go`, its own module | All, including `onChunk` | | Phases are `//go:wasmexport` functions; a package initializer, which `_initialize` runs, registers the configure handler with `pdk.SetConfigure`; the TinyGo runtime imports WASI's clock, random and `fd_write`, so its Plugins, the scaffold included, grant `clock.read`, `random.read` and `log.write`; 32 MiB suggested (hypothesis) |
| TypeScript | QuickJS-ng for `wasm32-unknown-unknown`, prebuilt; esbuild, which needs Node.js 18 or newer ([source](https://registry.npmjs.org/esbuild/0.28.2)), bundles the script | `@ruralz/pdk`, an npm package | All, including `onChunk` | M3 | An exported function per Phase ([TypeScript PDK](#typescript-pdk)); [import shim](#import-shim), no WASI; 16 MiB suggested (hypothesis), of which an instance starts with 1 MiB or less (hypothesis) |
| C# (experimental) | .NET 10 for `wasi-wasm`, compiled ahead of time by NativeAOT-LLVM, an experiment of the .NET team ([source](https://github.com/dotnet/runtimelab/tree/feature/NativeAOT-LLVM)) that runs on Windows x64 and on Linux x64 and arm64 | `Ruralz.Pdk`, a NuGet package | All, including `onChunk` | Planned (M4: Traffic and Plugins) | A static class with a method per Phase ([C# PDK](#c-pdk)); [import shim](#import-shim) over WASI 0.2; 16 MiB suggested (hypothesis), of which an instance starts with 15 MiB or less (hypothesis), the most of any PDK |
| AssemblyScript, C, Zig | Community PDKs from this specification | None from Ruralz | Any | Not planned | Specification and conformance suite |
| Python | None selected | None | None | Not planned (OQ-wasm-plugin-system-11) | Revisit after M3 |

Example Plugins ship under `examples/plugins/`, each in Go (TinyGo) and Rust, with a README whose Plugin and Policy YAML the integration tests run:

| Example | Config | Behavior | Capabilities |
|---|---|---|---|
| `header-rewrite` | `name`, an RFC 9110 token, and `value`, both required | `onRequestHeaders` sets request header `name` to `value`, replacing any value the client sent; a header the host refuses to write cannot decide, so `failureMode` applies | `request.headers.write`, `log.write` |
| `hmac-auth` | `key`, an `x-ruralz-key` HS256 field with operation `hmac`, so the key never enters guest memory; `toleranceSeconds`, 1 to 3600, default 300 | `onRequestBody` checks `x-signature-timestamp`, Unix seconds, against `clock_now` within the tolerance, and compares `x-signature`, the hexadecimal HMAC-SHA256 of `<timestamp>.<body>` under the key, in constant time; a missing, stale or wrong signature gets 401 through `response_send`. Its Policy is in the `auth` class | `request.headers.read`, `request.body.read`, `crypto.use`, `clock.read`, `response.send` |
| `consumer-counter` | `windowSeconds`, 1 to 86400, default 60 | Behind an authentication Policy, `onRequestHeaders` increments, by `state_incr`, the `rzplg:` key of the Consumer's name, which expires `windowSeconds` after the Consumer's first request, and keeps the count in the request's context; `onResponse` answers it in `x-consumer-count`. A request without a Consumer, or one the State Store cannot count, gets no header | `consumer.read`, `state.write`, `context.use`, `response.headers.write`, `log.write` |

The Go builds also need `clock.read`, `random.read` and `log.write`, which the TinyGo runtime's WASI imports request, so each README's Plugin grants the Capabilities of both builds. Each Go example is a module of its own, whose `replace` directive points at `sdk/go`; the Rust examples are the crates of one Cargo workspace in `examples/plugins`, with the PDK's pinned toolchain and a committed `Cargo.lock`. The integration suite `test/integration/plugins` builds each, pushes it as a signed artifact and runs it on `ruralzd` ([Integration tests](../engineering/03-testing-and-quality-strategy.md#integration-tests)).

### TypeScript PDK

The TypeScript PDK runs a Plugin's script on QuickJS-ng ([source](https://github.com/quickjs-ng/quickjs)), a JavaScript engine in C. Ruralz builds the engine for `wasm32-unknown-unknown` with the Rust bindings of `rquickjs-sys` ([source](https://github.com/DelSkayn/rquickjs)), behind the exports of Plugin ABI v1 and on the Rust PDK's Host Function wrappers. It imports Host Functions alone, no WASI function, so no Plugin grants a Capability for the engine's sake. The npm package `@ruralz/pdk` carries that engine prebuilt and the typed functions a script imports, so an author needs Node.js and no C or Rust toolchain ([TypeScript PDK toolchain](../engineering/02-repository-layout-and-conventions.md#typescript-pdk-toolchain)).

| Aspect | Rule |
|---|---|
| Script | `src/plugin.ts` with what it imports, bundled into one ES module that `_initialize` evaluates. The engine runs ECMAScript 2024 without `Intl` and `Atomics`, in the UTC time zone, and has no API of Node.js, a browser or a network. A script that throws, or awaits a promise nothing settles, as it loads fails the activation (RZ-CFG-051) |
| Phases | The script exports one function per Phase, named as the Phase, such as `onRequestHeaders`. It returns `CONTINUE`, `RESPOND`, `END_STREAM` or `CANNOT_DECIDE`; anything else is an invalid result, `RZ-PLG-007` |
| Config | An exported function `configure` receives the config, parsed, and refuses it by returning `false` or by throwing (RZ-CFG-051); without one every config is accepted. A `Key` of the PDK signs, verifies and computes HMACs with a handle the config holds |
| Values | Text is UTF-8. A byte that is not reads as U+FFFD, and a second function returns a header or context value as the bytes received. Bodies and chunks are `Uint8Array`, 64-bit integers `bigint` |
| Host errors | `ERR_ABSENT` reads as `undefined`, and the `ERR_INVALID` of a signature as `false`. Any other error of a Host Function throws a `HostError`, which holds the ABI's constant and the function's name. One the script does not catch, and a sticky one even when it does, makes the Phase return cannot-decide, and the instance lives on |
| Exceptions | Any other uncaught exception, or a rejected promise nothing handles, traps, `RZ-PLG-001`, so the instance is discarded with the script's state. Each uncaught error leaves a line in the guest log, with its stack as positions in `build/plugin.js`, when the Plugin holds `log.write` |
| Promises | A Phase function and `configure` may be `async`. No Host Function waits, so every promise settles before the call ends or never does; a Phase that returns one that never does is an invalid result, `RZ-PLG-007` |
| Clock and randomness | `Date` reads the clock through `clock.read`, `Math.random` the random source through `random.read`; without the Capability a use of either throws the `HostError` of an undeclared call. Without `random.read` the engine seeds its hash tables alike in every instance |
| State | A module variable lasts as long as its instance, which serves many requests one after another. Per-request state goes through `context.use` |
| Limits | An endless loop, in a regular expression too, ends at the deadline, `RZ-PLG-002`; an allocation past `limits.memoryBytes` is the exception `out of memory`, `RZ-PLG-003` when uncaught; a recursion about 1,000 calls deep (hypothesis) throws a `RangeError` |
| Host data | The engine's heap zeroes every block it frees. A value read from the host leaves no copy once the script holds no reference to it: at once, or for values that refer to each other at the engine's next collection |

A script is interpreted, inside a guest whose loops the runtime interrupts, so computing costs more than in Go or Rust; what a script leaves to the host, such as cryptography, does not. The [Performance model](#performance-model) states both. A Plugin that computes much raises `limits.timeout` or uses the Go or Rust PDK.

### C# PDK

Planned (M4: Traffic and Plugins). The C# PDK compiles a Plugin, together with the part of the .NET runtime that the Plugin uses, into one WebAssembly module. The compiler is NativeAOT-LLVM, an experimental fork of .NET's ahead-of-time compiler ([source](https://github.com/dotnet/runtimelab/tree/feature/NativeAOT-LLVM)). The NuGet package `Ruralz.Pdk` carries the typed calls of the Host Functions, a source generator that writes the exports of Plugin ABI v1, and the build files that set the compiler up for a Node. An author needs the .NET SDK and the WASI SDK in the versions that a project pins ([C# PDK toolchain](../engineering/02-repository-layout-and-conventions.md#c-pdk-toolchain)).

**This PDK is experimental**, as its compiler is:

- **No promise of support.** The .NET team keeps experiments that may or may not become part of .NET ([source](https://github.com/dotnet/runtimelab)). A later compiler can need another version of the PDK, or end.
- **Packages of its own feed.** The compiler is a set of prerelease packages that the .NET team publishes on a feed for its experiments ([source](https://github.com/dotnet/runtimelab/tree/feature/NativeAOT-LLVM#samples)), not on nuget.org, and without a signature. A project takes these packages, and no others, from that feed, and the content hash of each in the project's lock file is what holds them to the bytes the PDK was tested with.
- **Few platforms.** It runs on Windows x64 and on Linux x64 and arm64 with glibc. `ruralz plugin build` refuses a C# project on any other platform, macOS included. The other commands of `ruralz plugin` run wherever the CLI does.
- **The marks.** `ruralz plugin init` and `ruralz plugin build` say on standard error that the PDK is experimental, its README says so first, and its version stays below 1.0.0.

| Aspect | Rule |
|---|---|
| Plugin class | One static class has the attribute `[Plugin]`. The generator writes the exports for its methods while the project compiles, so a module looks nothing up by reflection and makes no code at run time |
| Phases | A static method without parameters per Phase, named as the Phase in Pascal case, such as `OnRequestHeaders`. It returns a `PhaseResult`: `Continue`, `Respond`, `EndStream` or `CannotDecide`; any other number is an invalid result, `RZ-PLG-007` |
| Config | A static method `Configure` receives the config, parsed as a `JsonElement` or as JSON text in a `ReadOnlySpan<byte>`, and refuses it by returning `false` or by throwing (RZ-CFG-051); without one every config is accepted. A `Key` of the PDK signs, verifies and computes HMACs with a handle the config holds |
| Values | Text is UTF-8. A byte that is not reads as U+FFFD, and a second method, whose name ends in `Bytes`, returns a header or context value as the bytes received. Bodies and chunks are bytes |
| Host errors | `ERR_ABSENT` reads as `null`, and the `ERR_INVALID` of a signature as `false`. Any other error of a Host Function throws a `HostException`, which holds the ABI's constant and the function's name. One the Plugin does not catch, and a sticky one even when it does, makes the Phase return cannot-decide, and the instance lives on |
| Exceptions | Any other uncaught exception traps, `RZ-PLG-001`, so the instance is discarded with the Plugin's state. Each uncaught error leaves a line in the guest log, with its type and message and without a stack, when the Plugin holds `log.write` |
| Capabilities | The module imports the Host Functions that the Plugin's code reaches, and no others. A call of one whose Capability the Plugin does not declare fails the build |
| Clock and randomness | `DateTime.UtcNow` and `Stopwatch` read the host's clock through `clock.read`, each reading one call of a Host Function; `Random` and `Guid.NewGuid` read the host's random source through `random.read`. The [import shim](#import-shim) says what they find without the Capability. The static methods of `Regex` need `random.read` too, for the cache that they keep; `new Regex` and `[GeneratedRegex]` do not |
| State | A static field lasts as long as its instance, which serves many requests one after another. The fields of the Plugin class are initialized before `Configure` runs, so an exception in one fails the activation (RZ-CFG-051). Per-request state goes through `context.use` |
| Limits | An endless loop ends at the deadline, `RZ-PLG-002`. An allocation past `limits.memoryBytes` is an `OutOfMemoryException`, `RZ-PLG-003` when uncaught; a heap with no room for the exception either ends the call with that code at once. A recursion that is too deep traps, `RZ-PLG-001`, with the line `stack overflow` where the references that its methods keep pass 1 MiB, which is about 260,000 calls that keep one each (hypothesis) |
| Host data | The package zeroes every buffer that held host data. A value that the Plugin received stays in its heap until the collector gives that memory to another object |

A Plugin has .NET's own library as far as the sandbox serves it:

| Part of the library | In a Plugin |
|---|---|
| Collections, text, LINQ, `decimal`, regular expressions | Work |
| JSON | `JsonDocument` works, and so does a serializer with a `JsonSerializerContext`, whose code is written as the project compiles ([source](https://learn.microsoft.com/en-us/dotnet/standard/serialization/system-text-json/source-generation)). One without looks types up at run time: it throws, and the build warns of it |
| Tasks and threads | An `async` method runs to its end, as no Host Function waits. A new thread, and waiting for a task that has not ended, throw a `PlatformNotSupportedException`; a timer never fires |
| Files, environment, arguments | There are none: a path is not found, and the lists are empty |
| `Console` | A write is a line of the guest log, with `log.write`; a read finds the end of the input |
| Sockets and HTTP | The build refuses a module that reaches them |
| `System.Security.Cryptography`, `System.IO.Compression` | Throw. `Host.ComputeDigest`, `Host.ComputeHmac`, `Host.GetRandomBytes` and `Key` stand in for the first |
| Cultures and time zones | The invariant culture and UTC, and no others |
| `Environment.Exit`, `Environment.FailFast` | Trap, `RZ-PLG-001` |

**Memory.** The garbage collector takes memory for the heap in segments of 4 MiB, up to `limits.memoryBytes`, and frees what no object of the Plugin holds however many calls an instance serves. What has no room after a collection is `RZ-PLG-003`. An instance starts with 15 MiB or less (hypothesis), so the default of 16 MiB leaves a Plugin about 3.5 MiB for the objects it holds at a time (hypothesis), 32 MiB about 18 MiB (hypothesis) and 64 MiB about 45 MiB (hypothesis). Raising `limits.memoryBytes` is therefore the way to a larger heap.

**Large bodies.** An array of 85,000 bytes or more goes to the segments for large objects ([source](https://learn.microsoft.com/en-us/dotnet/standard/garbage-collection/large-object-heap)), and has to fit into one. At the defaults a Plugin reads a body of 1 MB, turns it into text and replaces it (hypothesis), and fails at the text of one of 1.5 MB (hypothesis); with 32 MiB it does so for 2.5 MB (hypothesis). The property `RuralzHeapSegmentSize` of the project file sets another size for the segments, a power of two from 4 MiB to 1 GiB. An instance takes three of them at its start, so segments of 8 MiB need a limit of 32 MiB (hypothesis).

The generator refuses a Plugin class that it cannot export, with the place in the source:

| Error of the build | Cause |
|---|---|
| `RZPDK001` | No class has the attribute `[Plugin]` |
| `RZPDK002` | More than one class has it |
| `RZPDK003` | The Plugin class is not static, is generic, or is one that the rest of the project cannot use, such as a private one in another class |
| `RZPDK004` | The Plugin class has no method that is named as a Phase |
| `RZPDK005` | A method named as a Phase is not static, is private, has parameters, or returns no `PhaseResult` |
| `RZPDK006` | There is more than one `Configure`, or it is not static, is private, or takes or returns something else |
| `RZPDK007` | A method that is not private returns a `PhaseResult` and is named as no Phase |

The [Performance model](#performance-model) states what a call and an instance cost. Parsing a large body can take longer than the default `limits.timeout`, which such a Plugin raises; one that has to stay small or start fast uses the Rust or Go PDK.

### Import shim

An engine cannot know what a script will call, so the one of the TypeScript PDK imports every Host Function and exports every Phase. A Plugin made of it as it is would request every Capability. `ruralz plugin build` therefore links the script and the engine into a module of the Plugin's own, whose imports state what the Plugin does, as those of a Go or Rust Plugin do:

| Part of the module | Rule |
|---|---|
| Calls | Each Host Function is a JavaScript module of its own for a script, `ruralz:` and its name in the ABI, which the functions of `@ruralz/pdk` import. esbuild drops those that nothing in the script reaches and names the rest ([source](https://esbuild.github.io/api/#metafile)). The engine itself calls `log`, `clock_now` and `random_bytes`, for the line about an uncaught error, `Date`, `Math.random` and its seeds |
| Imports | An import stays when the script or the engine calls the function and the Plugin declares its Capability. A function of the module that returns `ERR_DENIED` takes the place of every other one |
| Exports | The four required functions, `_initialize`, the memory, and the Phases among the names the script exports |
| Script | A data segment of its own, in pages added at the end of the memory the engine starts with, so a longer script raises the module's memory minimum. The engine finds it by an address the module holds beside its length |

- **An undeclared call** fails in the guest as the ABI says: the script gets a `HostError` of `ERR_DENIED`, which is sticky, and the Phase returns cannot-decide whether or not the script catches it. The host sees neither the call nor its error, so the code is `RZ-PLG-011` where a denied call that reached it has `RZ-PLG-006`; `failureMode` applies to both alike. `ruralz plugin build` warns of every such call, naming the Host Function and the Capability.
- **The checks stay.** The build, the online stage and activation hold the module's imports to `spec.capabilities` and its Phase exports to `spec.phases`, as those of any other module (RZ-CFG-028). An import of a module other than the ABI's, or of a Host Function that the script calls and this release of the CLI does not know, is never replaced, so they refuse it.
- **The linker** is Ruralz code in the CLI. It takes the engine as untrusted input, refuses what is not WebAssembly 2.0, and is a [fuzz target](../engineering/03-testing-and-quality-strategy.md#fuzzing).
- **Reproducible.** One engine, script and set of Capabilities give the same bytes on every platform, and a bundle names no path of the machine it was made on, so a project built twice from one lockfile has one digest.

**WASI 0.2 of a C# Plugin.** Planned (M4: Traffic and Plugins). The .NET runtime stands on the C library of the WASI SDK, which imports functions of WASI 0.2 ([source](https://github.com/WebAssembly/WASI/tree/v0.2.0/preview2)). A Node has none of them. `ruralz plugin build` puts a function of the module's own in the place of each: it does without the host, or calls the host's WASI shim ([Host Function table](#host-function-table)) where the Plugin declares the Capability for it. The imports of Host Functions stay as the compiler wrote them.

| WASI 0.2 | In the module |
|---|---|
| Environment variables, arguments, working directory, directories, terminals | None of them exist |
| Standard input | It is at its end |
| Standard output and standard error | With `log.write` a write is one line of the guest log, at the level `info` or `error`; without it, it goes nowhere |
| `wasi:io/poll` | Everything is ready at once, as nothing in a Plugin waits |
| `wasi:clocks/monotonic-clock` | With `clock.read` the clock of the host; without it a counter that goes on by 1 ms at each reading, which tells no time |
| `wasi:clocks/wall-clock` | With `clock.read` the clock of the host; without it the call traps, after the line `the wall clock needs the Capability clock.read` |
| `wasi:random/random`, `wasi:random/insecure` | With `random.read` the random source of the host; without it the call traps, after the line `random bytes need the Capability random.read` |
| `wasi:random/insecure-seed` | With `random.read` bytes of the host's random source; without it the same ones in every instance |
| `wasi:cli/exit`, and the files of `wasi:filesystem/types` | The call traps; no Plugin can open a file |
| Any other import, `wasi:sockets` and `wasi:http` among them | The build refuses the module, and names the import |

- **A trap rather than a stand-in.** A Plugin without the Capability gets no made-up time, and no bytes that it could take for random ones. Seeds are another matter: WASI lets them be the same each time ([source](https://github.com/WebAssembly/wasi-random/blob/v0.2.0/wit/insecure-seed.wit)). Hash tables whose seeds are known can be made slow by chosen keys, so a Plugin that keys a table by what clients send SHOULD hold `random.read`.
- **The budget of calls.** Each reading of the host's clock and each line counts toward the 1,000 calls of Host Functions that a Phase call may make, as a call of the host's shim does. Past it the monotonic clock goes on by 1 ms at each reading and never goes back, so that a loop which waits by the clock ends; the host reports `RZ-PLG-006` all the same.
- **The linker and its output.** It is the same code in the CLI, with a fuzz target of its own. One project gives the same bytes in every directory of a platform, from the same packages, .NET SDK and WASI SDK, all of which the project pins.

## Developer experience and test harness

### Inner loop

```bash
ruralz plugin init geo-block
ruralz plugin build
ruralz plugin test
ruralz plugin push ghcr.io/acme/ruralz-plugins/geo-block:1.4.0
ruralz plugin inspect ghcr.io/acme/ruralz-plugins/geo-block:1.4.0
ruralz bundle validate --online ./shop-bundle
ruralz dev run ./shop-bundle
```

`ruralz plugin test` uses production limits; `ruralz dev run` uses Hot Reload and `warn` signatures (OQ-wasm-plugin-system-7). Extra flags are proposals for [CLI and API surface](../reference/01-cli-and-api-surface.md).

### Test harness

The harness is `internal/pluginhost/harness`: it loads a Plugin binary on the Plugin host and limits a Node runs, through the `plugin` Filter's own activation, and makes in-process Phase calls on exchanges a test builds, with the host fakes below; `ruralz plugin test` and the ABI conformance suite run on it. Its clock starts the guest's time where a case sets it and moves it with a base clock, on which the call deadline, the instantiation limit and the State Store fake's timeouts and latency run: real time in `ruralz plugin test`, so a case meets the limits a Node enforces, and a manually advanced clock in Ruralz's suites, where a limit fires only when the test advances it ([Hermetic rule scope](../engineering/03-testing-and-quality-strategy.md#hermetic-rule-scope)). A State Store call slower than the Policy's `stateStoreTimeout`, the Gateway default when unset, fails with a timeout, as a Node's State client fails it.

| Test type | What it checks | Where it runs |
|---|---|---|
| Phase cases | Declarative inputs and expected actions, mutations and logs | `ruralz plugin test` |
| Host fakes | State Store, clock and random source with injectable failures, and State Store latency | `ruralz plugin test` |
| Limit cases | Traps, deadline, memory, budget and parking match `ruralzd` | `ruralz plugin test` |
| ABI conformance | Host Function, encoding and WASI tables; the Go/TinyGo, Rust and TypeScript scaffolds, and the C# one, Planned (M4: Traffic and Plugins), activate; a Plugin with only `request.headers.read` cannot read `authorization`; CONTINUE after an advisory error continues, after a sticky one gets `RZ-PLG-006`; a key handle signs, verifies and computes HMACs while no key byte reaches guest memory; secret fields reach only `rz_configure`, and guest logs redact them; no data crosses requests; trap, deadline and memory cases through each PDK's panic and allocation paths; a parked State Store call keeps its deadline | Ruralz CI, `test/conformance/plugin` ([Testing and quality strategy](../engineering/03-testing-and-quality-strategy.md#conformance-suites)) |
| Hot Reload case | A request spanning a swap finishes on the old version; a `state.read` swap at 20,000 requests/s (target) yields no `RZ-PLG-005` | Ruralz CI |
| Fuzzing | Malformed pointers, lengths, header writes, memory growth past the limit; the engines, scripts and modules that the linker of the [import shim](#import-shim) takes | Ruralz CI |
| End to end | A Route with the Plugin behind a local `ruralzd` | `ruralz test run` |

### Observability

Calls emit span `ruralz.filter.<name>`. [Observability](10-observability.md) defines `ruralz_plugin_call_duration_seconds`, `ruralz_plugin_call_overhead_seconds`, `ruralz_plugin_failures_total` (codes include `RZ-PLG-008` to `RZ-PLG-011`), `ruralz_plugin_pool_instances`, `ruralz_plugin_pool_wait_seconds`, `ruralz_plugin_memory_reserved_bytes`, `ruralz_plugin_guest_events_total`, `ruralz_plugin_guest_logs_total` and reason `plugin_pool_degraded`, shown while a fault breaker is open; disabled signatures show as `ruralz_node_degraded_info{reason="plugin_signature_off"}`.

## Performance model

One wazero host-call microbenchmark measured 47.62 ns ([source](https://github.com/wazero/wazero/issues/2466)); the only dated Wasmtime comparison is from 2023 ([source](https://00f.net/2023/01/04/webassembly-benchmark-2023/)). Ruralz states its own values below as targets and hypotheses (P10).

| Item | Value |
|---|---|
| Phase call overhead, pooled, deadline interruption on, p99 (WG-8) | 50 µs or less (target) |
| Host Function call, excluding copying | 0.2 µs or less (hypothesis) |
| Header-only Plugin Phase with its logic, p99 | 100 µs or less (target) |
| Taking an idle instance without contention | 1 µs or less (hypothesis) |
| Cold compile of a 2 MiB artifact on one core | 1 s or less (hypothesis) |
| Instance creation, `rz_configure` included | 1 ms or less typical, 100 ms at most (hypothesis) |
| Creation throughput, 8 cores, 4 workers | 4,000 per second typical, 40 at the maximum (hypothesis) |
| `state.read` reference pool ramp from 1 to 25 instances | 250 ms or less (target) |
| Compiled code per MiB of Wasm, on amd64 and arm64 | 4 MiB or less (hypothesis), the interim accounting factor of the [wazero study](#wazero-study) |
| Gateway-added p99 with long guest calls during garbage collection | 1 ms or less (target), checked by the [wazero study](#wazero-study) |
| TypeScript: header-only Phase with its logic | 10 µs or less typical (hypothesis) |
| TypeScript: 1,000 loop steps of a script, each with a `Map` access | 1 ms or less typical (hypothesis) |
| TypeScript: a 64 KiB JSON body, read and parsed | 3 ms or less typical (hypothesis) |
| TypeScript: instance creation, the script's evaluation and `rz_configure` included | 3 ms or less typical (hypothesis) |
| C#, Planned (M4: Traffic and Plugins): header-only Phase with its logic | 10 µs or less typical (hypothesis) |
| C#, Planned (M4: Traffic and Plugins): 1,000 loop steps, each with a `Dictionary` access | 0.5 ms or less typical (hypothesis) |
| C#, Planned (M4: Traffic and Plugins): a 64 KiB JSON body, read and parsed | 5 ms or less typical (hypothesis) |
| C#, Planned (M4: Traffic and Plugins): instance creation, `rz_configure` included | 5 ms or less typical (hypothesis) |

### Sizing

By Little's law, busy instances per pool ≈ call rate × (guest time + State Store wait) (hypothesis):

| Plugin | Assumptions | Busy instances |
|---|---|---|
| Header-only | 20,000 requests/s, 3 calls of 20 µs | 1.2 (hypothesis) |
| `state.read` 16 MiB, healthy, 8 cores | 20,000 requests/s, 20 µs plus a 1 ms round trip; N = 64, R = 2, parked bound 62 | 20 parked (hypothesis), 25 with idle headroom; holds |
| `state.read` 16 MiB, healthy, 16 cores | 40,000 requests/s; same N, R and bound | 40 parked (hypothesis); holds |
| `state.read` 16 MiB, healthy, 32 cores | 60,000 requests/s; R = 3, parked bound 61 | 60 parked (hypothesis); holds narrowly; a 4 GiB cap (N = 128) is advised |
| `state.read` 16 MiB, brownout | Round trips reach the 50 ms `stateStoreTimeout` | 1,000 wanted (hypothesis); 62 park, the rest get `RZ-PLG-010` until the breaker opens, then `RZ-STS` |
| `state.read` 64 MiB, healthy, 8 cores | 20,000 requests/s; N = 16, R = 2, parked bound 14 | 20 wanted (hypothesis); the excess gets `RZ-PLG-010`: needs a 4 GiB cap, N = 32 |
| `onChunk` | 1,000 streams × 100 chunks/s × 20 µs | 2 cores (hypothesis) |

The 2 GiB default cap (target) fits a reference Bundle of 20 pools × 4 busy instances × 16 MiB, 1.25 GiB (hypothesis), plus swap headroom; audit flags the 64 MiB `state.*` Plugin (guaranteed parked bound 12). [Capacity planning](../operations/03-capacity-planning.md) SHOULD budget `onChunk` per stream.

The module of a TypeScript Plugin holds its script and so has a digest of its own: a Node compiles and accounts the engine once per Plugin, about 6.5 MiB of the compiled code limit each (hypothesis). The 512 MiB default (target) fits about 75 of them (hypothesis). A module of a C# Plugin, Planned (M4: Traffic and Plugins), holds its runtime in the same way: 0.8 to 3.2 MB (hypothesis), by what it uses of .NET's library. A small one is accounted at about 5.2 MiB (hypothesis), so the default fits about 95 (hypothesis).

## Threat model

This is the Plugin part of the threat model [Security and identity](08-security-and-identity.md) owns, at TB-2, TB-8 and TB-12.

| ID | Threat | Mitigation | Residual risk |
|---|---|---|---|
| PT-1 | Sandbox escape through a wazero defect | Pinned wazero with `govulncheck`; fuzzing; SM-13 | A native-code defect |
| PT-2 | Tampered artifact or mutated tag | Digest on every fetch; Sigstore `enforce` | A compromised publisher |
| PT-3 | Capability over-grant | Import-derived Capabilities; shims; runtime checks; audit; flagged diffs | A granted `credentials.read` exposes credentials; bodies may carry them |
| PT-4 | Auth bypass by a failing Plugin | Auth and authz closed only; audit of `open` enforcing Plugins | Other `open` classes skip on failure |
| PT-5 | CPU loop in a call or `rz_configure` | Deadlines with interruption; discard | One timeout per call |
| PT-6 | Memory exhaustion | Page limits; full reservation; pool share | Refused instances |
| PT-7 | Host work amplification | Call budget; the deadline inside Host Functions; log and metric caps | Bounded cost |
| PT-8 | Pool exhaustion by slow input or State Store brownout | Bounded wait; pool share; parked bound; breaker short-circuit | That pool degrades |
| PT-9 | Compile bomb | Structure limits; compile in CI and at ingest; one bounded worker; retries, then quarantine | Watched directories without CI |
| PT-10 | Exfiltration through logs, metrics or state | Credential headers hidden without `credentials.read`; keys only as handles; redaction; combined-Capability audit; TB-12 | Granted reads and the Policy's own secret fields leak, even across Regions |
| PT-11 | Cross-request leakage through instance reuse | PDKs zero host data; conformance; recycling | A buggy guest (OQ-wasm-plugin-system-18) |
| PT-12 | Side channels between Plugins | None | Not mitigated |
| PT-13 | Signature checks disabled | `off` is explicit and degraded | Operator choice |
| PT-14 | Tampered compiled-code cache | Compiled code never persisted | Restarts recompile |
| PT-15 | Attacker-triggered faults | Bounded refills; ratio breaker, half-open; audit error for `open` enforcing Plugins | During a trip, `open` Plugins are bypassed and `closed` Plugins deny for 95% of traffic (target) |
| PT-16 | State key collision, flooding or displaced settlement | Keys namespaced by Environment name; limits; Plugin writes in their own post-commit sub-queue, which never displaces settlement | A Plugin exhausts its own quota |
| PT-17 | Header injection or request smuggling | Write validation; framing recomputed | None known |
| PT-18 | Registry SSRF or credential leak | Host allowlist; address refusal | A compromised allowlisted host |
| PT-19 | Decisions on spoofable input | Trusted-edge rule; authenticated split attributes | Misconfiguration |

## proxy-wasm stance

Decision ([ADR-0005](../adr/0005-plugin-abi-v1.md)): Plugin ABI v1 is the only primary contract, and a proxy-wasm compatibility adapter is Planned (M4: Traffic and Plugins); the proxy-wasm ABI lacks deny-by-default Capabilities, `onChunk` and the one-round-trip rule. The adapter is Ruralz code: `mosn.io/proxy-wasm-go-host` was last pushed in 2024 ([source](https://github.com/mosn/proxy-wasm-go-host)) on wazero v1.2.1 and `wasmer-go` ([source](https://github.com/mosn/proxy-wasm-go-host/blob/main/go.mod)), and the original repository is gone ([source](https://github.com/tetratelabs/proxy-wasm-go-host)).

| Adapter rule | Statement |
|---|---|
| Mapping | Request callbacks map to `onRequestHeaders` and `onRequestBody`, response callbacks to `onUpstreamResponseHeaders` and `onUpstreamResponseBody`, `proxy_on_configure` ([source](https://github.com/proxy-wasm/spec)) to `rz_configure` |
| Affinity | Stream state lives in guest memory, so each request is pinned to one instance for its context's life; calls are serialized; 1,000 contexts per instance (target) (OQ-wasm-plugin-system-17) |
| Capabilities | Multiplexed imports are checked per call on their selector; property paths pass an allowlist |
| Unsupported imports | Outbound calls, timers and shared queues fail activation with RZ-CFG-028 |
| Limits | The same limits, `RZ-PLG` codes and `failureMode` behavior |
| Identification | OQ-wasm-plugin-system-8: `abi` accepts only `ruralz.plugin.v1` |
| Conformance | The ABI conformance suite plus a proxy-wasm filter corpus |

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-wasm-plugin-system-1 | Should `Plugin.spec.limits` gain pool and budget fields? | (a) Node defaults (current); (b) New fields | configuration-model | No |
| OQ-wasm-plugin-system-2 | How is a weighted per-request canary expressed? | (a) Rollout canary only (current); (b) A Policy weight; (c) A CEL hash | configuration-model | No |
| OQ-wasm-plugin-system-5 | Should Plugins make outbound calls? | (a) No (current); (b) An `http.call` Capability | wasm-plugin-system | No |
| OQ-wasm-plugin-system-7 | May `ruralz dev run` load an unpushed artifact? | (a) No, use a local registry; (b) A local path | cli-and-api-surface | No |
| OQ-wasm-plugin-system-8 | How does a Plugin declare the proxy-wasm ABI? | (a) A new `abi` value; (b) Import detection; (c) A separate kind | configuration-model | Yes, for Planned (M4: Traffic and Plugins) |
| OQ-wasm-plugin-system-10 | Is a wall-clock limit enough? | (a) Wall clock, budget, fault breaker (current); (b) CPU time; (c) Upstream metering | wasm-plugin-system | No |
| OQ-wasm-plugin-system-11 | Does Ruralz ship a Python PDK? | (a) Not planned (current); (b) Community | wasm-plugin-system | No |
| OQ-wasm-plugin-system-13 | How do Nodes advertise their ABI level to Rollouts? | (a) A heartbeat field; (b) A new identifier per addition | control-plane-and-gitops | Yes, for the first addition |
| OQ-wasm-plugin-system-15 | Will the Configuration model register maxima of 256 MiB and 1 s (target) and grant `response.send` in `geo-block`? | (a) Yes (proposed); (b) Other values | configuration-model | No |
| OQ-wasm-plugin-system-17 | How does adapter pinning interact with recycling and faults? | (a) Recycle only when unpinned; (b) No adapter recycling | wasm-plugin-system | Yes, for Planned (M4: Traffic and Plugins) |
| OQ-wasm-plugin-system-18 | Should Security and identity reword "never share memory across requests"? | (a) Reword (proposed); (b) A fresh-instance mode | security-and-identity | No |
| OQ-wasm-plugin-system-23 | The wazero study refuted the interim early-release rule: `CompiledModule.Close` leaves the last closed module mapped while a shared compilation cache lives. Does the owner adopt the measured replacement that ADR-0004 and this document now state? | (a) A compilation cache per digest, closed with the digest's last pool (current); (b) One shared cache, accepting retained code up to the peak number of compiled digests | wasm-plugin-system | No |
| OQ-wasm-plugin-system-24 | The wazero study refuted the interim accounting of 4 × Wasm bytes per digest and `limits.memoryBytes`: a digest compiles once, and toolchain binaries map up to 5.34 times their bytes. Does the owner adopt the measured replacement? | (a) 6 × Wasm bytes plus 128 KiB per distinct digest (current); (b) Another factor or allowance | wasm-plugin-system | No |
| OQ-wasm-plugin-system-25 | The wazero study refuted "no compile cancellation": with 2 or more compilation workers the deadline stops a compile between functions. Should compiles run on at least 2 workers so the cold compilation limit cancels them? | (a) Keep `WithCompilationWorkers` at max(1, `GOMAXPROCS`/4) and the abandoned-compile bound (current); (b) max(2, `GOMAXPROCS`/4), keeping the bound for the function in progress | wasm-plugin-system | No |
| OQ-wasm-plugin-system-26 | Which Environment name namespaces the `rzplg:` keys of a file-mode Node that watches a Bundle directory, which has no trust policy Environment? | (a) The Environment of `RURALZ_TRUST_POLICY_FILE` when set, else none (`rzplg::`) (current); (b) A process setting naming it | wasm-plugin-system | No |
| OQ-wasm-plugin-system-28 | Which WASI imports beyond the shim table may a guest link: `sched_yield` and `proc_raise` fail activation today? | (a) Keep the table (current); (b) `sched_yield` succeeds as a no-op, `proc_raise` traps | wasm-plugin-system | No |
