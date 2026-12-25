# syntax=docker/dockerfile:1

# Test driver for the ChatGPT subscription suite. It also carries harnessctl,
# which the certificate, credential and OAuth seed services run.
FROM golang:1.27.5 AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    set -eu; \
    CGO_ENABLED=0 go test -c -o /out/integration.test ./internal/integration/chatgpt-subscription; \
    CGO_ENABLED=0 go build -o /out/harnessctl ./internal/integration/harnessctl

FROM alpine:3.25

RUN apk add --no-cache ca-certificates openssh-client

COPY --from=build /out/integration.test /usr/local/bin/integration.test
COPY --from=build /out/harnessctl /usr/local/bin/harnessctl

ENTRYPOINT ["/usr/local/bin/integration.test", "-integration", "-test.v"]
