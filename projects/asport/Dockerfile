FROM rust:1.93.1-slim-bookworm@sha256:5b9332190bb3b9ece73b810cd1f1e9f06343b294ce184bcb067f0747d7d333ea AS build
WORKDIR /src
ADD --checksum=sha256:9fb90b7cf3fb9a4f0312b9181c692e42dc83a741f032c64bed02ebc8092d2943 https://codeload.github.com/AkinoKaede/asport/tar.gz/980c3d4d8abaf8f45800b0704dfd4bc552b2e53e /tmp/asport.tar.gz
COPY reuse-tcp-address.patch /tmp/reuse-tcp-address.patch
RUN apt-get update && apt-get install -y --no-install-recommends patch && rm -rf /var/lib/apt/lists/* \
    && tar -xzf /tmp/asport.tar.gz --strip-components=1 \
    && patch -p1 < /tmp/reuse-tcp-address.patch
RUN cargo build --locked --release --package asport-server

FROM scratch AS binary
COPY --from=build /src/target/release/asport-server /asport-server
COPY --from=build /src/LICENSE /LICENSE

FROM cgr.dev/chainguard/glibc-dynamic:latest AS runtime
COPY --from=binary /asport-server /usr/bin/asport-server
COPY --from=binary /LICENSE /usr/share/doc/asport/LICENSE
ENTRYPOINT ["/usr/bin/asport-server"]
