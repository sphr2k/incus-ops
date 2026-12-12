# Switching a deployment to cluster mode

[`management.yaml`](management.yaml) is the [monitoring example's](../monitoring/gitops/management.yaml) management declaration after the switch to cluster mode. The deployment ran on member `xps` (bootstrapped with `--cluster-member xps`) and enrolls a second member `oci`. Values are synthetic.

To switch an existing deployment, commit in one revision:

1. `IncusOps.spec.cluster` with `standaloneMember` set to the member the deployment runs on, and one entry per member.
2. `spec.placement.member` on every Instance and StorageVolume: the management roles and every existing resource on the standalone member, new resources on any enrolled member.
3. On a `v1alpha3` IncusOps, `spec.prune: false` (cluster mode does not prune).

The running release must already know `spec.cluster`; a revision that also changes the management image is decoded by the old release, which rejects the field. Before the switch, set the member config key `user.incus-ops.enrollment` of the standalone member to its enrollment UUID (an Incus administrator action; the restricted management identity cannot write member config).

The reconciler accepts the revision as a management handoff. The handoff worker checks, before it stops anything, that both roles run on the standalone member and the reconciler runs as `-cluster-member xps`, that every approved pool is a `dir` pool on its member, and that the standalone member carries the declared enrollment marker. It then writes the enrollment to `/ops-handoff/cluster-config.json` and replaces `-cluster-member xps` by `-cluster-config /ops-handoff/cluster-config.json` while both roles are stopped. The reconciler migrates its journal on its first start in cluster mode. See [CLUSTER-DEPLOYMENT.md](../../../../docs/architecture/CLUSTER-DEPLOYMENT.md#5-transition-upgrades-and-observability).

A fresh bootstrap of this snapshot with `--cluster-member xps` starts the reconciler in cluster mode directly.
