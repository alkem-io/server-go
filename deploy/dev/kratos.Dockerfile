# syntax=docker/dockerfile:1.7
# Kratos started only as migrate sql -> install/verify capture -> serve:
# the provider image of internal/identity/kratos-v26.2.0.json (KRATOS_IMAGE, set by scripts/dev-up.sh) with
# cmd/kratos-capture and the tested entrypoint deploy/poc/kratos-entrypoint.sh.
ARG KRATOS_IMAGE

FROM --platform=$BUILDPLATFORM golang:1.26-alpine3.24 AS capture
ENV GOTOOLCHAIN=auto
WORKDIR /src
COPY . .
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOTOOLCHAIN="go$(awk '$1 == "go" { print $2; exit }' go.mod)" \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /out/kratos-capture ./cmd/kratos-capture

FROM ${KRATOS_IMAGE}
COPY --from=capture /out/kratos-capture /usr/local/bin/kratos-capture
COPY deploy/poc/kratos-entrypoint.sh /usr/local/bin/kratos-entrypoint.sh
ENTRYPOINT ["/bin/sh", "/usr/local/bin/kratos-entrypoint.sh"]
