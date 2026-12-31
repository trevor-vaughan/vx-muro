#!/usr/bin/env bash
# Usage: integration.sh up|run|down|cycle <out-dir> [human|llm]
#   up    build the parity replayer and the images (vx-muro must already be
#         built static at bin/vx-muro), start the stack, wait until healthy
#   run   run the Venom suites in order; results under <out-dir>/venom
#   down  save every container's log to <out-dir>/logs, remove the stack
#   cycle up, run, then down whether or not up or run failed (task integration)
# Every command runs under the host-wide lock /tmp/vx-muro-integration-<uid>.lock
# (scripts/integration-lock.sh): runs from other checkouts share the container
# names and the compose project, so a second run waits for the first. cycle
# holds the lock from up through down.
# llm mode prints nothing for passing suites and only failures otherwise.
# VXM_FIPS=1 (task integration FIPS=1) is the FIPS leg: bin/vx-muro must be built
# against the FIPS module $VXM_FIPS_MODULE (the Taskfile's FIPS_MODULE), and the
# suites get the vars fips (1, else 0) and fips_module.
set -euo pipefail
cmd=${1:?usage: integration.sh up|run|down|cycle <out-dir> [human|llm]}
out=$(realpath -m "${2:?out-dir required}")
mode=${3:-human}
case "$mode" in
    human|llm) ;;
    *) echo "integration.sh: unknown mode '$mode' (want human or llm)" >&2; exit 2 ;;
esac
root=$(cd "$(dirname "$0")/.." && pwd)
itest=$root/test/integration
compose=(podman-compose -f "$itest/compose.yml")
export VXM_OUT=$out
export PATH=$root/.tools/bin:$PATH
fips=${VXM_FIPS:-0}
case "$fips" in
    0) fips_module="" ;;
    1) fips_module=${VXM_FIPS_MODULE:?VXM_FIPS=1 needs VXM_FIPS_MODULE (run through task integration FIPS=1)} ;;
    *) echo "VXM_FIPS must be 0 or 1, not '$fips'" >&2; exit 1 ;;
esac

# Rootless podman on an overlay root (a container inside a container) cannot
# mount the kernel overlay buildah puts over the build context; fuse-overlayfs can.
podman_build_opts=()
if podman info --format '{{index .Store.GraphStatus "Backing Filesystem"}}' 2>/dev/null | grep -x overlayfs >/dev/null &&
    command -v fuse-overlayfs >/dev/null; then
    podman_build_opts=(--storage-opt overlay.mount_program="$(command -v fuse-overlayfs)")
fi

# shellcheck source=scripts/integration-images.sh
. "$root/scripts/integration-images.sh"
# shellcheck source=scripts/venom-quiet.sh
. "$root/scripts/venom-quiet.sh"

log() { [[ "$mode" = llm ]] || echo "$@"; }

up() {
    mkdir -p "$out" "$itest/bin"
    if ! go version -m "$root/bin/vx-muro" | grep 'CGO_ENABLED=0' >/dev/null; then
        echo "$root/bin/vx-muro is not a static (CGO_ENABLED=0) build; run task build" >&2
        exit 1
    fi
    local built image
    built=$(go version -m "$root/bin/vx-muro" | sed -n 's/^\tbuild\tGOFIPS140=//p')
    # The build info records the module with its snapshot hash (<version>-<hash>); compare the version.
    if [[ "$fips" = 1 ]] && [[ "${built%%-*}" != "$fips_module" ]]; then
        echo "$root/bin/vx-muro is built against FIPS module '${built:-none}', not $fips_module: run task build FIPS=1" >&2
        exit 1
    fi
    if [[ "$fips" = 0 ]] && [[ -n "$built" ]]; then
        echo "$root/bin/vx-muro is a FIPS-module build ($built); the standard leg runs the standard build: run task build without FIPS=1" >&2
        exit 1
    fi
    cp "$root/bin/vx-muro" "$itest/bin/vx-muro"
    CGO_ENABLED=0 go build -tags integration -o "$itest/bin/parity" "$root/test/integration/parity"
    local ref
    for ref in "${compose_images[@]}"; do
        image=${ref#localhost/vxmi-}
        image=${image%:latest}
        log "building ${ref%:latest}"
        podman "${podman_build_opts[@]}" build -q -t "$ref" \
            -f "$itest/Containerfile.$image" "$itest" >"$out/build-$image.log" 2>&1 ||
            { cat "$out/build-$image.log" >&2; exit 1; }
    done
    log "starting the stack"
    "${compose[@]}" up -d --no-build >"$out/compose-up.log" 2>&1 || { cat "$out/compose-up.log" >&2; exit 1; }
    local deadline=$((SECONDS + 600)) c
    for c in vxmi-server vxmi-server-pdb vxmi-openvoxdb vxmi-postgres; do
        until podman healthcheck run "$c" >/dev/null 2>&1; do
            if [[ "$SECONDS" -ge "$deadline" ]]; then
                echo "$c not healthy after 600s; last log lines:" >&2
                podman logs --tail 30 "$c" >&2
                exit 1
            fi
            sleep 5
        done
        log "$c healthy"
    done
}

run() {
    local suite name rc=0
    mkdir -p "$out/venom"
    for suite in "$itest"/suites/*.venom.yml; do
        name=$(basename "$suite" .venom.yml)
        mkdir -p "$out/venom/$name"
        if [[ "$mode" = llm ]]; then
            # shellcheck disable=SC2310  # its status is the answer; it needs no set -e inside
            venom_quiet "$name" "$out/venom/$name/stdout.log" run "$suite" --lib-dir "$itest/suites/lib" \
                --output-dir "$out/venom/$name" --var out="$out" --var fips="$fips" --var fips_module="$fips_module" \
                --var-from-file "$itest/complete.yml" || rc=1
        else
            venom run "$suite" --lib-dir "$itest/suites/lib" --output-dir "$out/venom/$name" \
                --var out="$out" --var fips="$fips" --var fips_module="$fips_module" --var-from-file "$itest/complete.yml" || rc=1
        fi
    done
    return "$rc"
}

down() {
    mkdir -p "$out/logs"
    local c
    for c in $(podman ps -a --filter label=com.docker.compose.project=vx-muro-integration --format '{{.Names}}'); do
        podman logs "$c" >"$out/logs/$c.log" 2>&1 || echo "could not save the log of $c" >&2
    done
    # vx-muro's own log and the second-URL logger's, if the server got that far.
    rm -rf "$out/logs/vx-muro"
    if podman container exists vxmi-server &&
        ! podman cp vxmi-server:/var/log/vx-muro "$out/logs/vx-muro" 2>/dev/null; then
        echo "vxmi-server has no /var/log/vx-muro to save" >&2
    fi
    # The test containers hold no state worth a graceful stop.
    "${compose[@]}" down -v -t 1 >"$out/compose-down.log" 2>&1 || { cat "$out/compose-down.log" >&2; exit 1; }
}

if [[ "${VXM_INTEGRATION_LOCKED:-}" != 1 ]]; then
    # shellcheck source=scripts/integration-lock.sh
    . "$root/scripts/integration-lock.sh"
    export VXM_INTEGRATION_LOCKED=1
    run_locked integration integration bash "$0" "$@"
    exit
fi

case "$cmd" in
    up) up ;;
    run) run ;;
    down) down ;;
    cycle)
        # down's own failure exits non-zero from inside the trap.
        trap 'rc=$?; trap - EXIT; down; exit "$rc"' EXIT
        up
        run
        ;;
    *) echo "unknown command $cmd" >&2; exit 1 ;;
esac
