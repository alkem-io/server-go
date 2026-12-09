FROM --platform=$BUILDPLATFORM postgres:18.6@sha256:edb0c08dc33befd0262ab3b5cf1c4f3f8cfd8b09e88c05b45adee29d6761ddb6 AS build
ARG BUILDARCH
ARG TARGETARCH
RUN set -eux; \
    case "$TARGETARCH" in amd64|arm64) ;; *) exit 1 ;; esac; \
    test "$(dpkg --print-architecture)" = "$BUILDARCH"; \
    apt-get update; apt-get install -y --no-install-recommends ca-certificates; \
    # the pinned 18.6 header packages left the live pgdg suite; its archive serves the same versions (build stage only)
    echo 'deb [ signed-by=/usr/local/share/keyrings/postgres.gpg.asc ] https://apt-archive.postgresql.org/pub/repos/apt trixie-pgdg-archive main' \
      > /etc/apt/sources.list.d/pgdg-archive.list; \
    apt-get update; \
    apt-get install -y --no-install-recommends gcc libc6-dev make; \
    pg_package_version="$(dpkg-query -W -f='${Version}' postgresql-18)"; \
    case "$pg_package_version" in 18.6-*) ;; *) exit 1 ;; esac; \
    mkdir /tmp/pg-headers; cd /tmp/pg-headers; \
    apt-get download "postgresql-server-dev-18=$pg_package_version" "libpq-dev=$pg_package_version"; \
    for package in ./*.deb; do dpkg-deb -x "$package" /; done; \
    if [ "$TARGETARCH" != "$BUILDARCH" ]; then \
      test "$BUILDARCH:$TARGETARCH" = amd64:arm64; \
      dpkg --add-architecture arm64; \
      apt-get update; \
      apt-get install -y --no-install-recommends gcc-aarch64-linux-gnu libc6-dev-arm64-cross; \
      mkdir /tmp/pg-target-headers; cd /tmp/pg-target-headers; \
      apt-get download "postgresql-server-dev-18:arm64=$pg_package_version" "libpq-dev:arm64=$pg_package_version"; \
      for package in ./*.deb; do dpkg-deb -x "$package" /target; done; \
    fi; \
    rm -rf /tmp/pg-headers /tmp/pg-target-headers /var/lib/apt/lists/*
WORKDIR /build/authz-native
COPY integration/authz/native/kernel.c integration/authz/native/Makefile \
     integration/authz/native/authz_v01_native.control integration/authz/native/authz_v01_native--0.1.sql ./
RUN set -eux; \
    test -f kernel.c; \
    export AUTHZ_POSTGRES_PACKAGE="$(dpkg-query -W -f='${Version}' postgresql-18)"; \
    export AUTHZ_TARGET_ARCH="$TARGETARCH"; \
    set --; \
    if [ "$TARGETARCH" != "$BUILDARCH" ]; then \
      set -- 'CC=aarch64-linux-gnu-gcc' \
        'CFLAGS=-g -O2 -std=gnu11 -Wall -Wextra -Werror -Wno-unused-parameter -fno-omit-frame-pointer -fstack-protector-strong' \
        'LDFLAGS=-Wl,-z,relro -Wl,-z,now -Wl,--as-needed' \
        'PG_CPPFLAGS=-I/target/usr/include/postgresql/18/server -I/target/usr/include/postgresql/internal' \
        'AUTHZ_HEADER_DIR=/target/usr/include/postgresql/18/server'; \
    fi; \
    make with_llvm=no "$@"; \
    case "$TARGETARCH" in \
      amd64) readelf -h algebra_native_v01.so | grep -F 'Advanced Micro Devices X86-64' ;; \
      arm64) readelf -h algebra_native_v01.so | grep -F 'AArch64' ;; \
    esac; \
    nm -D --defined-only algebra_native_v01.so | grep -Eq '[[:space:]]authz_native_check$'; \
    nm -D --defined-only algebra_native_v01.so | grep -Eq '[[:space:]]pg_finfo_authz_native_check$'; \
    nm -D --defined-only algebra_native_v01.so | grep -Eq '[[:space:]]authz_native_stats$'; \
    nm -D --defined-only algebra_native_v01.so | grep -Eq '[[:space:]]pg_finfo_authz_native_stats$'; \
    make with_llvm=no DESTDIR=/stage "$@" install

FROM postgres:18.6@sha256:edb0c08dc33befd0262ab3b5cf1c4f3f8cfd8b09e88c05b45adee29d6761ddb6
COPY --from=build /stage/ /
