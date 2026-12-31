#!/usr/bin/env bash
# Usage: integration-k8s.sh up|run|up-run|down <out-dir> [human|llm]
#   up    k8s/minikube-deploy.sh --force: a fresh stack (log: <out-dir>/deploy.log)
#   run   the Venom suites test/integration/k8s/*.venom.yml in order against
#         it (results under <out-dir>/venom), then save every pod's log to
#         <out-dir>/logs
#   up-run  up, then run, under one lock acquisition (task integration:k8s)
#   down  k8s/minikube-deploy.sh --down: delete the minikube profile
# Every command runs under the host-wide lock /tmp/vx-muro-k8s-<uid>.lock
# (scripts/integration-lock.sh): runs from other checkouts share the minikube
# profile, so a second run waits for the first.
# llm mode prints nothing for passing steps and only failures otherwise.
set -euo pipefail
cmd=${1:?usage: integration-k8s.sh up|run|up-run|down <out-dir> [human|llm]}
out=$(realpath -m "${2:?out-dir required}")
mode=${3:-human}
case "$mode" in
    human|llm) ;;
    *) echo "integration-k8s.sh: unknown mode '$mode' (want human or llm)" >&2; exit 2 ;;
esac
root=$(cd "$(dirname "$0")/.." && pwd)
suites=$root/test/integration/k8s
# The suites' kubectl (minikube's, on the test profile and namespace) and Helm.
export PATH=$suites/bin:$root/.tools/bin:$PATH
profile=${VXM_K8S_PROFILE:-vx-muro}
# shellcheck source=scripts/venom-quiet.sh
. "$root/scripts/venom-quiet.sh"

up() {
    mkdir -p "$out"
    if [[ "$mode" = llm ]]; then
        "$root/k8s/minikube-deploy.sh" --force >"$out/deploy.log" 2>&1 ||
            { echo "k8s/minikube-deploy.sh --force failed:"; tail -n 40 "$out/deploy.log"; exit 1; }
    else
        "$root/k8s/minikube-deploy.sh" --force 2>&1 | tee "$out/deploy.log"
    fi
}

save_logs() {
    local pod
    rm -rf "$out/logs"
    mkdir -p "$out/logs"
    for pod in $(kubectl get pods -o name); do
        kubectl logs --all-containers "$pod" >"$out/logs/${pod#pod/}.log" 2>&1 ||
            echo "could not save the log of $pod" >&2
    done
}

run() {
    local suite name rc=0
    mkdir -p "$out/venom"
    for suite in "$suites"/*.venom.yml; do
        name=$(basename "$suite" .venom.yml)
        mkdir -p "$out/venom/$name"
        if [[ "$mode" = llm ]]; then
            # shellcheck disable=SC2310  # its status is the answer; it needs no set -e inside
            venom_quiet "$name" "$out/venom/$name/stdout.log" run "$suite" --lib-dir "$suites/lib" \
                --output-dir "$out/venom/$name" --var root="$root" --var profile="$profile" \
                --var-from-file "$root/test/integration/complete.yml" || rc=1
        else
            venom run "$suite" --lib-dir "$suites/lib" --output-dir "$out/venom/$name" \
                --var root="$root" --var profile="$profile" --var-from-file "$root/test/integration/complete.yml" || rc=1
        fi
    done
    save_logs
    return "$rc"
}

if [[ "${VXM_INTEGRATION_LOCKED:-}" != 1 ]]; then
    # shellcheck source=scripts/integration-lock.sh
    . "$root/scripts/integration-lock.sh"
    export VXM_INTEGRATION_LOCKED=1
    run_locked k8s "integration:k8s" bash "$0" "$@"
    exit
fi

case "$cmd" in
    up) up ;;
    run) run ;;
    up-run) up; run ;;
    down) "$root/k8s/minikube-deploy.sh" --down ;;
    *) echo "unknown command $cmd" >&2; exit 1 ;;
esac
