# ManifestMapping

[ADR-034](../adr/034-manifest-mapping.md) records the decision. [#388](https://github.com/sphr2k/incus-ops/issues/388) tracks rollout and deployment verification. This document is the accepted contract for an additive source for the [existing Configuration tree](CONFIGURATION-DELIVERY.md), not a new delivery controller. [ADR-045](../adr/045-integrated-ingress-auth-and-projections.md) ([#684](https://github.com/sphr2k/incus-ops/issues/684)) extends the `generated` branch with mapping-scoped `ingressGeneratedRef` projection so broker-authorized `Ingress` credentials and private policies do not need per-app entries in the Gateway `Configuration`.

## Authoring

```yaml
apiVersion: "incus-ops.io/v1alpha1"
kind: "ManifestMapping"
metadata:
  name: "public-gateway"
spec:
  match:
    - apiVersion: "gateway.networking.k8s.io/v1"
      kinds:
        - "HTTPRoute"
      matchLabels:
        incus-ops.io/target: "public"
    - apiVersion: "gateway.envoyproxy.io/v1alpha1"
      kinds:
        - "HTTPRouteFilter"
      matchLabels:
        incus-ops.io/target: "public"
---
apiVersion: "incus-ops.io/v1alpha1"
kind: "Configuration"
metadata:
  name: "gateway-resources"
spec:
  files:
    "/dev/shm/envoy-gateway/resources":
      activation: "Restart"
      tree:
        native:
          manifestMappingRef:
            name: "public-gateway"
```

An Instance selects `gateway-resources` through `configurationRefs` as usual. The `HTTPRoute` can sit with the backend workload, even as the next document in the same `.yaml.gotmpl` file. Omit `matchLabels` if `apiVersion` and `kinds` alone are sufficient. To add an internal gateway, declare another mapping with disjoint label values, label the corresponding native documents, and reference that mapping from the internal gateway's Configuration. The label is only selection metadata; `parentRefs` and other foreign fields keep their ordinary meaning.

A direct reference under `spec.files` delivers a singleton to the exact absolute file path. For example, with `envoy-bootstrap` selecting the exact API version and the kind `EnvoyGateway`:

```yaml
files:
  "/etc/envoy-gateway/standalone.yaml":
    activation: "Restart"
    manifestMappingRef:
      name: "envoy-bootstrap"
```

Author the selected document as a top-level workload manifest. Its contents retain the consumer's schema, including the absence of `metadata` where applicable. Keep bootstrap files separate from the directories the consumer scans for routes and policies.

## Matching and admission

- Apply the existing recursive source discovery and bounded template renderer to the same verified Git revision, using its `platform.yaml`. Include-only templates stay include-only. Classify **each rendered YAML document**, not each file. Local directory validation, Git validation, bootstrap and runtime admission must agree. Keep the existing API and validation rules for Incus-Ops documents, including unknown versions and kinds in the Incus-Ops group.
- `spec.match` is a nonempty list of rules. A rule requires one exact `apiVersion`; `kinds` is an optional nonempty allowlist (required for ungrouped API versions, e.g. `v1`); `matchLabels` is an optional nonempty string map of exact `metadata.labels` matches. A rule ANDs its fields; a mapping ORs its rules. A document matching two rules in the same mapping still has one destination. Zero or multiple matching mappings reject the candidate. No first-match precedence, fallback, annotations, wildcards, or implicit fan-out.
- Use the ordinary effective project scope for native references. `manifestMappingRef` is a same-project named reference, mutually exclusive with the other projection sources. Each declared mapping must be referenced by exactly one tree entry or absolute file entry; the enclosing Configuration can be intentionally reused across Instances. For the first version there is no per-document project selector or built-in workload routing logic.
- Require one object per document with string `apiVersion` and `kind`. A tree mapping also requires `metadata.name`. A direct file projection requires exactly one matched document and an explicit matching kind when the document has no name. Where supplied, `metadata.name` and `metadata.namespace` must be valid strings, and selectors use only literal string labels. Reject duplicate mapping identities, duplicate foreign document identities within one mapping (group, kind, namespace, name; version does not make a new identity), malformed mapping or document envelopes, and unresolved mapping references before publishing the candidate. No foreign schema or reference resolution in Incus-Ops.

## Projection and lifecycle

- Preserve every selected document’s semantic content. Tree projections emit one flat `.yaml` file per document with a stable, safe filename derived from its identity. Direct file projections write to the declared path. Document order, source paths and relocation do not affect output identity. Reject filename, file/directory and ownership collisions; never overwrite another source. An empty mapping contributes no files. Delivery must remove obsolete mapped files when a selection changes; don't leave an old route active merely because it was removed from Git.
- Apply bounded document count, nesting, file size, total bytes and launch budgets before admission. Store the non-sensitive compiled output in the accepted snapshot for deterministic restore. A formatting-only change or relocation must not change the effective projection; changed content follows the existing fenced `Restart` path. `Live` is out of scope initially. No `.gotmpl` or `flatten` modifier on `gitPath` is added.
- Mapped documents do not resolve `secretRef` or `certificateRef`. Reject directly authored core `Secret` documents on this path, even if a rule would match. Reject Secret selectors when explicitly enumerated. Existing structured projections can still produce native Secret files (or sensitive non-Secret documents, such as a policy containing a private claim match). Keep those files in a separate `generated` child of the same owned tree, with `manifestMappingRef` under `native`; the two branches do not overlay. The consumer reads both, and sees ordinary native references by name, never Incus-Ops expressions. Git authors remain responsible for keeping sensitive values out of mapped documents of any kind.

## Envoy boundary

Envoy Gateway's File provider loads each configured directory non-recursively, so point it explicitly at `native` and, when present, `generated`. Incus-Ops does not evaluate Gateway API policy, connect to a Kubernetes API server, or treat successful delivery as xDS acceptance. Runtime acceptance means the consumer actually loads the intended resources, including removals and fail-closed paths.
