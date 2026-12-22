#!/usr/bin/env bash
# Shared commands for the CI jobs. Service startup and artifact transport belong to the workflow.
set -euo pipefail

case $1 in
    deps)
        packages=(build-base make)
        case $2 in
            lint) ;;
            test)
                packages+=(docker-cli docker-cli-buildx postgresql18-client)
                if [[ $3 == rest ]]; then packages+=(poppler-utils); fi
                ;;
            schema|gates) packages+=(docker-cli docker-cli-buildx postgresql18-client) ;;
            vips) packages+=(docker-cli docker-cli-buildx pkgconf vips-dev vips-heif vips-jxl vips-poppler poppler-utils) ;;
            drift) packages+=(curl) ;;
            *) exit 2 ;;
        esac
        apk add --no-cache "${packages[@]}"
        ;;
    lint)
        if [[ ${LINT_FULL:-1} == 1 ]]; then
            build_packages=$(CGO_ENABLED=0 bash scripts/go-packages.sh -f '{{if or .GoFiles .CgoFiles}}{{.ImportPath}}{{end}}')
            CGO_ENABLED=0 go build $build_packages
        fi
        python3 -B scripts/lint-go.py "${LINT_BASE:-origin/develop}"
        ;;
    sqlc)
        mkdir -p "$(go env GOPATH)/bin"
        curl --fail --silent --show-error --location \
            https://github.com/sqlc-dev/sqlc/releases/download/v1.31.1/sqlc_1.31.1_linux_amd64.tar.gz |
            tar -xz -C "$(go env GOPATH)/bin" sqlc
        ;;
    golangci-lint)
        version=2.15.0
        name="golangci-lint-$version-linux-amd64"
        base="https://github.com/golangci/golangci-lint/releases/download/v$version"
        dir=$(mktemp -d)
        trap 'rm -rf -- "$dir"' EXIT
        bin=$(go env GOPATH)/bin
        cd "$dir"
        wget -q "$base/$name.tar.gz"
        wget -q "$base/golangci-lint-$version-checksums.txt"
        grep " $name.tar.gz\$" "golangci-lint-$version-checksums.txt" | sha256sum -c -
        tar -xzf "$name.tar.gz"
        mkdir -p "$bin"
        mv "$name/golangci-lint" "$bin/"
        ;;
    migrate)
        go run ./cmd/tools/migrate -database 'postgres://x:x@postgres/alkemio_test?sslmode=disable' -timeout 5m
        ;;
    test)
        id
        export DATABASE_URL='postgres://x:x@postgres/alkemio_test?sslmode=disable'
        export NATS_URL='nats://nats:4222' REDIS_ADDR=redis:6379
        export FILE_TEST_MINIO_URL=http://minio:9000 FILE_TEST_MINIO_ACCESS=replication-test FILE_TEST_MINIO_SECRET=replication-test-only
        export ELASTICSEARCH_URL=http://elasticsearch:9200
        # The packages of a shard share one PostgreSQL, NATS and Redis: one package at a time. coverage.sh compiles in
        # parallel first.
        export GOFLAGS="${GOFLAGS:-} -p=1"
        bash scripts/coverage.sh
        # The two Collaboration targets build with other flags than the coverage run and share none of its build cache.
        # They run in the shortest shard, and compile on every core: only the tests above share services.
        if [[ $2 == graphql ]]; then GOFLAGS="${GOFLAGS/ -p=1/}" make test-collaboration test-collaboration-e2e; fi
        ;;
    test-times)
        # One row per test and per package that ended: package, test, result, seconds. The whole event stream is
        # uploaded only for a failed run; this is what shows where a green run spent its time.
        python3 -B - .cache/*-cover.json > ".cache/$2-test-times.tsv" <<'PY'
import json, sys
for path in sys.argv[1:]:
    for line in open(path, encoding="utf-8"):
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if event.get("Action") in ("pass", "fail", "skip") and "Package" in event:
            print(event["Package"], event.get("Test", ""), event["Action"], event.get("Elapsed", ""), sep="\t")
PY
        wc -l ".cache/$2-test-times.tsv"
        ;;
    coverage)
        # $3, on a narrowed run (tools/gates/select_tests.py), lists the packages whose code changed: every test that
        # links one ran, so their coverage is what a run of every test measures. The baseline needs every test.
        profiles=() measure=(--check)
        if [[ -n ${3:-} ]]; then measure=(--packages "$3"); fi
        for shard in core-1 core-2 postgres graphql rest; do
            mapfile -t found < <(find "$2" -type f -name "$shard-cover.out" 2>/dev/null)
            if [[ -n ${3:-} ]] && ((${#found[@]} == 0)); then continue; fi  # a shard the narrowed run skipped
            if ((${#found[@]} != 1)); then
                echo "expected one coverage profile for $shard, got ${#found[@]}" >&2
                exit 1
            fi
            profiles+=("${found[0]}")
        done
        awk 'FNR == 1 && /^mode:/ && NR > 1 { next } 1' "${profiles[@]}" /dev/null > merged-cover.out
        python3 -B scripts/coverage_merge.py merged-cover.out "${measure[@]}" | tee coverage.log
        python3 -B -m unittest discover -s bench/etl -p 'test_*.py'
        ;;
    elasticsearch)
        log=/tmp/elasticsearch-start.log
        if [[ $2 == start ]]; then
            # nohup and the redirect let the step end while the image is still being pulled.
            nohup bash .github/ci/sidecar.sh elasticsearch --memory 2g \
                --tmpfs /usr/share/elasticsearch/data:rw,size=512m,uid=1000,gid=0,mode=0770 \
                -e discovery.type=single-node -e xpack.security.enabled=false -e node.store.allow_mmap=false \
                -e cluster.routing.allocation.disk.threshold_enabled=false -e 'ES_JAVA_OPTS=-Xms512m -Xmx512m' \
                docker.elastic.co/elasticsearch/elasticsearch:9.5.7@sha256:8aa3b18f6a26880f4c2fa1ffb37a48213e201b0b6a1a47412c66b1f5d533de91 \
                > "$log" 2>&1 &
            exit
        fi
        for _ in $(seq 1 90); do
            if python3 -c 'import urllib.request; urllib.request.urlopen("http://elasticsearch:9200/_cluster/health?wait_for_status=yellow&timeout=1s", timeout=4)' 2>/dev/null; then
                echo 'elasticsearch: ready'
                exit
            fi
            sleep 2
        done
        cat "$log" >&2 || true
        echo 'elasticsearch: not ready after three minutes' >&2
        exit 1
        ;;
    vips-image)
        # The file image is the Dockerfile's `file` stage, which starts from alpine:$ALPINE_VERSION and installs no
        # other Alpine release; reading that base gives the image's Alpine without building it.
        version=$(sed -n 's/^ARG ALPINE_VERSION=//p' Dockerfile)
        test -n "$version"
        grep -qxF 'FROM ${DOCKERHUB_LIBRARY}alpine:${ALPINE_VERSION} AS file' Dockerfile
        built=$(docker run --rm "${CI_DOCKERHUB_MIRROR:+$CI_DOCKERHUB_MIRROR/}alpine:$version" cat /etc/alpine-release)
        runner=$(cat /etc/alpine-release)
        echo "file image Alpine $built, vips job Alpine $runner"
        [[ ${built%.*} == "${runner%.*}" ]]
        ;;
    vips)
        DATABASE_URL='postgres://x:x@postgres/alkemio_test?sslmode=disable' \
            NATS_URL='nats://nats:4222' TRUST_REFMOCK_URL=http://refmock:9000 make vips-check VIPS_TAGS=vips,musl
        ;;
    *) exit 2 ;;
esac
