# syntax=docker/dockerfile:1

ARG GO_VERSION=1.27.4
ARG ALPINE_VERSION=3.25

# Static binary built with CGO disabled (cross-compiles natively on $BUILDPLATFORM).
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS builder

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=""

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    set -eu; \
    LDFLAGS="-s -w"; \
    if [ -n "${VERSION}" ]; then \
        LDFLAGS="${LDFLAGS} -X main.version=${VERSION}"; \
    fi; \
    CGO_ENABLED=0 \
    GOOS="${TARGETOS:-linux}" \
    GOARCH="${TARGETARCH:-$(go env GOARCH)}" \
    go build -trimpath -ldflags="${LDFLAGS}" -o /out/ai-concurrency-shaper .

# Minimal scratch rootfs: updated CA certificates, tzdata, non-root user, sticky /tmp.
FROM alpine:${ALPINE_VERSION} AS rootfs

RUN set -eu; \
    apk upgrade --no-cache --no-progress --no-interactive; \
    apk add --no-cache --no-progress --no-interactive ca-certificates tzdata; \
    update-ca-certificates; \
    mkdir -p /rootfs/etc/ssl/certs /rootfs/usr/share /rootfs/tmp; \
    cp /etc/ssl/certs/ca-certificates.crt /rootfs/etc/ssl/certs/ca-certificates.crt; \
    cp -a /usr/share/zoneinfo /rootfs/usr/share/zoneinfo; \
    printf 'nonroot:x:65532:65532:nonroot:/nonexistent:/sbin/nologin\n' > /rootfs/etc/passwd; \
    printf 'nonroot:x:65532:\n' > /rootfs/etc/group; \
    chmod 0644 /rootfs/etc/ssl/certs/ca-certificates.crt /rootfs/etc/passwd /rootfs/etc/group; \
    chmod 1777 /rootfs/tmp

# Final scratch image: non-root, no shell.
FROM scratch

COPY --link --from=rootfs /rootfs /
COPY --link --from=builder /out/ai-concurrency-shaper /usr/local/bin/ai-concurrency-shaper

ENV SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt

USER 65532:65532

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/ai-concurrency-shaper"]
