# Steps

The work left in the current milestone, M2 WASM + Control/GitOps, in build order: a row depends only on rows above it. Take the first row and delete it when its work and tests are done and the gates pass. The linked document defines what each row builds, and an Open question that blocks a row is answered before the row starts; the [Roadmap and milestones](01-roadmap-and-milestones.md) holds the milestone's scope and exit criteria.

| Step | Paths | Design |
|---|---|---|
| Control Stream: `Enroll`, `Stream`, Snapshots and per-resource Deltas, `Signed` objects, ACK and NACK, `ErrorDetail` errors, flow control, heartbeat with per-`rolloutId` counters, reconnect, peer layer, the Plugin pull relay on 8091 through the `registries[]` allowlist; the protos' remaining typed fields; decoding fuzz targets and container-free integration tests | `internal/controlstream/`, `internal/control/`, `internal/gateway/`, `api/proto/ruralz/control/v1/` | [ADR-0007](../adr/0007-control-stream-protocol.md), [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md) |
| Signed revocation feed, and file mode's `RURALZ_REVOCATION_FILE` | `internal/control/`, `internal/gateway/` | [Security and identity](../architecture/08-security-and-identity.md) |
| Ruralz Console, with `make console` and the `console` PR pipeline job | `console/`, `internal/console/`, `Makefile`, `.github/workflows/` | [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md), [Repository layout](../engineering/02-repository-layout-and-conventions.md) |
| Kubernetes: the Revision builds and the definitions of CRD sources | `internal/control/` | [ADR-0016](../adr/0016-kubernetes-helm-and-crds.md), [Deployment topologies](../operations/01-deployment-topologies.md) |
| Topologies T3, T5 in Control mode, T6, T7, T8 and T10; the M2 degraded states and metrics | `deploy/`, `internal/gateway/`, `internal/telemetry/` | [Deployment topologies](../operations/01-deployment-topologies.md), [Observability](../architecture/10-observability.md) |
| Required properties of M2: Rollout, Last-Known-Good in Control mode | `test/property/` | [Testing and quality strategy](../engineering/03-testing-and-quality-strategy.md) |
| M2 exit checks: the SM-8 OpenAPI import corpus, the Plugin ABI conformance suite on both PDKs, every Planned (M2) Feature Catalog row; the OpenSSF Scorecard measured and published | `test/`, `docs/` | [Roadmap and milestones](01-roadmap-and-milestones.md) |
