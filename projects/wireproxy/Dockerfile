FROM --platform=$BUILDPLATFORM golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build
WORKDIR /src
ADD --checksum=sha256:021d82fc8e9620fd09ab72427d71f25aaf4c05ed5010d86eaae1346577e43e7b https://codeload.github.com/windtf/wireproxy/tar.gz/e00074911d2e8b23bac6b74703fa1a2b522cff2b /tmp/wireproxy.tar.gz
COPY reverse-udp.patch /tmp/reverse-udp.patch
RUN tar -xzf /tmp/wireproxy.tar.gz --strip-components=1 && \
    git apply --unidiff-zero /tmp/reverse-udp.patch
ENV CGO_ENABLED=0
RUN go test ./...
ARG TARGETARCH
RUN GOOS=linux GOARCH="$TARGETARCH" go build -trimpath -ldflags="-s -w" -o /wireproxy ./cmd/wireproxy

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS runtime
COPY --from=build /wireproxy /usr/bin/wireproxy
COPY --from=build /src/LICENSE /usr/share/doc/wireproxy/LICENSE
USER 65532:65532
ENTRYPOINT ["/usr/bin/wireproxy"]
CMD ["--config", "/etc/wireproxy/config"]

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS edge
RUN apk add --no-cache iproute2 nftables wireguard-tools-wg
ENTRYPOINT ["/usr/bin/wg"]
CMD ["--version"]
