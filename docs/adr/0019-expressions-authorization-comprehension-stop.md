---
id: ADR-0019
title: "Expressions and authorization: CEL inline under its cost limit, OPA and Cedar engines, no Lua"
status: accepted
---

# ADR-0019: Expressions and authorization: CEL inline under its cost limit, OPA and Cedar engines, no Lua

## Context and problem statement

Ruralz needs small expressions in many fields ([Allowed places](../architecture/02-configuration-model.md#allowed-places)) and authorization richer than one boolean. A static cost estimate and a runtime cost limit bound the work of an evaluation, and they bound its time when cost tracking is linear in the units it charges, as in `cel-go` v0.33.x, which adds each charge to the running cost in constant time ([source](https://github.com/cel-expr/cel-go/blob/v0.33.5/common/cost/tracker.go)). The [Configuration model](../architecture/02-configuration-model.md#limits) therefore bounds evaluation by the cost limit alone.

Which expression language and authorization engines run inside `CGO_ENABLED=0` binaries ([ADR-0001](0001-implementation-language-go.md)) with bounded cost and time, compiled once per Revision and validated identically everywhere? `authz.cel`, `authz.opa` and `authz.cedar` are Filter class `authz` and `failureMode: closed` only ([foundation pack section 10](../_meta/foundation-pack.md#10-policy-type-registry)).

## Decision drivers

- **Bounded, typed evaluation**: no loops, I/O or randomness on the request path; a static bound, and a runtime bound that also bounds time (S4 in [Selection criteria](../engineering/01-tech-stack-and-libraries.md#selection-criteria)).
- **Gates G1 to G3**: pure Go, Apache-2.0-compatible license, Go Cryptographic Module only.
- **Compile once, read lock-free**: programs compile with the Revision and evaluate without read locks ([System overview](../architecture/01-system-overview.md#design-principles)).
- **Validate everywhere**: inline policies fail in `ruralz bundle validate`; signed OCI policy artifacts, pinned by digest, fail in the online stage, at Ruralz Control ingest or as a Node NACK.
- **No extra request-path hop**: P3 allows only declared, timed remote calls ([pack section 8.7](../_meta/foundation-pack.md#87-state-store-round-trips)), and authorization fails closed (P9) ([Vision](../vision/01-vision-and-positioning.md#principles)).
- **One custom-code path**: arbitrary logic is a sandboxed Plugin (P6) ([product non-goal 3](../vision/01-vision-and-positioning.md#product-non-goals)).
- **Free**: every expression and policy engine ships in every public build, FIPS included (P1).

## Considered options

1. **CEL inline under its cost limit, OPA and Cedar engines, no Lua**: CEL inline, bounded by the static estimate and the runtime cost limit alone, OPA and Cedar as pluggable engines and no Lua runtime.
2. **CEL inline with a wall-clock stop**: the same languages and engines, with a tracked comprehension also stopped at the request deadline, or at 50 ms (target) when that comes first, through `ContextEval` interrupt checks ([source](https://github.com/cel-expr/cel-go/blob/master/cel/program.go)).
3. **CEL only**: richer rules become `authz`-class `plugin` Policies ([source](https://github.com/google/cel-go/blob/main/policy/README.md)).
4. **CEL plus embedded Lua**: a Lua interpreter linked into `ruralzd` for scripted logic.
5. **OPA as an external decision service**, such as a sidecar.

## Decision outcome

Chosen option: "CEL via cel-go v0.33.x, import path `cel.dev/cel-go`, inline, bounded by its static cost estimate and its runtime cost limit alone; OPA (`opa/v1/topdown`) and Cedar (`cedar-go`) as pluggable authz engines; no Lua", because CEL is typed, non-Turing-complete and offers `CostLimit` and `CostModelVersion` ([source](https://github.com/cel-expr/cel-go/blob/v0.33.5/cel/options.go)); cel-go v0.33.x tracks cost linearly, so the cost limit bounds an evaluation's time as well as its work, and a wall-clock stop would only fail evaluations the limit already bounds; OPA evaluates a compiled query in process, with functions of the Node for its built-ins ([source](https://github.com/open-policy-agent/opa/blob/main/v1/topdown/query.go)); and cedar-go ships the core Cedar authorizer ([source](https://github.com/cedar-policy/cedar-go/blob/main/README.md)). All three are Apache-2.0 ([Library catalog](../engineering/01-tech-stack-and-libraries.md#library-catalog)). CEL SHOULD come first, with OPA the fallback for Cedar ([Authorization](../architecture/08-security-and-identity.md#authorization)).

| Surface | Rule |
|---|---|
| CEL module | `cel.dev/cel-go` v0.33.x, whose cost tracking is linear, with its cost model pinned to revision 1 through `cel.CostModelVersion` in every environment ([source](https://github.com/cel-expr/cel-go/blob/v0.33.5/docs/cost-model.md#model-revisions)); the alias `github.com/google/cel-go` "will eventually be removed" ([source](https://github.com/google/cel-go/blob/main/README.md)), so it is banned |
| CEL places | The fields, variables and runtime-error rules of [Allowed places](../architecture/02-configuration-model.md#allowed-places); standard library plus strings and encoders extensions and the Ruralz functions `url.pathEscape` and `url.queryEscape`, each costing 1 plus 0.1 unit per input byte with a result sized at three times its input ([Limits](../architecture/02-configuration-model.md#limits)), only |
| CEL cost | An estimate above 10,000 units at nominal sizes is RZ-CFG-015 (target); `CostLimit` stops evaluation at 1,000,000 units (target). An expression can reach that limit when its estimate with its inputs at the Revision's caps exceeds it: the request header limit, which counts the request target, plus Policy edits, claims of at most 4 × 16 KiB and the Revision's Routes and Consumers, every other input unbounded; any other expression evaluates untracked. The limit is a runtime error, also where a logical operator would absorb an error value, since it ends the whole evaluation. No wall-clock stop applies: neither the request deadline nor a cancelled request stops an evaluation ([Limits](../architecture/02-configuration-model.md#limits)) |
| `authz.cel` | `config.rule` is a bool over the base variables; false denies with 403 RZ-AUTH-010 |
| `authz.opa` | `opa/v1/topdown`, over a query compiled per Policy and Revision; allowlisted pure built-ins only, the deterministic built-ins of OPA v1.23.3 but those that verify against the clock or take key material and `print` and `trace`, so no `http.send` ([OPA and Cedar schemas](../architecture/08-security-and-identity.md#opa-and-cedar-schemas)); the evaluator's query sees strict built-in errors; the input holds only what the Rego refers to, by an analysis of the compiled modules; data is an immutable per-Revision document behind a lock-free Ruralz `storage.Store`, never `storage/inmem`; the evaluation runs on the request goroutine under the smaller of the time left in the request and 5 ms (target), where topdown stops between two steps; bounds on the numbers, names and texts of a request keep the conversion of the input from outlasting it ([OPA and Cedar schemas](../architecture/08-security-and-identity.md#opa-and-cedar-schemas)); the built-ins count their work toward one budget of 524,288 steps (target) and stop at the deadline also within a call: a function of the Node that gives the same results takes the place of each whose work the lengths of its operands do not tell, and the others run once their work is counted ([Work of the Rego built-ins](../architecture/08-security-and-identity.md#work-of-the-rego-built-ins)); 16 MiB of data per Policy (target); under 100 µs at p99 (hypothesis); a deny is 403 RZ-AUTH-011 |
| `authz.cedar` | cedar-go v1.9.x core authorizer, synchronous and never abandoned; it takes no context, so 1,000 policies and 10,000 entities per Policy (target) bound it, and 524,288 comparisons for the sets of a request (target), counted before the policies run ([OPA and Cedar schemas](../architecture/08-security-and-identity.md#opa-and-cedar-schemas)); validation stops at parsing; under 100 µs at p99 (hypothesis); a deny is 403 RZ-AUTH-012 |
| Engine memory | Identical engines compile once, by digest; per Revision at most 64 MiB of compiled engine memory and 50,000 entities (target), a deterministic estimate of canonical bytes times 4 (hypothesis), counted toward snapshot size; a violation, like a Policy over its engine's caps, is RZ-CFG-046, from `ruralz bundle validate` for inline policies and from the online stage for OCI policy artifacts |
| Engine configuration | Registered engine `config` schemas: each engine takes its policies inline, or from an OCI policy artifact pinned by digest and verified as Plugin artifacts are ([OPA and Cedar schemas](../architecture/08-security-and-identity.md#opa-and-cedar-schemas)) |
| Failure | Every `authz.*` type is `failureMode: closed` only (`open` is RZ-CFG-029); a runtime error or deadline is 403 RZ-AUTH-015 |
| Binaries | cel-go links into `ruralzd`, `ruralz-control` and `ruralz`; OPA's `ast` compiler and cedar-go join all three with their types, while OPA's evaluator, whose built-ins link `lestrrat-go/jwx/v3`, links into `ruralzd` alone (size accepted: [Tech stack](../engineering/01-tech-stack-and-libraries.md#dependency-graph)) |
| Lua | No Lua runtime; scripted logic is CEL or a WASM Plugin |

*Figure 1: CEL and the engines compile with the Revision; the cost limit alone bounds a CEL evaluation.*

```mermaid
flowchart LR
  bundle["Bundle: CEL fields and authz Policies"]
  val["Shared validation in ruralz, ruralz-control and ruralzd"]
  celc["cel-go: parse, type-check, cost estimate"]
  prep["OPA compile; cedar-go parse"]
  snap["Compiled snapshot; engines shared by digest"]
  req["Request after the auth class"]
  ac["authz.cel under CostLimit"]
  ao["authz.opa compiled query under min(deadline, 5 ms) and the budget of its built-ins"]
  acd["authz.cedar authorizer"]
  dec{"Every Policy allows?"}
  allow["Admission and later classes"]
  deny["403: RZ-AUTH-010 to 012"]
  err["403 RZ-AUTH-015: could not decide"]
  bundle --> val
  val --> celc --> snap
  val --> prep --> snap
  snap -.-> req
  req --> ac --> dec
  req --> ao --> dec
  req --> acd --> dec
  dec -- "yes" --> allow
  dec -- "a deny" --> deny
  dec -- "error, cost limit or deadline" --> err
```

### Consequences

- Good, because every inline field uses one bounded, typed language that cannot loop or call out, bounded in both time and cost.
- Good, because CEL, inline Rego and Cedar errors appear in `ruralz bundle validate`, since all three binaries link the same libraries ([Dependency graph](../engineering/01-tech-stack-and-libraries.md#dependency-graph)).
- Good, because teams reuse Rego or Cedar policies without a sidecar, free in every build (P1).
- Good, because a CEL evaluation's outcome depends on its inputs alone: one that finishes under the cost limit gives its result on any Node, at any load and past any deadline, so an `authz.cel` rule never denies for lack of time.
- Bad, because the time a CEL evaluation takes rests on cel-go's linear cost tracking and on what one unit costs to run; a cel-go release that slowed either would leave evaluation bounded in cost but not in time.
- Bad, because only CEL fully meets S4: OPA has a deadline, which it looks for between the steps of an evaluation, but no cost or allocation limit, and cedar-go has neither. So the Node bounds what the values of a request can take of either engine, and counts the work of OPA's built-ins, by what the linked versions of the libraries do.
- Bad, because the Node maintains functions of its own for some of OPA's built-ins, which have to give the results of the linked OPA.
- Bad, because three evaluators must be secured and upgraded, and OPA grows the stripped `ruralzd` binary.
- Bad, because cedar-go is idle since 2026-06-01 and lacks the schema validator ([source](https://github.com/cedar-policy/cedar-go/blob/main/README.md)); its [Watch list](../engineering/01-tech-stack-and-libraries.md#watch-list) fallback is "OPA only; fork".
- Bad, because OPA v1 links a SigV4a key derivation outside the Go Cryptographic Module, a named G3 exception ([FIPS build](../engineering/01-tech-stack-and-libraries.md#fips-build)), so the FIPS build, Planned (M5), needs a replacement or an accepted caveat (OQ-tech-stack-and-libraries-9).

### Confirmation

- **Banned imports**: depguard rejects `github.com/google/cel-go` and any Lua runtime ([Banned imports](../engineering/02-repository-layout-and-conventions.md#banned-imports)).
- **Dependency admission**: the G1 cross-build, license gate and `go list -deps` G3 check cover all three libraries.
- **Runtime limit tests**: a tracked program over a capped list fails at 1,000,000 units; a tracked comprehension fails there too, also as the left operand of `||`; every environment estimates and charges under cost model revision 1; and `accessLog.when` after a request that ran to its Route deadline runs to its result.
- **Engine time tests**: bodies and claims made to keep cedar-go or OPA busy, such as names with one hash or numbers with a long exponent, cannot decide, while ordinary ones of the same size decide. The tests make the hashes that the linked versions of the libraries use, so an upgrade that changes one fails them.
- **Built-in tests**: a property test calls every OPA built-in that counts its work with random values and compares the result with that of OPA's own function, so an upgrade that changes one fails it. Rego that calls a built-in with a long value cannot decide, and with one of the documented size decides.
- **Fuzzing**: the "CEL compile and cost estimator" target checks that actual cost stays within the static estimate, and within the estimate at the caps for inputs within them ([Fuzzing](../engineering/03-testing-and-quality-strategy.md#fuzzing)).
- **Configuration conformance suite**: negative fixtures cover RZ-CFG-014, RZ-CFG-015 and RZ-CFG-029. Fixtures in all three binaries: Rego calling `http.send`, `net.lookup_ip_addr`, `time.now_ns`, `rand.intn` or `uuid.rfc4122` fails compilation, and a Bundle at the engine ceiling gets one verdict.
- **Amendment trigger**: a pull request that adds an expression language, policy engine, CEL extension or allowlisted OPA built-in, or adopts another `cel-go` cost model revision, MUST amend this ADR.

## Pros and cons of the options

### CEL inline under its cost limit, OPA and Cedar engines, no Lua

- Good, because one bound, the cost limit, governs every evaluation in time as in work, with no clock in the evaluator, and the engines add data-driven and entity-based models in process.
- Bad, because three evaluators and an idle cedar-go ([source](https://github.com/cedar-policy/cedar-go)) stay linked.

### CEL inline with a wall-clock stop

- Good, because time stays bounded whatever cost tracking does.
- Bad, because the stop fails a comprehension that would finish under the cost limit, so the same rule decides on one Node and denies with RZ-AUTH-015 on a slower or busier one, and an evaluation that starts past the request deadline, such as `accessLog.when` after a request that ran to it, fails at its first interrupt check.

### CEL only

- Good, because it links one evaluator, and cel-go's policy package offers a YAML rule format ([source](https://github.com/google/cel-go/blob/main/policy/README.md)).
- Bad, because shared rule sets would move into Plugins, which wazero cannot meter by instruction ([source](https://github.com/wazero/wazero/issues/422)).

### CEL plus embedded Lua

- Good, because Lua is familiar for small request and response transformations.
- Bad, because Lua is Turing-complete with no static cost bound, duplicates the Plugin path, and no Go Lua runtime has been researched.

### OPA as an external decision service

- Good, because OPA and its data would live outside `ruralzd`.
- Bad, because each decision adds a declared, timed remote call before commit that fails closed ([pack section 8.7](../_meta/foundation-pack.md#87-state-store-round-trips)).

## More information

- The root `opa/rego` package is rejected: it is deprecated and kept "for the lifetime of OPA v1.x" ([source](https://github.com/open-policy-agent/opa/blob/main/rego/rego.go)), so `authz.opa` imports packages of `opa/v1`: `ast` to compile and `topdown` to evaluate.
- Owners: [Security and identity](../architecture/08-security-and-identity.md#authorization) (engines, limits, `RZ-AUTH` codes) and [CEL expressions and allowed places](../architecture/02-configuration-model.md#cel-expressions-and-allowed-places) (CEL fields, variables, limits).
- Related: [ADR-0003](0003-configuration-format.md), [ADR-0004](0004-wasm-runtime-wazero.md), [ADR-0005](0005-plugin-abi-v1.md) and [ADR-0014](0014-ai-api-surface.md).
- Revisit when a `cel-go` release adds a cost model revision or slows its cost tracking, cedar-go hits its watch-list trigger, or OPA fails the G3 check.
