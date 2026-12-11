# syntax=docker/dockerfile:1

# HTTPS JWKS mirror for the principals-and-mTLS suite.
FROM golang:1.27.4 AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o /out/jwks ./internal/integration/principals-and-mtls/jwksserver

FROM alpine:3.25

RUN apk add --no-cache ca-certificates

COPY --from=build /out/jwks /usr/local/bin/jwks

ENTRYPOINT ["/usr/local/bin/jwks"]
