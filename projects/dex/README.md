# Dex for Incus OIDC

Dex is a standalone workload managed by incus-ops. It keeps its signing keys, OAuth grants and refresh tokens in SQLite on the retained `dex-data` volume. The image applies the [Incus 7.7 compatibility patch](https://github.com/dexidp/dex/issues/5213) to a pinned upstream revision. The patch leaves the ID-token hash intact. Remove it once the chosen upstream combination passes both Incus flows.

## Build and smoke test

```sh
projects/dex/build.sh --test
projects/dex/build.sh -t incus-ops-dex:local
projects/dex/smoke.sh incus-ops-dex:local
```

The SQLite refresh patch reads the stored connector data before entering the token rotation transaction. Dex uses a single SQLite connection. The regression test exercises a refresh against SQLite itself.

Dex CI tests the patches and builds and smoke-tests OCI images on native amd64 and arm64 runners. Both builds smoke-test the exported OCI archive that is used for publication. A passing main-branch run publishes the OCI image index at `ghcr.io/sphr2k/incus-ops/dex:<commit>`. Use its index digest when choosing the image for a deployment. Ensure your Incus image importer can read the package.

## Configure a deployment

Copy [workload.yaml](workload.yaml) into the private GitOps project. It references an existing storage pool and Doppler provider. Replace the placeholder digest, URLs, Workspace group and storage pool and architecture as needed, and configure the instance's network. Keep the Cloudflare OIDC client credentials in Doppler. Set the Dex issuer behind HTTPS and ensure Incus and login clients can reach it. Register the Dex callback with the Cloudflare application, enable its Workspace groups scope and refresh-token grant, and scope the Access policy to the intended administrator group.

Dex advertises S256 but leaves global PKCE enforcement off because the Incus 7.7 device flow reaches Dex’s browser authorization step without a code challenge. The Cloudflare connector accepts a missing `email_verified` claim because the Access application is restricted to the Workspace identity provider and the administrator group. Keep that Access policy and the Dex group allowlist in place.

Mount a volume writable by Dex's container UID/GID 1001 at `/var/dex` before starting. Keep that volume across image replacements and protect its backups as signing-key material.

Before switching an Incus server, verify the Cloudflare group value and expiry and refresh behavior with a member and a nonmember. Check native Incus Web code with S256 PKCE and native CLI device login against the same public client ID. Configure Incus to request `openid,email,profile,groups,offline_access` and expect audience `incus`. Install the Incus OIDC authorization route for the exact admin group before configuring Dex as issuer, and verify existing TLS recovery access. The example only describes the Dex workload.
