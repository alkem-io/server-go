#!/usr/bin/env bash
# The steps of the deploy workflow (.github/workflows/build-push-deploy.yml) on the cluster kubectl points at.
#
#   images      prints the images this repository builds, the list the workflow builds
#   tag <image> prints the tag the image is pushed with
#   preempt     cancels an older dev run before waiting for the environment
#   lock        records the run that holds the workflow's concurrency group
#   start       moves every image's workload to its tag and starts the services
#
# The deploy-state ConfigMap holds the run and its phase. A phase update uses the resourceVersion to
# detect a concurrent change.
set -euo pipefail

# Every image this repository builds, in rollout order. The workflow builds this list and start rolls out each image, so
# an image cannot be built and left out of the deploy.
images=(postgres kratos-capture migration core file collaboration)

run=$GITHUB_RUN_ID
fail() { echo "::error::$*" >&2; exit 1; }
output() { echo "$1" >> "$GITHUB_OUTPUT"; }
summary() { echo "$1" >> "$GITHUB_STEP_SUMMARY"; }

# apply_configmap <name> <key> <value> ...
apply_configmap() {
  jq -n '$ARGS.positional as $a | {apiVersion: "v1", kind: "ConfigMap", metadata: {name: $a[0]},
    data: ([range(1; $a | length; 2) as $i | {($a[$i]): $a[$i + 1]}] | add)}' --args "$@" | kubectl apply -f -
}

field() { jq -r --arg key "$1" '.data[$key] // ""'; }
read_state() { kubectl get configmap deploy-state --ignore-not-found -o json; }
# Writes the state it read with a new phase; fails when the state changed in between.
replace_phase() { jq --arg phase "$2" '.data.phase = $phase' <<< "$1" | kubectl replace -f - > /dev/null; }

enter_phase() {
  local state
  state=$(read_state)
  [[ $(field run <<< "$state") == "$run" && $(field phase <<< "$state") != cancelled ]] ||
    fail "a newer run took the environment over"
  replace_phase "$state" "$1" || fail "a newer run took the environment over"
}

preempt() {
  local state holder phase
  for _ in 1 2 3 4 5; do
    state=$(read_state)
    [[ -n $state ]] || { echo "no run has held the environment yet"; return; }
    holder=$(field run <<< "$state")
    phase=$(field phase <<< "$state")
    ((holder < run)) || { echo "run $holder is not older than this one"; return; }
    case $phase in
      done | cancelled) echo "run $holder is $phase"; return ;;
    esac
    if replace_phase "$state" cancelled; then
      echo "cancelling run $holder ($phase)"
      summary "Cancelled the older run $holder, which was $phase."
      gh run cancel "$holder" --repo "$GITHUB_REPOSITORY" || echo "::warning::run $holder could not be cancelled; waiting for it"
      return
    fi
  done
  echo "the run that holds the environment keeps moving on; waiting for it"
}

lock() {
  local state holder=0
  state=$(read_state)
  if [[ -n $state ]]; then holder=$(field run <<< "$state"); fi
  # Builds finish in any order: an older commit does not replace a newer one on dev. Re-running a run by hand does.
  if [[ $ENVIRONMENT == dev && ${GITHUB_RUN_ATTEMPT:-1} == 1 ]] && ((holder > run)); then
    summary "**Skipped.** The newer run $holder took dev first."
    output proceed=false
    return
  fi
  apply_configmap deploy-state run "$run" phase deploying
  output proceed=true
}

images() { jq -cn '$ARGS.positional' --args "${images[@]}"; }

# The commit, except for PostgreSQL: the last commit that changed its build, so the database restarts only when its
# image changes.
tag() {
  case $1 in
    postgres)
      [[ $(git rev-parse --is-shallow-repository) == false ]] || fail "the PostgreSQL tag needs the full history"
      git log -1 --format=%H "$GITHUB_SHA" -- integration/authz/native .github/workflows/build-push-postgres.yml
      ;;
    *) echo "$GITHUB_SHA" ;;
  esac
}

start() {
  local name version
  local -A ref
  # Every tag first, so a missing one moves nothing.
  for name in "${images[@]}"; do
    ref[$name]=$REGISTRY/alkemio-phoenix-$name:$(tag "$name")
  done
  for name in "${images[@]}"; do
    case $name in
      postgres)
        # Unchanged when the tag is, so the database restarts only for a new image.
        kubectl set image statefulset/postgres "postgres=${ref[postgres]}"
        kubectl rollout status statefulset postgres --timeout=10m
        ;;
      kratos-capture)
        # Kratos's init containers install and verify Core's capture in its database, and Core accepts only its own
        # commit's capture. The release keeps its chart version and values, so Helm's state stays true
        # (dev-orchestration phoenix/base/kratos/kratos-upgrade.sh).
        version=$(helm get metadata kratos --output json | jq -r .version)
        helm upgrade kratos kratos --repo https://k8s.ory.sh/helm/charts --version "$version" --reuse-values \
          --set-string capture.image="${ref[kratos-capture]}"
        ;;
      migration) ;; # Core's migrate init container, moved with Core in one rollout.
      core) kubectl set image deployment/core "core=${ref[core]}" "migrate=${ref[migration]}" ;;
      file | collaboration) kubectl set image "deployment/$name" "$name=${ref[$name]}" ;;
      *) fail "deploy.sh start has no rollout for the image $name" ;;
    esac
  done
  # Start Kratos first so its capture is available to Core.
  kubectl scale deployment kratos --replicas=1
  kubectl rollout status deployment kratos --timeout=10m
  kubectl scale deployment core file collaboration alkemio-web-deployment --replicas=1
  for name in core file collaboration alkemio-web-deployment; do
    kubectl rollout status deployment "$name" --timeout=10m
  done
  # A newer run may be cancelling this one; it deploys over it.
  (enter_phase "done") 2> /dev/null || true
}

case ${1:-} in
  images | preempt | lock | start) "$1" ;;
  tag) tag "$2" ;;
  *)
    echo "usage: deploy.sh images|tag <image>|preempt|lock|start" >&2
    exit 2
    ;;
esac
