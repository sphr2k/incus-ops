# Configuration and material delivery

The configuration API and certificate lifecycle were delivered under [ADR-030](../adr/030-modular-control-plane.md) in #309 and #310. [ADR-032](../adr/032-central-material-delivery.md) defines the material delivery contract; its runtime wiring is not complete (#439, #440). Sections 4 and 5 describe the target contract. ADR-030 lists [where the implementation differs](../adr/030-modular-control-plane.md#implemented-ownership-versus-this-target), and [#401](https://github.com/sphr2k/incus-ops/issues/401) owns closing those gaps. Envoy integration remains tracked in #282.

The [ManifestMapping source](MANIFEST-MAPPING.md) extends Configuration trees without changing secret delivery or `gitPath` (ADR-034, #388).

## 1. Canonical model

There is exactly one authored application configuration API: Instance references reusable Configuration resources. Configuration has no consumer reference or independent delivery lifecycle. SecretProvider identifies external material; Certificate owns a certificate lifecycle. Remove File, Secret and SecretBinding as public kinds and Instance.spec.files, secretEnv and secretRefresh. No compatibility decoder, aliases, legacy fallback fields, dual writers or persistent translation layer. Native environment overrides must not create another authored application configuration path; OCI image defaults remain intact. Native storage mounts remain for storage, not alternative managed configuration delivery.

| Boundary | Responsibility |
| --- | --- |
| Instance | Native compute, storage, network and lifecycle; configurationRefs |
| Configuration | Reusable explicit env and filesystem projections |
| SecretProvider | External material source and reconciler refresh policy |
| Certificate | Explicit DNS-01 issuance and renewal |
| Internal grant | Compiled consumer/purpose-bound capability, never authored |

A source is not a projection and a projection is not a controller. No separate sources/aliases section, File reference resource, generic template language, ingress DSL or SecretProjectionController. Management credentials are typed purpose-specific material references, not application configuration.

## 2. Manifest contract

Use the normal envelope and effective project scope. Examples use v1alpha1 for new kinds; assign the incompatible versions of changed existing kinds together in the implementation. Only the new API is supported after cutover.

```yaml
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata:
  name: app
spec:
  env:
    LOG_LEVEL:
      value: info
    SETTINGS:
      valueFrom:
        gitPath: assets/app/settings.json
    DB_PASSWORD:
      valueFrom:
        secretRef: {provider: workload-secrets, key: DB_PASSWORD}
  files:
    /etc/app/config.yaml:
      valueFrom:
        gitPath: assets/app/config.yaml
    /etc/app/ca.pem:
      valueFrom:
        gitPath: assets/app/ca.pem
      activation: Live
    /run/app/password:
      valueFrom:
        secretRef: {provider: workload-secrets, key: DB_PASSWORD}
    /etc/app/tls:
      activation: Live
      tree:
        tls.crt:
          valueFrom:
            certificateRef: {name: edge-wildcard, part: Chain}
        tls.key:
          valueFrom:
            certificateRef: {name: edge-wildcard, part: PrivateKey}
```

Instance.spec.configurationRefs is a list of {name: app} in the same project. Omission means no managed configuration. References are unique, have no merge precedence, and cannot grant authority beyond the consumer's independently authorized scope. All referenced Configurations compose into effective per-instance intent. An unreferenced Configuration creates no grants, staging or mutations. Each consumer of a reused Configuration receives independent incarnation-bound grants and delivery state.

### Projection grammar

Exactly one of value or valueFrom for env. Files accept exactly one of value, valueFrom, yaml, json or tree, plus optional activation at the outer absolute path only. No alternative shorthand, explicit type discriminator or global targetPath. value is a literal UTF-8 string, including empty string; require quotes for non-string-looking YAML values. yaml and json serialize structured JSON-compatible data, including scalar, list and map nodes. Within such documents an object containing exactly valueFrom is a reserved expression leaf. Its payload is the typed source union. To emit a literal object of a reserved shape, use an object containing exactly literal, whose payload is serialized verbatim without expression traversal. No dynamic keys, interpolation into strings, arbitrary executable templates or patching foreign objects. Use safe deterministic serialization; resolved string material remains a string, never reinterpreted as YAML syntax.

valueFrom selects exactly one source: gitPath (canonical repo-relative path), secretRef ({provider,key,pointer?}), certificateRef ({name,part}). Optional sibling encoding selects UTF8 (default, exact content without trimming) or Base64 (standard padded encoding); only scalar bytes, not trees. The optional pointer is RFC 6901 into a bounded JSON object/array returned by a provider; require a string leaf, no implicit conversion, malformed JSON or missing pointer fails closed. No general templating language. Existing compound credential uses must be explicitly remodeled as structured documents or provider-supplied values; inventory them before cutover.

| Source | Shape | Authority |
| --- | --- | --- |
| value | UTF-8 bytes | accepted Git |
| gitPath | file or directory | same accepted immutable Git commit |
| secretRef | scalar material | reconciler resolver, scoped provider/key/selector grant |
| certificateRef | Chain or PrivateKey bytes | CertificateController, delivered through the member broker |
| yaml/json | file | deterministic structured serialization |
| tree | directory | explicit relative child projections |

gitPath resolves a file or directory relative to the repository root within an explicit admitted asset root (configurable, default `assets/`) from the same commit, not a local mutable checkout or remote URL; local `incus-ops validate` applies the same resolution rules. Assets are outside the strict manifest discovery subtree, but inside the verified repository and admitted asset scope. Source reader must retrieve and validate them by commit before acceptance and persist the bounded set of referenced non-secret `gitPath` blobs alongside the accepted snapshot in the journal so restart restore remains functional before the next Git poll; do not treat arbitrary foreign YAML assets as Incus-Ops manifests. Reject absolute paths, traversal, symlinks, submodules, special files, oversized content and implicit glob expansion. Env accepts a Git file, never a directory; validate UTF-8, NUL and platform exec size limits without logging values. Disallow dangerous environment names and conflicts with managed native configuration. Image-defined defaults are not authored projections.

**Secret and certificate file targets.** A file whose content comes from `secretRef` or `certificateRef` mounts its parent directory, and a tree mounts itself. Put such files in a directory under `/dev/shm`, for example `/dev/shm/<app>/tls.crt`: that is the container's private tmpfs, so no extra device is needed. A mount root outside `/dev/shm`, or `/dev/shm` itself, gets a `tmpfs:` disk device, and a restricted Incus project can refuse that device. Local `incus-ops validate` warns about such targets (`warning: Configuration … outside /dev/shm`) but cannot know the project restriction. The reconciler's handling of a refused device is in [RECONCILIATION.md](RECONCILIATION.md#abgelehnte-native-änderung).

tree composes relative named children with the same file projection grammar (no child activation); nested tree and gitPath directory are supported, with bounded depth/count/bytes. Reject duplicate and ancestor/descendant overlap, even when expansion reveals it only at candidate validation. No overlay precedence. Single-file projection owns only that path, leaves sibling files untouched. Directory/tree projection owns the entire mounted subtree; existing lower filesystem content is obscured, not merged or deleted. Removal detaches/removes only owned material, never application data. Reject root destination, reserved paths, incompatible mount/profile overlaps, duplicate env names, unsafe symlinks and path type changes without explicit reviewed transition. Multiple Configurations can target different directories; no shared filesystem root is required. File-to-directory inference follows source shape, not an extra type flag.

Manifest normalization, asset reference discovery and executable projection use the same path-ordered tree walk and structured document interpreter. Schema validation checks reference shape, asset binding checks each reference against the accepted commit, and `Set.CompileInstanceConfigurations` resolves effective configuration for the runtime graph. Asset retrieval stays outside the compiler.

The planned ManagementConfiguration in [#384](https://github.com/sphr2k/incus-ops/issues/384) can reuse the tree walk and structured document interpreter in `internal/manifest` with a bootstrap-scoped resolver. Workload compilation and broker delivery carry workload authority. Bootstrap retains its private role-specific inputs, provider restrictions and read-only mounts.

## 3. Activation and ownership

The [target activation rules](../adr/043-resource-lifecycle.md#wirksame-konfiguration-und-secrets) distinguish one planned restart for a batch of changes from a guarantee of exactly one execution after a lost response.

Env always requires Restart, with no activation field. Files default Restart; Live is explicit opt-in per outer file/tree. Restart means a real Incus Instance restart (or materialization at its initial/next authorized start), not a process-local signal or root rebuild. ResourceReconciler alone owns Instance power/rebuild/mount mutations and executes restart requests. ConfigurationController owns effective projection planning, material dependencies, desired/observed generations, publication/activation intent and status. Bounded init/materializer executes delivery; it is not a second controller or persistent sidecar.

| Change | Action |
| --- | --- |
| Env or Restart file | stage complete effective configuration; one authorized restart |
| Live-only file/tree | publish coherent target generation without restart if supported |
| Static content declared Live changes on a running instance | reason `live_file_update_unsupported`, and no restart for it. Static files are read-only mounts and static siblings of a sensitive Live tree travel in the launch contract, so neither can be replaced live. This also covers a newly added Live file. If a Restart-scoped file or network change needs a restart anyway, that restart mounts the new Live file under its own authorization; static siblings of a sensitive Live tree always block. Removing a file ends its declaration and follows the Restart rules. Declare the projection Restart, or stop the instance |
| Both changed, restart authorized | coalesce; stage together and activate at one restart |
| Stopped instance | stage intent; deliver at next authorized start, never start solely for config |
| Restart needed but not authorized | reason `configuration_restart_pending`; Restart-scoped outputs are never applied live. Live scopes that changed are still published live |
| Revocation | fence affected consumer; no continued revoked access or rollback |

All initial configuration is delivered at startup; Startup is not a third mode. Coalesce changes across referenced Configurations per Instance; bind operation identity to accepted revision, target incarnation, material generations and activation plan. No-op material does not restart. A Live update guarantees delivery visibility only after actual publication readback, not that the consumer reloads it. Application-applied/healthy status requires independent consumer evidence. No generic promise of atomic activation across unrelated filesystem paths: stage each owned tree; for related files use a single explicit tree and prove coherent consumer observation. When atomicity is not achievable or required consumer guarantees are absent, block Live rather than silently restarting. A consumer needing restart must declare Restart. Use an explicit restart-based fixture before enabling Live for a target. Changes arriving in flight are fenced/reobserved, not allowed to publish stale generation. Respect existing allowRestart and lifecycle policies.

## 4. Material authority and broker

This section specifies the [ADR-032](../adr/032-central-material-delivery.md) contract. Provider resolution in the reconciler and a push-only broker are implemented ([#439](https://github.com/sphr2k/incus-ops/issues/439), [#440](https://github.com/sphr2k/incus-ops/issues/440)); the private mTLS endpoint for every topology and member-scoped delivery on clusters remain the target.

### Source resolution and authorization

`reconcile` resolves typed `localFile` and `doppler` inputs. It observes active authorized selections once per effective provider and configuration, deduplicates reads, and compares outputs privately. `refreshInterval` defaults to 15 minutes for both variants. A newly authorized start can resolve immediately. Periodic refresh requires a fresh source read; transient failure keeps the last usable generation until its freshness bound. An explicit denial or missing required input fences affected grants. `maxAge` bounds reuse from the last successful source read. With zero reuse, a start or refresh needs a fresh resolution for its own bounded claim. Resending material or re-establishing the connection cannot extend freshness.

Compile grants from the accepted Git revision and independent, operator-controlled constraints. Bind the exact deployment/project, member enrollment, binding and native workload incarnation, source selector, purpose and destination. References authorize only the selected outputs. No wildcard grants, arbitrary client selectors or self-authorization by attaching a Configuration. Workload, registry, DNS, ACME and management scopes remain distinct. Registry credentials bind the canonical origin and repository; DNS/ACME credentials bind the authorized zone and names; management credentials bind the role and exact credential. Keep the existing protected-source rules: every `{provider, key}` referenced by `OCIImageSource.pullAuth` or `DNSProvider.cloudflare.tokenRef`, and every file of an `ops-` volume, is excluded from all workload delivery, including equivalent provider aliases. Management credentials are bootstrap input (ADR-044) and are never referenced.

Providers and their bootstrap tokens belong in reconciler-private credential storage. A Doppler token resolves from the fixed credential layout `providers/<provider>` (ADR-044). Registry, DNS, ACME and management consumers obtain their credentials directly through purpose-scoped reconciler paths. Scope any credential handoff to the authorized operations that need it. Workload brokers receive only pre-resolved workload values.

### Publish and activate

1. Publish the complete member policy and confirm a matching policy ACK from the listening broker as defined by the [cluster transport contract](CLUSTER-DEPLOYMENT.md#4-broker-control-and-member-scoped-security-state). Persist only the accepted revision, policy/operation intent and opaque generation references in the journal. Recover pending material work by revalidating and resolving it again against the current intent.
2. Push a bounded, typed material bundle to the intended broker over the same private ConnectRPC mTLS endpoint. Bind delivery to the authenticated deployment and member, current policy epoch/generation and broker session, binding and incarnation, exact destinations, ordered material revision, opaque generation and freshness deadline. The broker exposes no arbitrary retrieval, path or listing method. Keep secret payloads out of traces, request logs, diagnostic bodies and metadata RPCs.
3. Accept the bundle only against the exact active authorization and supported format. Install the complete generation atomically in memory; partial delivery never becomes ready. Exact retries are idempotent. Reject older or conflicting material and stale sessions. Loss of readiness or removal of a grant fences pending and in-flight material responses, closes revoked listeners and invalidates corresponding cache entries. Preserve durable revocation and high-water evidence across restart.
4. Report material readiness for the exact policy, binding, generation and live broker session. Before a managed start, Restart or Live update, the reconciler verifies fresh matching material readiness and obtains the applicable claim. The local broker revalidates the binding, usable generation and claim before serving. Init reports materialization through the local path. Policy ACK, material readiness and consumer application are distinct.
5. On reconnect, read the current session and authorization and reconcile by exact member and binding. A broker can continue serving a resident generation during a transient reconciler outage only within its existing authorization, freshness and claim limits. This does not authorize new native dispatch. Missing, invalid, expired or revoked material fails closed. A broker restart clears all material and requires resync. Existing processes retain what was already delivered. An unseen revocation can take effect only when the broker learns it or the eligible material expires.

Use opaque generation IDs independent of secret values. Keep a single source refresh per provider and apply changes according to the projection destination's activation rule. A no-op result does not trigger application activation. Apply revocation and accepted-revision fences both before publishing and when reporting readiness.

### Certificate

```yaml
apiVersion: incus-ops.io/v1alpha1
kind: Certificate
metadata:
  name: edge-wildcard
spec:
  dnsNames: ["*.apps.example.test"]
  dnsProviderRef: {name: cloudflare}
```

CertMagic runs in `reconcile` and owns DNS-01 issuance for explicitly authorized SANs, including explicit wildcard and apex names. The initial issuer is Let's Encrypt; staging is controlled by the operator or fixture. Authorize the ACME credential and names against the DNS provider's verified zone. `DNSProvider` target and owner are required when used by `Instance.spec.dns`; ACME-only references can omit them. Keep TXT challenge ownership separate from application DNS ownership. Issuance and renewal obey existing freshness and mutation fences.

Keep the ACME account key, TLS private keys and issuer state in retained storage mounted only in `reconcile`. Authorize certificate consumption separately from issuance. Push only the declared Chain and/or PrivateKey projections. When both are authorized, deliver the matching pair from one certificate generation in a single bundle. Bound freshness by certificate validity and the active grant, and reject incoherent or expired material before activation. Certificate renewal publishes an opaque generation through the same broker delivery path as provider-backed values. There is no shared export volume or broker access to the CertMagic store.

## 5. Runtime contract and COSI

| State/operation | Exclusive owner |
| --- | --- |
| AcceptedSnapshot and freshness | GitSnapshotController |
| Native observation and coverage | IncusObserverController |
| Effective ConfigurationIntent, delivery/activation intent and ConfigurationStatus | ConfigurationController |
| Policy publication and matching ACK status | BrokerPolicyController |
| Provider resolution, refresh and material delivery authorization | reconciler material authority |
| Local grant enforcement, volatile material and workload sockets | member broker |
| Certificate material and metadata status | CertificateController |
| Native mount and power/restart operations | ResourceReconciler |
| Target-scoped publication | one authorized materializer per owned scope |
| Consumer interpretation | consumer itself |

**Implementation status:** ConfigurationController is a logical responsibility, not a registered COSI controller, and no ConfigurationIntent or ConfigurationStatus resource exists. Activation is decided in the native resource path from the scopes that actually changed (#434): the broker fingerprints the Restart scope (environment and every file that is not Live) and the Live scope separately against the baseline confirmed by the last authorized start and names which of them differ. A changed Restart scope with an authorized restart takes one restart that delivers everything. Otherwise changed Live scopes are materialized without restart, and a changed Restart scope whose restart is not authorized is reported as `configuration_restart_pending` while the instance keeps running with the configuration of its last start. The reconciler claims a change once in its journal, recording the activation it was claimed for. Delivery to the materializer is not application: the Live baseline advances only after the reconciler confirms that the materializer succeeded, so a failed Live update is repeated. A stopped instance is never started for configuration. The reconciler publishes this evidence per Instance as the `configuration` entry of the [read-only deployment status](OPERATIONS.md#read-only-deployment-status): applied and published generation per activation scope (#436). The rest of this paragraph is the target contract.

No controller-to-controller imperative calls; typed COSI edges and mapped events. ConfigurationController is keyed by Instance incarnation, tracks per-projection/scope material generations and one coalesced restart intent. Broker reports metadata over the typed management API. The dedicated material method carries secret values outside COSI, Git, journal, status, native config, public content-addressed artifacts, args and logs. Non-secret Git contents may use ordinary staging. Secret-bearing projection outputs inherit sensitivity transitively and use private volatile consumer storage (environment or tmpfs); for startup delivery and bounded Live updates, the materializer runs as a materialize mode of the already-mounted `incus-ops-init` binary (via bounded `incus exec` for Live) reusing the workload's existing broker Unix socket and peer-cred identity without adding a permanent sidecar, verifies UID/GID, mounts, safe file operations and bounded sizes. Do not fetch secret values in general reconcile planning. No permanent helper by default. Keep CLI/init independent of provider SDKs.

Admission validates the entire desired graph and expanded target claims. Publish workload material only after current policy ACK. Distinguish accepted, dependency pending, staged, published, restart pending, applied (when observed), stale, failed and revoked. Track revision and opaque material generations independently. Journal non-secret intent/operation identity, exact target and phase before side effects; per-key lock, stale revision/incarnation/authorization/coverage fence immediately before writes; reobserve interrupted work. Retain last working state only while authorized and usable. Reject incomplete candidate before publication; on revocation fence or stop target using existing lifecycle authorization; if unable, report blocked, not revoked/healthy. Never restore revoked access. Do not treat file write, ACK, container Running or parse as effective application convergence.

## 6. Envoy Gateway example

```yaml
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata:
  name: gateway-resources
spec:
  files:
    /etc/envoy-gateway/resources:
      activation: Live
      tree:
        gateway.yaml:
          valueFrom: {gitPath: assets/gateway/gateway.yaml}
        routes:
          valueFrom: {gitPath: assets/gateway/routes}
        oidc-secret.yaml:
          yaml:
            apiVersion: v1
            kind: Secret
            metadata: {name: console-oidc, namespace: default}
            type: Opaque
            data:
              client-secret:
                valueFrom:
                  secretRef: {provider: workload-secrets, key: CONSOLE_CLIENT_SECRET}
                  encoding: Base64
        tls-secret.yaml:
          yaml:
            apiVersion: v1
            kind: Secret
            metadata: {name: wildcard-tls, namespace: default}
            type: kubernetes.io/tls
            data:
              tls.crt:
                valueFrom:
                  certificateRef: {name: edge-wildcard, part: Chain}
                  encoding: Base64
              tls.key:
                valueFrom:
                  certificateRef: {name: edge-wildcard, part: PrivateKey}
                  encoding: Base64
```

Instance references gateway-resources and optionally another Configuration for bootstrap/env. Dex separately references the same authorized provider key in its own Configuration. Under [ADR-045](../adr/045-integrated-ingress-auth-and-projections.md) ([#687](https://github.com/sphr2k/incus-ops/issues/687)), `ingressGeneratedRef` projects broker-authorized `Ingress` secrets/policies into the Gateway's `generated` tree ([#684](https://github.com/sphr2k/incus-ops/issues/684)) and `oidcCallbacksFrom` projects derived `Ingress` OIDC callback URIs into Dex's structured `Configuration` while keeping Dex an ordinary managed `Instance` ([#685](https://github.com/sphr2k/incus-ops/issues/685)). Native Gateway API manifests are passed unchanged. Incus-Ops neither parses their resource reference graph nor validates foreign secretRef, namespace, route/policy attachment or backend semantics. Incorrect foreign references are Envoy Gateway errors, as in Kubernetes; report sanitized observed consumer status without pretending the delivery controller validated them. Still validate all Incus-Ops sources, destinations and authorizations. For #282 prove that missing/malformed foreign resources never silently expose protected routes, and distinguish delivery success from application rejection. Native Gateway reconciles and translates to xDS. Separate public wildcard and internal xDS TLS. No gateway-specific controller, projection type or schema dependency. Live is conditional on actual standalone watcher/activation proof including rotations/removals; if not proven, explicitly select Restart or reject candidate.

## 7. Clean-break implementation and cutover

No backwards compatibility. Inventory every old kind/field, bootstrap, provider-token, DNS, registry, management, templates, fixtures, CI and private deployment consumer; rewrite to the new API. Remove old decoders, field aliases, docs/examples and code paths as part of the coordinated cutover; old input fails strict validation. Reuse sound internal primitives, not legacy public paths. No migration on startup of a role. The credential cutover of ADR-032 runs inside the coordinated management handoff, as approved for #440: while both roles are stopped and ordinary writers are fenced, the upgrade worker mounts the provider credential volumes in the reconciler, names its credential root, removes them from the broker and verifies the result before starting either role. It preserves native ownership, retained data, binding revocation/high-water safety, ACME state and the exact management role identity; the role hash is taken over the layout before the move. A failure leaves both roles stopped until the worker repeats the step successfully, and there is no automatic way back to the previous release. Other incompatible state transitions remain explicit and need their own approval. No deletion/recreation of retained workloads/data to simplify migration. Do not claim existing persisted state is compatible. Existing issues #153/#250/#260/#264/#266 retain their own scope; use shared primitives, no duplicate writers.

Acceptance is in #309/#310/#282: strict grammar and unsupported old API, source snapshot/size/path security, multi-consumer scopes and protected key denial, env-from-file, structured literal and encoding, tree collision/ownership, restart coalescing/no-op/blocked/stopped cases, Live proof, freshness/rotation without Git change, crash/supersession/revocation, non-root materialization and no disclosure, exact native and consumer readback. Protected CI on disposable Incus; no actual production change implied.
