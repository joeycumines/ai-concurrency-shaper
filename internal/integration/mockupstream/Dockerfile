# syntax=docker/dockerfile:1

# Static simulator binary built with CGO disabled.
FROM golang:1.27.4 AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -o /out/mockupstream ./internal/integration/mockupstream

# Minimal scratch rootfs: the simulator needs no shell, certificates, or user files.
FROM scratch

COPY --from=build /out/mockupstream /mockupstream

USER 65532:65532

EXPOSE 18080 18081

ENTRYPOINT ["/mockupstream", "-listen", ":18080", "-control", ":18081"]
