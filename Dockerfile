# syntax=docker/dockerfile:1.7
ARG GO_VERSION=1.27.5
# The one Alpine release of every image, at the current stable release; the CI vips job runs on the same release and
# fails when the built file image reports another.
ARG ALPINE_VERSION=3.24
ARG DOCKERHUB_LIBRARY=

# ── Builder ───────────────────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM ${DOCKERHUB_LIBRARY}golang:${GO_VERSION}-alpine${ALPINE_VERSION} AS source

ENV GOTOOLCHAIN=auto

WORKDIR /src

# Cache module downloads separately from source changes
COPY go.mod go.sum ./
COPY cmd/oidc-service/legacy/go.mod cmd/oidc-service/legacy/go.sum ./cmd/oidc-service/legacy/
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .

FROM source AS builder

# Pure Go (no CGO) → cross-compile for the target platform from the build host
# VERSION is the release the help dialog reports as the server version; config versions.server overrides it.
ARG TARGETOS TARGETARCH VERSION=
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X github.com/alkem-io/server-go/internal/config.Version=${VERSION}" -o /out/alkemio-server ./cmd/core

FROM source AS collaboration-builder

ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /out/alkemio-collaboration ./cmd/collaboration/cmd/server

FROM ${DOCKERHUB_LIBRARY}alpine:${ALPINE_VERSION} AS collaboration

COPY --from=collaboration-builder /out/alkemio-collaboration /bin/alkemio-collaboration
COPY --from=source /src/cmd/collaboration/internal/domain/service/whiteboardrender/notices/ /usr/share/licenses/alkemio-collaboration/
USER 65532:65532
EXPOSE 4006
ENTRYPOINT ["/bin/alkemio-collaboration"]

FROM source AS migration-builder

ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /out/alkemio-migrate ./cmd/tools/migrate

FROM scratch AS migration

COPY --from=source /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=migration-builder /out/alkemio-migrate /bin/alkemio-migrate
USER 65532:65532
ENTRYPOINT ["/bin/alkemio-migrate"]

# ── Kratos capture (target: kratos-capture). Only the capture installer, for a deployment that runs the provider's
# own Kratos image: it runs install and then verify against the Kratos database before Kratos serves.
FROM source AS kratos-capture-builder

ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /out/kratos-capture ./cmd/kratos-capture

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS kratos-capture

COPY --from=kratos-capture-builder /out/kratos-capture /bin/kratos-capture
ENTRYPOINT ["/bin/kratos-capture"]

FROM source AS oidc-service-builder

ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /out/alkemio-oidc-service ./cmd/oidc-service

FROM ${DOCKERHUB_LIBRARY}alpine:${ALPINE_VERSION} AS oidc-service

COPY --from=oidc-service-builder /out/alkemio-oidc-service /bin/alkemio-oidc-service
COPY --from=source /src/cmd/oidc-service/legacy/LICENSE /usr/share/licenses/alkemio-oidc-service/LICENSE
COPY --from=source /src/cmd/oidc-service/legacy/configs/kratos/alkemio-claims.jsonnet /etc/oidc-service/
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/bin/alkemio-oidc-service"]

# ── Core runtime data ─────────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM ${DOCKERHUB_LIBRARY}alpine:${ALPINE_VERSION} AS core-runtime-data

RUN apk add --no-cache ca-certificates tzdata \
    # nonroot uid/gid 65532 — matches K8s securityContext convention (org standard)
    && addgroup -g 65532 nonroot \
    && adduser -D -u 65532 -G nonroot nonroot

# ── The target platform's libvips unpacked on the build host, with no target emulation: the cross-link's sysroot and the file
# container's runtime layer (the arm64 file image builds on an amd64 host, as the link spike proved).
FROM --platform=$BUILDPLATFORM ${DOCKERHUB_LIBRARY}alpine:${ALPINE_VERSION} AS file-target

ARG TARGETARCH
RUN set -eu; arch=$(case "$TARGETARCH" in arm64) echo aarch64;; amd64) echo x86_64;; esac); \
    for root in "sysroot vips-dev build-base" "runtime vips vips-heif vips-jxl vips-poppler"; do \
      set -- $root; dir=$1; shift; \
      apk add --quiet --root "/$dir" --arch "$arch" --initdb --no-scripts --keys-dir "/usr/share/apk/keys/$arch" \
        --repositories-file /etc/apk/repositories "$@"; \
    done; \
    mkdir -p /storage

# ── File builder: CGO against the target's libvips (the imaging pipeline; the legacy file-service build,
# cmd/file/file-service/Dockerfile) and the SDK's bundled musl signer library. Core stays CGO-free. On a build host of the target's architecture
# the link is native; arm64 on an amd64 host is the spike's cross-link: clang and LLD against the aarch64 sysroot, PIE as Alpine's
# clang links (receipts/link-spike.md).
FROM --platform=$BUILDPLATFORM ${DOCKERHUB_LIBRARY}golang:${GO_VERSION}-alpine${ALPINE_VERSION} AS file-builder

ARG TARGETARCH
ENV GOTOOLCHAIN=auto

RUN apk add --no-cache build-base pkgconf vips-dev clang lld
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/oidc-service/legacy/go.mod cmd/oidc-service/legacy/go.sum ./cmd/oidc-service/legacy/
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
COPY --from=file-target /sysroot /sysroot
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    set -eu; export CGO_ENABLED=1 GOARCH="$TARGETARCH"; mode=; \
    if [ "$(go env GOHOSTARCH)" != "$TARGETARCH" ]; then \
      export CC="clang --target=aarch64-alpine-linux-musl --sysroot=/sysroot" PKG_CONFIG_SYSROOT_DIR=/sysroot \
        PKG_CONFIG_LIBDIR=/sysroot/usr/lib/pkgconfig:/sysroot/usr/share/pkgconfig CGO_LDFLAGS=-fuse-ld=lld; \
      mode=-buildmode=pie; \
    fi; \
    go build $mode -tags vips,musl -trimpath -ldflags "-s -w" -o /out/alkemio-file ./cmd/file; \
    # The importer normalizes images like the file container, so it takes the same libvips build.
    go build $mode -tags vips,musl -trimpath -ldflags "-s -w" -o /out/alkemio-importer ./cmd/importer/cmd

# ── The importer's runtime: the file container's libvips plus Node for the offline whiteboard and memo preparer.
FROM file-target AS importer-target

ARG TARGETARCH
RUN set -eu; arch=$(case "$TARGETARCH" in arm64) echo aarch64;; amd64) echo x86_64;; esac); \
    apk add --quiet --root /runtime --arch "$arch" --no-scripts --keys-dir "/usr/share/apk/keys/$arch" \
      --repositories-file /etc/apk/repositories nodejs

# ── The preparer with its locked dependencies, pure JavaScript installed on the build host.
FROM --platform=$BUILDPLATFORM ${DOCKERHUB_LIBRARY}alpine:${ALPINE_VERSION} AS wb-rehome

RUN apk add --no-cache npm
WORKDIR /opt/wb-rehome
COPY cmd/importer/offline/wb-rehome/package.json cmd/importer/offline/wb-rehome/package-lock.json cmd/importer/offline/wb-rehome/rehome.cjs ./
RUN npm ci --omit=dev

# ── Importer (target: importer). The single-use legacy importer with its source-preparation SQL and the Kratos
# archive restore. The restore steps themselves need pg_restore 18, so a deployment runs them from the
# PostgreSQL image and takes the scripts from /import here. `importer import` runs the whiteboard and memo preparer
# from /opt/wb-rehome, outside /import, which the import jobs copy into a memory volume.
FROM ${DOCKERHUB_LIBRARY}alpine:${ALPINE_VERSION} AS importer

COPY --from=importer-target /runtime/ /
COPY --from=core-runtime-data /etc/passwd /etc/group /etc/shadow /etc/
COPY --from=core-runtime-data /etc/ssl /etc/ssl
COPY --from=core-runtime-data /usr/share/ca-certificates /usr/share/ca-certificates
COPY --from=core-runtime-data /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=file-builder /out/alkemio-importer /bin/alkemio-importer
COPY deploy/import/f155-replay.sql deploy/import/post-details-source-preparation.sql cmd/importer/restore-kratos.sh /import/
COPY --from=wb-rehome /opt/wb-rehome /opt/wb-rehome

USER nonroot:nonroot
ENTRYPOINT ["/bin/alkemio-importer"]

# ── File container (target: file). The binary links libvips dynamically, so the runtime carries it (legacy file-service), copied
# in from the target's unpacked packages: nothing runs on the target platform while the image builds.
FROM ${DOCKERHUB_LIBRARY}alpine:${ALPINE_VERSION} AS file

COPY --from=file-target /runtime/ /
COPY --from=core-runtime-data /etc/passwd /etc/group /etc/shadow /etc/
COPY --from=core-runtime-data /etc/ssl /etc/ssl
COPY --from=core-runtime-data /usr/share/ca-certificates /usr/share/ca-certificates
COPY --from=core-runtime-data /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=file-builder /out/alkemio-file /bin/alkemio-file
COPY --from=file-target --chown=65532:65532 /storage /storage

USER nonroot:nonroot
EXPOSE 4003
ENTRYPOINT ["/bin/alkemio-file"]

# ── Core runtime (default target) ──────────────────────────────────────────────
FROM ${DOCKERHUB_LIBRARY}alpine:${ALPINE_VERSION}

COPY --from=core-runtime-data /etc/passwd /etc/group /etc/shadow /etc/
COPY --from=core-runtime-data /etc/ssl /etc/ssl
COPY --from=core-runtime-data /usr/share/ca-certificates /usr/share/ca-certificates
COPY --from=core-runtime-data /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=core-runtime-data /home /home
COPY --from=builder /out/alkemio-server /bin/alkemio-server

USER nonroot:nonroot

# HTTP port (config-driven; 8080 is the dev default — see internal/config)
EXPOSE 8080

# Migrations are embedded in the binary (go:embed) — no extra files needed
ENTRYPOINT ["/bin/alkemio-server"]
