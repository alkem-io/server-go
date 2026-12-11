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
            CGO_ENABLED=0 go build ./...
            if [[ ${CGO_ENABLED:-1} != 0 ]]; then CGO_ENABLED=0 go vet ./...; fi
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
    registry-template)
        DATABASE_URL='postgres://x:x@postgres/alkemio_test?sslmode=disable' \
            TESTKIT_PROVISION_REGISTRY_TEMPLATE=registry_template \
            go test -count=1 -run '^TestRegistryTemplateBuild$' ./internal/testkit
        echo 'TESTKIT_REGISTRY_TEMPLATE=registry_template' >> "$GITHUB_ENV"
        ;;
    test)
        id
        export DATABASE_URL='postgres://x:x@postgres/alkemio_test?sslmode=disable'
        export NATS_URL='nats://nats:4222' REDIS_ADDR=redis:6379
        export FILE_TEST_MINIO_URL=http://minio:9000 FILE_TEST_MINIO_ACCESS=replication-test FILE_TEST_MINIO_SECRET=replication-test-only
        if [[ $2 == rest || $2 == postgres-graphql ]]; then export ELASTICSEARCH_URL=http://elasticsearch:9200; fi
        bash scripts/coverage.sh
        if [[ $2 == rest ]]; then make test-collaboration; fi
        ;;
    coverage)
        profiles=()
        for shard in importer-1 importer-2 postgres-graphql rest; do
            mapfile -t found < <(find "$2" -type f -name "$shard-cover.out")
            if ((${#found[@]} != 1)); then
                echo "expected one coverage profile for $shard, got ${#found[@]}" >&2
                exit 1
            fi
            profiles+=("${found[0]}")
        done
        awk 'FNR == 1 && /^mode:/ && NR > 1 { next } 1' "${profiles[@]}" > merged-cover.out
        python3 -B scripts/coverage_merge.py merged-cover.out --check | tee coverage.log
        python3 -B -m unittest discover -s bench/etl -p 'test_*.py'
        ;;
    vips-image)
        iid=$(mktemp)
        trap 'rm -f -- "$iid"' EXIT
        docker buildx build --quiet --load --target file --iidfile "$iid" \
            --build-arg "DOCKERHUB_LIBRARY=${CI_DOCKERHUB_MIRROR:+$CI_DOCKERHUB_MIRROR/}" .
        image=$(cat "$iid")
        built=$(docker run --rm --entrypoint cat "$image" /etc/alpine-release)
        docker image rm "$image" >/dev/null
        runner=$(cat /etc/alpine-release)
        echo "file image Alpine $built, vips job Alpine $runner"
        [[ ${built%.*} == "${runner%.*}" ]]
        ;;
    vips)
        DATABASE_URL='postgres://x:x@postgres/alkemio_test?sslmode=disable' \
            TRUST_REFMOCK_URL=http://refmock:9000 make vips-check VIPS_TAGS=vips,musl
        ;;
    *) exit 2 ;;
esac
