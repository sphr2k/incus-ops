# Native Doppler acceptance on Debian/Kairos

This fixture exercises the three release roles on a standalone Debian 13/Kairos amd64 host with Incus 7.7. It serves a synthetic KYAML commit over authenticated Git HTTPS and stages a native OCI container. The fixture compares the exact published policy and broker ACK with the launch contract and the workload's binding-specific read-only Unix socket mount. The selected Doppler mode determines whether the app runs. [Acceptance issue #15](https://github.com/sphr2k/incus-ops/issues/15)

This is the historical acceptance fixture for the Unix management transport and broker-side Doppler resolution. To reproduce it, use the [acceptance source revision](https://github.com/sphr2k/incus-ops/commit/ff641c66dc9d7b0946f5a01218d5ab4ee1ec2dbe) and follow its build instructions. Current runtime acceptance is tracked in [#539](https://github.com/sphr2k/incus-ops/issues/539).

Build the management runtime, workload init and test harness from the same checkout using the pinned toolchain.

```sh
revision=$(git rev-parse HEAD)
GOOS=linux GOARCH=amd64 mise exec -- ./scripts/build "$revision" /tmp/incus-ops-runtime incus-ops-runtime
GOOS=linux GOARCH=amd64 mise exec -- ./scripts/build "$revision" /tmp/incus-ops-init incus-ops-init
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 mise exec -- go build -trimpath \
  -o /tmp/incus-ops-doppler-acceptance ./experiments/doppler-acceptance
```

Run on the authorized test host from an executable directory. The test runner needs local Incus administrator access and reads the native server certificate and the host's public CA bundle. Supply the host's existing private Incus HTTPS endpoint. OCI image pulls go to Docker Hub and the broker connects to the real Doppler API. Use a host where temporary pools, projects, bridges and project-restricted trust entries may be created. The fixture creates those resources with unique names and removes its own resources on normal completion or a reported test failure.

```sh
sudo ./incus-ops-doppler-acceptance -runtime-binary ./incus-ops-runtime \
  -init-binary ./incus-ops-init \
  -endpoint https://incus.example.test:8443
```

The default run generates an invalid token and requires Doppler to deny it over verified TLS. The application marker must stay absent and the broker must record the init request as `provider_unavailable`.

For the positive run, add `-token-file /private/path/to/fixture-token` using a `0600` file and a read-only service token scoped to a disposable Doppler config. Set `INCUS_OPS_PROOF_VALUE` to the synthetic value `synthetic-incus-ops-live-proof` in that config and leave `INCUS_OPS_PROOF_ABSENT` undefined. The fixture expects init to start the app with the selected value and the reconciler to repair CPU drift after the reconciler reports the launch settled. The original process, externally set field and retained volume data must survive the correction. Both modes check that the Doppler token, the fixture Git token, and the fixture value are absent from the expanded native config, launch contract, role logs, journal and broker high-water state. The live RPC probe verifies the exact accepted revision and binding and checks that the fixture value is absent from the returned status. Revoke the disposable Doppler token when finished.

Capture both release binary hashes, Incus/kernel version and printed Git revision. The positive run is required for the authorized-secret acceptance. The IncusOS-specific scenarios have a separate acceptance lane in #15.

## Restart policy and health on a disposable VM

In a dedicated VM named `issue17-incus` running standalone Incus 7.7, invoke
the fixture with `-local-file -recovery restart` and then with
`-local-file -recovery opt-out`. Both runs use synthetic credentials and
v1alpha2 manifests. The first run kills fixture processes, exercises the
crash backoff and broker authorization, and restarts the **entire Incus daemon**
to check management boot order and workload recovery. Never run this mode
against a shared or production daemon. The second run proves a one-shot launch
and a Down health transition after exit with crash recovery disabled.
