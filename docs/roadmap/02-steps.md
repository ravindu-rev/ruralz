# Steps

The work left in the current milestone, M4 Event protocols + multi-region, in build order: a row depends only on rows above it. Take the first row and delete it when its work and tests are done and the gates pass. The linked document defines what each row builds, and an Open question that blocks a row is answered before the row starts; the [Roadmap and milestones](01-roadmap-and-milestones.md) holds the milestone's scope and exit criteria.

| Step | Paths | Design |
|---|---|---|
| Cells across Regions: topology T9 with its multi-region game day and runbooks, and the regional, divided and home Region Quota patterns | `deploy/helm/`, `internal/config/`, `test/integration/` | [Scalability and distributed state](../architecture/11-scalability-and-distributed-state.md), [Deployment topologies](../operations/01-deployment-topologies.md), [High availability and disaster recovery](../operations/04-high-availability-and-disaster-recovery.md) |
| The end of `ruralz/v1alpha1` and `ruralz.io/v1alpha1` with release `0.8.0`: `ruralz/v1beta1` becomes the hub version, and after the finalize Ruralz Control writes the stored objects back in the storage version and takes the old one out of `status.storedVersions` | `pkg/config/`, `internal/config/convert/`, `internal/control/`, `internal/tool/schemagen/`, `deploy/helm/` | [Release](../engineering/04-release-versioning-and-compatibility.md), [Configuration model](../architecture/02-configuration-model.md), [ADR-0016](../adr/0016-kubernetes-helm-and-crds.md) |
| Exit checks of M4: the messaging integration tests, every Planned (M4) Feature Catalog row, SM-15 | `test/`, `docs/` | [Roadmap and milestones](01-roadmap-and-milestones.md) |
