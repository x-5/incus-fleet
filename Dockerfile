# syntax=docker/dockerfile:1.7

# Multi-target non-root container builds for Incus Fleet:
#   all-in-one (default) : Alpine non-root (UID 10001), embedded UI + xorriso
#   server               : Alpine non-root (UID 10001), API-only (-tags noui) + xorriso
#   web                  : nginx-unprivileged (UID 101), separated stateless Vue panel
#   stateless            : scratch non-root (UID 65532), K3s/PSS Restricted stateless center

ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown

# --- Frontend build -----------------------------------------------------------
FROM --platform=$BUILDPLATFORM oven/bun:1.4.3-alpine AS web-builder
WORKDIR /src/web

COPY web/package.json web/bun.lock ./
RUN bun install --frozen-lockfile

COPY web/ ./
RUN bun run build

# --- Shared Go build dependencies ---------------------------------------------
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS go-deps
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY web/embed.go web/embed_noui.go ./web/
COPY web/dist/.gitkeep ./web/dist/.gitkeep

# --- Go binary with embedded UI (all-in-one & stateless) ----------------------
FROM go-deps AS go-builder-all
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION
ARG COMMIT
ARG BUILD_DATE

COPY --from=web-builder /src/web/dist ./web/dist
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X github.com/mickeyzzc/incus-fleet/internal/version.Version=${VERSION} -X github.com/mickeyzzc/incus-fleet/internal/version.Commit=${COMMIT} -X github.com/mickeyzzc/incus-fleet/internal/version.BuildDate=${BUILD_DATE}" \
    -o /out/incus-fleet ./cmd/incus-fleet

# --- Go binary without embedded UI (separated API server) ---------------------
FROM go-deps AS go-builder-server
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION
ARG COMMIT
ARG BUILD_DATE

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -tags noui -trimpath \
    -ldflags="-s -w -X github.com/mickeyzzc/incus-fleet/internal/version.Version=${VERSION} -X github.com/mickeyzzc/incus-fleet/internal/version.Commit=${COMMIT} -X github.com/mickeyzzc/incus-fleet/internal/version.BuildDate=${BUILD_DATE}" \
    -o /out/incus-fleet ./cmd/incus-fleet

# --- Minimal rootfs assets for the scratch stateless target -------------------
FROM --platform=$BUILDPLATFORM alpine:3.21 AS scratch-root
RUN apk add --no-cache ca-certificates tzdata \
    && mkdir -p /rootfs/etc /rootfs/tmp \
    && printf 'nonroot:x:65532:65532:nonroot:/tmp:/sbin/nologin\n' > /rootfs/etc/passwd \
    && printf 'nonroot:x:65532:\n' > /rootfs/etc/group \
    && chmod 1777 /rootfs/tmp

# --- Target: stateless (K3s Restricted PSS, scratch, UID 65532) ---------------
FROM scratch AS stateless
COPY --from=scratch-root /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=scratch-root /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=scratch-root /rootfs/etc/passwd /etc/passwd
COPY --from=scratch-root /rootfs/etc/group /etc/group
COPY --from=scratch-root --chown=65532:65532 /rootfs/tmp /tmp
COPY --from=go-builder-all /out/incus-fleet /usr/bin/incus-fleet

USER 65532:65532
WORKDIR /tmp
ENV HOME=/tmp \
    TMPDIR=/tmp \
    INCUS_FLEET_UNATTENDED_WORK_DIR=/tmp/unattended

EXPOSE 8080 8444
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/bin/incus-fleet", "-healthcheck"]
ENTRYPOINT ["/usr/bin/incus-fleet"]

# --- Shared Alpine non-root runtime (UID 10001, includes xorriso) -------------
FROM alpine:3.21 AS runtime-base
RUN apk add --no-cache ca-certificates tzdata xorriso \
    && addgroup -g 10001 -S incus-fleet \
    && adduser -u 10001 -S -G incus-fleet -H -s /sbin/nologin incus-fleet \
    && mkdir -p /etc/incus-fleet /var/lib/incus-fleet \
    && chown -R 10001:10001 /etc/incus-fleet /var/lib/incus-fleet

WORKDIR /var/lib/incus-fleet
EXPOSE 8080 8444

# --- Target: server (separated API-only control plane, UID 10001) -------------
FROM runtime-base AS server
COPY --from=go-builder-server /out/incus-fleet /usr/bin/incus-fleet

USER 10001:10001
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/bin/incus-fleet", "-healthcheck"]
ENTRYPOINT ["/usr/bin/incus-fleet"]

# --- Target: web (separated stateless Vue panel, UID 101) ---------------------
FROM nginxinc/nginx-unprivileged:1.27-alpine AS web
USER root
RUN rm -f /etc/nginx/conf.d/default.conf
COPY deploy/docker/nginx.conf /etc/nginx/nginx.conf
COPY deploy/docker/nginx.conf.template /etc/nginx/templates/fleet.conf.template
COPY --from=web-builder /src/web/dist /usr/share/nginx/html
USER 101:101

ENV API_UPSTREAM=http://incus-fleet-server:8080 \
    NGINX_ENVSUBST_OUTPUT_DIR=/tmp \
    NGINX_ENVSUBST_FILTER=^API_UPSTREAM$

EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["wget", "-q", "--spider", "http://127.0.0.1:8080/healthz"]

# --- Target: all-in-one (default single-container image, UID 10001) -----------
FROM runtime-base AS all-in-one
COPY --from=go-builder-all /out/incus-fleet /usr/bin/incus-fleet

USER 10001:10001
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/bin/incus-fleet", "-healthcheck"]
ENTRYPOINT ["/usr/bin/incus-fleet"]
