# syntax=docker/dockerfile:1
# ---- Stage 1: build the grants CLI from upstream source ----
# The CLI used to be cross-compiled on a workstation by vendor-cli.sh and
# committed as bin/grants-pp-cli-linux. Nothing in the image said which
# upstream source that binary came from.
#
# Now the image builds it from one pinned upstream commit, stamped on the
# image as the label org.pubvera.cli.commit. Same pattern as pubvera-recallis
# and pubvera-retractis.
#
# PP_LIBRARY_COMMIT is declared before the first FROM so it is global. An ARG
# declared after a FROM exists only in that stage; each stage that needs the
# value re-declares it with a bare ARG and inherits this default. Declaring
# the default inside the builder stage only left the label empty on
# pubvera-recallis (measured 2026-09-24), and CI now fails on that.
ARG PP_LIBRARY_COMMIT=58edea349ce3df8a301d4d8950119487c32604b8

FROM golang:1.26-alpine AS cli-builder
ARG PP_LIBRARY_COMMIT
RUN CGO_ENABLED=0 go install -trimpath \
    github.com/mvanhorn/printing-press-library/library/health/grants/cmd/grants-pp-cli@${PP_LIBRARY_COMMIT}

# ---- Stage 2: build the Go web server ----
FROM golang:1.26-alpine AS web-builder
WORKDIR /build
# go.sum pins the hash of every module the server imports (the MCP SDK and its
# dependencies, see mcp.go). Downloading them in their own layer means a change
# to a .go file does not download them again; go mod download checks every
# module against go.sum, so a tampered module fails the build.
COPY go.mod go.sum ./
RUN go mod download
COPY main.go mcp.go opengrants.go semaphore.go version.go index.html app.js app-module.js style.css ./
# The CalVer version from the release workflow; "dev" for any other build.
# -X names the variable main.appVersion: for package main the linker uses
# "main", not the module path.
ARG APP_VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-X main.appVersion=${APP_VERSION}" -o /out/server .
# Copy index.html, its scripts and style.css to /out so they're available in runtime
COPY index.html app.js app-module.js style.css /out/

# ---- Stage 3: minimal runtime ----
# Pinned to a specific minor so two builds on different days share the same
# base image. Still receives Alpine security patches within 3.24; moving to a
# newer minor must be a deliberate change, not a silent one.
# The stage has a name because CI rebuilds it on every run (no-cache-filters:
# runtime in .github/workflows/deploy.yml). A cached apk layer keeps the package
# versions of the build that wrote the cache: on 2026-12-22 it still held
# busybox 1.37.0-r32 while the fixes were in 1.37.0-r33 to r35.
FROM alpine:3.24 AS runtime
# The unprivileged user the server runs as (see USER below). UID 10001 is the
# same as pubvera-bibliovera, so host-side checks use one number everywhere.
# zlib 1.3.2-r1 has CVE-2026-4738 (fixed in 1.4-r0); libcrypto3/libssl3 3.5.9-r0
# have OpenSSL CVE-2026-95692, -107496, -95691, -88823, -88822 (fixed in 3.5.9-r1).
# Upgraded by name so the change stays reviewable; never a bare apk upgrade.
# The image scan (grype 0.122.1, --only-fixed --fail-on high) failed on
# 2026-12-03; its log does not name the package. pubvera-bibliovera, on the
# same alpine:3.24 base, failed on 2026-12-02 on busybox, busybox-binsh and
# ssl_client (CVE-2026-140044, fixed in 1.37.0-r32), so the same three are
# upgraded by name here. The healthcheck uses busybox wget, so busybox stays.
RUN apk add --no-cache ca-certificates && apk upgrade --no-cache zlib libcrypto3 libssl3 busybox busybox-binsh ssl_client && adduser -D -u 10001 app
WORKDIR /app
COPY --from=web-builder /out/server ./server
COPY --from=web-builder /out/index.html ./index.html
COPY --from=web-builder /out/app.js ./app.js
COPY --from=web-builder /out/app-module.js ./app-module.js
COPY --from=web-builder /out/style.css ./style.css
COPY --from=cli-builder /go/bin/grants-pp-cli ./grants-pp-cli
RUN chmod +x ./server ./grants-pp-cli

# The upstream commit the CLI was built from, readable with docker inspect.
ARG PP_LIBRARY_COMMIT
LABEL org.pubvera.cli.commit=${PP_LIBRARY_COMMIT}

# The CalVer version the server reports on /version.
ARG APP_VERSION=dev
LABEL org.opencontainers.image.version=${APP_VERSION}

ENV CLI_BIN=/app/grants-pp-cli
# Matches defaultPort in main.go. Declared here so the image itself carries the
# value and the healthcheck below can follow it.
ENV PORT=8095
EXPOSE 8095
# $PORT is resolved by the container shell at runtime, not at build time, so an
# overridden PORT keeps the healthcheck pointing at the right port instead of
# reporting unhealthy against a working app.
HEALTHCHECK --interval=30s --timeout=3s CMD wget -q -O- "http://localhost:${PORT:-8095}/healthz" || exit 1
# The server ran as root (UID 0, measured with docker top on 2026-10-10). The
# container has no mounts and writes nothing (docker diff = 0 lines), so the
# root-owned, world-readable files under /app are enough for this user. CI
# checks the UID of PID 1 in the running image.
USER app
CMD ["./server"]
