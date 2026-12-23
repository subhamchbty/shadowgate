# syntax=docker/dockerfile:1

# One Dockerfile, two images:
#   docker build --target weir -t weir .
#   docker build --target mock -t weir-mock .
# weir is the last stage, so a plain `docker build .` builds it.
#
# The build stages run on the build machine's platform and cross-compile for the target one, so a multi-platform
# build (docker buildx build --platform linux/amd64,linux/arm64) needs no emulation.

FROM --platform=$BUILDPLATFORM golang:1.26 AS deps
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# Static binaries (no cgo), so the runtime image needs no libc. -trimpath keeps local paths out of the binary.
# .git is not copied in, so the version comes from the VERSION build argument; without one the binary reports "dev".
FROM deps AS build-weir
ARG TARGETOS TARGETARCH VERSION
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /out/weir ./cmd/weir

FROM deps AS build-mock
ARG TARGETOS TARGETARCH
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/upstream ./mock/upstream

# Distroless: no shell or package manager, and the nonroot user. Both servers listen on ports above 1024.
FROM gcr.io/distroless/static-debian12:nonroot AS mock
COPY --from=build-mock /out/upstream /upstream
EXPOSE 9001
ENTRYPOINT ["/upstream"]

FROM gcr.io/distroless/static-debian12:nonroot AS weir
COPY --from=build-weir /out/weir /weir
# The default config is the compose stack's: it expects upstreams reachable as primary, canary and shadow, as in
# docker-compose.yml. Anywhere else those names do not resolve and every request gets a 502, so mount your own
# config over /etc/weir. Mount the directory rather than the file, so that edits followed by SIGHUP are seen
# (editors often replace the file, which a single-file bind mount does not follow).
COPY deploy/config.yaml /etc/weir/config.yaml
EXPOSE 8080 9090
ENTRYPOINT ["/weir"]
CMD ["-config", "/etc/weir/config.yaml"]
