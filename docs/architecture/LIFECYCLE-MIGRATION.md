# Lifecycle migration preview

From local checkouts of the accepted and proposed manifest trees, run:

```sh
incus-ops plan lifecycle ./accepted ./proposed
```

The planner renders both directories with the same renderer used for Git
snapshots. It reports the effective global prune setting and each Instance's
old and proposed API version, power state, root lifecycle, update policy and
deletion policy. An absent value means that revision has no declaration for the
identity. A removed legacy declaration still shows its previous Retain policy.
The output contains manifest identities and policy values only.

In the proposed directory, set `apiVersion: incus-ops.io/v1alpha3` on each
Instance whose lifecycle you want to review. A proposed Instance may use its
inline source or a same-project `imageRef` pointing to a v1alpha1 Image in the
same directory. The planner resolves the source before applying defaults.
Use the same v1alpha3 version on IncusOps to preview the new global prune
default. Set `spec.prune: false` there to preview retaining instances globally.
Keeping the original API versions preserves their effective policies.

| Condition | Effective preview default | Compatible overrides | Native equivalent and reason |
|---|---|---|---|
| Ordinary OCI | Running / Disposable / RecreateRoot / Delete | Explicit power state, Manual or Retain. A restart opt-out defaults updates to Manual. | Incus exposes separate start, rebuild and delete operations. These policies describe what the GitOps controller should do. |
| OCI with a Persistent root | Running / Persistent / Manual / Retain | Explicit power state. | Incus rebuild replaces the root. Persistent roots require retaining their data. |
| System container or VM | Unmanaged / Persistent / Manual / Retain | Explicit power state. | No generic OCI root replacement for these workload types. |
| Reconciler and broker | Unmanaged / Persistent / Manual / Retain | Preserve explicit power state. Bootstrap requires Running. | Dedicated role management owns replacement. |
| Global prune | True when IncusOps opts into the preview version | Explicit false. | No native Git inventory or prune setting. |

These are preview defaults. Git validation and journal decoding reject the
preview version. The planner does not inspect the live server or operation
journal and cannot certify eligibility for migration or pruning. Current
releases continue using the existing lifecycle contract when a preview is
created or discarded.

The journal records the native instance UUID from verified operation readback
when Incus provides it. Existing journal rows without a UUID remain readable.
Once recorded, a different UUID blocks operation admission and recovery even
if the ownership marker matches. Older binaries reject journal fields they do
not recognize, so rolling back the binary also requires a compatible journal.

Incus [v7.7.0 instance deletion](https://github.com/lxc/incus/blob/v7.7.0/cmd/incusd/instance_delete.go)
loads an instance by project and name without an expected identity
precondition. A client-side identity read cannot prevent a replacement under
the same name between that read and the delete request. Pruning must verify the journaled UUID during admission, again immediately
before dispatch, and during recovery. The native endpoint leaves a check-to-use
window under concurrent out-of-band writers, so the trusted single-writer
project boundary is required. A reviewed migration must also establish how to roll back
with pending operations. Rolling back manifests cannot restore a deleted root.
Track these gates in [issue #158](https://github.com/sphr2k/incus-ops/issues/158).
