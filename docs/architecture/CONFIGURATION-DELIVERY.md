# Configuration and material delivery

Agreed clean-break target under [ADR-030](../adr/030-modular-control-plane.md), epic #306. Implementation: #309 (configuration), #310 (certificates), #282 (Envoy integration). This specifies the new API and responsibilities, not implemented behavior.

## 1. Canonical model

There is exactly one authored application configuration API: Instance references reusable Configuration resources. Configuration has no consumer reference or independent delivery lifecycle. SecretProvider identifies external material; Certificate owns a certificate lifecycle. Remove File, Secret and SecretBinding as public kinds and Instance.spec.files, secretEnv and secretRefresh. No compatibility decoder, aliases, legacy fallback fields, dual writers or persistent translation layer. Native environment overrides must not create another authored application configuration path; OCI image defaults remain intact. Native storage mounts remain for storage, not alternative managed configuration delivery.

| Boundary | Responsibility |
| --- | --- |
| Instance | Native compute, storage, network and lifecycle; configurationRefs |
| Configuration | Reusable explicit env and filesystem projections |
| SecretProvider | External material source, broker access and refresh policy |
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
| secretRef | scalar material | broker, scoped provider/key/selector grant |
| certificateRef | Chain or PrivateKey bytes | CertificateController, exported through broker |
| yaml/json | file | deterministic structured serialization |
| tree | directory | explicit relative child projections |

gitPath resolves a file or directory relative to the repository root within an explicit admitted asset root (configurable, default `assets/`) from the same commit, not a local mutable checkout or remote URL; local `incus-ops validate` applies the same resolution rules. Assets are outside the strict manifest discovery subtree, but inside the verified repository and admitted asset scope. Source reader must retrieve and validate them by commit before acceptance and persist the bounded set of referenced non-secret `gitPath` blobs alongside the accepted snapshot in the journal so restart restore remains functional before the next Git poll; do not treat arbitrary foreign YAML assets as Incus-Ops manifests. Reject absolute paths, traversal, symlinks, submodules, special files, oversized content and implicit glob expansion. Env accepts a Git file, never a directory; validate UTF-8, NUL and platform exec size limits without logging values. Disallow dangerous environment names and conflicts with managed native configuration. Image-defined defaults are not authored projections.

tree composes relative named children with the same file projection grammar (no child activation); nested tree and gitPath directory are supported, with bounded depth/count/bytes. Reject duplicate and ancestor/descendant overlap, even when expansion reveals it only at candidate validation. No overlay precedence. Single-file projection owns only that path, leaves sibling files untouched. Directory/tree projection owns the entire mounted subtree; existing lower filesystem content is obscured, not merged or deleted. Removal detaches/removes only owned material, never application data. Reject root destination, reserved paths, incompatible mount/profile overlaps, duplicate env names, unsafe symlinks and path type changes without explicit reviewed transition. Multiple Configurations can target different directories; no shared filesystem root is required. File-to-directory inference follows source shape, not an extra type flag.

## 3. Activation and ownership

Env always requires Restart, with no activation field. Files default Restart; Live is explicit opt-in per outer file/tree. Restart means a real Incus Instance restart (or materialization at its initial/next authorized start), not a process-local signal or root rebuild. ResourceReconciler alone owns Instance power/rebuild/mount mutations and executes restart requests. ConfigurationController owns effective projection planning, material dependencies, desired/observed generations, publication/activation intent and status. Bounded init/materializer executes delivery; it is not a second controller or persistent sidecar.

| Change | Action |
| --- | --- |
| Env or Restart file | stage complete effective configuration; one authorized restart |
| Live-only file/tree | publish coherent target generation without restart if supported |
| Both in one candidate | coalesce; stage together and activate at one restart |
| Stopped instance | stage intent; deliver at next authorized start, never start solely for config |
| Restart needed but not authorized | RestartPending; no silent Live fallback |
| Revocation | fence affected consumer; no continued revoked access or rollback |

All initial configuration is delivered at startup; Startup is not a third mode. Coalesce changes across referenced Configurations per Instance; bind operation identity to accepted revision, target incarnation, material generations and activation plan. No-op material does not restart. A Live update guarantees delivery visibility only after actual publication readback, not that the consumer reloads it. Application-applied/healthy status requires independent consumer evidence. No generic promise of atomic activation across unrelated filesystem paths: stage each owned tree; for related files use a single explicit tree and prove coherent consumer observation. When atomicity is not achievable or required consumer guarantees are absent, block Live rather than silently restarting. A consumer needing restart must declare Restart. Use an explicit restart-based fixture before enabling Live for a target. Changes arriving in flight are fenced/reobserved, not allowed to publish stale generation. Respect existing allowRestart and lifecycle policies.

## 4. Material authority and broker

SecretProvider keeps typed existing localFile/doppler provider variants, protected bootstrap credential references and maxAge cache policy. Add refreshInterval for material observation (default 15m, positive duration, applied uniformly to both `doppler` and `localFile`; maxAge is not refresh cadence). The broker polls only active authorized selections, batches and deduplicates reads per effective provider/configuration, compares effective outputs privately, emits opaque version/change events and never secret-derived public digests. A newly authorized start with missing or expired cache may resolve immediately; the refresh interval is not a startup delay. A fresh online read is required for periodic external refresh; an unavailable provider is not a change or an empty value. Use the existing freshness/receipt/claim concepts, adapting the wire contract without legacy support. CertMagic renewals publish an opaque generation; no redundant polling of the ACME provider by consumers. Apply refresh according to the projection destination's activation rule, not a separate restartOnChange field.

Direct references do not imply unrestricted provider access. Broker policy compiles exact project, consumer incarnation, source selector, purpose and destination grant. Private operator-controlled provider/key/consumer/purpose constraints remain independent of authored Git; validate and enforce both, including protected provider bootstrap keys. No wildcard grants, arbitrary client-supplied selector, or self-authorization by attaching a Configuration. Workload, registry, DNS, ACME and management scopes remain distinct. Registry grants bind canonical registry origin/repository; DNS/ACME grants bind authoritative zone, allowed names and purpose; management grants bind role and exact credential. Separate protected sources/keys from workload exports; strictly and automatically exclude every `{provider, key}` referenced by `IncusOps.credentials`, `SecretProvider.doppler.tokenRef`, `OCIImageSource.pullAuth`, or `DNSProvider.cloudflare.tokenRef` from workload `Configuration` access with no exceptions, even under another alias. Broker revalidates current grant before response; revocation closes capabilities and fences in-flight work. Already delivered bytes cannot be recalled.

Replace every current Secret reference, including non-workload users: DNSProvider.cloudflare.tokenRef and management credentials use direct {provider,key,pointer?}; OCI pull uses a typed registry auth block containing username/password direct references, authorized against the existing canonical registry/repository. Provider bootstrap tokens use a protected localFile source only (no recursive broker self-dependency); preserve external bootstrap/handoff trust. The new OCI source field is `pullAuth: {username: {provider: registry-secrets, key: USERNAME}, password: {provider: registry-secrets, key: TOKEN}}`; both references are required when pullAuth is present. It applies only to the declared canonical registry and repository of that source. The broker grants only the importer, never the application or another registry. No legacy pullSecretRef or weaker grant survives. Management credentials must never be treated as normal Configuration.env/files.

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

CertMagic within reconcile, DNS-01 only; use explicit wildcard SANs and explicitly authorized apex only. No inferred per-host issuance, HTTP-01, TLS-ALPN-01, listener or on-demand issuance. Initial issuer is ACME Let's Encrypt (test staging endpoint only under fixture/operator control); no public provider/client selector. DNSProvider supplies verified zone scope (`target` and `owner` are optional on `DNSProvider` and required only when referenced by `Instance.spec.dns`, not for ACME-only `Certificate.spec.dnsProviderRef`); a separate ACME-purpose broker grant authorizes only the credential and names needed for this Certificate. DNS record ownership and TXT challenge ownership are distinct. CertificateController owns protected retained storage, account key, renewal and status. CertMagic generates TLS private keys and CSRs inside reconcile and manages issuance/renewal natively. Broker does not generate keys, sign CSRs or act as a KMS; a CSR-only split is deliberately out of scope for the homelab threat model. Broker is the single sensitive-material delivery authority, including explicitly exported Chain/PrivateKey from a dedicated narrow Incus custom storage volume (strictly separate from CertMagic's private retained ACME storage) to which `CertificateController` writes only `{certName}/{generation}/chain.pem` and `key.pem` and which `broker` mounts read-only. Broker cannot read arbitrary CertMagic storage, ACME account key or unrelated private keys, and `brokercontrol` RPC stays secret-free. Same certificate generation supplies matching chain/key throughout one materialization. Explicit consumer authorization is required independently of issuance permission. The secure bounded export, generation fencing, rotation and revocation path must be proven on pinned Incus; no direct alternative credential publisher. Until explicit maintenance authorization is specified, stale Git/coverage obey existing mutation fences. No per-host certificate transparency leakage by automatic route discovery.

## 5. Runtime contract and COSI

| State/operation | Exclusive owner |
| --- | --- |
| AcceptedSnapshot and freshness | GitSnapshotController |
| Native observation and coverage | IncusObserverController |
| Effective ConfigurationIntent, delivery/activation intent and ConfigurationStatus | ConfigurationController |
| Policy publication and matching ACK status | BrokerPolicyController |
| Secret resolution, refresh and export authorization | broker (separate service) |
| Certificate material and metadata status | CertificateController |
| Native mount and power/restart operations | ResourceReconciler |
| Target-scoped publication | one authorized materializer per owned scope |
| Consumer interpretation | consumer itself |

No controller-to-controller imperative calls; typed COSI edges and mapped events. ConfigurationController is keyed by Instance incarnation, tracks per-projection/scope material generations and one coalesced restart intent. Broker emits metadata only, via typed local control protocol; no second secret API or secret bytes in COSI, Git, journal, status, native config, public content-addressed artifacts, args, or logs. Non-secret Git contents may use ordinary staging. Secret-bearing projection outputs inherit sensitivity transitively and use private consumer storage (prefer tmpfs); for startup delivery and bounded Live updates, the materializer runs as a materialize mode of the already-mounted `incus-ops-init` binary (via bounded `incus exec` for Live) reusing the workload's existing broker Unix socket and peer-cred identity without adding a permanent sidecar, verifies UID/GID, mounts, safe file operations and bounded sizes. Do not fetch secret values in general reconcile planning. No permanent helper by default. Keep CLI/init independent of provider SDKs.

Admission validates the entire desired graph and expanded target claims; resolve materials only after current policy ACK. Distinguish accepted, dependency pending, staged, published, restart pending, applied (when observed), stale, failed and revoked. Track revision and opaque material generations independently. Journal non-secret intent/operation identity, exact target and phase before side effects; per-key lock, stale revision/incarnation/authorization/coverage fence immediately before writes; reobserve interrupted work. Retain last working state only while authorized and usable. Reject incomplete candidate before publication; on revocation fence or stop target using existing lifecycle authorization; if unable, report blocked, not revoked/healthy. Never restore revoked access. Do not treat file write, ACK, container Running or parse as effective application convergence.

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

Instance references gateway-resources and optionally another Configuration for bootstrap/env. Dex separately references the same authorized provider key in its own Configuration. Native Gateway API manifests are passed unchanged. Incus-Ops neither parses their resource reference graph nor validates foreign secretRef, namespace, route/policy attachment or backend semantics. Incorrect foreign references are Envoy Gateway errors, as in Kubernetes; report sanitized observed consumer status without pretending the delivery controller validated them. Still validate all Incus-Ops sources, destinations and authorizations. For #282 prove that missing/malformed foreign resources never silently expose protected routes, and distinguish delivery success from application rejection. Native Gateway reconciles and translates to xDS. Separate public wildcard and internal xDS TLS. No gateway-specific controller, projection type or schema dependency. Live is conditional on actual standalone watcher/activation proof including rotations/removals; if not proven, explicitly select Restart or reject candidate.

## 7. Clean-break implementation and cutover

No backwards compatibility. Inventory every old kind/field, bootstrap, provider-token, DNS, registry, management, templates, fixtures, CI and private deployment consumer; rewrite to the new API. Remove old decoders, field aliases, docs/examples and code paths as part of the coordinated cutover; old input fails strict validation. Reuse sound internal primitives, not legacy public paths. No automatic migration on startup; explicit coordinated offline state transition or new journal/policy bootstrap only after verified checkpoint, preserving native ownership, retained data, binding revocation/high-water safety, ACME state and exact management role identity. Document incompatible rollback/recovery and obtain explicit approval before actual production cutover. No deletion/recreation of retained workloads/data to simplify migration. Do not claim existing persisted state is compatible. Existing issues #153/#250/#260/#264/#266 retain their own scope; use shared primitives, no duplicate writers.

Acceptance is in #309/#310/#282: strict grammar and unsupported old API, source snapshot/size/path security, multi-consumer scopes and protected key denial, env-from-file, structured literal and encoding, tree collision/ownership, restart coalescing/no-op/blocked/stopped cases, Live proof, freshness/rotation without Git change, crash/supersession/revocation, non-root materialization and no disclosure, exact native and consumer readback. Protected CI on disposable Incus; no actual production change implied.
