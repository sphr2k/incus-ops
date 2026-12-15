# ADR-034 — Map co-located workload manifests into Configuration

**Status:** Accepted. [#388](https://github.com/sphr2k/incus-ops/issues/388) tracks rollout and deployment verification. The [contract](../architecture/MANIFEST-MAPPING.md) is implemented in source admission and Configuration delivery.

## Context

[ADR-029](029-standalone-envoy-gateway.md) keeps Envoy Gateway an ordinary managed OCI workload. Its routes and policies are already native Gateway API and Envoy documents, but embedding them as strings in a central Configuration obscures reviews and separates a route from the workload it exposes. A dedicated asset directory improves syntax highlighting without solving co-location. Operators also need to distinguish multiple consumers of the same API versions without moving files or introducing Envoy-specific behavior.

## Decision

Introduce an Incus-Ops `ManifestMapping` as a declarative source of non-sensitive workload documents. It matches rendered documents by exact API version, optional kind allowlist and optional exact labels. A foreign document must match exactly one mapping, independent of file or directory. The native decoder remains strict for every Incus-Ops document. Mapped documents and native resources may share one multi-document template.

Configuration explicitly projects a mapping into a file tree or delivers one selected document to a fixed filename. The single-file form admits startup configuration formats without Kubernetes metadata by requiring one exact match and an explicit kind. See [#578](https://github.com/sphr2k/incus-ops/issues/578). Instance remains the sole owner of the Configuration association and workload lifecycle. A mapping neither targets a running instance directly nor writes files. Existing Configuration delivery owns staging and activation; the destination application interprets the foreign documents. Trust and material delivery do not change: structured secret/certificate projections remain explicit and independent of selection.

## Alternatives

- **Directory import or `gitPath` plus flattening:** useful for file bundles, but routes would still be grouped by consumer rather than colocated with the relevant workload. Keep `gitPath` unchanged.
- **Implicit dispatch by API group or hardcoded Envoy kinds:** simple for one gateway, ambiguous with a second and coupled to specific consumers.
- **Mandatory routing annotations or priority rules:** add per-document boilerplate or hide ambiguity. Exact `matchLabels` is sufficient where destinations need disambiguation; unmatched and ambiguous documents fail admission.
- **Separate workload-manifest controller or ingress DSL:** duplicates Configuration ownership or the consumer's routing model without addressing authoring better.

## Consequences

Source admission gains a deterministic classification step after rendering. The exact accepted output must survive controller restart; an invalid candidate must not replace it. A delivered tree is not evidence that the consumer accepted the resources. The initial Envoy rollout verifies the data plane separately and keeps secret-bearing documents out of the mapping path.
