# ADR-026 — Source CI, release evidence and deployment ownership

**Status:** Accepted.

## Context

Incus Ops publishes multiple artifact families. Shared CI provides the build and
evidence machinery. A private GitOps repository operates the deployed release.
Fast feedback depends on running independent checks in parallel and on checking
each source input once. Release acceptance depends on preserving the connection
between required source checks, verified artifacts and actual convergence.

## Decision

- The source repository owns build inputs, component-specific smoke and native
  integration scenarios, and the required checks for each change. The protected
  gate evaluates applicable checks for the exact PR head using trusted base
  code. Workflow trigger coverage and gate coverage must agree.
- Shared CI owns toolchains, caches, generic builds, and release evidence
  generation and verification. Coordinated artifacts from the same Go module
  and source revision share one complete source check. Independent artifact
  smoke and evidence still gate publication. Standalone callers run the
  required source check for their module. Cache hits carry no proof of success.
- The deployment repository owns concrete signer policy, release compatibility,
  the desired pins, and fresh readback of its own target. Release notifications
  and catch-up use the same release qualification, including proof of the actual
  installer tied to the immutable release. Dependency scanning has its own
  cadence. Promotion and rollout remain serialized per target.

## Consequences

Shared workflow updates reach consumers through reviewed immutable pins.
A change to the workflow signer must be coordinated with consumer policy so
existing deployments remain verifiable during adoption. Component checks and
private runtime assertions stay with their owning code and configuration.
This decision extends [ADR-022](022-semver-releases.md) and
[ADR-023](023-agent-autopilot.md). GitHub Issues own implementation and
acceptance.
