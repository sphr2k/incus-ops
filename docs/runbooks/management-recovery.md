# Bootstrap, upgrade and recover the management roles

The external admin client installs and updates the management roles through the supported Incus API. The project certificate used for continuous reconciliation stays separate from the break-glass admin credential. The broker has a dedicated provider credential and can run without an Incus credential. Configure private endpoints and project settings in the deployment repository. Use the reserved `ops-` prefix for management instances, volumes and profiles. Workload manifests cannot declare those names or attach those volumes. The reconciler also checks managed storage inherited from observed profiles and protects configured launch-volume aliases within their pool.

## Bootstrap

1. Confirm the Incus version, server certificate identity, project, effective volume namespace, storage driver and required API extensions. Keep a working break-glass connection throughout setup.
2. Provision the private credential, journal, broker state, policy, acknowledgment, socket and launch volumes described in [Secrets and trust](../architecture/SECRETS.md). Use the volume file API to populate credential files with mode `0600` and the broker high-water directory with mode `0700` for the process identity. Mount credentials read-only and use separate files for the Git token, Incus client key, server pin and provider token.
3. Import the verified release by digest and create the stopped management instances outside the Git manifests they will reconcile. Verify the origin and digest of the launch wrapper and provision it in its own versioned volume. Keep the instances stopped while checking that their attachments resolve to the intended project and volumes.
4. Save the controller UUID and broker epoch with the private deployment configuration. On fresh volumes use `reconcile run --initialize-journal` and `broker run --initialize-state` once. `--initialize-journal` needs the cluster ID described below; bootstrap creates it, and a start without it fails before the journal is created. Remove both initialization flags from subsequent starts, including restart after a successful setup. A missing journal or high-water state during restart is a recovery incident.
5. Start the broker, then start the reconciler in read-only mode to validate source and observation. The broker can wait for the first policy. Enable apply after checking the project and source, then verify policy acknowledgment and a disposable workload. Enable power changes only within the intended single-writer project. Manage the roles from the external admin client.

## Re-bootstrap after the breaking credential release

[ADR-044](../adr/044-management-credentials-bootstrap-input.md) removes the legacy credential declarations (`IncusOps.spec.credentials`, `SecretProvider.spec.doppler.tokenRef`) without a migration. An existing deployment is therefore deleted and bootstrapped again. The journal facts (bindings, policy pins and incarnation IDs) are lost, and the new reconciler adopts the workloads automatically. In this order:

1. Stop apply and keep a copy of the reviewed Git revision and the bootstrap inputs.
2. Delete both management roles and any upgrade worker instance.
3. Delete every `ops-` custom volume that the deployment owns.
4. Detach the `ops-` devices from workload instances.
5. Remove every `user.incus-ops.*` key from workload instances and volumes, including `user.incus-ops.deletion-policy`. A leftover key reads as a foreign or broken marker and blocks automatic adoption.
6. Run `incus-ops bootstrap` with the existing inputs: the Incus client certificate and key, the optional Git token and the Doppler broker tokens, as flags or `INCUS_OPS_*_FILE`. Bootstrap writes the fixed `ops-credentials` volume.
7. Verify the deployment status and a disposable workload before resuming normal reconciliation.

## Cluster ID

The reconciler binds its journal to the cluster-wide server key `user.ui.incus-ops.cluster-id`, a canonical lower-case UUID. It reads the value from `GET /1.0` over the pinned, authenticated connection. Incus shows only `user.ui.*` server keys to identities without `can_view_sensitive` on the server, so project-restricted reconcilers can read the ID too. The ID is not a credential; TLS verification against the server pin still authenticates the server.

Normal reconciliation never creates or changes the ID, and a malformed value stops the reconciler before it opens the journal or changes Incus. Bootstrap keeps a valid existing ID and otherwise creates one; its plan shows the action. Creating the ID patches only this key with an ETag guard and needs permission to edit the server configuration; a restricted identity fails until an unrestricted bootstrap or admin has created it. All deployments of one cluster, including member-scoped ones, share the ID; their journals stay separate through controller and source. The deployment status keeps reporting the pinned server key as `serverId`, so readback clients verify it against their own pin.

Earlier releases bound the journal to the public key of the pinned server certificate. The first start of a newer release migrates such a journal automatically: it opens the whole journal under the current pin's key binding, creates a missing cluster ID, re-reads it, keeps every entry, revision and snapshot and rewrites only the binding. A journal bound to a different key or cluster fails closed, and a missing ID without such a journal is not created. Incus checks the ETag outside its update transaction, so when several deployments of one cluster upgrade at the same time, let one bootstrap plan or apply create the ID first. After the migration, a server key rotation needs only the updated pin. Adoption approvals include the binding, so plans made before the migration need a new review. A downgrade to a release that binds to the server key cannot open a migrated journal.

A restore of the same cluster keeps its server configuration and therefore its ID. An independent clone must get a new ID before its reconciler starts: remove or replace `user.ui.incus-ops.cluster-id` on the clone, otherwise the clone would accept a copy of the original journal.

## Recover from a management process exit

incus-ops derives `boot.autostart=true` and `boot.autorestart=true` for both `Running` management roles from the management manifest ([ADR-037](../adr/037-power-policy-host-start.md)); do not set them by hand or in the manifest. The bootstrap entrypoint flags are restart-safe: an existing journal or broker state is reopened, not initialized again. Run each role as the OCI entrypoint or make its entrypoint wrapper exit when the role exits. Incus 7.7 retries an unexpected instance exit up to ten times in one minute. An explicit Incus stop holds the instance stopped while the daemon stays up. Broker and reconciler need no start order: the reconciler retries an unavailable broker. [Pinned Incus boot option definitions](https://github.com/lxc/incus/blob/v7.7.0/internal/instance/config.go#L97-L128)

After a broker restart, verify a fresh acknowledgment for the expected epoch, generation, digest and bindings. After a reconciler restart, verify the expected journal scope and current Git revision. If restart attempts stop or state cannot be reopened, inspect the stopped role and use the recovery steps below. Keep the existing journal and broker state during that recovery.

## Capture a coordinated checkpoint

1. Pause the reconciler and settle any pending native operation before taking a restorable checkpoint. If disposition is uncertain, preserve the current files and inventory while investigating ownership and the live postcondition.
2. Record the most recent policy publication and broker acknowledgment, including epoch, generation and digest. Keep that evidence separately from the volume backups for independent freshness verification. Stop the broker and record the clean stop and the checkpoint time. Quiesce application writes as needed for a consistent application backup.
3. Export the journal, launch contract volume, broker high-water state, policy, private credentials and other non-reconstructible management volumes as one checkpoint. The journal stores the expected digest of each current launch contract. Preserve owners and modes and protect the backup as credential material. Keep an encrypted, independently recoverable offsite copy with checksums and a separate decryption credential. Back up application instances and retained data volumes separately. An IncusOS system backup is a separate artifact and includes encryption keys.
4. Record the controller UUID, the `user.ui.incus-ops.cluster-id` value, authoritative Incus server key, Git URL/ref/path, effective project, checkpoint time, journal schema compatibility and verified release and wrapper digests. Leave socket listeners and acknowledgment files out of the restore set. The broker recreates them when its current policy is accepted.

For native custom volumes, the Go client can create an export with `CreateStorageVolumeBackup` and download it with `GetStorageVolumeBackupFile`. Use a new protected destination. Record whether the archive includes snapshots and whether it uses a storage-driver-specific format. A native snapshot on its own shares the disk's failure domain. [Incus volume backups](https://linuxcontainers.org/incus/docs/main/howto/storage_backup_volume/). [IncusOS system backup](https://linuxcontainers.org/incus-os/docs/main/reference/system/backup/).

## Upgrade

1. Capture the coordinated checkpoint and verify the replacement release and wrapper. Keep the prior image, wrapper and backup until compatibility and data checks pass.
2. Start the updated broker with the existing high-water state and policy volumes. Confirm its acknowledgment matches the expected epoch, generation and digest.
3. Start the updated reconciler with the existing journal and verify it opens the expected scope and sees the accepted Git source. Re-enable apply after checking native Incus operations and ownership. Verify an existing workload's data and readiness.
4. Migrate a workload's wrapper under its authorized restart policy. Keep old wrapper volumes while instances use them. Use the rollback procedure below if a management binary must be replaced with an earlier release.

## Roll back a management binary

1. Pause apply, verify that native mutations have completed and capture the current coordinated checkpoint. Hold Git at the reviewed revision during validation and keep the original writer stopped. Verify the earlier release and wrapper digests.
2. Start the earlier reconciler against a writable copy of a compatible journal, with the original scope and both apply and initialization disabled. An inspection start can persist the verified Git snapshot into that copy. For a build from before persisted desired snapshots, use the matching pre-upgrade journal. That build can reject a newer journal as `operation journal is unavailable` even when the numeric schema is unchanged.
3. Keep the latest independently verified broker policy and high-water state when replacing the broker binary. Start with empty acknowledgment and socket directories. Require a fresh acknowledgment for the exact expected epoch, generation, digest and bindings. Keep issuance paused if the earlier broker cannot accept the current state or if policy freshness is uncertain.
4. Compare the journal's accepted revision, settled ownership and launch contracts with the live inventory. Resolve differences introduced since the checkpoint while apply remains paused. Enable apply after those checks pass, verify the existing workload and retained data, and keep the newer checkpoint for recovery.

The rollback exercise verified journal compatibility and retained app data on Debian/Kairos and on a separate IncusOS VM. The broker exercise on the XPS also verified that reverting the binary while keeping current high-water state preserves revocations. [Rollback acceptance evidence](https://github.com/sphr2k/incus-ops/issues/16#issuecomment-7436195173)

## Recover

1. Keep apply paused and hold the original writer stopped. Checkpoint the current environment before any replacement. Use the external admin credential to verify the server and inventory independently of the checkpoint.
2. Compare the restored policy and high-water state against the independent freshness evidence and any revocations since the checkpoint. A mutually consistent older journal, policy and broker state can hide a later revocation. Keep secret issuance offline when you cannot establish freshness. Preserving an old acknowledgment or restoring all files together does not prove freshness.
3. Use `CreateStoragePoolVolumeFromBackup` to import application data and management archives as new volumes. Verify names, ownership, file modes and expected data before attaching them. Retain the original volumes until verification and approval for cleanup. Start with empty socket and acknowledgment volumes. Configure the broker and reconciler to use the same replacement socket volume, and configure the reconciler to use the restored launch contract volume. Schedule any needed workload stop or remount under the authorized restart policy. Existing bind mounts retain their original backing volumes until remounted.
4. Reopen the journal using the original controller UUID, Git URL/ref/path, project and cluster ID. A restore of the same cluster keeps its `user.ui.incus-ops.cluster-id`; check it before the reconciler starts. A new endpoint or server key can use the journal when the cluster ID and the other binding fields match. An independent clone of the cluster gets a new cluster ID before it starts its own reconciler, so it cannot open the original journal. A different cluster or a missing journal requires an explicit ownership recovery and credential review. The binding is checked when the journal opens. Initializing a new journal does not reconstruct ownership from markers.
5. If the reconciler reports `secret_launch_contract_unavailable` for a checkpointed binding, keep the workload stopped and recover the contract files that match the journal. A fresh broker acknowledgment verifies policy readiness while the launch contract has its own digest check.
6. Check native ownership and data from the external admin client. With restored credentials and initialization flags absent, start the broker only after establishing policy freshness. Confirm a fresh acknowledgment. Start the reconciler without `--apply`. It can still verify and record an acceptable Git revision in its local journal, so preserve the checkpoint and hold the source at the reviewed revision during inspection.
7. Re-enable writes after the journal, expected source and ownership agree. Verify the same workload data, policy generation and application behavior. Record the recovery time from starting the restore to these checks and record the checkpoint age and any data loss separately. Exercise recovery regularly against disposable resources.

Use a separate, explicitly authorized workflow for IncusOS system restore because it can replace system settings and encryption keys. Recovery of an application instance or VM backup and restore on a newly keyed server are distinct tests.

## Inventory legacy file-transport volumes

Current releases use broker RPC through `ops-broker-control`.
Releases that still provide `-import-policy-dir` require the complete old
policy to migrate existing high-water state. Complete that transition
before upgrading to a release without the import.
The [Incus 7.7 fixture](../../projects/incus-ops/.ci/broker-control-rpc/migrate.sh)
checks that the current broker refuses persisted file-transport state.

For an already migrated site, prepare a retirement plan for exactly
`ops-policy` and `ops-broker-ack` where present. Record the Incus version and
the exact runtime image digests for the installed, upgrade and supported
rollback releases. Check instance devices, profiles, bootstrap inputs and
the supported recovery checkpoints for each volume. In particular, verify
that recovery of the current broker retains its verified high-water state
and revocations and can run without the legacy policy and ACK.

Read the inventory from an identity that can see the full scope. Use native
GETs for the project, storage pool, volume and snapshots. Record the project,
pool, type, name, creation timestamp, bootstrap owner and references for
each candidate. Re-read the exact volume if the inventory has changed during
the review. Keep an unresolved inventory, references or snapshots as an
explicit retention reason. The deployment's `volumeMaintenance` summary
reports management volumes with and without observed native references.

For example, select the reviewed remote, project and pool before querying
the custom-volume collection. Keep the output private. An empty array from
a filtered identity is insufficient evidence.

```bash
incus query "$remote:/1.0/storage-pools/$pool/volumes/custom?project=$project&recursion=1" |
  jq -e --arg project "$project" '
    if type != "array" then error("incomplete volume inventory") else . end
    | map(select(.name == "ops-policy" or .name == "ops-broker-ack"))
    | if any(.[]; .project != $project or (.used_by | type) != "array"
         or (.created_at // "") == "" or (.created_at | startswith("0001")))
      or (map(.name) | unique | length) != length
      then error("unverified legacy volume identity") else . end
    | map({name, project, created_at, used_by,
           owner: .config["user.incus-ops.bootstrap-owner"]})
  '
```

For each matching name, read
`/1.0/storage-pools/{pool}/volumes/custom/{name}/snapshots?project={project}`
and preserve the record if the result is incomplete. An absent bootstrap
owner requires separate provenance evidence before the operator can propose
retirement.

| Synthetic observation | Retirement decision |
| --- | --- |
| `ops-policy` has no mounts and the site still needs the one-time import | Retain for migration. |
| `ops-broker-ack` has no mounts and the pre-RPC release is still in the supported recovery scope | Retain for recovery. |
| A candidate has a native reference, a snapshot or incomplete readback | Retain and resolve the reference, snapshot or inventory before review. |
| An unmounted `ops-journal` is present beside the legacy volumes | Retain as durable management state. |
| The RPC migration has converged, backup and recovery verification have passed, and the exact legacy volume has complete inventory with zero references and snapshots | Submit the exact volume for separate retirement approval. |

Keep the real plan and evidence in the private deployment repository. The
approved list must match the re-read volume identity at retirement time.
The automatic file-projection collector leaves these management volumes
protected. This procedure grants no deletion authority.

Retired operation outcomes extend the journal entry format. Keep a
compatible pre-upgrade checkpoint for rollback to releases that predate
those outcomes. Validate earlier binaries on a copy of that checkpoint.
