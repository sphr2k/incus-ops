# Third-party notices and sources

incus-ops is distributed under [Apache-2.0](../LICENSE). The [notices archive](../projects/incus-ops/cmd/incus-ops/kodata/third-party-notices.tar.gz) accompanies the reusable OCI image at `/var/run/ko/third-party-notices.tar.gz`. Include it alongside any separately distributed executable. It contains the project license, upstream notices for Go modules, the generated ESO Doppler client and ExternalDNS Cloudflare adapter, the PKI helpers copied from cert-manager, and the Go toolchain, exact source links and the SPDX inventories already supplied with each platform of the OCI base image used to generate the archive.

The linked COSI Runtime and Sidero Labs modules use MPL-2.0. Their unmodified corresponding source is available from the exact module ZIP links in `manifest.json`. The base image records the Wolfi baselayout as MIT, the CA bundle as MPL-2.0 and MIT, and tzdata as CC-PDDC. The archive retains the vendor’s SPDX declarations and available source URLs for the base packages.

Regenerate the archive after a linked dependency, Go toolchain or base image change. Build an unpushed management OCI layout with [Dockerfile.management](../projects/incus-ops/Dockerfile.management), then extract the runtime and init executables for amd64 and arm64. Build the two matching CLI executables from the same commit using the pinned Go toolchain. Pass all six executables and the layout from the Go module directory.

```sh
cd projects/incus-ops
python3 scripts/generate-third-party-notices.py \
  --binary /path/to/incus-ops-linux-amd64 \
  --binary /path/to/incus-ops-linux-arm64 \
  --binary /path/to/incus-ops-runtime-linux-amd64 \
  --binary /path/to/incus-ops-runtime-linux-arm64 \
  --binary /path/to/incus-ops-init-linux-amd64 \
  --binary /path/to/incus-ops-init-linux-arm64 \
  --oci-layout /path/to/oci-layout \
  --out cmd/incus-ops/kodata/third-party-notices.tar.gz
```

The generator checks the management executable digests against the actual image layers and the linked module checksums against the Go module archive. It records the upstream and generated source checksums for the patched ESO and ExternalDNS sources and the checksums of the copied cert-manager files. The build test checks that the committed notices still match the toolchain, base image reference, project license and Linux binary module metadata. The committed archive records a base-image snapshot. The current Chainguard SPDX files ship in the runtime layers under `/var/lib/db/sbom`.
