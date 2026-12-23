# syntax=docker/dockerfile:1

# One Dockerfile, two images:
#   docker build --target gateway -t shadowgate .
#   docker build --target mock    -t shadowgate-mock .
# The gateway is the last stage, so a plain `docker build .` builds it.

FROM golang:1.26 AS deps
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# Static binaries (no cgo), so the runtime image needs no libc. -trimpath keeps local paths out of the binary.
FROM deps AS build-gateway
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gateway ./cmd/gateway

FROM deps AS build-mock
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/upstream ./mock/upstream

# Distroless: no shell or package manager, and the nonroot user. Both servers listen on ports above 1024.
FROM gcr.io/distroless/static-debian12:nonroot AS mock
COPY --from=build-mock /out/upstream /upstream
EXPOSE 9001
ENTRYPOINT ["/upstream"]

FROM gcr.io/distroless/static-debian12:nonroot AS gateway
COPY --from=build-gateway /out/gateway /gateway
# The default config is the compose stack's: it expects upstreams reachable as primary, canary and shadow, as in
# docker-compose.yml. Anywhere else those names do not resolve and every request gets a 502, so mount your own
# config over /etc/shadowgate. Mount the directory rather than the file, so that edits followed by SIGHUP are seen
# (editors often replace the file, which a single-file bind mount does not follow).
COPY deploy/config.yaml /etc/shadowgate/config.yaml
EXPOSE 8080 9090
ENTRYPOINT ["/gateway"]
CMD ["-config", "/etc/shadowgate/config.yaml"]
