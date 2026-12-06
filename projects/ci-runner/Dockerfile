ARG RUNNER_IMAGE=ghcr.io/actions/actions-runner:2.338.2@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300
FROM --platform=$BUILDPLATFORM $RUNNER_IMAGE AS tools
ARG TARGETARCH
ARG GH_VERSION=2.106.1
ARG INCUS_VERSION=7.7.0

RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) \
        incus_arch=x86_64; \
        gh_sha=1bbab1a7006c882dcfb729ea48dd592958b0a681b38da26692018f941955266d; \
        incus_sha=e828b61eac8b23d98d5f576eebcdda1419f7caca9632bd64bbef76bdeafb752f ;; \
      arm64) \
        incus_arch=aarch64; \
        gh_sha=b661012cb007e5bb27ddc95946c1a4280d266f93af0c99cae7623b7480b72024; \
        incus_sha=8d17f7bbe1e59d3b3bd613d5051776d31337d0995ae36e7a3acf33b7636ea47e ;; \
      *) printf 'Unsupported architecture: %s\n' "$TARGETARCH" >&2; exit 1 ;; \
    esac; \
    gh_asset="gh_${GH_VERSION}_linux_${TARGETARCH}"; \
    mkdir /tmp/runner-tools; \
    cd /tmp/runner-tools; \
    curl -fsSL "https://github.com/cli/cli/releases/download/v${GH_VERSION}/${gh_asset}.tar.gz" -o gh.tar.gz; \
    curl -fsSL "https://github.com/lxc/incus/releases/download/v${INCUS_VERSION}/bin.linux.incus.${incus_arch}" -o incus; \
    printf '%s  gh.tar.gz\n%s  incus\n' "$gh_sha" "$incus_sha" | sha256sum --check; \
    tar -xzf gh.tar.gz --strip-components=2 "${gh_asset}/bin/gh"; \
    chmod 0755 gh incus

FROM $RUNNER_IMAGE AS runtime
USER root
RUN gpasswd --delete runner sudo
COPY --from=tools /tmp/runner-tools/gh /tmp/runner-tools/incus /usr/local/bin/
COPY --chmod=0755 start.sh /usr/local/bin/ci-runner
USER runner
ENTRYPOINT ["/usr/local/bin/ci-runner"]
