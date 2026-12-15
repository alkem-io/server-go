#!/usr/bin/env bash
# The steps of the deploy workflow (.github/workflows/build-push-deploy.yml) on the cluster kubectl points at.
#
#   preempt     cancels an older dev run before waiting for the environment
#   lock        records the run that holds the workflow's concurrency group
#   start       moves the services to this commit and starts them
#
# The deploy-state ConfigMap holds the run and its phase. A phase update uses the resourceVersion to
# detect a concurrent change.
set -euo pipefail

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

start() {
  local name image=$REGISTRY/alkemio-phoenix
  kubectl set image deployment/core "core=$image-core:$GITHUB_SHA" "migrate=$image-migration:$GITHUB_SHA"
  kubectl set image deployment/file "file=$image-file:$GITHUB_SHA"
  kubectl set image deployment/collaboration "collaboration=$image-collaboration:$GITHUB_SHA"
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
  preempt | lock | start) "$1" ;;
  *)
    echo "usage: deploy.sh preempt|lock|start" >&2
    exit 2
    ;;
esac
