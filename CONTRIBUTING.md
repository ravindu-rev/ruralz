# Contributing to Ruralz

Ruralz is Apache-2.0 with no feature gating: every contribution lands in the one public build ([ADR-0002](docs/adr/0002-apache-2-license-no-feature-gating.md)). The design lives in [docs/](docs/README.md); start with the Contributor reading path there. [Repository layout and conventions](docs/engineering/02-repository-layout-and-conventions.md) is the authoritative source for everything below.

## Sign off every commit (DCO)

Ruralz uses the [Developer Certificate of Origin 1.1](https://developercertificate.org/), not a CLA. Every commit carries a `Signed-off-by:` trailer whose name and email match the commit author:

```sh
git commit -s                  # adds the trailer
git rebase --signoff main      # repairs a branch
```

`make dco` checks every non-merge commit of a range, by default the commits of your branch that `origin/main` lacks; the PR pipeline runs it on every pull request. Dependabot commits are exempt because Dependabot cannot sign off.

## Commit titles

Pull requests merge with a merge commit, so every commit reaches `main` with its own title and sign-off, and merge only when the branch is up to date with `main` and the required `pr` check passes. Every commit title follows Conventional Commits: `<type>(<scope>): <subject>`, imperative mood, a lower-case first word, no trailing period. No check enforces the titles, but the release reads them: a merge to `main` releases a new version when its commits hold a breaking change, a `feat`, a `fix` or a `perf`, and their titles become the release notes ([Release pipeline](docs/engineering/04-release-versioning-and-compatibility.md#release-pipeline)). Add `!` after the scope and a `BREAKING CHANGE:` footer for a breaking change; `Refs: OQ-<docslug>-<n>` or `Refs: ADR-NNNN` footers link decisions. Announce each deprecated surface with a `Deprecated: <surface>; removed in MAJOR.MINOR.0` footer, at least two minor releases after the release that ships it ([Conventional Commits](docs/engineering/02-repository-layout-and-conventions.md#conventional-commits)).

| Type | Scopes |
|---|---|
| `feat`, `fix`, `perf`, `refactor` | `gateway`, `control`, `cli`, `config`, `filter`, `plugin`, `ai`, `statestore`, `controlstream`, `console`, `sdk`, `api`, `deploy` |
| `test` | The scopes above, `conformance` |
| `docs` | A document slug: the file name under `docs/` without its numeric prefix and extension, such as `docs(data-plane)` |
| `build`, `ci` | `deps`, `deps-dev`, `tools`, `workflows` |
| `chore`, `revert` | Any |

## Build and check locally

Go comes from the `go.mod` `toolchain` line: with the default `GOTOOLCHAIN=auto`, any Go 1.21 or newer downloads it. The Makefile needs bash, git and curl. The Node.js and pnpm of Ruralz Console and the TypeScript PDK, the C compiler of that PDK's engine, and the .NET SDK, NuGet packages and WASI SDK of the C# PDK are among the tools it installs, so no target needs a Node.js or a .NET SDK of your own.

```sh
make help                                       # list targets
make tools                                      # pinned golangci-lint, govulncheck, actionlint, shellcheck, buf, its protoc plugins, promtool, TinyGo, Node.js, pnpm, the WASI SDK and Helm into bin/
make lint dco supply-chain test integration     # what the PR pipeline runs
make console                                    # and, for a change to Ruralz Console or the REST API
```

| Target | PR pipeline job | What it runs |
|---|---|---|
| `make lint` | `ci` | golangci-lint with `.golangci.yml`, gofumpt and goimports, actionlint on the workflows, and the buf rules checks: `buf format`, `buf lint`, `buf breaking` against `BREAKING_MAIN` (default `origin/main`) and the newest release tags, and the committed protobuf code against `buf generate`; and `helm lint --strict` on the chart (`deploy/helm`) with each values file of its tests |
| `make dco` | `ci` | The DCO check of every non-merge commit of `DCO_RANGE` (default `origin/main..HEAD`) |
| `make supply-chain` | `ci` | `go mod verify`, govulncheck, and `depgate`: license gate G2, crypto denylist G3, the Raft, pgx, jwx, AWS SDK and MaxMind DB reader denylists of the binaries that must not link them, no test support in a binary, and advisory version floors |
| `make test` | `unit`, a job for each half | `make test-race`, the tests as `go test -race -shuffle=on` with cgo, then `make test-nocgo`, the tests again with `CGO_ENABLED=0`, including the property tests, the fuzz seed corpora and `./test/conformance/config` |
| `make pdk-typescript` | `integration` | The TypeScript PDK in `sdk/typescript/`: the frozen pnpm install, the Prettier check, clippy and the build of its engine, `tsc` and its tests on Node.js |
| `make pdk-dotnet` | `integration` | The C# PDK in `sdk/dotnet/`: the check of its white space, the build of its library and source generator, its tests, its NuGet package and, but for macOS, where the compiler does not run, a Plugin built from that package; its first run downloads some 450 MB of tools into `bin/` |
| `make filters` | `integration` | The filters of the proxy-wasm corpus in `test/conformance/plugin/proxywasm/`: their crates from crates.io, as the `Cargo.lock` pins them, and clippy for each WebAssembly target |
| `make dotnet-compiler-copy` | None: an owner | The packages of the C# PDK's compiler with their checksums, sources and licenses into `dist/dotnet-compiler/`, for the release that keeps a copy of them; it uploads nothing |
| `make integration` | `integration`, a job for each half | `make pdk-typescript`, `make pdk-dotnet`, `make filters` and `make released`, which builds the programs of the previous release from its Git tag, then the tests of every package with some behind the tag `integration`: `make integration-suites`, those of `test/integration`, which are the Node, Ruralz Control, State Store and topology suites and the Helm chart's, then `make integration-packages`, the conformance suites and the tests of all other packages, with promtool's alert rule tests; needs a local `redis-server`, the programs of PostgreSQL 15 or newer, Docker for the container kinds of the State Store and of PostgreSQL, the message brokers, the OCI registry and the Autobahn test suite, and Linux with unprivileged user namespaces or root for the chart's pods |
| `make console` | `console` | Ruralz Console in `console/`: the frozen pnpm install, the licenses of the npm packages it ships, `tsc`, ESLint, the Prettier check, Vitest, the Vite build into `internal/console/dist/` and the tests of its Go handler; `make build` then embeds that build, and `make clean` puts the committed placeholder page back |
| `make generate` | None | `go generate ./...`, the copy of `deploy/grafana` into the Helm chart (`deploy/helm/files/grafana`) and `buf generate`, then fails if the generated JSON Schema, served-feature table, alert rules, Grafana dashboards (`deploy/grafana`), the chart's copy of them, Ruralz Console's REST types (`console/src/api/schema.gen.ts`) or protobuf code (`internal/gen/proto`) differ from the index |
| `make build` | None | Every binary, `ruralz-control-kube` included, for linux/amd64 and linux/arm64, the CLI also for darwin and windows, with `CGO_ENABLED=0`, `-trimpath` and `-s -w` into `dist/` |
| `make release-dry-run`, `make release` | None: the release | Release packaging (archives, images, the Helm chart, the OpenSSF Scorecard and the Plugin PDKs) without signing, then with keyless signing; `RELEASE_PART=image`, `chart`, `scorecard`, `package` or `pdk` runs one part |

## Code conventions

- New Go code starts in `internal/`; `cmd/<binary>/main.go` holds wiring only. `pkg/` and `api/schema` import only the standard library and `pkg/`.
- Every hand-written Go, proto, TypeScript and C# file starts with `Copyright <creation year> <copyright holder>` (Revington for Revington's work) and `SPDX-License-Identifier: Apache-2.0`; a proto file carries them as the trailing comment of its `syntax` statement, so its generated Go code starts with the `Code generated` line.
- The protos under `api/proto/` generate the Go code under `internal/gen/proto/`: change a proto, run `make generate`, and commit both.
- Client-facing errors carry an `RZ-<AREA>-<NNN>` code registered in `internal/errcode`.
- `console/src/api/schema.gen.ts` is generated from `api/openapi/ruralz-control-v1.yaml`: change the document, run `make generate`, and commit both.
- The JSON Schema under `api/schema/` is generated from the Go types of each configuration apiVersion, `pkg/config/v1alpha1` and `pkg/config/v1beta1`: change the types and their `+ruralz:` markers in both packages alike, run `make generate`, and commit them with the schema.
- No `init()`, no mutable package-level variables, no `import "C"`, and no `fmt.Print*` outside `internal/cli`.
- A new dependency needs a row in the [Tech stack catalog](docs/engineering/01-tech-stack-and-libraries.md) in the same pull request, and a Go one an entry in the depguard allow list of `.golangci.yml`.

## Pull requests

- A pull request brings its tests, regenerated files and documentation with it.
- The one required check is `pr`, the last job of the PR pipeline, which passes once its `ci`, `unit` and `integration` jobs passed.
- A design change updates the owning document in `docs/` in the same pull request.

## Reporting security issues

Never report a vulnerability in a public issue; follow [SECURITY.md](SECURITY.md).
