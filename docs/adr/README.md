# Architecture Decision Records

This is the index of Ruralz architecture decision records (ADRs). Each ADR uses the MADR format described in the [style guide](../_meta/style-guide.md) and records one decision with its context, the options considered, the chosen option and how compliance is confirmed. An ADR's status is `proposed` or `accepted`, and an ADR is edited in place when its decision changes. The owning document is the document that states the decision in full and links the ADR.

The [documentation index](../README.md) lists every document and reading path.

| ID | Title | Status | Owning document |
|---|---|---|---|
| [ADR-0001](0001-implementation-language-go.md) | Implementation language: Go with CGO_ENABLED=0 static binaries | accepted | [Tech Stack and Libraries](../engineering/01-tech-stack-and-libraries.md) |
| [ADR-0002](0002-apache-2-license-no-feature-gating.md) | License: Apache-2.0 for all components, no feature gating, DCO and Revington trademark policy | accepted | [Vision and Positioning](../vision/01-vision-and-positioning.md) |
| [ADR-0003](0003-configuration-format.md) | Configuration format: YAML with JSON Schema, a Kubernetes-style resource model and a Ruralz parser | accepted | [Configuration Model](../architecture/02-configuration-model.md) |
| [ADR-0004](0004-wasm-runtime-wazero.md) | WASM runtime: wazero | accepted | [WASM Plugin System](../architecture/05-wasm-plugin-system.md) |
| [ADR-0005](0005-plugin-abi-v1.md) | Plugin ABI v1: capability-based with Extism-style conventions, proxy-wasm adapter Planned (M4: Traffic and Plugins) | accepted | [WASM Plugin System](../architecture/05-wasm-plugin-system.md) |
| [ADR-0006](0006-control-store-raft-boltdb.md) | Control Store: embedded hashicorp/raft with raft-boltdb/v2 on bbolt, Postgres optional | accepted | [Control Plane and GitOps](../architecture/04-control-plane-and-gitops.md) |
| [ADR-0007](0007-control-stream-protocol.md) | Control Stream: own gRPC snapshot and delta protocol with xDS-style ACK/NACK | accepted | [Control Plane and GitOps](../architecture/04-control-plane-and-gitops.md) |
| [ADR-0008](0008-rate-limiting-local-bucket-and-gcra.md) | Rate limiting: local token bucket plus GCRA in the State Store, fail-open by default | accepted | [Traffic Management and Resilience](../architecture/09-traffic-management-and-resilience.md) |
| [ADR-0009](0009-http-stack-net-http-quic-go.md) | HTTP stack: net/http and quic-go, no fasthttp | accepted | [Data Plane](../architecture/03-data-plane.md) |
| [ADR-0012](0012-graphql-engine-graphql-go-tools.md) | GraphQL engine: wundergraph/graphql-go-tools v2 | accepted | [Multi-Protocol Support](../architecture/07-multi-protocol.md) |
| [ADR-0013](0013-messaging-client-libraries.md) | Messaging clients: franz-go, nats.go JetStream and paho.golang, with Ruralz's own MQTT server | accepted | [Multi-Protocol Support](../architecture/07-multi-protocol.md) |
| [ADR-0014](0014-ai-api-surface.md) | AI API surface: OpenAI-compatible facade plus native passthrough, provider usage authoritative | accepted | [AI/LLM Gateway](../architecture/06-ai-llm-gateway.md) |
| [ADR-0015](0015-zero-downtime-upgrades-so-reuseport.md) | Zero-downtime upgrades: SO_REUSEPORT, drain and readiness gating, no socket passing | accepted | [Zero-Downtime Upgrades and Hot Reload](../operations/02-zero-downtime-upgrades-and-hot-reload.md) |
| [ADR-0016](0016-kubernetes-helm-and-crds.md) | Kubernetes packaging: Helm chart and CRDs mirroring kinds, Gateway API deferred | accepted | [Deployment Topologies](../operations/01-deployment-topologies.md) |
| [ADR-0017](0017-artifact-signing.md) | Artifact signing: Revisions and Plugins signed, verified by Nodes by default | accepted | [Security and Identity](../architecture/08-security-and-identity.md) |
| [ADR-0018](0018-telemetry-opentelemetry-prometheus-exporter.md) | Telemetry: OpenTelemetry-first with an slog bridge and the OpenTelemetry Prometheus exporter | accepted | [Observability](../architecture/10-observability.md) |
| [ADR-0019](0019-expressions-authorization-comprehension-stop.md) | Expressions and authorization: CEL inline under its cost limit, OPA and Cedar engines, no Lua | accepted | [Security and Identity](../architecture/08-security-and-identity.md) |
| [ADR-0020](0020-per-message-routing.md) | Per-message routing: a message of a broker or a device is a request of its own | accepted | [Multi-Protocol Support](../architecture/07-multi-protocol.md) |
