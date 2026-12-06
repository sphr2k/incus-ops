FROM --platform=$BUILDPLATFORM rust:1.93.1-slim-bookworm@sha256:5b9332190bb3b9ece73b810cd1f1e9f06343b294ce184bcb067f0747d7d333ea AS build
RUN cargo install --locked --version 0.7.8 cargo-auditable
WORKDIR /src
ADD --checksum=sha256:9fb90b7cf3fb9a4f0312b9181c692e42dc83a741f032c64bed02ebc8092d2943 https://codeload.github.com/AkinoKaede/asport/tar.gz/980c3d4d8abaf8f45800b0704dfd4bc552b2e53e /tmp/asport.tar.gz
COPY reuse-tcp-address.patch udp-session-lock-order.patch /tmp/
RUN apt-get update && apt-get install -y --no-install-recommends patch && rm -rf /var/lib/apt/lists/* \
    && tar -xzf /tmp/asport.tar.gz --strip-components=1 \
    && patch -p1 < /tmp/reuse-tcp-address.patch \
    && patch -p1 < /tmp/udp-session-lock-order.patch
COPY Cargo.lock /src/Cargo.lock
ARG TARGETARCH
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) arch=x86_64 ;; \
      arm64) arch=aarch64 ;; \
    esac; \
    target="$arch-unknown-linux-gnu"; \
    linker="$arch-linux-gnu-gcc"; \
    if [ "$(dpkg --print-architecture)" != "$TARGETARCH" ]; then \
      apt-get update && apt-get install -y --no-install-recommends "gcc-$(printf %s "$arch" | tr _ -)-linux-gnu" "libc6-dev-$TARGETARCH-cross"; \
    fi; \
    rustup target add "$target"; \
    cargo auditable build --config "target.$target.linker='$linker'" --locked --release --package asport-server --target "$target"; \
    cp "target/$target/release/asport-server" /asport-server; \
    readelf --section-headers --wide /asport-server | grep -Eq '[[:space:]]\.dep-v0[[:space:]]+PROGBITS[[:space:]]'

FROM scratch AS binary
COPY --from=build /asport-server /asport-server
COPY --from=build /src/LICENSE /LICENSE

FROM cgr.dev/chainguard/glibc-dynamic:latest@sha256:4f076ea9e26eb05353ab8aa0af7c43f0f6086152a52dc30b212dbdd7147565c3 AS runtime
COPY --from=binary /asport-server /usr/bin/asport-server
COPY --from=binary /LICENSE /usr/share/doc/asport/LICENSE
ENTRYPOINT ["/usr/bin/asport-server"]
