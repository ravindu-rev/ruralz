# Ruralz

Ruralz is an open-source API gateway written in Go where every feature, including the control plane and console, is free (Apache-2.0, no feature gating). The `0.6` releases carry milestones M0 to M3 and the first part of milestone M4 ([Status](#status)).

## What is Ruralz

Ruralz has two runtime components and one CLI:

| Component | Binary | Role |
|---|---|---|
| **Ruralz Gateway** | `ruralzd` | The stateless data plane. Each running process is a Node that terminates client protocols, matches requests to Routes, runs an ordered Filter Chain of built-in Filters and sandboxed WASM Plugins, and forwards to Upstreams, including LLM providers, with load balancing, retries and circuit breaking. |
| **Ruralz Control** | `ruralz-control` | The optional control plane. It builds Revisions from Git, delivers Rollouts to Clusters over the mTLS Control Stream that each Node dials, and hosts the **Ruralz Console** with RBAC, audit log and Drift detection. |
| `ruralz` CLI | `ruralz` | Validates, renders, diffs and builds Bundles, drives Rollouts, and builds, tests and publishes Plugins. |

Shared runtime state (Rate Limits, Quotas, Token Budgets, caches) lives in an external State Store: `redis` for Redis, Valkey or Dragonfly, or `memory` for a single Node. Nodes keep serving their active Revision while Ruralz Control is unavailable, and file mode runs them without Ruralz Control at all. Configuration is YAML (JSON accepted) in a Kubernetes-style resource model validated by a published JSON Schema ([ADR-0003](docs/adr/0003-configuration-format.md)).

*Figure 1: system context; solid arrows are on the request path, dashed arrows carry configuration.*

```mermaid
flowchart LR
    clients["API clients and AI agents"]
    ops["Operators and CI"]
    git["Git repository"]
    gw["Ruralz Gateway (ruralzd) Nodes"]
    ctl["Ruralz Control (ruralz-control) with Ruralz Console"]
    ss["State Store"]
    up["Upstreams"]
    llm["LLM providers (AIProvider)"]
    clients -->|"HTTP, gRPC, GraphQL, WebSocket, SSE"| gw
    gw --> up
    gw --> llm
    gw -->|"stateful Policies only"| ss
    gw -.->|"Control Stream, Node dials 8091"| ctl
    ctl -.->|"read Bundles"| git
    ops -.->|"commits"| git
    ops -.->|"REST API and Ruralz Console"| ctl
```

The [System overview](docs/architecture/01-system-overview.md) owns the full component map, request lifecycle and trust boundaries.

## Why Ruralz

Ruralz is built on four commitments:

- **Every feature is free.** Every feature, including Ruralz Control and Ruralz Console, is Apache-2.0. Authentication, stateful Rate Limits, the AI/LLM gateway, every protocol, the control plane, RBAC, audit log and Ruralz Console SSO are all in the same public build or planned for it.
- **There is no feature gating.** No license keys, no license files, no entitlement checks and no "enterprise" build. The FIPS build has the same features and license as the default build, and nothing is limited by Node count.
- **Revenue never buys features.** Revington earns revenue only from Ruralz Cloud (a managed control plane, not yet launched) and commercial support; neither delivers a private feature, and support work lands upstream under Apache-2.0.
- **Every capability is tracked.** The [Feature Catalog](docs/features/01-feature-catalog.md) lists every Ruralz capability with its release or milestone, or `Not planned` with a reason.

## Four differentiators

The four differentiators are (1) **WASM plugin system**, (2) **AI/LLM gateway**, (3) **built-in control plane + GitOps**, (4) **multi-protocol native**.

| # | Differentiator | What it covers | Release or milestone | Design |
|---|---|---|---|---|
| 1 | WASM plugin system | Sandboxed Plugins on Plugin ABI v1 with deny-by-default Capabilities, pulled from OCI by digest and signed, in any Phase | `0.2.0`; `onChunk` with the streaming protocols `0.3.0`; proxy-wasm adapter `0.6.0` | [WASM plugin system](docs/architecture/05-wasm-plugin-system.md) |
| 2 | AI/LLM gateway | `AIProvider` and `AIModel`, an OpenAI-compatible facade plus native passthrough, Token Budgets and Semantic Cache | `0.3.0` | [AI/LLM gateway](docs/architecture/06-ai-llm-gateway.md) |
| 3 | built-in control plane + GitOps | Ruralz Control builds and signs Revisions from Git and runs canary Rollouts with automatic rollback; Ruralz Console, RBAC, audit log, Drift detection | `0.2.0`; Ruralz Console SSO and SAML Planned (M5) | [Control plane and GitOps](docs/architecture/04-control-plane-and-gitops.md) |
| 4 | multi-protocol native | HTTP/1.1 to HTTP/3, gRPC, GraphQL federation, WebSocket, SSE, Kafka, NATS and MQTT | HTTP/1.1 and HTTP/2 `0.1.0`; SSE `0.3.0`; gRPC and GraphQL `0.4.0`; WebSocket `0.4.0`; HTTP/3 `0.5.0`; publishing to Kafka, NATS and MQTT `0.6.0`; topic ingress and MQTT listeners Planned (M4: Event ingress) | [Multi-protocol](docs/architecture/07-multi-protocol.md) |

[Vision and positioning](docs/vision/01-vision-and-positioning.md) defines the differentiators and the principles `P1` to `P10`.

## Status

The `0.6` releases, on the [releases page](https://github.com/ravindu-rev/ruralz/releases), ship the tracks Event publishing, and Traffic and Plugins, of milestone M4 Event protocols + multi-region: publishing to Kafka, NATS JetStream and MQTT brokers; request hedging, with a budget and a backoff for retries, the experimental C# PDK, and an adapter for proxy-wasm filters. They also serve the Responses API on the OpenAI-compatible façade and Amazon Bedrock's InvokeModel for Claude models, and limit what one client holds on the ports for operators and Nodes. They build on HTTP/3 toward clients and Upstreams, the TypeScript PDK and the configuration version `ruralz/v1beta1`, which `0.5.0` shipped; on gRPC, gRPC-Web and Connect with HTTP/JSON transcoding, GraphQL with federation and subscriptions, and WebSocket sessions, direct and multiplexed, which `0.4.0` shipped; on the AI/LLM gateway with native passthrough and an OpenAI-compatible façade, Token Budgets, Semantic Cache, guardrails and MCP, and on Server-Sent Events, which `0.3.0` shipped; on M2 WASM + Control/GitOps, which `0.2.0` shipped: the WASM plugin system with its Go and Rust PDKs, Ruralz Control with Ruralz Console, Kubernetes packaging, and the Bundle tooling commands of the `ruralz` CLI; and on M1 Core gateway, which `0.1.0` shipped: the file-mode Ruralz Gateway with core Policies and Hot Reload. What is left of M4 is Event ingress, Multi-region and the end of `ruralz/v1alpha1`.

Every merge to `main` releases what its Conventional Commits titles call for ([Release pipeline](docs/engineering/04-release-versioning-and-compatibility.md#release-pipeline)). A capability not yet released carries a `Planned (Mx)` tag naming the milestone that delivers it, even when its design is complete; a released capability carries none. Milestones have an order but no dates.

| Milestone | Scope |
|---|---|
| M0 Foundations | Repository, CI gates, license and governance, configuration contracts |
| M1 Core gateway | File-mode Ruralz Gateway with core Policies, Hot Reload and release `0.1.0` |
| M2 WASM + Control/GitOps | Differentiators (1) and (3), Kubernetes packaging, Bundle tooling commands and release `0.2.0` |
| M3 AI gateway + gRPC/GraphQL/WS/SSE + HTTP/3 | Differentiator (2) and most of (4), in the releases from `0.3.0` to `0.5.0` |
| M4 Event protocols + multi-region | Kafka, NATS and MQTT, Cells across Regions |
| M5 Enterprise hardening | SSO/SAML for Ruralz Console, FIPS build, monetization hooks |

The [Roadmap and milestones](docs/roadmap/01-roadmap-and-milestones.md) holds the scope and exit criteria of each milestone not yet exited, [Steps](docs/roadmap/02-steps.md) the work left in the current one, and the [Feature Catalog](docs/features/01-feature-catalog.md) maps every capability to its release or milestone.

## Install

Each release, from `0.2.0` on, publishes these artifacts ([Release artifacts](docs/engineering/04-release-versioning-and-compatibility.md#release-artifacts)). The [releases page](https://github.com/ravindu-rev/ruralz/releases) holds its files, with release notes that list every verification command:

| Artifact | Name | Platforms |
|---|---|---|
| Ruralz Gateway | `ruralzd_<version>_<os>_<arch>.tar.gz`; the linux archives add its files of `deploy/systemd/` | linux/amd64, linux/arm64; darwin/arm64 and darwin/amd64 for development only |
| Ruralz Control with Ruralz Console | `ruralz-control_<version>_<os>_<arch>.tar.gz`; the linux archives add its files of `deploy/systemd/` | linux/amd64, linux/arm64; darwin/arm64 and darwin/amd64 for development only |
| CLI | `ruralz_<version>_<os>_<arch>.tar.gz`, `.zip` on Windows | linux/amd64, linux/arm64, darwin/arm64, darwin/amd64, windows/amd64 |
| Container images | `ghcr.io/ravindu-rev/ruralzd` and `ghcr.io/ravindu-rev/ruralz-control`, tagged `X.Y.Z` and `X.Y`; no `latest` | linux/amd64, linux/arm64 |
| Helm chart | `oci://ghcr.io/ravindu-rev/charts/ruralz`, tagged `X.Y.Z`; the releases page also holds its archive, `ruralz-<version>.tgz` | Kubernetes |
| CRDs | `ruralz-crds.yaml`, which the chart does not hold | Kubernetes |
| Schemas and API description | `ruralz-<apiVersion>-authoring.schema.json` and `ruralz-<apiVersion>-rendered.schema.json` for each apiVersion the release serves, such as `ruralz-v1beta1-authoring.schema.json`; `ruralz-control-v1.openapi.yaml`, the OpenAPI 3.1 description of `/api/v1/` | All |
| Plugin PDKs | The Go module `github.com/ravindu-rev/ruralz/sdk/go`, the Rust crate `ruralz-pdk`, the npm package `@ruralz/pdk` and the experimental NuGet package `Ruralz.Pdk`, on their own versions, which the release notes name and `ruralz plugin init` pins | All |
| Checksums | `SHA256SUMS` over every other file of the release, signed in `SHA256SUMS.sigstore.json` | All |

The archive of a binary holds that binary, `LICENSE`, `NOTICE`, this `README.md` and its own `THIRD_PARTY_LICENSES`. `SHA256SUMS`, each image and the Helm chart are signed keylessly with Sigstore by the reusable workflow `release-build.yml` of the release run on `main`.

To install an archive, download it with `SHA256SUMS` and `SHA256SUMS.sigstore.json`, check the signature of `SHA256SUMS` with cosign 3.1.3 or newer on 3.x, then check the archive against `SHA256SUMS` and unpack it. cosign 2.6.5 or newer on 2.x also works with `--new-bundle-format` added; older versions have a verification bypass, GHSA-fx35-mq7g-6g98 ([source](https://github.com/sigstore/cosign/releases)).

```bash
version=X.Y.Z  # the release, without its v
cosign verify-blob SHA256SUMS --bundle SHA256SUMS.sigstore.json \
  --certificate-identity "https://github.com/ravindu-rev/ruralz/.github/workflows/release-build.yml@refs/heads/main" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --ignore-missing -c SHA256SUMS
tar -xzf "ruralzd_${version}_linux_amd64.tar.gz"
```

On macOS, check the files with `shasum -a 256 --ignore-missing -c SHA256SUMS`. A browser download carries a quarantine flag, which stops the unnotarized binary; after the checks, `xattr -d com.apple.quarantine ruralzd` (or `ruralz-control` or `ruralz`) clears it, and a `curl` download never carries it. The release notes add the provenance and SBOM checks with `gh attestation verify`.

Deployments SHOULD pin each image and the Helm chart by digest, which the release notes and `release-manifest.json` name. Check the signature, then pull by that digest:

```bash
image=ghcr.io/ravindu-rev/ruralzd@sha256:<digest>
cosign verify "$image" \
  --certificate-identity "https://github.com/ravindu-rev/ruralz/.github/workflows/release-build.yml@refs/heads/main" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
docker pull "$image"
```

The same `cosign verify` checks `ghcr.io/ravindu-rev/ruralz-control` and the chart, `ghcr.io/ravindu-rev/charts/ruralz`, each by its own digest.

Each image runs as user and group 65532 and needs no more than a read-only root filesystem, no capabilities and no new privileges, with `/var/lib/ruralz` on a volume ([Packaging and audit](docs/engineering/04-release-versioning-and-compatibility.md#packaging-and-audit)). The `ruralzd` image exposes ports 8080, 8443 and 9901 and needs a stop grace period above the 30 s Drain exit bound (target). The `ruralz-control` image exposes ports 8090, 8091, 8092 and 9902 and also holds the `ruralz` CLI.

The Helm chart deploys both on Kubernetes; [Operating a release](docs/operations/01-deployment-topologies.md#operating-a-release) gives the steps around `helm install`. [Deployment topologies](docs/operations/01-deployment-topologies.md) covers running Nodes and Ruralz Control, under systemd too.

## Documentation map

Start at the [documentation index](docs/README.md), which gives reading paths for evaluators, contributors, operators, Plugin authors and AI platform engineers.

| If you want to | Read |
|---|---|
| Judge fit and positioning | [Vision and positioning](docs/vision/01-vision-and-positioning.md), [Feature Catalog](docs/features/01-feature-catalog.md) |
| Understand the architecture | [System overview](docs/architecture/01-system-overview.md), [Configuration model](docs/architecture/02-configuration-model.md), [Data plane](docs/architecture/03-data-plane.md) |
| Plan a deployment | [Deployment topologies](docs/operations/01-deployment-topologies.md), [Scalability and distributed state](docs/architecture/11-scalability-and-distributed-state.md) |
| Contribute | [Repository layout and conventions](docs/engineering/02-repository-layout-and-conventions.md), [Tech stack and libraries](docs/engineering/01-tech-stack-and-libraries.md), [Testing and quality strategy](docs/engineering/03-testing-and-quality-strategy.md) |
| Look up commands, APIs and terms | [CLI and API surface](docs/reference/01-cli-and-api-surface.md), [Glossary](docs/glossary.md) |
| See what ships when | [Roadmap and milestones](docs/roadmap/01-roadmap-and-milestones.md), [Steps](docs/roadmap/02-steps.md) |
| Read the decisions | [Architecture Decision Records](docs/adr/README.md) |

## License and governance

- **License.** Every component is Apache-2.0: `ruralzd`, `ruralz-control`, Ruralz Console, the `ruralz` CLI, SDKs, the Helm chart and the documentation. See [LICENSE](LICENSE) and [NOTICE](NOTICE). There is no feature gating and no separate "enterprise" build ([ADR-0002](docs/adr/0002-apache-2-license-no-feature-gating.md)).
- **Copyright.** Copyright 2026 Revington ([revington.co](https://revington.co)).
- **Trademark policy.** "Ruralz" is a trademark of Revington (revington.co), and Apache-2.0 grants no trademark rights. The [trademark policy](TRADEMARKS.md), modeled on ASF nominative use, lets anyone name Ruralz truthfully, redistribute unmodified copies and say "based on Ruralz" or "compatible with Ruralz" when it is true; a modified build takes its own name.
- **Repository.** The monorepo [github.com/ravindu-rev/ruralz](https://github.com/ravindu-rev/ruralz) is owned by the GitHub account `ravindu-rev`.
- **Contributions.** Every commit carries a DCO 1.1 `Signed-off-by:` line matching its author; there is no CLA. The PR pipeline checks it on every pull request; see [DCO sign-off](docs/engineering/02-repository-layout-and-conventions.md#dco-sign-off).
- **Adopters.** [ADOPTERS.md](ADOPTERS.md) lists who runs Ruralz in production and says so in public. Add yourself with a pull request.
- **Stewardship.** Future releases stay Apache-2.0 because of principle P1 and ADR-0002; a structural safeguard such as a pledge or foundation stewardship is OQ-vision-and-positioning-9.
