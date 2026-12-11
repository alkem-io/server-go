#!/usr/bin/env bash
# The steps of the deploy workflow (.github/workflows/build-push-deploy.yml) on the cluster kubectl points at.
#
#   preempt     a newer run, before it waits for the environment: cancels the older run that holds it, unless that run is
#               swapping an import in, or is staging the very import this run needs
#   lock        the run that holds the environment (the workflow's concurrency group) records itself
#   decide      finishes a swap a dead run left, rules on the import, removes a staged import nobody needs
#   stage       imports into a copy beside the running services; whoever kills it leaves the environment as it was
#   begin-swap  the point of no return: from here on no run may cancel this one
#   swap        stops the services and puts the copy in place
#   start       moves the services to this commit and starts them
#
# The ConfigMap deploy-state holds {run, phase, fingerprint}. The phase changes with a compare-and-swap on its
# resourceVersion, so of a run entering the swap and a newer run cancelling it, exactly one wins.
# The ConfigMap import-state holds the fingerprint of the import the environment serves.
set -euo pipefail

fingerprint_key=alkemio.io/import-fingerprint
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

job_exists() { [[ -n $(kubectl get job "$1" --ignore-not-found -o name) ]]; }
# Complete, Failed, or nothing while it runs.
job_result() {
  kubectl get job "$1" -o json | jq -r '[.status.conditions[]? | select(.status == "True") | .type] |
    if index("Failed") then "Failed" elif index("Complete") then "Complete" else "" end'
}
job_fingerprint() {
  kubectl get job "$1" -o json | jq -r --arg key "$fingerprint_key" '.metadata.annotations[$key] // ""'
}
# Foreground: the job's pod, a dead run's included, is gone when this returns.
delete_job() { kubectl delete job "$1" --ignore-not-found --cascade=foreground --wait --timeout=5m; }
create_job() {
  kubectl create job --from="cronjob/$1" "$1" --dry-run=client -o json |
    jq --arg key "$fingerprint_key" --arg value "$2" '.metadata.annotations[$key] = $value' | kubectl create -f -
}
wait_job() {
  local deadline=$((SECONDS + $2)) result pod container
  while :; do
    result=$(job_result "$1" || true) # an unreachable API server is asked again
    case $result in
      Complete) return 0 ;;
      Failed) break ;;
    esac
    ((SECONDS < deadline)) || fail "job $1 still runs after $2s"
    sleep "${POLL_SECONDS:-5}"
  done
  kubectl describe "job/$1" || true
  for pod in $(kubectl get pods -l "job-name=$1" -o name || true); do
    for container in $(kubectl get "$pod" -o jsonpath='{.spec.initContainers[*].name} {.spec.containers[*].name}' || true); do
      kubectl logs "$pod" -c "$container" --prefix --tail=80 || true
    done
  done
  fail "job $1 failed"
}

# Everything that reads or writes the databases or the file storage, Kratos and the client included.
stop_services() {
  kubectl scale deployment core file collaboration kratos alkemio-web-deployment --replicas=0
  kubectl wait --for=delete pod -l 'app in (core, file, collaboration, alkemio-web)' --timeout=120s || true
  kubectl wait --for=delete pod -l app.kubernetes.io/instance=kratos --timeout=120s || true
}

# Waits for the swap job and records what the environment serves now.
finish_swap() {
  local served
  served=$(job_fingerprint import-swap)
  wait_job import-swap 900
  apply_configmap import-state fingerprint "$served" commit "$GITHUB_SHA"
  delete_job import-stage
  delete_job import-swap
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
      swapping) echo "run $holder is swapping its import in; waiting for it"; return ;;
      importing)
        # Nothing would be gained by starting the same import over, and a run without one would lose it.
        if [[ $IMPORT == never || $(field fingerprint <<< "$state") == "$FINGERPRINT" ]]; then
          echo "run $holder is staging an import this run keeps; waiting for it"
          return
        fi
        ;;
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
  apply_configmap deploy-state run "$run" phase deploying fingerprint "$FINGERPRINT"
  output proceed=true
}

decide() {
  local deployed due served
  # A swap a dead run left: the services are stopped and the data may be half moved. It can only go forward.
  if job_exists import-swap; then
    if [[ $(job_result import-swap) == Failed ]]; then
      served=$(job_fingerprint import-swap)
      delete_job import-swap
      create_job import-swap "$served"
    fi
    finish_swap
  fi
  delete_job import # the in-place import of earlier versions of this workflow

  deployed=$(kubectl get configmap import-state --ignore-not-found -o jsonpath='{.data.fingerprint}')
  case $IMPORT in
    always) due=true ;;
    never) due=false ;;
    *) if [[ $deployed == "$FINGERPRINT" ]]; then due=false; else due=true; fi ;;
  esac
  echo "import $IMPORT: due=$due (inputs ${deployed:-none} -> $FINGERPRINT)"
  if job_exists import-stage; then
    if [[ $due == true && $IMPORT != always && $(job_result import-stage) != Failed &&
      $(job_fingerprint import-stage) == "$FINGERPRINT" ]]; then
      echo "taking over the import a previous run staged"
    else
      delete_job import-stage
    fi
  fi
  output "due=$due"
  if [[ $due == true ]]; then
    summary "**Import: runs.** Mode \`$IMPORT\`; the $ENVIRONMENT databases and files are replaced."
  else
    summary "**Import: skipped.** Mode \`$IMPORT\`; its inputs are unchanged since the last import."
  fi
}

stage() {
  local postgres current importer=$REGISTRY/alkemio-phoenix-importer:$GITHUB_SHA
  kubectl get cronjob/import-stage cronjob/import-swap -o name ||
    fail "the import jobs are missing: apply phoenix/overlays/$ENVIRONMENT of alkem-io/dev-orchestration"
  enter_phase importing
  current=$(kubectl get statefulset postgres -o jsonpath='{.spec.template.spec.containers[?(@.name=="postgres")].image}')
  postgres=$current
  if [[ -n ${POSTGRES_TAG:-} ]]; then postgres=$REGISTRY/alkemio-phoenix-postgres:$POSTGRES_TAG; fi
  if [[ $postgres != "$current" ]]; then
    # Another native extension than the one the served database was built for: the services cannot stay up.
    stop_services
    kubectl set image statefulset/postgres "postgres=$postgres"
  fi
  kubectl rollout status statefulset/postgres --timeout=10m
  if ! job_exists import-stage; then
    kubectl set image cronjob/import-stage "scripts=$importer" "import=$importer" \
      "prepare=$postgres" "kratos-restore=$postgres" "ready=$postgres"
    kubectl set image cronjob/import-swap "swap=$postgres"
    create_job import-stage "$FINGERPRINT"
  fi
  wait_job import-stage 14400
}

swap() {
  stop_services
  create_job import-swap "$FINGERPRINT"
  finish_swap
}

start() {
  local name image=$REGISTRY/alkemio-phoenix
  kubectl set image deployment/core "core=$image-core:$GITHUB_SHA" "migrate=$image-migration:$GITHUB_SHA"
  kubectl set image deployment/file "file=$image-file:$GITHUB_SHA"
  kubectl set image deployment/collaboration "collaboration=$image-collaboration:$GITHUB_SHA"
  # Kratos first: after an import its init containers install the capture Core requires.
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
  preempt | lock | decide | stage | swap | start) "$1" ;;
  begin-swap) enter_phase swapping ;;
  *)
    echo "usage: deploy.sh preempt|lock|decide|stage|begin-swap|swap|start" >&2
    exit 2
    ;;
esac
