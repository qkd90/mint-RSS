# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web ./web
COPY seed ./seed
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG BUILD_TIME=
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X main.buildVersion=${VERSION} -X main.buildTime=${BUILD_TIME}" -o /out/mint-rss . \
    && mkdir -p /out/data /out/tmp

RUN set -eu; \
    case "$TARGETARCH" in \
        amd64) platform=x64; sha256=95ccbc0268d54307cd4c1c5f2ab67da8f8819d61010a87814c814d69079e56cc ;; \
        arm64) platform=arm64; sha256=e0065f0454c4fe3745970b4389068413a1a0497b28da902b78a8f1624305a981 ;; \
        *) echo "Unsupported QoderCN CLI architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    wget -O /tmp/qoder.tar.gz "https://static.qoder.com.cn/qoder-cli-cn/releases/1.1.109/qoderclicn-linux-$platform.tar.gz"; \
    echo "$sha256  /tmp/qoder.tar.gz" | sha256sum -c -; \
    mkdir /out/qoder; \
    tar -xzf /tmp/qoder.tar.gz -C /out/qoder; \
    mv /out/qoder/qoderclicn /out/qodercn

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/mint-rss /mint-rss
COPY --from=build /out/qodercn /usr/local/bin/qodercn
COPY --from=build /out/qoder/ /usr/share/doc/qodercn/
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build --chmod=1777 /out/tmp /tmp
USER 65532:65532
ENV HOME=/data MINT_LISTEN=:8080 MINT_DB=/data/mint-rss.db
EXPOSE 8080
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s CMD ["/mint-rss", "healthcheck"]
ENTRYPOINT ["/mint-rss"]
