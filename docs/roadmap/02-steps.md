# Steps

The work left in the current milestone, M3 AI gateway + gRPC/GraphQL/WS/SSE + HTTP/3, in build order: a row depends only on rows above it. The rows follow the milestone's tracks, each ending with its exit checks, and work that another track builds on comes first. Take the first row and delete it when its work and tests are done and the gates pass. The linked document defines what each row builds, and an Open question that blocks a row is answered before the row starts; the [Roadmap and milestones](01-roadmap-and-milestones.md) holds the milestone's scope and exit criteria.

| Step | Paths | Design |
|---|---|---|
| GraphQL federation: `graphql.supergraph` and `graphql.subgraphs`, planning in all three binaries, complexity limits | `pkg/config/v1alpha1/`, `internal/config/`, `internal/gateway/`, `test/conformance/protocol/` | [Multi-protocol](../architecture/07-multi-protocol.md), [ADR-0012](../adr/0012-graphql-engine-graphql-go-tools.md), [Tech stack](../engineering/01-tech-stack-and-libraries.md) |
| GraphQL subscriptions over WebSocket and Server-Sent Events, toward the Upstream too (`graphql.subscriptions`), each operation of a session admitted like a request | `pkg/config/v1alpha1/`, `internal/config/`, `internal/gateway/`, `internal/filter/validation/graphql/`, `test/conformance/protocol/` | [Multi-protocol](../architecture/07-multi-protocol.md), [ADR-0012](../adr/0012-graphql-engine-graphql-go-tools.md) |
| Mirrors of the unary calls to `grpc` Upstreams and of the requests to `graphql` ones, those that transcoding makes included | `internal/gateway/`, `test/conformance/protocol/` | [Traffic management and resilience](../architecture/09-traffic-management-and-resilience.md#mirroring) |
| Exit checks of the gRPC and GraphQL track: protocol conformance and its Planned (M3: gRPC and GraphQL) Feature Catalog rows | `test/`, `docs/` | [Roadmap and milestones](01-roadmap-and-milestones.md) |
| Exit checks of the WebSocket and SSE track: protocol conformance and its Planned (M3: WebSocket and SSE) Feature Catalog rows | `test/`, `docs/` | [Roadmap and milestones](01-roadmap-and-milestones.md) |
| Exit checks of the HTTP/3 track and of M3: protocol conformance, every Planned (M3) Feature Catalog row, SM-14 | `test/`, `docs/` | [Roadmap and milestones](01-roadmap-and-milestones.md) |
