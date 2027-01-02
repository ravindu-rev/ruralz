# Repository Layout and Conventions

## Summary

This document fixes how the monorepo `github.com/ravindu-rev/ruralz` is organized and how code enters it: the tree and import rules for `ruralzd` (Ruralz Gateway), `ruralz-control` (Ruralz Control) and the `ruralz` CLI; Go conventions and golangci-lint; protobuf layout and buf; JSON Schema generation from Go types; commit, DCO and pull request rules; CI stages; and documentation verification.

## Scope and non-goals

In scope: the subjects the Summary lists, plus the Ruralz Console source location and frontend toolchain, which [Tech stack and libraries](01-tech-stack-and-libraries.md) assigns here.

Non-goals:

- Library selection, license admission and version floors, owned by [Tech stack and libraries](01-tech-stack-and-libraries.md); this document names no linked library without a catalog row there, and no CI tool without a CI tooling row.
- Test layers, thresholds and what the PR pipeline tests, owned by [Testing and quality strategy](03-testing-and-quality-strategy.md); this document owns the pipeline's workflow, jobs and `make` targets.
- Versions, the release pipeline, release artifacts, signing and SBOMs, owned by [Release, versioning and compatibility](04-release-versioning-and-compatibility.md).
- JSON Schema content (kinds, fields, defaults, `x-ruralz-*` values), owned by the [Configuration model](../architecture/02-configuration-model.md); this document owns the generation mechanism and paths.
- The CLI surface, owned by [CLI and API surface](../reference/01-cli-and-api-surface.md), and Control Stream message semantics, owned by [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md).

## Monorepo tree

Ruralz is one Git repository and one root Go module, `github.com/ravindu-rev/ruralz`, with the top-level Go directories fixed by the [foundation pack](../_meta/foundation-pack.md) section 2: `cmd/ruralzd`, `cmd/ruralz-control`, `cmd/ruralz-control-kube`, `cmd/ruralz`, `internal/`, `pkg/`, `api/` and `sdk/`. The layout grows with each milestone.

*Figure 1: top-level directories of the monorepo `github.com/ravindu-rev/ruralz`.*

```mermaid
mindmap
  root(("`github.com/ravindu-rev/ruralz`"))
    cmd
      ruralzd
      ruralz-control
      ruralz-control-kube
      ruralz
    internal
      gateway
      control
      config
      filter
      pluginhost
    pkg
      config v1alpha1, v1beta1
    api
      proto
      schema
      openapi
    sdk
    console
    deploy
    test
    examples
    docs
    scripts
```

Package names under `internal/` are proposals that owning documents MAY refine while the import rules hold.

```text
github.com/ravindu-rev/ruralz
├── cmd/
│   ├── ruralzd/                 main package of Ruralz Gateway
│   ├── ruralz-control/          main package of Ruralz Control
│   ├── ruralz-control-kube/     main package of the Helm chart's helper
│   └── ruralz/                  main package of the CLI
├── internal/
│   ├── gateway/                 ruralzd supervisor; snapshot, handler, exchange, executor, stream, router,
│   │                            listener, device, eventsource, upstream, grpc, admin, reload, lkg, drain,
│   │                            handover (Package layers)
│   ├── control/                 ruralz-control's replica: configuration, REST API, Control Stream server, Git and
│   │                            CRD sources, Revision builds, Rollouts, revocation, keys, backup (Package layers);
│   │                            regional holds the state of a regional relay (Planned (M4: Multi-region))
│   ├── chart/                   the Helm chart's helper: init containers volume and join, the Jobs
│   ├── controlstore/            the Control Store's contract; raft (default), postgres (Planned (M4: Multi-region));
│   │                            peernet, the port 8092; feed, what a regional relay gets of it
│   ├── controlstream/           the Control Stream's transport, both ends
│   ├── signed/                  signed objects: canonical payloads, envelopes, the offline root's chain
│   ├── cli/                     root, command, completion, adminclient, openapi, export, audit, wasmlink; one
│   │                            package per noun
│   ├── config/                  diag, tree, hub, revision, stages loader to canonical, pipeline
│   ├── expr/, cel/              CEL contracts (stdlib only) and the cel-go implementation
│   ├── grpc/                    descriptor sets, HTTP rules, the JSON form of messages, transcoding and the reach
│   │                            of a Route, shared by configuration, Nodes and the CLI
│   ├── ai/                      what the AI gateway shares with the CLI and Ruralz Control: usage and its record in
│   │                            the access log, token estimates, prices, providers, the rules of MCP on tool
│   │                            schemas; the wire formats of the providers, dialect
│   ├── graphql/                 GraphQL without listeners: documents, limits, persisted queries, supergraphs, the planner
│   ├── filter/                  Filter SPI; built-in Filters, one package per Policy type; builtin
│   ├── pluginhost/              wazero host, Host Functions, Capability gate, adapter of the proxy-wasm ABI, harness
│   ├── kube/                    Kubernetes API client: EndpointSlices, CRD objects, Secrets, token issuers
│   ├── statestore/              State Store API; breaker, keys, memory, redis, manager, postcommit
│   ├── secret/, identity/       secretRef contracts and resolver; Consumers and credential indexes
│   ├── revocation/              revocation items, and the list a Node enforces
│   ├── signing/                 digests, OCI registry access and credentials, Sigstore verification
│   ├── telemetry/               catalog, emit handles, aggregates, tracing, logs, OTLP runtime
│   ├── clock/, phase/, problem/ leaf contracts: clock, Phases and Filter classes, RFC 9457 writer
│   ├── goroutine/               how a part starts goroutines, and who hears of a panic in one; its log record
│   ├── errcode/                 RZ-<AREA>-<NNN> registry
│   ├── buildinfo/               version, commit and flavor set by -ldflags -X
│   ├── milestone/               which milestones and tracks of the roadmap this build serves
│   ├── console/                 Ruralz Console's handler and embedded build; dist/ holds a committed placeholder
│   ├── gen/proto/               generated protobuf Go code (committed)
│   ├── testkit/                 test support: binaries, processes, PKI, Kubernetes API, fault proxy, mocks,
│   │                            load, allocations
│   └── tool/                    CI programs (Package layers); never linked into a binary
├── pkg/
│   ├── config/v1alpha1/         public Go types of the ten kinds; schema source of ruralz/v1alpha1
│   └── config/v1beta1/          the same kinds; schema source of ruralz/v1beta1
├── api/
│   ├── proto/ruralz/control/v1/ package ruralz.control.v1
│   ├── proto/ruralz/plugin/v1/  package ruralz.plugin.v1
│   ├── schema/                  embed package; ruralz/<version>/ holds the generated JSON Schema of an apiVersion
│   └── openapi/                 REST API description for /api/v1/
├── sdk/                         Plugin PDKs: go/, rust/, typescript/, dotnet/; the Cargo workspace of
│                                typescript/engine/
├── console/                     Ruralz Console TypeScript source
├── deploy/                      container/, systemd/, grafana/; helm/ chart, crds/ (generated)
├── test/                        conformance/, integration/, property/, t5/, study/, fixtures/
├── examples/                    example Bundles, validated in CI; tests/, their test cases; plugins/, example Plugins
├── docs/                        documentation (see Docs as code)
├── scripts/                     install-tools.sh (pinned CI tools), update-test-suites.sh (vendored suites)
├── .github/                     workflows/, dependabot.yml, CODEOWNERS, pull request template
├── .gitattributes, .gitignore, .golangci.yml, buf.yaml, buf.gen.yaml
├── go.mod, go.sum, Makefile
└── LICENSE, NOTICE, README.md, CONTRIBUTING.md, SECURITY.md, TRADEMARKS.md, ADOPTERS.md
```

### Directory responsibilities

| Path | Contents | Owning document | Milestone |
|---|---|---|---|
| `cmd/ruralzd` | `main` for Ruralz Gateway: wiring only; `internal/gateway/setting` parses `RURALZ_*` | [Data plane](../architecture/03-data-plane.md) | M1 |
| `cmd/ruralz-control` | `main` for Ruralz Control | [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md) | M2 |
| `cmd/ruralz-control-kube` | `main` for the Helm chart's helper, `internal/chart` | [Deployment topologies](../operations/01-deployment-topologies.md#install-and-replacement-of-replicas) | M2 |
| `cmd/ruralz` | `main` for the CLI | [CLI and API surface](../reference/01-cli-and-api-surface.md) | M1 |
| `internal/` | Every non-public Go package; the default home for new code | Feature documents (content); this document (boundaries) | M0 |
| `pkg/` | Public Go API: the configuration types of each apiVersion, `pkg/config/v1alpha1` and `pkg/config/v1beta1`; product SemVer from `1.0.0` | [Release](04-release-versioning-and-compatibility.md) | M0; `v1beta1` M3 |
| `api/` | Protos, generated JSON Schema, OpenAPI; the importable `api/schema` package has the same promise as `pkg/` | This document (layout); contract owners (content) | M0 schema; M2 protos and OpenAPI |
| `sdk/` | Plugin PDKs, each with the `LICENSE`, `NOTICE` and `THIRD_PARTY_LICENSES` its published package carries ([Publishing the PDKs](04-release-versioning-and-compatibility.md#publishing-the-pdks)); the Go PDK is its own module, tagged `sdk/go/vX.Y.Z` on its own SemVer; the TypeScript PDK is an npm package with its engine's crate in `engine/` ([TypeScript PDK toolchain](#typescript-pdk-toolchain)); the C# PDK is a NuGet package ([C# PDK toolchain](#c-pdk-toolchain)) | [WASM plugin system](../architecture/05-wasm-plugin-system.md#sdk-matrix) | M2 Go and Rust; M3 TypeScript; M4 C# |
| `console/` | Ruralz Console source, a React and TypeScript SPA | [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md) (content); this document (toolchain) | M2 |
| `deploy/` | Dockerfile, systemd units and helper, alert rules and Grafana dashboards; Helm chart, whose `files/grafana/` is a generated copy of `grafana/`, CRDs ([ADR-0016](../adr/0016-kubernetes-helm-and-crds.md)) | [Deployment topologies](../operations/01-deployment-topologies.md) | M1; M2 chart and CRDs |
| `test/`, `examples/` | Suites needing built binaries or a State Store, fixtures; example Bundles, each beside the `control/` with its Environments and Clusters, and, in `examples/tests/`, cases for them that `ruralz test run` takes | [Testing and quality strategy](03-testing-and-quality-strategy.md) | M1 |
| `test/study/` | Studies that measure a library's fit for the design as tests: `grpc` and `graphql`, the gRPC and GraphQL study (R-1), whose results [Multi-protocol](../architecture/07-multi-protocol.md) and [ADR-0012](../adr/0012-graphql-engine-graphql-go-tools.md) state; size probes under each study's `testdata/` | [Testing and quality strategy](03-testing-and-quality-strategy.md) | M2 |
| `examples/plugins/` | Example Plugins `header-rewrite`, `hmac-auth` and `consumer-counter`, each a directory with a README holding its Plugin and Policy YAML, a Go (TinyGo) module in `go/` and a Rust crate in `rust/`, the crates one Cargo workspace; `test/integration/plugins` builds each and runs it against `ruralzd` | [WASM plugin system](../architecture/05-wasm-plugin-system.md#sdk-matrix) | M2 |

### Where Go code goes

- New code starts in `internal/`. `pkg/` becomes a SemVer promise at `1.0.0` ([Release, versioning and compatibility](04-release-versioning-and-compatibility.md)), so a move to `pkg/` needs the owner's decision.
- `cmd/<binary>` holds only `main.go` with `func main`; flags and logic live under `internal/`, and repocheck fails on anything else.
- Built-in Filters map from the Policy `type` (foundation pack section 10) to a path: dots become slashes, hyphens are dropped (`auth.api-key` in `internal/filter/auth/apikey`). `headers` lives in `internal/filter/header` (Go packages are singular); `plugin` maps to `internal/pluginhost`.
- depguard confines each wrapped library to its package (tech stack criterion S7), as [Banned imports](#banned-imports) lists; rueidis stays in `internal/statestore/redis`, including the Semantic Cache vector client.
- The shared validation library in `internal/config` links into all three binaries, so `ruralz bundle validate`, Ruralz Control ingest and Node activation give identical offline diagnostics for the same overlay and variables, but for the RZ-CFG-040 warnings of `ruralz`; online checks can still fail later ([Configuration model](../architecture/02-configuration-model.md#validation-and-diff-semantics)).

### Ruralz Console assets

`internal/console` embeds `all:dist` with `go:embed` and serves it at `/console` ([Ruralz Console](../architecture/04-control-plane-and-gitops.md#serving-ruralz-console)). Only a placeholder `internal/console/dist/index.html` is committed, so `go build ./...` compiles on a fresh clone without Node.js and `ruralz-control` serves it at `/console`, stating that Ruralz Console was not built; the Ruralz Console production build overwrites it before `ruralz-control` is built, and the release puts it back afterwards ([Packaging and audit](04-release-versioning-and-compatibility.md#packaging-and-audit)). The root `.gitignore` MUST anchor `/dist/` and add `internal/console/dist/*` and `!internal/console/dist/index.html`. A build is never committed: repocheck holds the committed page to the placeholder's digest, and `make clean` puts the placeholder back in a working tree.

### Ruralz Console toolchain

Ruralz Console builds from `console/` with the toolchain below. Each tool has a catalog row with its license in [Tech stack and libraries](01-tech-stack-and-libraries.md#library-catalog), and the non-Go license gate covers the npm dependencies the build ships ([License rules](01-tech-stack-and-libraries.md#license-rules)): after the frozen install the build runs `pnpm --dir console licenses list --prod --json | go run ./internal/tool/depgate -pnpm -` ([CI tooling](01-tech-stack-and-libraries.md#ci-tooling)).

| Role | Tool | Rule |
|---|---|---|
| Package manager | pnpm | `console/package.json` pins every direct dependency and the committed `console/pnpm-lock.yaml` fixes the tree; installs never change the lockfile. The toolchain is `devDependencies`; only `dependencies`, React and React DOM, ship. `console/pnpm-workspace.yaml` runs no package's install script, refuses a transitive package from outside the registry, admits a version to the lockfile once it is 7 days old and fails an install on an unmet peer or Node.js version |
| Bundler | Vite | The production build writes `internal/console/dist/`, overwriting the placeholder before `ruralz-control` is built ([Ruralz Console assets](#ruralz-console-assets)) |
| Type checker | `tsc` | `tsc --noEmit` in `strict` mode, since Vite transpiles TypeScript without checking types ([source](https://vite.dev/guide/features.html#transpile-only)) |
| Test runner | Vitest with Testing Library | Unit and component tests beside the code they test, in shuffled order ([Ruralz Console tests](03-testing-and-quality-strategy.md#ruralz-console-tests)) |
| DOM environment | jsdom | The tests run in jsdom's DOM inside Node.js, so component tests need no browser |
| Linter | ESLint with typescript-eslint | Type-aware rules and React's rules of hooks over every TypeScript file of `console/`; a warning fails too |
| Formatter | Prettier | Committed files are Prettier-formatted; CI runs it in check mode, which rewrites nothing |

Every hand-written TypeScript file starts with the license header of [Code conventions](#code-conventions), which repocheck checks.

Ruralz Console takes the REST API's types from the committed OpenAPI document, never by hand: `internal/tool/consolegen` writes `console/src/api/schema.gen.ts` with a type for every schema, each operation's parameters, body and answer, the roles each role includes and the bounds of what a request sends. Its operation table holds the method, path, role, scope and step-up flag that the server enforces, so Ruralz Console disables what a user's roles do not allow by the server's own rules. `make generate` runs it and a unit test fails on a stale file, while the tests of `internal/control/rest` hold every route, schema, enumeration and request bound of the document to the server's, and fail on one they do not know. A change of the API therefore fails Ruralz Console's type check until its screens follow.

`make console` runs the toolchain in order: the frozen pnpm install, the license gate above, `tsc --noEmit`, ESLint, the Prettier check, Vitest, the Vite build into `internal/console/dist/`, then the Go tests of `internal/console`, which fail on a build its handler cannot serve. It runs on Node.js 26, the LTS line since 2026-10-28 ([source](https://github.com/nodejs/Release/blob/main/schedule.json)); `make tools` installs Node.js and pnpm into `bin/`, pinned and checksum-verified like the other CI tools ([CI tooling](01-tech-stack-and-libraries.md#ci-tooling)). The PR pipeline runs it in a job of its own, `console`, which `pr` needs ([CI stages](#ci-stages)).

### TypeScript PDK toolchain

The npm package of the [TypeScript PDK](../architecture/05-wasm-plugin-system.md#typescript-pdk) holds two builds: the library, the TypeScript in `sdk/typescript/src/`, and the engine, a Rust crate in `sdk/typescript/engine/` around the C sources of QuickJS-ng. `make pdk-typescript` writes both to `sdk/typescript/dist/`, which Git ignores; the package, the CLI's integration tests and the Plugin ABI suite take them from there. Each tool has a row with its license in the [library catalog](01-tech-stack-and-libraries.md#library-catalog) or in [CI tooling](01-tech-stack-and-libraries.md#ci-tooling). None but Node.js reaches the author of a Plugin, whose project brings an esbuild and a TypeScript of its own.

| Role | Tool | Rule |
|---|---|---|
| Package manager | pnpm | `sdk/typescript/package.json` pins every tool as a development dependency, the committed `pnpm-lock.yaml` fixes the tree, and `pnpm-workspace.yaml` holds an install to the rules of [Ruralz Console's](#ruralz-console-toolchain) |
| Compiler | `tsc` | Writes the library's JavaScript and declarations, in `strict` mode. The library is a typed layer over the functions of the engine, so it has no linter besides |
| Formatter | Prettier | Check mode over the PDK, the TypeScript guests of the Plugin ABI suite and the script with which the CLI bundles a Plugin |
| Test runner | Node.js | `node --test` runs `sdk/typescript/test/`, whose scripts esbuild bundles and the built engine runs, against a stand-in for the host |
| Engine build | cargo | The engine's directory holds `rust-toolchain.toml`, which pins Rust 1.100.1, and `.cargo/config.toml`, with the target `wasm32-unknown-unknown`, the stack size and the C flags. Both bind only in the directory cargo runs in, so every recipe changes to it |
| C compiler | clang of the WASI SDK | The version that `sdk/typescript/engine/wasi-sdk-version` names, a file of the engine because another compiler makes another engine. `make tools` installs it without the SDK's C library, since `rquickjs-sys` brings the one the engine links |

The root of the engine's Cargo workspace is `sdk/Cargo.toml`, above the engine and the Rust PDK it links; the Rust PDK stays a workspace of its own. cargo tells the crates of a build apart by their paths, which end up in the names of their code: by a path below the workspace's root, or by the whole path of a crate outside it. With the root above both crates, one commit and the pinned tools give the engine the same bytes in every directory.

`make pdk-typescript` runs the toolchain in order: the frozen pnpm install, the Prettier check, clippy and the release build of the engine, `tsc`, the copy of the engine into `dist/`, whose size it prints, and the tests. The PR pipeline's `integration` job runs it before the suites that read `dist/` ([CI stages](#ci-stages)), and the release before it packs the package ([Packaging and audit](04-release-versioning-and-compatibility.md#packaging-and-audit)). `make lint` checks the format of the engine alone: its clippy compiles the C sources too, so it runs here.

### C# PDK toolchain

The NuGet package of the [C# PDK](../architecture/05-wasm-plugin-system.md#c-pdk) holds two assemblies: the library, in `sdk/dotnet/src/Ruralz.Pdk/`, and the source generator that writes a Plugin's exports, in `sdk/dotnet/src/Ruralz.Pdk.Generators/`. Beside them it holds the build files of `sdk/dotnet/build/`, with the C source that the linker adds to every module. `make pdk-dotnet` builds all of it below `sdk/dotnet/bin/`, which Git ignores; the release, the CLI's integration tests and the Plugin ABI suite take the package from there. Each tool has a row with its license in [CI tooling](01-tech-stack-and-libraries.md#ci-tooling).

| Role | Tool | Rule |
|---|---|---|
| Compiler of the package | .NET SDK | `sdk/dotnet/global.json` pins one version, 10.0.401, and `make pdk-dotnet` installs it into `bin/`. Warnings are errors, those of the SDK's own analyzers included. No build runs with telemetry, adds a directory to the user's `PATH` or makes a developer certificate |
| Package manager | NuGet | `scripts/install-tools.sh` puts every package that a build restores, each pinned by its SHA-256, into `bin/nuget-packages/`: from its feed, else from the copy below. `sdk/dotnet/nuget.config` names that directory as the only source, so no build asks a feed |
| Formatter | `dotnet format whitespace` | Check mode over the PDK and the C# guests of the Plugin ABI suite |
| Test runner | A program of its own | `sdk/dotnet/test/` runs the library against a stand-in for the host, and the generator on sources that it refuses and sources that it takes, without a test framework |
| Packer | `releasekit pack-nuget` | Writes the package with the files in one order and at one time, and refuses it when its content hash is not the one that `internal/cli/plugin/csharp` pins for the lock file of a new project |
| Compiler of a Plugin | NativeAOT-LLVM | The package depends on one exact version of it. `sdk/dotnet/package-test/` is a Plugin that is built from the package alone, as a project of an author is |
| Linker of a Plugin | clang of the WASI SDK, with its C library | The version that `sdk/dotnet/build/Ruralz.Pdk.targets` names, for which the compiler was made. It is another one than the engine of the TypeScript PDK has, in a directory of its own, `bin/dotnet-wasi-sdk/` |

The version of the .NET SDK is exact because two things follow it: the C# compiler that loads the generator, and the analyzer package `Microsoft.NET.ILLink.Tasks`, which the SDK adds to a project by its own version and the project's lock file names. Moving the SDK, the compiler or the WASI SDK is one change, with a new version of the PDK. A change of any file that the package holds changes its content hash, which `releasekit pack-nuget` prints for the constant of the CLI.

The packages have a second source, since the compiler is on a feed for experiments alone and nobody promises that it stays there. A GitHub release of this repository holds a copy of all six. It is no release of Ruralz, and its tag names the version of the compiler, such as `dotnet-compiler-10.0.0-rc.1.26357.1`. `scripts/install-tools.sh` asks the feed of a package first and this release after it, and takes only the file with the pinned SHA-256. Another file, or none, is an error on standard error with the address that it came from, and the next source is asked. When neither gives the pinned file, the script exits 1. Its last lines name each file that came from the copy, with its address, and GitHub shows them as warnings on the page of the run: a feed that has lost a package calls for another version of the compiler.

`make dotnet-compiler-copy` writes the files of that release into `dist/dotnet-compiler/`: the pinned packages, `SHA256SUMS`, and a `README.md` that says what they are, where each comes from and under which licenses, with the license texts that the packages lack. It uploads nothing. An owner makes the release, once for each version of the compiler ([Release runbook](04-release-versioning-and-compatibility.md#release-runbook)). `releasekit compiler-copy`, which the target runs, refuses a package that is not the pinned one, one under another license than MIT, and one without a review of the software of others that it holds ([License rules](01-tech-stack-and-libraries.md#license-rules)). An author takes the packages from the same release ([A copy of the compiler](../architecture/05-wasm-plugin-system.md#a-copy-of-the-compiler)).

`make pdk-dotnet` runs the toolchain in order: the check of the white space, the build of the library and the generator, the tests, the package, and the Plugin of `package-test/`, whose size it prints. macOS has no compiler for a Plugin, so there it ends with the package, and the suites skip what needs a C# Plugin. The PR pipeline's `integration` job runs it before the suites that build C# Plugins ([CI stages](#ci-stages)), and the release before it packages the PDKs ([Packaging and audit](04-release-versioning-and-compatibility.md#packaging-and-audit)).

### Package layers

Packages form layers L0 to L8. The rule is "acyclic, never upward": a package imports only packages of its own layer or a lower one. Test support and CI tools sit outside the layers and may import any production package; production code never imports them. The map lists every package; paths are under `internal/` unless they start with `pkg/`, `api/`, `cmd/` or `test/`.

```text
L8    cmd/ruralzd -> gateway    cmd/ruralz -> cli    cmd/ruralz-control -> control
      cmd/ruralz-control-kube -> chart
L7    gateway (Run)    cli (root)    control (Run)    chart (Run)
L6    gateway/{reload,lkg,source,session,enrollment}    cli/{ai,bundle,launch,dev,control,plugin,testrun}
      control/{gitops,crd,conversion,stream,rest}
L5    config/pipeline    gateway/{handler,handover,compile}    filter/builtin    filter/builtin/checks
      cli/{node,rollout,envflags}    control/{builder,rollout}
L4    config/{loader,validate,diff,render,delta}    gateway/{ai,composition,device,drain,eventsource,graphql,replay}
      gateway/upstream/forward
      cli/{adminclient,ociclient,openapi,trust}    cli/plugin/{csharp,typescript}    control/{definition,revocation}
L3    cel    telemetry (Runtime)    config/{schemaview,overlay,subst,defaults,convert,precedence,canonical}
      statestore/{memory,redis,manager,postcommit}
      gateway/{executor,exchange,retire,router,redirect,listener,reuseport,tap,testmessage,readiness,admin}
      gateway/{upstream,websocket,nodecount,artifact,grpc}    gateway/upstream/mirror    gateway/ai/{credential,routing}
      pluginhost{,/harness}    cli/restclient
      filter/auth/{jwt,jwt/jwks,jwtsign,apikey,basic,mtls,upstreamoauth2,upstreamsigv4}
      filter/authz/{ip,cel,geoip,opa,cedar}    filter/cors
      filter/validation/{graphql,jsonschema}    filter/header    filter/transform{,/dotpath,/request,/response}
      filter/{ratelimit,quota,cache}    filter/cache/{revalidate,coalesce}
      filter/ai/{tokenbudget,guardrail,semanticcache,mcp{,/check}}
      control/{config,keys,backup,pki,join,access,fleet,regional,registry,relay,signer,satoken}
L2    config/{schemaidx,registry,profile,pinned}    identity    filter/auth    filter/auth/upstreamcred
      filter/auth/{jwt,upstreamsigv4}/check    filter/authz/{geoip,opa,cedar}/check
      filter/ai/{tokenbudget,semanticcache,guardrail}/check    filter/ai/guardrail/detect    ai/modelcall
      filter/validation/graphql/check
      secret/{resolver,vault}    cel/celtypes    kube    pluginhost/configschema
      telemetry/{aggregate,tracing,genai,logsink,accesslog,auditexport}    statestore/{breaker,keys}    nodedir    revocation
      gateway/{setting,admission,body,mqtt,ingress,snapshot}    gateway/listener/h3    gateway/grpc/transport
      gateway/upstream/{balance,discovery,h3,health,resilience}    gateway/messaging{,/wire,/kafka,/nats,/mqtt}
      clientaddr    egress    tlsconf    adminauth    redact    signing    enrolltoken    enrollcred    sdnotify
      controlstream    controlstore/{raft,postgres}    cli/{command,completion,export,audit,wasmlink}
      control/{audit,replicadir,sourcetree,gitsig}    control/signer/{awskms,azurekeyvault,gcpkms,vaulttransit}
L1    expr    secret    config/{tree,hub}    telemetry/emit    statestore    filter    gateway/rollout
      gateway/stream{,/sse}    gateway/grpc/{field,protocol}    signed    graphql/{planner,restparam}
      controlstore{,/frame,/contentdir,/backupstream,/upkeep,/peernet,/feed}    portlimit
L0    errcode    buildinfo    milestone    clock    phase    problem    adminapi    config/{diag,revision}
      goroutine{,/faultlog}
      telemetry/catalog    ai{,/estimate,/price,/provider,/usage,/mcpschema,/dialect,/dialect/eventstream}
      ai/dialect/isolation    grpc/{wire,descriptor,httprule,message,transcode,reach,argschema}    gateway/websocket/handshake
      mqtt/{client,packet}    graphql{,/syntax,/lru,/supergraph}
      ulid    jsonval    httpfield    sfv    routematch    brokermsg    netaddr    dn    capin    nodecert    relayref    relaycert
      awspartition    serviceaccount    sockbuf    cgroup    fdlimit    pluginhost/proxywasm    pkg/config/{v1alpha1,v1beta1}
      api/{schema,openapi}    console
      gen/proto/ruralz/{control/v1,control/v1/controlv1connect,plugin/v1}
test  clock/clocktest    goroutine/goroutinetest
      filter/filtertest    filter/builtin/builtintest    filter/authz/geoip/geoiptest    cel/celtest
      gateway/handler/handlertest    gateway/messaging/messagingtest    gateway/messaging/wire/wiretest
      gateway/ingress/ingresstest    gateway/device/devicetest    grpc/descriptor/descriptortest
      ai/modelcall/modelcalltest
      portlimit/portlimittest
      statestore/statestoretest{,/redisserver,/respproxy}    controlstore/controlstoretest{,/peertest,/postgresserver}    signing/signingtest
      pluginhost/pluginhosttest    telemetry/aggregate/aggregatetest    cli/launch/launchtest    cli/restclient/resttest
      testkit/{binaries,proc,pki,faultproxy,canary,promtext,promrules,corpus,allocs,versions,unserved,brokerimage}
      testkit/{mockup,mockidp,mockcontrol,mockai,mockgrpc,mockgraph,awssig,otlpsink,loadgen,topology,kubeapi,wspeer}
      testkit/{gitserver,ociregistry,pluginartifact,pluginbuild,mcpclient,aiclient,authenticator}
      test/conformance/{config,protocol,plugin{,/proxywasm}}    test/{property,t5}    test/study/{grpc,graphql}
      test/integration/{cel,telemetry,security,statestore,plugins,control,chart,topologies,kafka,nats,mqtt,messaging}
tool  tool/{repocheck,commitcheck,depgate,bufcheck,schemagen,telemetrygen,consolegen,pdkgen,releasekit}
```

Wiring injects what an import would climb for: the admin server's `/metrics`, `/config/dump` and `/debug/upstreams` handlers and what it asks for `/debug/snapshots` and `/debug/event-sources`, the openers of the State Store drivers and of the clients of message brokers, those that publish and those that read event sources, and the pipeline's offline Policy checks (`checks.Table()`) and CEL compiler.

`checks.Table()` links into all three binaries, so an offline check never imports a module that `cmd/ruralz` does not link ([Dependency graph](01-tech-stack-and-libraries.md#dependency-graph)). A Policy type's check lives in its Filter package unless that package links such a module, as `auth.jwt`'s links jwx, `authz.geoip`'s links `maxminddb-golang` and `auth.upstream-sigv4`'s links aws-sdk-go-v2; then it lives in a `check` package beside it, `filter/auth/jwt/check`, `filter/authz/geoip/check` and `filter/auth/upstreamsigv4/check`, which the Filter's Build imports for the same rules. The offline checks of `authz.opa` and `authz.cedar`, which compile their policies with the engines, live in `check` packages too, apart from the Filters that evaluate them, and so do those of the `ai.*` types, in `filter/ai/<type>/check`. So does that of `validation.graphql`. A type the schema admits whose Filter is not served yet keeps its check at its own path until the Filter ships. depgate fails a `cmd/ruralz` build that links jwx, aws-sdk-go-v2 or smithy-go, and a `ruralz` or `ruralz-control` build that links `maxminddb-golang`.

### Import boundaries

| Rule | Reason | Enforced by |
|---|---|---|
| `internal/gateway/...` never imports `internal/control/...`, `internal/controlstore/...` or `internal/cli/...` | P2: the gateway stands alone ([Vision](../vision/01-vision-and-positioning.md#principles)); `ruralzd` never links a library of the Control Store, Raft or pgx | depguard; depgate's denylist over `go list -deps ./cmd/ruralzd` also catches transitive imports |
| `internal/control/...` never imports `internal/gateway/...` | Ruralz Control is never on the request path | depguard |
| `internal/chart` never imports `internal/control` itself, `internal/control/config`, a Control Store implementation below `internal/controlstore`, `internal/gateway/...` or `internal/cli/...` | The Helm chart's helper shares with Ruralz Control the packages of a replica's data directory and of joining, never the replica, its Control Store or the signer SDKs | depguard `charthelper`; depgate's denylist over `go list -deps ./cmd/ruralz-control-kube` |
| `internal/config/...`, `internal/expr` and `internal/cel` never import `internal/gateway`, `internal/filter`, `internal/statestore` or `internal/cli` | Every binary runs one configuration pipeline; Policy checks are injected | depguard `config` |
| `internal/filter/...`, `internal/identity` and `internal/statestore/...` never import `internal/gateway` or `internal/cli` | The gateway implements their contracts | depguard `filter` |
| Only `ruralzd` and `internal/cli/ai` import `internal/secret/resolver` | Only Nodes resolve secret values, and `ruralz ai calibrate` those of the providers it measures ([Secrets](../architecture/08-security-and-identity.md#secrets) rule 1) | depguard `secretresolver` |
| Leaf contracts (`phase`, `expr`, `clock`, `problem`, `adminapi`, `milestone`, `telemetry/{catalog,emit}`, `config/{diag,revision}`) import only the standard library, `pkg/config/v1alpha1`, `phase`, `errcode`, `telemetry/catalog` and, for the usage records that `telemetry/emit` takes, `ai`, `ai/price` and `ai/usage` | Every layer builds on them | depguard `contracts` (strict) |
| Production code never imports test support (`internal/testkit`, `*test` packages) or `internal/tool` | Nothing test-only ships | depguard `testsupport` and `tools`; depgate |
| Every third-party import is on the admitted list, which mirrors the catalog rows | Admission ([tech stack](01-tech-stack-and-libraries.md#admission)) | depguard `admitted` (strict) |
| `pkg/...` imports only the standard library and other `pkg/...` packages | No third-party or internal type leaks into public API (S7) | depguard; exported-API check in repocheck |
| `sdk/...` never imports the root module | PDKs compile to WASM guests with their own toolchains and versions | Separate modules |
| No `import "C"` anywhere | `CGO_ENABLED=0` static binaries ([ADR-0001](../adr/0001-implementation-language-go.md)); a `CGO_ENABLED=0` build silently excludes such files | repocheck source scan |
| `internal/cli/...` never imports `internal/gateway/...` or a State Store driver | `ruralz dev run` launches a local `ruralzd` (foundation pack section 9) | depguard `cli` |
| No `plugin` standard package, no Lua | Custom code is a WASM Plugin or CEL (product non-goal 3) | depguard |

## Go conventions and linters

### Toolchain and modules

The root `go.mod` declares `go 1.27.3` and `toolchain go1.27.5`, as fixed by [ADR-0001](../adr/0001-implementation-language-go.md) and the [version floor](01-tech-stack-and-libraries.md#version-floor) rules. The `go` line keeps the code on Go 1.27 APIs: vet's `stdversion` check, which golangci-lint runs, reports any standard library API newer than it.

Binaries embed build metadata with `-ldflags -X` on three variables of `internal/buildinfo`: `version` (the tag without its `v`, default `0.0.0-dev`), `commit` (the full Git commit) and `flavor` (`default`; `fips` Planned (M5)). There is no build date, so a rebuilt tag reproduces identical binaries. Nested modules exist only under `sdk/`, and as the Go example Plugins in `examples/plugins/` and the Plugin guests in `testdata/` directories, which build against `sdk/go` through a `replace` directive. Each Cargo workspace, the Rust PDK in `sdk/rust`, the Rust example Plugins in `examples/plugins` and the Rust guests in `testdata/`, pins Rust 1.100.1 with its `wasm32-unknown-unknown` and `wasm32v1-none` targets in a `rust-toolchain.toml`, which rustup installs, and commits its `Cargo.lock`; the workspace of the TypeScript PDK's engine, in `sdk/`, pins the first of the two targets alone ([TypeScript PDK toolchain](#typescript-pdk-toolchain)). The C# PDK in `sdk/dotnet` pins its .NET SDK in a `global.json` ([C# PDK toolchain](#c-pdk-toolchain)). The repository commits no `go.work` file, so CI builds each module the way its users consume it.

Build tools stay out of `go.mod`. Go 1.24 added `tool` directives that put executables into the module graph ([source](https://go.dev/doc/go1.24)), and golangci-lint is GPL-3.0 ([source](https://github.com/golangci/golangci-lint/blob/v2.15.0/LICENSE)), so the linter, buf and other CI tools run as pinned, checksum-verified binaries installed by `make tools`, never as `tool` directives ([license rules](01-tech-stack-and-libraries.md#license-rules)).

### Code conventions

| Area | Rule |
|---|---|
| Packages | Lower-case, singular, no underscores (foundation pack section 12); no `util`, `common` or `misc` |
| Files | Lower-case with underscores (`route_match.go`); tests beside code; golden files under `testdata/` |
| License header | Every hand-written Go, Rust, proto, TypeScript and C# file starts with `Copyright <creation year> <copyright holder>` (Revington for Revington's work) and `SPDX-License-Identifier: Apache-2.0` ([ADR-0002](../adr/0002-apache-2-license-no-feature-gating.md)); a proto file carries the two lines as the trailing comment of its `syntax` statement, which `protoc-gen-go` and `protoc-gen-connect-go` do not copy, so its generated Go files start with their `Code generated` line ([buf rules](#buf-rules)) |
| Generated files | First line `// Code generated by <tool>. DO NOT EDIT.`; no license header; excluded from lint; regenerated by `make generate`; the unit tests fail on a stale JSON Schema, served-feature table, alert rule, dashboard or `console/src/api/schema.gen.ts`, and on a Helm chart whose copy of `deploy/grafana/` differs from it, and `make lint` on stale protobuf code |
| Line endings | `.gitattributes` pins LF on every OS |
| Build constraints | Platform, Go version and `goexperiment` constraints, plus the test-only tag `integration` (the integration tests) on `_test.go` files, and two test-only build tags that `internal/testkit/binaries` sets, each on one pair of files: `ruralz_testclock`, for the controllable-clock builds of `ruralzd` and `ruralz-control`, on the `internal/clock` files that pick the process clock ([Hermetic rule scope](03-testing-and-quality-strategy.md#hermetic-rule-scope)), and `ruralz_preview`, for the builds that serve the whole milestone in progress, on the `internal/milestone` files that hold that constant ([Preview builds](03-testing-and-quality-strategy.md#preview-builds)). Release tooling refuses a binary built with either. No feature tags (P1) |
| Context | First parameter of any function that blocks or calls the network or the State Store; never stored in a struct |
| Ended requests | A client that has read an answer checks the request's context: one that has ended fails the call with its cause, whatever came. A server that sees its client leave may still answer with an empty 200 or end a body as if it were whole, and `net/http` returns that when it races the end of the request. Only a reader that refuses an empty or cut answer anyway, such as a JSON decoder, needs no check. Tests use a transport that answers only once the request has ended |
| Goroutines | Each has an owner that cancels and waits for it, and recovers a panic, which its owner hears of: a part starts its goroutines with `internal/goroutine` ([Faults](../architecture/03-data-plane.md#faults)). Every channel, queue and pool is bounded (System overview) |
| Errors | Wrap with `%w`; client-facing errors carry an `RZ-<AREA>-<NNN>` code registered in `internal/errcode`, map to a status through it and leave through `problem.Write` (RFC 9457) |
| Time | Code that measures or schedules time takes an `internal/clock.Clock`; only `clock.Real` calls `time.Now`; tests use `clocktest.Fake`; a timer due at a deadline is armed with `NewTimerAt`, `AfterFuncAt` or `ResetAt`, which read the clock as they arm it, never with a duration computed from `Now`, which an advance of a test's clock in between would push past the deadline; the steps of one deadline share that instant; a loop that does what is due by the clock arms its next look with `ResetAt` from the time it read, so what passes while it works brings another look at once; `clocktest.Held` tests both, as it lets time pass right after a reading |
| Logging | `log/slog` through `internal/telemetry` only ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)) |
| Telemetry names | Metrics `ruralz_<component>_<name>_<unit>`, counters ending in `_total`; spans `ruralz.filter.<name>`, `ruralz.upstream.<name>`, `ruralz.route.match` (foundation pack section 2) |
| State | No `init()` or mutable package-level variables, except tests, generated code, sentinel errors, `go:embed` variables, the build metadata the linker sets in `internal/buildinfo`, and the Go PDK's guest state in `sdk/go/pdk` (its allocation table and configure handler), which the Wasm exports reach without a receiver; registries are explicit tables |
| `unsafe` | Only in `sdk/go/pdk`, whose guest buffer addresses are the ABI's pointers, each use with a gosec G103 suppression giving that reason, in tests, and in the generated protobuf code, which `protoc-gen-go` writes with it |

### golangci-lint linter set

golangci-lint v2.15.x ([source](https://github.com/golangci/golangci-lint/releases/tag/v2.15.0)), a binary built with Go 1.27 or newer, runs every linter below in `make lint`, which the PR pipeline's `ci` job runs. A finding blocks merge. A suppression MUST name the linter and give a reason (`//nolint:gosec // reason`).

| Linter | Purpose in Ruralz |
|---|---|
| `errcheck`, `govet`, `ineffassign`, `staticcheck`, `unused` | The standard set |
| `bodyclose`, `contextcheck`, `noctx` | Response bodies closed; context propagated to every network call |
| `depguard` | Import boundaries and banned imports |
| `errorlint`, `nilerr` | Wrapped `RZ` errors match through `errors.Is` and `errors.As` |
| `exhaustive` | Switches over enums (Rollout states, Phases, Filter classes) cover every value |
| `forbidigo` | Bans `fmt.Print*` outside `internal/cli` and the deprecated `x/net/http2` `Server` and `Transport` ([ADR-0009](../adr/0009-http-stack-net-http-quic-go.md)) |
| `gochecknoinits`, `gocritic`, `unparam`, `unconvert`, `usestdlibvars` | No `init()`; style, performance and simplification |
| `goheader` | Go license header: any holder, SPDX line required; repocheck covers proto, TypeScript and C# |
| `gosec` | Security diagnostics |
| `misspell`, `revive`, `sloglint` | American English; documented exports; `slog` with no global logger, static messages and `snake_case` keys |
| `nolintlint` | Every suppression is specific and explained |
| `protogetter`, `spancheck` | Protobuf getters; spans ended with errors recorded |
| `tagliatelle` | `camelCase` JSON tags matching YAML keys, scoped to `pkg/config` and `internal/config`, because provider and OAuth2 wire formats (`max_tokens`, `access_token`) are snake_case |

Formatters are `gofumpt` and `goimports`, with `github.com/ravindu-rev/ruralz` as the local import prefix. An excerpt of `.golangci.yml` follows.

```yaml
# .golangci.yml (golangci-lint configuration, not a Ruralz Bundle)
version: "2"
run:
  go: "1.27"
  build-tags: [integration]
linters:
  default: standard
  enable: [bodyclose, contextcheck, depguard, errorlint, exhaustive, forbidigo,
           gochecknoinits, gocritic, goheader, gosec, misspell, nilerr, noctx,
           nolintlint, protogetter, revive, sloglint, spancheck, tagliatelle,
           unconvert, unparam, usestdlibvars]
  settings:
    misspell:
      locale: US
      ignore-rules: [mosquitto]
    nolintlint:
      require-specific: true
      require-explanation: true
    tagliatelle:
      case:
        rules:
          json: camel
  exclusions:
    rules:
      - linters: [tagliatelle]
        path-except: '^(pkg|internal)/config/'
formatters:
  enable: [gofumpt, goimports]
  settings:
    goimports:
      local-prefixes: [github.com/ravindu-rev/ruralz]
```

### Banned imports

| Import | Use instead | Reason |
|---|---|---|
| `github.com/google/cel-go` | `cel.dev/cel-go` | Read-only alias path (foundation pack section 7) |
| `log` (depguard rule `log$`) | `log/slog` via `internal/telemetry` | One structured logging path (ADR-0018) |
| `github.com/tetratelabs/wazero` outside `internal/pluginhost` | `internal/pluginhost` | S7 wrapping; `ruralz plugin test` runs Plugins through the same host package as `ruralzd` |
| `github.com/hashicorp/raft` outside `internal/controlstore/raft` | `internal/controlstore` interface | MPL-2.0 exception scoped to the Control Store ([license rules](01-tech-stack-and-libraries.md#license-rules)) |
| `github.com/jackc` outside `internal/controlstore/postgres` | `internal/controlstore` interface | S7 wrapping; the driver alone words what the PostgreSQL client reports, whose errors name the server and the user ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)) |
| `github.com/goccy/go-yaml`, `go.yaml.in/yaml/v4`, `gopkg.in/yaml` | `internal/config/profile` | The restricted YAML profile is Ruralz code and the only YAML parser and emitter ([ADR-0003](../adr/0003-configuration-format.md)) |
| `go.yaml.in/yaml/v3` outside `internal/config/profile` tests | `internal/config/profile` | Only the profile's tests use it, as a differential oracle |
| `github.com/santhosh-tekuri/jsonschema` outside `internal/config/schemaview` and `internal/filter/validation/jsonschema` | Those two packages | S7 wrapping |
| `github.com/sigstore`, `oras.land/oras-go` and `github.com/opencontainers` outside `internal/signing` | `internal/signing` | S7 wrapping ([ADR-0017](../adr/0017-artifact-signing.md)) |
| `cel.dev/cel-go`, `cel.dev/expr` outside `internal/cel` | `internal/expr` contracts | Everything else codes against the contracts |
| `github.com/lestrrat-go/jwx` outside `internal/filter/auth/jwt`; its `jwt`, `jwe` and root packages anywhere | `jwk`, `jws` and `jwa` there | The others link `golang.org/x/crypto` (G3) |
| `go.opentelemetry.io`, `github.com/prometheus` outside `internal/telemetry` and `internal/testkit/otlpsink` | `internal/telemetry` handles | [ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md) confinement |
| `google.golang.org/grpc` outside `internal/telemetry`, `internal/gateway/grpc`, `internal/testkit`, `test/conformance/protocol`, `test/study/grpc` and the tests of `internal/cli/testrun` | `internal/telemetry` handles; the `grpc` pool of `internal/gateway/upstream` | S7 wrapping of the OTLP transport ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)) and of the client of `grpc` Upstreams, whose one importer in a binary is `internal/gateway/grpc/transport`; the servers and clients of tests |
| `github.com/aws` outside `internal/filter/auth/upstreamsigv4`, `internal/gateway/messaging/kafka` and `internal/control/signer/awskms`; `cloud.google.com/go/kms` and `google.golang.org/api` outside `internal/control/signer/gcpkms`; `github.com/Azure/azure-sdk-for-go` outside `internal/control/signer/azurekeyvault` | Those packages | Each SDK links into one binary: the SigV4 signer into `ruralzd`, which signs requests and the sign-in to Amazon MSK with it, and the external signers into `ruralz-control`, each through one package |
| `github.com/wundergraph` outside `internal/graphql` and `test/study/graphql`; `github.com/99designs/gqlgen`, `github.com/movio/bramble` and `github.com/graphql-go/graphql` anywhere | `internal/graphql/planner`, whose API has no type of the engine | S7 wrapping; the engine reads only what Ruralz wrote and shares nothing between clients ([ADR-0012](../adr/0012-graphql-engine-graphql-go-tools.md)) |
| `github.com/coder/websocket` outside `internal/gateway/websocket`, `internal/cli/testrun`, `internal/testkit`, `test/conformance/protocol` and `test/study/graphql` | `internal/gateway/websocket` | S7 wrapping: every session of a Node runs on one loop, with one table of close codes and one write bound, those that `internal/gateway/graphql` has with clients and with services included; `ruralz test run` opens the sessions of its `websocket` cases itself, and the others are the peers of tests |
| `github.com/twmb/franz-go` outside `internal/gateway/messaging/kafka` and `test/integration/{kafka,messaging}` | `internal/gateway/messaging` | S7 wrapping: a `kafka` Upstream is known by the client that `internal/gateway/messaging` describes ([ADR-0013](../adr/0013-messaging-client-libraries.md)); the suites prepare and read the brokers with it |
| `github.com/go-git` outside `internal/control/gitops` and `internal/testkit/gitserver`; `github.com/ProtonMail/go-crypto` outside `internal/control/gitsig`; `golang.org/x/crypto` outside `internal/testkit/gitserver` and the tests of `internal/control/gitsig` | Those packages | S7 wrapping of Ruralz Control's Git source, its commit signature checks and the tests' Git server; no Ruralz package of a binary imports `golang.org/x/crypto` itself (G3) |
| `connectrpc.com/connect` outside `internal/controlstream`, the generated `internal/gen/proto`, `internal/gateway/grpc`, `internal/testkit`, `test/conformance/protocol` and `test/study/grpc` | The Control Stream client and server of `internal/controlstream`; the calls of `internal/gateway/grpc` | S7 wrapping of the Control Stream's RPC library ([ADR-0007](../adr/0007-control-stream-protocol.md)), and of the one that writes the answers of gRPC ingress; `cmd/ruralz` links it only with the GraphQL planning set, which never calls it ([Dependency graph](01-tech-stack-and-libraries.md#dependency-graph)) |
| `github.com/tiktoken-go` outside `internal/ai/estimate` | `internal/ai/estimate` | S7 wrapping; token counts serve only estimates and the streaming guard, never a charge ([ADR-0014](../adr/0014-ai-api-surface.md)) |
| `golang.org/x/sys` outside `internal/gateway/reuseport`, `internal/gateway/handover`, `internal/testkit/proc`; `golang.org/x/net` outside `test/conformance/protocol` | Standard library | Socket steering, peer credentials, test namespaces; the HTTP/2 `Framer` in tests |
| `k8s.io/` outside `internal/kube` and `test/integration/chart` | `internal/kube` | S7 wrapping; the Helm chart's suite decodes what it renders into the Kubernetes API types |
| `github.com/nats-io` outside `internal/gateway/messaging/nats` and `test/integration/{nats,messaging}`; its `nats-server` and `jwt` outside tests | `internal/gateway/messaging` contracts | S7 wrapping ([ADR-0013](../adr/0013-messaging-client-libraries.md)); the server and the JWTs of its users are test tooling, never linked |
| `github.com/eclipse/paho.golang` outside `internal/gateway/messaging/mqtt`, `test/integration/{mqtt,messaging}` and the tests of `internal/gateway/mqtt`; its `autopaho` anywhere | `internal/gateway/messaging` contracts | S7 wrapping ([ADR-0013](../adr/0013-messaging-client-libraries.md)); the Node reconnects by itself, and `autopaho` links `gorilla/websocket`. The MQTT server for devices is Ruralz code, and paho.golang the client of another project that its tests connect with |
| `github.com/testcontainers` outside tests and the launchers `internal/statestore/statestoretest/redisserver`, `internal/controlstore/controlstoretest/postgresserver` and `internal/testkit/ociregistry` | Those launchers | Test tooling, never linked |
| `encoding/json/v2`, `encoding/json/jsontext` outside the oracle tests of `internal/jsonval` and `internal/config/canonical` | `internal/jsonval` | One strict JSON reader bounds nesting and decoded cost; `jsontext` has no option for either |
| Any module without a catalog row | Add a row in the same pull request | [Dependency admission](01-tech-stack-and-libraries.md#admission) |

### Ruralz-specific checks

`internal/tool/repocheck`, a standard-library Go program whose `TestRepositoryIsClean` runs it on the repository in the unit tests, checks what no linter covers: `cmd/` holds wiring only; metric and span names match foundation pack section 2; every `RZ-<AREA>-<NNN>` literal is registered; `pkg/` and `api/schema` expose no third-party types; proto, TypeScript and C# license headers; no `import "C"`; the Ruralz Console placeholder is unchanged; every Go module, crate, npm package and NuGet package directly under `sdk/` holds the repository's `LICENSE`, a `NOTICE` that starts with the repository's and depgate's `THIRD_PARTY_LICENSES`. It also runs the no-license-check scan of [ADR-0002](../adr/0002-apache-2-license-no-feature-gating.md) over every file in `cmd/`, `internal/`, `pkg/`, `sdk/` and `console/`: any denylisted identifier, string or hostname absent from the allowlist file blocks merge (P1). Terms match ignoring case and the separators `-`, `_` and spaces, so `licenseKey`, `license_key` and `LICENSE-KEY` all match; the allowlist is `internal/tool/repocheck/nolicensecheck.allow`, one `<path or directory/> <term> # <reason>` line per entry. It also checks `internal/telemetry/catalog` and every `ruralz_*` name under `docs/architecture/` against the [Observability](../architecture/10-observability.md#metrics-catalog) metrics and degraded-state tables; the Ruralz Console check compares the placeholder page's SHA-256, and accepts a local build in the working tree while git's index holds the placeholder.

repocheck type-checks every package that a binary links, with the files of every platform, and refuses a goroutine that does not recover a panic ([Faults](../architecture/03-data-plane.md#faults)). What a `go` statement or the `Go` of a `sync.WaitGroup` starts has to begin with a deferred function that recovers, such as `defer goroutine.Catch(hear)`, or to do nothing but call one function that does. `internal/goroutine` starts its goroutines that way, so a part that uses it needs nothing else. Any other goroutine needs an entry in `internal/tool/repocheck/goroutine.allow`, one `<path> <function> # <reason>` line with the function that starts it, such as `serve`, or `Conn.serve` for a method; an entry that excuses nothing is a finding as well. Tests, test support and tools are in no binary, so the rule leaves them out.

Other standard-library programs: `internal/tool/commitcheck` checks the DCO sign-off of every non-merge commit of a range (`make dco`); `internal/tool/bufcheck` runs the Breaking and Generate checks of the [buf rules](#buf-rules) (`make lint`, and `make generate` with `-write`); `internal/tool/consolegen` generates Ruralz Console's REST types ([Ruralz Console toolchain](#ruralz-console-toolchain)); `internal/tool/depgate` runs G2, G3, the `ruralzd` denylist of Raft and pgx, the `ruralz` jwx denylist, the denylist of the Helm chart's helper and the advisory floors ([CI tooling](01-tech-stack-and-libraries.md#ci-tooling)), from M1 also denies test support and `internal/tool` in every binary and writes each artifact's `THIRD_PARTY_LICENSES` and `NOTICE` (`-notices`), gates what the Go PDK links (`-gomod`), and runs the non-Go license gate over the recorded `cargo metadata` output of a Rust PDK, or of the engine that an npm PDK ships (`-cargo`, with `-npm` for the package), over what the C# PDK's compiler and WASI SDK link into a Plugin (`-nuget`), and over the `pnpm licenses list` output of Ruralz Console (`-pnpm`), comparing the legal files a PDK commits with what it would write (`-check`); `telemetrygen` generates alert rules and Grafana dashboards, whose unit tests fail on stale committed output; and `releasekit` decides, builds, audits and publishes the release and the Plugin PDKs ([Release pipeline](04-release-versioning-and-compatibility.md#release-pipeline)), and writes the copy of the C# PDK's compiler ([C# PDK toolchain](#c-pdk-toolchain)).

## API and protobuf definitions

All language-neutral contracts live under `api/`. Protobuf files are the source of truth for the Control Stream and for the Plugin ABI v1 constants and artifact config message; Go code generated from them is committed under `internal/gen/proto/`, so `go build` never needs buf. Proto packages are fixed by foundation pack section 12.

| Path | Proto package | Contents | Owner | Milestone |
|---|---|---|---|---|
| `api/proto/ruralz/control/v1/` | `ruralz.control.v1` | `control_stream.proto`: service `ControlStream` with unary `Enroll` and bidirectional `Stream`, and their messages ([ADR-0007](../adr/0007-control-stream-protocol.md)) | [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md#control-stream) | M2 |
| `api/proto/ruralz/plugin/v1/` | `ruralz.plugin.v1` | `abi.proto`: the Plugin ABI v1 constants as enums, the Host Function error results, the `level`, `alg` and `chunk_read` direction values and the `request_info` and `consumer_info` field identifiers; `artifact.proto`: the artifact config message `ArtifactConfig`. Every PDK generates its constants from them ([ADR-0005](../adr/0005-plugin-abi-v1.md)) | [WASM plugin system](../architecture/05-wasm-plugin-system.md#contract) | M2 |
| `api/openapi/` | None | REST API under `/api/v1/` on 8090: the hand-authored OpenAPI 3.1 document `ruralz-control-v1.yaml`, which a drift test holds to the routes Ruralz Control serves and their roles | [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md) | M2 |
| `api/schema/ruralz/v1alpha1/`, `api/schema/ruralz/v1beta1/` | None | Generated JSON Schema of each apiVersion ([Schema generation from Go types](#schema-generation-from-go-types)) | [Configuration model](../architecture/02-configuration-model.md) | M0; `v1beta1` M3 |

The WASM import module `ruralz.plugin.v1` is the ABI contract; the proto package of the same name describes its constants and the artifact config message and never crosses the ABI, which passes raw buffers and canonical JSON ([WASM plugin system](../architecture/05-wasm-plugin-system.md#contract)).

Each file's `go_package` option places its Go code under `internal/gen/proto/`, at the proto path, in a package named after the proto package and its version:

| Proto package | Go packages | Generator |
|---|---|---|
| `ruralz.control.v1` | `internal/gen/proto/ruralz/control/v1` (`controlv1`), the messages; `internal/gen/proto/ruralz/control/v1/controlv1connect`, the connect client and handler of `ControlStream` | `protoc-gen-go`; `protoc-gen-connect-go` |
| `ruralz.plugin.v1` | `internal/gen/proto/ruralz/plugin/v1` (`pluginv1`) | `protoc-gen-go` |

Hand-written tests sit beside the generated files: they hold every field's number, type and JSON name and every enum value to the documents, so a renumbering fails; round-trip every message through the binary and JSON encodings; and run the generated connect client against the generated handler over HTTP/2 with TLS in gRPC mode, a unary `Enroll` and a `Stream`.

### buf rules

buf v1.73.x (Apache-2.0) ([source](https://github.com/bufbuild/buf/releases/tag/v1.73.0)) ([source](https://github.com/bufbuild/buf/blob/main/LICENSE)) is the only proto tool contributors run. One `buf.yaml` at the repository root declares `api/proto` as the module:

```yaml
# buf.yaml (buf configuration, not a Ruralz Bundle)
version: v2
modules:
  - path: api/proto
lint:
  use: [STANDARD, COMMENTS]
  # Foundation pack section 2 fixes the service name ControlStream.
  service_suffix: Stream
  ignore_only:
    # The enums of abi.proto carry the frozen Plugin ABI v1 numbers.
    ENUM_ZERO_VALUE_SUFFIX:
      - api/proto/ruralz/plugin/v1/abi.proto
breaking:
  use: [FILE]
```

`service_suffix: Stream` keeps the pack's `ControlStream` name lint-clean. The `STANDARD` rules name each RPC's messages `<RPC>Request` and `<RPC>Response`, so the Control Stream's are `EnrollRequest` and `EnrollResponse`, and `StreamRequest` and `StreamResponse`, the envelopes of every message on the stream ([Control Stream](../architecture/04-control-plane-and-gitops.md#control-stream)). The one exception, `ignore_only`, exempts `abi.proto` from `ENUM_ZERO_VALUE_SUFFIX`: its enums carry the frozen ABI's numbers, where 0 is debug, method, name or client to Upstream ([WASM plugin system](../architecture/05-wasm-plugin-system.md#contract)), and no message field holds one, so proto3's zero default never stands in for a value.

Generation is hermetic. `buf.gen.yaml` names only local plugins in `bin/`, `protoc-gen-go`, `protoc-gen-connect-go` ([CI tooling](01-tech-stack-and-libraries.md#ci-tooling)) and `protoc-gen-ruralz-pdk`, never a Buf Schema Registry remote plugin, and `buf.yaml` declares no `deps`, so `buf generate` reads nothing from the network ([source](https://buf.build/docs/configuration/v2/buf-gen-yaml/#type-of-plugin)). `make tools` builds the first two with `go install` from the module, at the `go.mod` version of the module that ships it, `google.golang.org/protobuf` and `connectrpc.com/connect`, and again whenever `go.mod` moves that version, so generated code and runtime move together; it builds `protoc-gen-ruralz-pdk` from `internal/tool/pdkgen` in the checkout whenever its source or `go.mod` changes.

```yaml
# buf.gen.yaml (buf configuration, not a Ruralz Bundle)
version: v2
plugins:
  - local: bin/protoc-gen-go
    out: internal/gen/proto
    opt: paths=source_relative
  - local: bin/protoc-gen-connect-go
    out: internal/gen/proto
    opt: paths=source_relative
  - local: bin/protoc-gen-ruralz-pdk
    out: sdk
```

| Check | Command | Rule |
|---|---|---|
| Format | `buf format --diff --exit-code`; `make fmt` rewrites the protos with `buf format --write` | Canonical formatting |
| Lint | `buf lint` | Directory matches package; versioned package suffix; enum zero values end in `_UNSPECIFIED`, except in `abi.proto`; every message, field, oneof, enum value, service and RPC has a comment (`COMMENTS`) |
| Breaking | `internal/tool/bufcheck breaking`: `buf breaking --against` the `main` branch, `BREAKING_MAIN` (default `origin/main`), and the newest `vX.Y.Z` release tag of each of the two newest release lines, N and N-1, the minors of the skew window, as the Release document requires | No removed or renumbered field, no changed type, no renamed RPC within a `v1` package; a breaking change needs a new package (`v2`) and a Release document decision |
| Generate | `internal/tool/bufcheck generate`: `buf generate` into a temporary directory, compared with the committed `internal/gen/proto/` | The Go code of `protoc-gen-go` and `protoc-gen-connect-go`, and every PDK's constants under `sdk/`, as committed: a generated file that is missing or differs, a committed file `buf generate` no longer writes, and output outside the Makefile's `PROTO_OUT` directories all fail |

A Breaking baseline is the committed bytes of its `buf.yaml` and `.proto` files, read with `git cat-file`, so no checkout or line-ending conversion changes them, and refs naming one commit are one baseline. A baseline whose tree holds no `buf.yaml` holds no protos: every proto is new against it and nothing can break, so it passes. That is how the change that adds the first protos passes against `main` and `v0.1.0`, which predate them; once `main` and the release tags hold protos, every change is checked against each of them. A `main` ref that does not resolve, as in a clone without `origin/main`, is an error, never a pass.

`make generate` runs `bufcheck generate -write`, which makes `internal/gen/proto/` equal to `buf generate`'s output, deleting the files of a removed proto, then fails like the other generated trees until the result is staged. Hand-written tests and `testdata/` directories beside the generated files are not generated output. Every PDK's constants come from `internal/tool/pdkgen`, a Ruralz protoc plugin written on `google.golang.org/protobuf/compiler/protogen` that `buf generate` runs as a local plugin beside the Go generators, writing the enums of `abi.proto` as committed constants under `sdk/`, `sdk/go/abi/abi.go` for the Go PDK, `sdk/rust/src/abi/mod.rs` for the Rust PDK, `sdk/typescript/src/abi/index.ts` for the TypeScript PDK and `sdk/dotnet/src/Ruralz.Pdk/Abi/Abi.g.cs` for the C# PDK, each starting with its `Code generated` line, so guests carry no protobuf runtime; `make generate` and `bufcheck generate` treat `sdk/go/abi/`, `sdk/rust/src/abi/`, `sdk/typescript/src/abi/` and `sdk/dotnet/src/Ruralz.Pdk/Abi/` as generated output beside `internal/gen/proto/`.

The PR pipeline's `ci` job runs the four checks through `make lint`, so CI regenerates the protobuf code with the pinned plugins and rejects a stale or hand-edited copy; `make generate` regenerates it with the other generated trees and the legal files each PDK commits.

Proto style: files are `lower_snake_case.proto`, messages and services `PascalCase`, fields `lower_snake_case` (JSON mapping `lowerCamelCase`, the documents' names, such as `nodeId`), and removed fields become `reserved` numbers and names. A file opens with `syntax = "proto3";`, the license header as that statement's trailing comment, and the package's description as a comment detached from the `package` statement, so generated Go files neither copy the license header nor take the description as Go package documentation. Compatibility windows belong to [Release, versioning and compatibility](04-release-versioning-and-compatibility.md).

## Schema generation from Go types

The Configuration model publishes one JSON Schema (draft 2020-12) per apiVersion in two views, authoring and rendered, "generated from one source" ([ADR-0003](../adr/0003-configuration-format.md), [schema keywords](../architecture/02-configuration-model.md#schema-keywords-that-drive-tooling)). This document fixes that source and the output:

| Item | Value |
|---|---|
| Source packages | One per apiVersion: `github.com/ravindu-rev/ruralz/pkg/config/v1alpha1` (directory `pkg/config/v1alpha1`) and `github.com/ravindu-rev/ruralz/pkg/config/v1beta1`. Each holds the Go types for the envelope, the ten kinds and each Policy type's `config` |
| Generator | `internal/tool/schemagen`, invoked by a `//go:generate` directive in the `doc.go` of each package |
| Output path | `authoring.schema.json` and `rendered.schema.json` in `api/schema/ruralz/<version>/`, each holding one definition per kind. The run of `pkg/config/v1alpha1`, whose field set the hub has, also writes the served-feature table `internal/config/registry/planned_gen.go`, from the `+ruralz:planned` markers |
| Embedding | Package `api/schema` embeds the files of every apiVersion with `go:embed`, so every source-loading path validates against identical bytes; `internal/config/convert` says which apiVersions a build serves ([Release milestone and tracks](#release-milestone-and-tracks)) |
| Derived output | `deploy/crds/ruralz-crds.yaml` and `deploy/crds/control-only-checks.md`, which the run of `pkg/config/v1alpha1` writes from the rendered view of every apiVersion the release serves ([Kubernetes definitions](#kubernetes-definitions)) |
| Published | Committed under `api/schema/` and embedded in every binary; the two files of each apiVersion a release serves also ship with it ([Release artifacts](04-release-versioning-and-compatibility.md)); their `$id` uses a Revington-owned domain, an identifier that no binary fetches ([apiVersion lifecycle](04-release-versioning-and-compatibility.md#apiversion-lifecycle-and-deprecation-windows)) |

An apiVersion is a source package and an output directory of its own, and no package uses a type of another. The hub, whose Go types are those of `pkg/config/v1alpha1`, and the conversions stay in `internal/config/hub` and `internal/config/convert`, because the hub is never public ([Configuration model](../architecture/02-configuration-model.md#hub-and-spoke-conversion)).

The packages of `ruralz/v1alpha1` and `ruralz/v1beta1` declare the same kinds, fields, types, defaults and checks, so a resource converts between the two as it stands. A change to one package is therefore made in the other too, all but the schema level, which counts the releases of each apiVersion by itself: the fields of its first release are level 0, so what is level 4 in `ruralz/v1alpha1` is level 1 in `ruralz/v1beta1`, which began with the fields of level 3. `TestVersionsAgree` compares the two packages, descriptions and markers included, and names the file, the field and the edit that make them agree. `go generate ./pkg/config/...` then regenerates both versions, and one commit holds both packages with their output.

*Figure 2: the Go types of each apiVersion generate its two schema views, those of `ruralz/v1alpha1` the served-feature table too, and the served views the Kubernetes definitions.*

```mermaid
flowchart LR
  alpha["pkg/config/v1alpha1 Go types and markers"]
  beta["pkg/config/v1beta1 Go types and markers"]
  gen["internal/tool/schemagen"]
  auth["authoring.schema.json of each version"]
  rend["rendered.schema.json of each version"]
  emb["api/schema embed package"]
  table["Served-feature table"]
  bins["ruralzd, ruralz-control, ruralz"]
  eds["Editors and YAML language servers"]
  crd["deploy/crds"]
  drift["Unit tests: compare the packages, regenerate and diff"]
  alpha --> gen
  beta --> gen
  gen --> auth
  gen --> rend
  gen -- "v1alpha1" --> table
  auth --> emb
  rend --> emb
  emb --> bins
  table --> bins
  auth --> eds
  rend -- "served versions" --> crd
  gen -.-> drift
```

### Normative artifact

The generated JSON Schema, not the Go types, is the contract every tool reads, keeping the Configuration model rule that "the JSON Schema is the single source of truth". Every source-loading path validates the parsed, substituted document against the embedded schema of its own apiVersion before decoding it into Go types ([Configuration model](../architecture/02-configuration-model.md#validation-and-diff-semantics)). Go types carry only `json` tags.

### Markers

Doc comments become `description`. Marker lines start with `+ruralz:`, are stripped from the description and emit schema keywords:

| Marker | Emits | Example |
|---|---|---|
| `+ruralz:required` | `required` in the parent object | On `PolicyRef.Name` |
| `+ruralz:ref=<Kind>` | `x-ruralz-ref` | `+ruralz:ref=Policy` |
| `+ruralz:secret` | `x-ruralz-secret` | On a `SecretValue` field |
| `+ruralz:cel=<variables>:<result type>` | `x-ruralz-cel` and `minLength: 1`, so a CEL field never holds an empty expression; on a map of expressions both stand in its `additionalProperties` | On a `when` field |
| `+ruralz:list=<map, orderedMap, set or atomic>[,key=<field>]` | `x-ruralz-list` | `+ruralz:list=orderedMap,key=name` |
| `+ruralz:impact=<class>` | `x-ruralz-impact` | `+ruralz:impact=security` |
| `+ruralz:since=<level>` | `x-ruralz-since` on a field; on an enum `const` its value's entry in the `x-ruralz-since-values` of the enum | `+ruralz:since=2` |
| `+ruralz:celSince=<variable>:<level>`, several separated by commas | `x-ruralz-since-variables` beside `x-ruralz-cel`, with the level of each variable that a release gave the expressions of a field it had before | `+ruralz:celSince=region:4` |
| `+ruralz:validation=<CEL rule>` | `x-ruralz-validations` | Rule over `self` |
| `+ruralz:default=<value>` | `default` | `+ruralz:default=true` |
| `+ruralz:policyType=<type>` | The `config` definition selected by `Policy.spec.type` | `+ruralz:policyType=ratelimit` |
| `+ruralz:open` | Omits `additionalProperties: false` on a type | A Policy `config` whose feature fields are not all registered |
| `+ruralz:pattern=`, `minLength=`, `maxLength=`, `minimum=`, `maximum=`, `minItems=` | The standard keyword of the same name | `+ruralz:minItems=1` |
| `+ruralz:minProperties=<n>` | `minProperties` on a type or a map-typed field | On `RouteMatch` |
| `+ruralz:exactlyOneOf=`, `atMostOneOf=`, `atLeastOneOf=<fields>` | `oneOf`, `not` or `anyOf` over `required` of each field, on a type | `+ruralz:exactlyOneOf=exact,prefix,template,regex` |
| `+ruralz:requiredIf=<field>,<member>=<value>` | `if` (member `const` value, `required`) and `then` (`required` field), on a type; the value must belong to the member's enum, or be `true` or `false` for a bool member, whose `const` is then the boolean | `+ruralz:requiredIf=url,driver=redis` on `StateStore`; `+ruralz:requiredIf=group,collection=true` on `CompositionStep` |
| `+ruralz:planned=<milestone>`, or `<milestone>:<track>` for an item of one track | No schema keyword: an entry of the served-feature table, on a kind's spec type, a field or an enum `const` ([Release milestone and tracks](#release-milestone-and-tracks)) | `+ruralz:planned=M4` on the `UpstreamProtocol` constant of `kafka` |

A struct may embed another struct of its package, by value and without a tag or markers, to have the fields of that one beside its own, as the `oauth2` of a broker's `credentials` has those of `auth.upstream-oauth2` beside `extensions`. Each field keeps its description and its markers, the level included, and the rules of the embedded type between fields, such as `requiredIf`, hold for both types. The embedded type has none of the fields beside it. schemagen rejects two fields of one object with one name, and on an embedded type any other marker than those of such rules and `+ruralz:policyType`.

Markers on a type declaration apply to its definition; markers on a field apply to its property. A `+ruralz:planned` milestone later than the one the release serves marks a kind, field or enum value the release does not serve. schemagen writes one row of the served-feature table per kind, and per field or enum value at each schema path where a resource of a kind can hold it (`spec.listeners[].http3`, with the Policy type for a field of a Policy `config`). The rows are those of the hub's field set, which cover every apiVersion: the Node's serve check walks every resource of a Revision in the hub form, whichever apiVersion it is written in, with the hub's schema, and refuses each occurrence present with a value other than its schema default with RZ-CFG-040 ([Error codes](../architecture/02-configuration-model.md#error-codes)), so a default that stage G materializes never refuses a Revision; an unserved kind is one finding at the resource's `kind`, and nothing inside an unserved field is reported again. `ruralz` runs the same check on a source Bundle and warns ([Diagnostics and source map](../architecture/02-configuration-model.md#diagnostics-and-source-map)). Policy types take their milestones from the Policy type registry instead. schemagen rejects an unknown marker, a list field without `+ruralz:list`, a `SecretValue` or `SecretRef` field without `+ruralz:secret`, an optional bool or number that is not a pointer, an optional field without `omitempty`, a `+ruralz:secret` field without a `+ruralz:impact` that includes `security`, a `+ruralz:default` value that fails its field's own `pattern`, `minLength`, `maxLength`, `minimum` or `maximum`, a `+ruralz:minLength` on a `+ruralz:cel` field, a `+ruralz:celSince` without `+ruralz:cel` beside it, of a variable that the field does not have or of one that came with the field, a `+ruralz:default` on a `+ruralz:required` field, a second `+ruralz:impact` marker on one field, or impact classes not listed once each in ascending byte order, and a `+ruralz:planned` value that is not a milestone after the release's own, up to `M5`, on a struct type other than a kind's spec type, or on a `Kind` or `PolicyType` constant; a constant takes no other marker than this one and `+ruralz:since`.

### Release milestone and tracks

`internal/milestone` decides what a release serves. Its constant `Release` (3 in this release) is the newest milestone the release serves, all of it. A milestone can exit per track, as M3 did, so that a release serves some of its items while others stay Planned. A list beside `Release`, `event-publishing` and `traffic-plugins` in this release, therefore holds the slugs of the exited tracks of the milestone in progress. The tracks:

| Track | Slug | Marker | Document tag |
|---|---|---|---|
| AI gateway | `ai` | `+ruralz:planned=M3:ai` | `Planned (M3: AI gateway)` |
| gRPC and GraphQL | `grpc-graphql` | `+ruralz:planned=M3:grpc-graphql` | `Planned (M3: gRPC and GraphQL)` |
| WebSocket and SSE | `websocket-sse` | `+ruralz:planned=M3:websocket-sse` | `Planned (M3: WebSocket and SSE)` |
| HTTP/3 | `http3` | `+ruralz:planned=M3:http3` | `Planned (M3: HTTP/3)` |
| Event publishing | `event-publishing` | `+ruralz:planned=M4:event-publishing` | `Planned (M4: Event publishing)` |
| Traffic and Plugins | `traffic-plugins` | `+ruralz:planned=M4:traffic-plugins` | `Planned (M4: Traffic and Plugins)` |
| Event ingress | `event-ingress` | `+ruralz:planned=M4:event-ingress` | `Planned (M4: Event ingress)` |
| Multi-region | `multi-region` | `+ruralz:planned=M4:multi-region` | `Planned (M4: Multi-region)` |

- An item is served once `Release` reaches its milestone, or its track is in the list. The served-feature table, the Policy type registry, the CLI command table, the languages of `ruralz plugin init` and `ruralz plugin build`, the case members and protocols of `ruralz test run` and the Control Store drivers of `ruralz-control` all decide by this one rule, and the message that refuses an item names its milestone and track in the form of the document tag.
- The table of apiVersions in `internal/config/convert` follows the same rule. An apiVersion the build does not serve is refused like an unknown one, with RZ-CFG-007, and everything that lists apiVersions holds the served ones alone: the hint of that error, `ruralz version`, the schema levels a Node advertises, the targets of `ruralz bundle render --api-version`, the versions of the [Kubernetes definitions](#kubernetes-definitions), whether `ruralz-control` serves the [conversion webhook](../architecture/04-control-plane-and-gitops.md#conversion-webhook), and the schema files and notes of a release ([Release artifacts](04-release-versioning-and-compatibility.md#release-artifacts)). What Ruralz writes itself is in the newest of them, which `Newest` of the table's registry names ([Hub-and-spoke conversion](../architecture/02-configuration-model.md#hub-and-spoke-conversion)). The Helm chart reads no Go constant: its named template `ruralz.conversionWebhook` says whether the chart has the objects of the webhook, and `ruralz.multiRegion` whether it takes what a deployment of several Regions does, Planned (M4: Multi-region): relays, `controlStore.driver: postgres` and a second address of the Nodes. A test of its suite fails while either and the release differ.
- An item several tracks need carries the tag of the one that exits first, in the order of the table and of [Steps](../roadmap/02-steps.md).
- An item outside the tracks of its milestone names no track, and is served when the milestone exits, as the TypeScript PDK and `ruralz/v1beta1` were with M3.
- The change that adds a track to the list also removes its markers, from every source package, and its tags. When the milestone exits, `Release` names it and the list is empty again.
- schemagen rejects a slug the table lacks, a track of another milestone, and a track already in the list.
- The suites test a track on built binaries before it exits, with the test-only builds that serve the whole milestone in progress ([Preview builds](03-testing-and-quality-strategy.md#preview-builds)).

### Presence and defaults

A Go zero value cannot tell an absent field from an explicit `false` or `0`, so:

- `required` comes only from `+ruralz:required`, never from a missing `omitempty`.
- Every optional bool and number, and every optional field whose default is not the Go zero value, is a pointer, so an authored `overridable: false` decodes as set.
- Stage G (`internal/config/defaults`) applies the `default` values of the embedded schema of a resource's own apiVersion only to nil pointers and absent fields; the loader (`internal/config/loader`, stages A to E) writes no default, so an absent field stays absent until then.
- The `ruralz.canonical.v1` encoder is schema-driven, never relying on `encoding/json` `omitempty`: it writes materialized defaults and omits a field whose `x-ruralz-since` in the hub's schema is above 0 only when it equals its default ([canonical form](../architecture/02-configuration-model.md#canonical-form-and-revision)).
- A golden test proves that an explicit `overridable: false` survives canonicalization and changes the Revision.

A named string type with a `const` block becomes an `enum`; `Duration` and byte-size types get the syntax the Configuration model defines. The authoring view adds the `${VAR}` alternative to every substitutable non-string scalar and to every substitutable string constrained by an enum or a pattern. RZ-CFG-011 forbids substitution in keys, `apiVersion`, `kind`, `metadata.name` and `ref`, `secret` or `cel` fields; schemagen hard-codes the envelope fields and reads the markers for the rest.

The example uses only Configuration model fields; marker values are illustrative.

```go
// RouteSpec is the spec of a Route.
type RouteSpec struct {
    // Listeners names Gateway listeners; default all.
    // +ruralz:list=set
    Listeners []string `json:"listeners,omitempty"`

    // Policies attaches Route-scoped Policies in authored order.
    // +ruralz:list=orderedMap,key=name
    // +ruralz:impact=security
    Policies []PolicyRef `json:"policies,omitempty"`

    // Timeout is the whole-request deadline.
    Timeout *Duration `json:"timeout,omitempty"`
}

// PolicyRef names a Policy in the same rendered Bundle.
type PolicyRef struct {
    // +ruralz:required
    // +ruralz:ref=Policy
    Name string `json:"name"`
}

// PolicySpec (excerpt): a pointer keeps an explicit false.
type PolicySpec struct {
    // Overridable, when false on a Gateway Policy, forbids Route replace or exclude.
    // +ruralz:default=true
    // +ruralz:impact=security
    Overridable *bool `json:"overridable,omitempty"`
}
```

### Kubernetes definitions

From the rendered view of every apiVersion the release serves schemagen writes `deploy/crds/ruralz-crds.yaml`, one `CustomResourceDefinition` per kind with an entry per version, and `deploy/crds/control-only-checks.md`, the list of every check those definitions do not hold with its reason ([ADR-0016](../adr/0016-kubernetes-helm-and-crds.md)). Kubernetes takes only a structural schema ([source](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/#specifying-a-structural-schema)), so each construct of the view has one form there. A construct or keyword without a row here fails generation, so no check is lost in silence.

| Rendered view | `CustomResourceDefinition` |
|---|---|
| `$ref` | The definition, inlined. A keyword beside the `$ref` joins the definition's own: the narrower limit, both patterns, the text of the field. A definition that reaches itself fails generation |
| `additionalProperties: false` | Dropped, because the API server keeps no field the schema does not name |
| An object left open (`+ruralz:open` and raw JSON) | `x-kubernetes-preserve-unknown-fields: true`; today `Policy.spec.config` and `Plugin.spec.configSchema` |
| `anyOf` of an integer and a string (byte sizes, ports) | `x-kubernetes-int-or-string: true` with the constraints of both alternatives |
| `default` | Text at the end of the `description`: stage G materializes defaults for every source, so a stored object keeps what its author wrote |
| `x-ruralz-list` | `map` and `orderedMap` become the list type `map` with their key, so a server-side apply merges entries by key as an overlay does; every other list is `atomic`, a `set` too, whose check for a repeated value becomes a row of `control-only-checks.md` |
| An object without a required field, but for the `spec` of a kind | `x-kubernetes-map-type: atomic`, so what a server-side apply empties [stays as its author wrote it](../architecture/02-configuration-model.md#kubernetes-mapping) |
| An optional list with a key, an optional map, and a `spec` without a required field, outside what is replaced whole | `nullable: true`, because a server-side apply may leave `null` there. A required one that may be empty fails generation: the apply that empties it would drop it |
| Field combinations and `+ruralz:requiredIf` | One `x-kubernetes-validations` rule each, whose message has the words of `ruralz bundle validate` |
| `x-ruralz-validations` | `x-kubernetes-validations`, each field under the name Kubernetes gives it in a rule (`namespace` becomes `__namespace__`) |
| `x-ruralz-ref`, `x-ruralz-cel`, `x-ruralz-since`, `x-ruralz-since-values`, `x-ruralz-since-variables`, and a `config` schema chosen by `Policy.spec.type` | A row of `control-only-checks.md`, which names the level of `ruralz/v1alpha1`, the hub's, and leaves out what stands in a field of that level or a later one |
| `x-ruralz-impact`, `x-ruralz-secret` | Dropped: they drive diffs and rendering, and a secret field's own schema already takes only a `secretRef` |

The API server refuses a definition with a rule it estimates above 10,000,000 cost units over all the values the rule runs on, or with rules above 100,000,000 together in one version ([source](https://github.com/kubernetes/apiextensions-apiserver/blob/v0.37.4/pkg/apis/apiextensions/validation/validation.go)). schemagen bounds each rule from above by the terms of that estimate, with a list or map without a maximum holding whatever a 3 MiB request can. A rule over a limit becomes a row of `control-only-checks.md`, and so does one the API server cannot run or schemagen cannot bound: one that reads a variable other than `self` or content stored without a schema, compares whole lists or objects, builds a map, or calls a function other than `has`, `size`, `startsWith`, `endsWith`, `contains`, `matches` and the list macros.

The envelope of each definition follows ADR-0016: names, scope, category, the `status` subresource with its conditions, and printer columns, which show a kind's main field, then `Accepted`, `Programmed` and the age. With one version it says `conversion.strategy: None`. With several, it stores objects in the newest version that the release before serves too, `ruralz.io/v1beta1`; a deprecated version names in its `deprecationWarning` what RZ-CFG-025 does, the release that removes it and its successor; and the definition leaves `conversion` out, so that an apply keeps the webhook the leader of Ruralz Control names there. Strings that a YAML 1.1 reader such as `kubectl` would take for booleans (`yes`, `on`) are quoted. Each definition stays below the 262,144 bytes that a client-side `kubectl apply` can keep in its annotation ([source](https://github.com/kubernetes/apimachinery/blob/v0.38.0/pkg/api/validation/objectmeta.go)). The tests of schemagen hold the committed definitions and those of the whole milestone in progress, which they generate, to every rule of this section.

### Generator rules

- `schemagen` uses only the standard library (`reflect` for structure, `go/parser` and `go/doc` for comments and markers) and, for the CRDs, the YAML encoder of `internal/config/profile`. Adopting a third-party generator needs a catalog row first (foundation pack section 7).
- Output is deterministic: keys sorted, two-space indentation, LF line endings, a trailing newline, no timestamps. Regenerating on any OS yields identical bytes, and `TestCommittedSchemaIsCurrent`, for the files of every apiVersion, `TestCommittedCRDsAreCurrent` and `TestCommittedPlannedIsCurrent` fail on any diff from the committed files.
- A Go test in `internal/config/schemaview` meta-validates both files of every apiVersion against draft 2020-12 with `santhosh-tekuri/jsonschema/v6`. The example Bundle tests of the configuration conformance suite, in `test/conformance/config` ([Golden tests](03-testing-and-quality-strategy.md#golden-tests)), validate `examples/` through the configuration pipeline facade with `checks.Table()` and the CEL compiler, so every stage runs: every document of a Bundle or of the `control/` beside it against the authoring view, and every Bundle rendered without `--env` and for each Environment of that `control/` with no diagnostic, warnings included, but for those of what the release does not serve (RZ-CFG-040). A Bundle with a variable that has no default renders for its Environments alone. `examples/shop-bundle/` and `examples/control/` hold the Configuration model's [example Bundle](../architecture/02-configuration-model.md#complete-annotated-example-bundle), `examples/shop-rest-bundle/` its [REST example Bundle](../architecture/02-configuration-model.md#rest-example-bundle), and the other Bundles are those of [agent traffic](../architecture/06-ai-llm-gateway.md#mcp-and-a2a-example-bundles), of [model traffic](../architecture/06-ai-llm-gateway.md#model-comparison-example-bundle), of [a federated graph](../architecture/07-multi-protocol.md#graphql-example-bundle), of [transcoding](../architecture/07-multi-protocol.md#example-bundle) and, in `examples/multi-region/` with a `control/` of its own, of [a divided Quota](../architecture/11-scalability-and-distributed-state.md#divided-quota-example-bundle), each byte for byte, and the test fails when a file differs from its document or a configuration file is in none; it also checks that a Node serves the REST example Bundle, that one which serves the milestone in progress serves the others, and that the descriptor sets of the transcoding Bundle are those of the `.proto` files beside them.
- A Plugin `configSchema` is authored by the Plugin publisher and never generated.

## Commits and pull requests

### DCO sign-off

Ruralz uses the Developer Certificate of Origin, not a CLA ([ADR-0002](../adr/0002-apache-2-license-no-feature-gating.md)). Every commit MUST carry a `Signed-off-by:` trailer whose name and email match the commit author, which certifies DCO 1.1 ([source](https://developercertificate.org/)). `git commit -s` adds the trailer; `git rebase --signoff` repairs a branch. The PR pipeline's `ci` job (`make dco`) rejects a pull request with any non-merge commit of its own lacking a matching sign-off. Dependabot, the weekly update bot ([Update policy](01-tech-stack-and-libraries.md#update-policy)), cannot sign off, so the check skips commits it authors.

The DCO keeps contributor paperwork low ([source](https://helm.sh/blog/helm-dco/)) but is not what keeps Ruralz free: Apache-2.0 lets a redistributor ship later derivative works under other terms ([source](https://www.apache.org/licenses/LICENSE-2.0)), so that commitment comes from P1 and ADR-0002.

### Conventional Commits

Commit titles follow Conventional Commits: `<type>(<scope>): <subject>`, imperative mood, lower-case subject, no trailing period. No check enforces them, but the release reads them: the types and footers of the non-merge commits a merge brings to `main` decide whether it releases and which version, and the titles become the release notes ([Release pipeline](04-release-versioning-and-compatibility.md#release-pipeline)).

| Type | Use | Scope values |
|---|---|---|
| `feat` | New behavior | `gateway`, `control`, `cli`, `config`, `filter`, `plugin`, `ai`, `statestore`, `controlstream`, `console`, `sdk`, `api`, `deploy` |
| `fix` | Bug fix | Same as `feat` |
| `perf` | Performance improvement, no other behavior change | Same as `feat` |
| `refactor` | No behavior change | Same as `feat` |
| `test` | Tests only | `feat` scopes, `conformance` |
| `docs` | Documentation only | Document slug, for example `docs(data-plane)` |
| `build`, `ci` | Build system, CI workflows | `deps`, `deps-dev` for the toolchains of Ruralz Console and the TypeScript PDK, which do not ship, `tools`, `workflows` |
| `chore`, `revert` | Maintenance, reverts | Any |

A breaking change adds `!` after the scope and a `BREAKING CHANGE:` footer. A `Release-As: X.Y.Z` footer raises the next release to `X.Y.Z` when its commits make a lower version, as for `1.0.0` ([Release pipeline](04-release-versioning-and-compatibility.md#release-pipeline)). Footers also carry `Refs: OQ-<docslug>-<n>` or `Refs: ADR-NNNN` when a change implements a decision.

A change that breaks nothing but asks something of whoever upgrades, such as an order of steps, says so in an `Upgrade: <what to do, and when>` footer. The release notes list it among the upgrade notes without the scope of its commit, so its sentence names what it is about.

A change that deprecates a surface adds one footer per surface, `Deprecated: <surface>; removed in MAJOR.MINOR.0`, naming the surface as users meet it (a CLI flag, a Bundle field, an apiVersion, a metric) and the first release without it, at least two minor releases after the one that ships the commit, as [Release, versioning and compatibility](04-release-versioning-and-compatibility.md#migration-tooling) sets out; the release notes list these footers.

A change spanning several scopes omits the scope. A document slug is the file name of a Markdown document under `docs/`, lower-cased, without its extension and numeric prefix: `docs/architecture/03-data-plane.md` is `data-plane` and `docs/glossary.md` is `glossary`.

```text
fix(statestore): skip remaining calls once the request deadline expires

Later Policies now apply failureMode without waiting, as foundation pack
section 8.7 requires.

Signed-off-by: Jane Doe <jane@example.com>
```

### Pull request rules

| Rule | Detail |
|---|---|
| Merge method | Merge commits only: every commit of a pull request reaches `main` with its own Conventional Commits title, which the release reads, and its own `Signed-off-by:`; the merge commit's title is GitHub's merge message and its message the pull request title |
| Same-PR duties | Tests, regenerated files, documentation, and a catalog row for any new dependency |
| Size | SHOULD stay under 400 changed lines, excluding generated files (target) |
| Up to date | A pull request merges only when its branch is up to date with `main`, so the PR pipeline ran on the combined change |
| Target branch | Pull requests, Dependabot's included, target `main`, from which every release ships ([Release cadence and support windows](04-release-versioning-and-compatibility.md#release-cadence-and-support-windows)) |
| Approvals | None required, and nobody, admins included, bypasses the rules; the one required check is `pr`, the PR pipeline's last job ([CI stages](#ci-stages)) |

### Repository settings

An admin sets the repository's GitHub settings below in GitHub itself; no code in the repository reads or writes them.

| Area | Setting |
|---|---|
| Merging | Merge commits only, titled by GitHub's merge message with the pull request title as their message; squash and rebase merging off; head branches deleted after merge |
| `main` | One ruleset, `main`: required status check `pr` from GitHub Actions; branches up to date before merging; merge commits only; 0 approvals and no other review requirement; no bypass actors; deletion and force pushes blocked |
| `develop` | One ruleset, `develop`: deletion blocked, with no bypass actors, so `develop` outlives the merge of its pull requests into `main`, which deletes head branches |
| `v*` tags | One tag ruleset, `v* tag updates and deletion`, without bypass actors, so nobody, the release workflow included, moves or deletes a `v*` tag. Creation is not restricted, so that `release.yml` creates each release tag, an unsigned annotated tag, as GitHub Actions ([Release pipeline](04-release-versioning-and-compatibility.md#release-pipeline)) |
| `sdk/go/v*` tags | One tag ruleset, `sdk/go/v* tag updates and deletion`, with the rules of the `v*` one, whose pattern does not match these tags, since `*` matches no `/` ([source](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/creating-rulesets-for-a-repository)); the Go PDK has no GitHub Release that would keep its tag |
| Actions | Only actions pinned to a full commit SHA; a read-only default `GITHUB_TOKEN`; Actions cannot create or approve pull requests; fork pull-request workflows of every outside contributor wait for approval |
| Security | Private vulnerability reporting, which `SECURITY.md` names; Dependabot alerts and security updates; secret scanning with push protection |
| Releases | Immutable releases: a published release's assets and tag never change |
| No API | The public visibility and repository link of the packages `ghcr.io/ravindu-rev/ruralzd`, `ghcr.io/ravindu-rev/ruralz-control` and `ghcr.io/ravindu-rev/charts/ruralz`, set by hand after the first push of each ([Release runbook](04-release-versioning-and-compatibility.md#release-runbook)) |

The [Release runbook](04-release-versioning-and-compatibility.md#release-runbook) also holds the settings of the `ruralz-pdk` crate on crates.io, of the `@ruralz/pdk` package on npm and of the `Ruralz.Pdk` package on nuget.org.

## CI stages

`.github/workflows/pr.yml`, the PR pipeline, runs on every pull request to `main`, with no path filters, in three stages; each starts once the one before it passed. A job of its own, `console`, starts beside `unit` once `ci` passed and runs the [Ruralz Console toolchain](#ruralz-console-toolchain). Only it and `integration`, which builds the TypeScript PDK, need Node.js. Each job runs `make` targets a contributor runs locally. [Testing and quality strategy](03-testing-and-quality-strategy.md#pr-pipeline) owns what the tests cover.

| Job | What runs | Make targets |
|---|---|---|
| `ci` | golangci-lint with `.golangci.yml` and its formatters, on the module, on the Go PDK for the host and `wasip1`, and on the Go example Plugins for `wasip1`; `cargo fmt --check` and `cargo clippy` on the Rust workspaces for the host and each `wasm32` target, and `cargo fmt --check` on the TypeScript PDK's engine and on the filters of the [proxy-wasm corpus](03-testing-and-quality-strategy.md#conformance-suites); actionlint with the pinned shellcheck on the workflows; the [buf rules](#buf-rules) checks, the generated protobuf code included; `helm lint --strict` on the Helm chart with each values file of its tests; the [DCO sign-off](#dco-sign-off) of the pull request's own non-merge commits, Dependabot's aside; `go mod verify` and govulncheck on the module and the Go PDK; depgate over the binaries, over the modules the Go PDK links, over the crates the Rust PDK ships for any `wasm32` target, over what the engine of the TypeScript PDK holds and over what the C# PDK links into a Plugin, each PDK also against the legal files it commits; and `releasekit pdk-next`, which fails on a changed PDK without a new version ([Publishing the PDKs](04-release-versioning-and-compatibility.md#publishing-the-pdks)) | `make lint`, `make dco`, `make supply-chain` |
| `unit` | Two jobs of one matrix side by side, `unit (race)` and `unit (nocgo)`, which both must pass. Each runs the unit tests, the property tests, every fuzz target's seed corpus and the repository's own tests (repocheck, depgate, the generated files against their sources, the error codes against the documents), and then the Go PDK's tests: the first as `go test -race -shuffle=on ./...` with cgo and the `netgo,osusergo` tags; the second as `CGO_ENABLED=0 go test -cpu 2 -shuffle=on -cover ./...`, the shipped configuration on two processors, with the statement coverage of each package, and then the Rust PDK's `cargo test` too | `make test-race`, `make test-nocgo`; `make test` runs both |
| `integration` | Two jobs of one matrix side by side, which both must pass and take about the same time: `integration (suites)` tests the packages of `test/integration`, and `integration (packages)` all others, the conformance suites among them. Each first makes what its tests need. Both run `make filters`, which fetches the crates of the filters of the [proxy-wasm corpus](03-testing-and-quality-strategy.md#conformance-suites) and runs `cargo clippy` on them for each `wasm32` target. `integration (packages)` runs the [TypeScript PDK toolchain](#typescript-pdk-toolchain), with the Node.js, pnpm and WASI SDK it installs, and the [C# PDK toolchain](#c-pdk-toolchain), with its own .NET SDK, NuGet packages and WASI SDK; `integration (suites)` runs `make released`, which builds the programs of the newest release tag before the commit, on the controllable clock, for the [upgrade test](03-testing-and-quality-strategy.md#topology-suite), and leaves its Helm chart and CRDs beside them, so these jobs check out the history with its tags. Then comes `go test -race -shuffle=on -tags integration` on `ubuntu-24.04`, on the packages with a test file that the tag adds, since `unit (race)` has run the same tests of all others, with a local `redis-server`, `mosquitto_pub`, the runner's PostgreSQL 16, whose programs `RURALZ_TEST_POSTGRES_BIN` names, and the runner's Docker for the testcontainers cases, under `RURALZ_TEST_STATESTORE=process,container`, so the suites of the State Store and of the `postgres` Control Store run every kind of both flavors, the protocol suite its [Autobahn cases](03-testing-and-quality-strategy.md#autobahn-cases) and the suites of the [message brokers](03-testing-and-quality-strategy.md#message-brokers) their servers, and under `RURALZ_TEST_PDK_TOOLCHAINS=required`, so the Plugin ABI suite builds its guests with TinyGo, Rust, the TypeScript PDK and the C# PDK, and the proxy-wasm corpus its filters with Rust, or fails, and under `RURALZ_TEST_KUBERNETES=apiserver`, for which `make kubernetes` installs the pinned [API servers of Kubernetes](03-testing-and-quality-strategy.md#api-servers-of-kubernetes): the conformance suites, the State Store, CLI and Node integration tests, the [Ruralz Control suite](03-testing-and-quality-strategy.md#ruralz-control-suite) and the Helm chart's suite, which installs the chart on those API servers with the pinned Helm and runs its pods as processes in unprivileged user namespaces, and the release tooling's tests with the pinned Helm, npm and Scorecard | `make integration-suites`, `make integration-packages`; `make integration` runs both |
| `console` | The [Ruralz Console toolchain](#ruralz-console-toolchain) on Node.js 26 (the frozen pnpm install, the non-Go license gate over the npm packages Ruralz Console ships, `tsc --noEmit`, ESLint, the Prettier check, Vitest, the Vite build and the Go tests of `internal/console` over it) | `make console` |

A last job, `pr`, needs every other job and passes only when each of them passed. It is the one required status check ([Repository settings](#repository-settings)), so neither a failed job nor one skipped after a failure lets a pull request merge.

`.github/workflows/release.yml` runs on every push to `main`: when the commits since the previous release call for a release, it runs `pr.yml` again on the pushed commit through `workflow_call`, where only `ci` works when the tests passed on the same files in the run of the merged pull request, then releases that commit ([Release pipeline](04-release-versioning-and-compatibility.md#release-pipeline)). Every workflow runs its steps in bash with `pipefail`, so a step fails when any command of a pipe does. Before opening a pull request, run `make lint dco supply-chain test integration`, and for a change to `console/`, `internal/console` or the OpenAPI document also `make console`; `make integration` needs a local `redis-server`, the programs of PostgreSQL 15 or newer, Docker for the container kinds of the State Store and of PostgreSQL, the message brokers, the OCI registry and the Autobahn test suite, and Linux with unprivileged user namespaces or root for the Helm chart's process tests; `make lint`, `make test`, `make supply-chain`, `make integration`, `make generate` and the release targets need rustup, which installs the pinned Rust toolchain; `make console` and `make pdk-typescript`, which `make integration` runs, need nodejs.org and the npm registry, from which they install their Node.js, pnpm and packages; `make pdk-typescript` also needs github.com for the WASI SDK and crates.io for the crates of the engine; `make filters`, which `make integration` runs too, needs crates.io for the crates of the filters; `make pdk-dotnet`, which it runs as well, needs builds.dotnet.microsoft.com for the .NET SDK, api.nuget.org and pkgs.dev.azure.com for the NuGet packages and github.com for its WASI SDK, some 450 MB of downloads; and `make integration` with `RURALZ_TEST_KUBERNETES=apiserver` needs github.com for the API servers of Kubernetes, some 380 MB in `bin/`.

## Docs as code

Documentation lives in `docs/` and changes in the same pull requests as code: `README.md` and `glossary.md` at the root, then `vision/`, `architecture/`, `engineering/`, `operations/`, `features/`, `reference/`, `roadmap/`, `adr/` (MADR 4.0 plus `Confirmation` ([source](https://github.com/adr/madr/releases/tag/4.0.0)), indexed by the [ADR index](../adr/README.md)) and `_meta/` (the foundation pack and the style guide).

### Rules

- Documents state the current design only, with no history.
- An Open questions section holds only open questions; an answered question becomes body text and leaves the table.
- The [style guide](../_meta/style-guide.md) holds the writing rules; the [foundation pack](../_meta/foundation-pack.md) fixes canonical names, kinds, registries and shared system rules.
- Diagrams are Mermaid source, never images, so diffs stay readable.
- Every vendor or library claim cites its source inline as `([source](https://...))`.
- Every `RZ-<AREA>-<NNN>` code a document names MUST be registered in `internal/errcode`, and every registered code MUST appear in a document; `TestMatchesDocs`, which the `unit` job runs on every pull request, documentation-only ones included, fails otherwise.

## Open questions

None.
