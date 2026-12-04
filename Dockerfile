# syntax=docker/dockerfile:1

# Build arguments carry build metadata only. Never pass a credential as one:
# every secret reaches the process at run time through its own environment
# variable, never through the image.

ARG GO_VERSION=1.26
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION
ARG COMMIT
ARG DATE
WORKDIR /src
# Dependencies are pinned by go.sum and verified before anything is compiled,
# so the build cannot silently resolve a different module version.
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY cmd ./cmd
COPY internal ./internal
RUN set -eux; \
    ldflags="-s -w \
      -X github.com/codeasier/go-router/internal/version.Version=${VERSION} \
      -X github.com/codeasier/go-router/internal/version.Commit=${COMMIT} \
      -X github.com/codeasier/go-router/internal/version.Date=${DATE}"; \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
      go build -trimpath -ldflags "$ldflags" -o /out/go-router ./cmd/go-router; \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
      go build -trimpath -ldflags "$ldflags" -o /out/go-router-dashboard ./cmd/go-router-dashboard

# The runtime image has no shell, no package manager, no interpreter and no
# root account: the static binaries, the system trust store and the licence
# texts only. Run it with --read-only and mount a writable volume for the
# dispatch journal; see docs/deployment.md.
FROM gcr.io/distroless/static-debian12:nonroot AS runtime
COPY --from=build /out/go-router /usr/local/bin/go-router
COPY LICENSE NOTICE /usr/share/doc/go-router/
USER nonroot:nonroot
WORKDIR /var/lib/go-router
# Informational only. The inference listener of a provider or synthetic mode
# must be a numeric loopback address, so a port cannot be published; share the
# host network namespace or a sidecar's instead.
EXPOSE 20128
ENTRYPOINT ["/usr/local/bin/go-router"]

FROM gcr.io/distroless/static-debian12:nonroot AS dashboard
COPY --from=build /out/go-router-dashboard /usr/local/bin/go-router-dashboard
COPY LICENSE NOTICE /usr/share/doc/go-router/
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/go-router-dashboard"]
