#!/usr/bin/env bash
# Sourced by scripts/compare.sh and scripts/compare-ctl.sh (needs $root, the
# repository): the parts of a compare run's provenance key that can change
# under a run (test/load/provenance.go), and what both scripts must agree on:
# the machine a run records, the check before using a lock in /tmp, when a unit
# is finished and the defaults of the CPU lists, the guard's and noise limits and the ceilings' steps.
# shellcheck disable=SC2154,SC2034 # root is the sourcing script's; the *_src names are its

# The ceilings' steps when VXMC_CEILING_RATES and VXMC_CEILING_STEP are unset.
ceiling_rates_default=5,10,20,40,80,160
ceiling_step_default=3m

# The noise limits when VXMC_NOISE_MAX_CORES and VXMC_NOISE_MAX_SWAP are unset.
noise_max_cores_default=1
noise_max_swap_default=1

# The guard's limits, or their defaults.
guard_min_free=${VXMC_GUARD_MIN_FREE:-8G}
guard_min_available=${VXMC_GUARD_MIN_AVAILABLE:-12G}
guard_max_swap_growth=${VXMC_GUARD_MAX_SWAP_GROWTH:-2G}

# check_guard_limits LOAD: fail, saying why, unless the guard (LOAD is the built
# generator) can read the limits.
check_guard_limits() {
    if ! "$1" guard -min-free "$guard_min_free" -min-available "$guard_min_available" \
        -max-swap-growth "$guard_max_swap_growth" -check; then
        echo "VXMC_GUARD_MIN_FREE, VXMC_GUARD_MIN_AVAILABLE or VXMC_GUARD_MAX_SWAP_GROWTH is not a byte count (see the error above)" >&2
        return 1
    fi
}

# default_cpus: set backend_cpus and client_cpus to the CPU lists a run takes
# unless given both: the upper half of the physical cores with their SMT
# siblings for the backends, the rest for the generator.
# shellcheck disable=SC2312 # coreutils filters over lscpu; with pipefail a failing lscpu still fails the assignment
default_cpus() {
    local split
    # lscpu -p lines: CPU,CORE. Cores at or above the median core id go to
    # the backends, with every CPU (SMT thread) on them.
    split=$(lscpu -p=CORE | grep -v '^#' | sort -un | awk '{c[NR] = $1} END {print c[int(NR / 2) + 1]}')
    backend_cpus=$(lscpu -p=CPU,CORE | grep -v '^#' | awk -F, -v s="$split" '$2 >= s {print $1}' | paste -sd,)
    client_cpus=$(lscpu -p=CPU,CORE | grep -v '^#' | awk -F, -v s="$split" '$2 < s {print $1}' | paste -sd,)
}

# ceiling_sizes_default HOSTS: the size ceiling's estates when
# VXMC_CEILING_SIZES is unset: HOSTS doubled up to 64x.
# shellcheck disable=SC2312 # arithmetic through paste; there is no failure to handle
ceiling_sizes_default() { for i in 0 1 2 3 4 5 6; do echo $(($1 << i)); done | paste -sd,; }

# finished DIR: the unit DIR ended: scripts/compare.sh does not run it again.
finished() { [[ -e "$1/done" ]] || [[ -e "$1/failed" ]] || [[ -e "$1/guarded" ]] || [[ -e "$1/skipped" ]]; }

# machine: the CPU model and the memory, in whole GiB, of this machine (JSON),
# as versions.json's common.cpu and common.memory record them.
# shellcheck disable=SC2312 # provenance: a tool that fails records an empty value instead of aborting the run
machine() {
    jq -n --arg cpu "$(LC_ALL=C lscpu | sed -n 's/^Model name: *//p')" \
        --arg memory "$(LC_ALL=C free -g | awk '/^Mem:/ {print $2 " GiB"}')" '{cpu: $cpu, memory: $memory}'
}

# own_files PATH...: fail, saying why, unless each PATH (a lock or its .owner)
# is absent or a regular file of this user's. /tmp is shared: another user
# could create the name first, and a write through their symlink would
# overwrite a file of this user's (as in scripts/integration-lock.sh).
own_files() {
    local f
    for f in "$@"; do
        if [[ -L "$f" ]] || { [[ -e "$f" ]] && { [[ ! -f "$f" ]] || [[ ! -O "$f" ]]; }; }; then
            echo "refusing $f: it is a symlink, not a regular file or not yours; ask its owner (ls -l shows who) or root to remove it, or remove it yourself if it is yours and no compare run is using it" >&2
            return 1
        fi
    done
}

# The images a unit runs in, by the (floating) names they come from. A run
# does not use these names after its first use: run_image pins each under a
# name of the run's own, so that a rebuild or pull elsewhere on the machine
# (task integration rebuilds localhost/vxmi-openvoxdb:latest) cannot change
# what a run's later units run in.
pg_src=docker.io/library/postgres:18.4-alpine@sha256:9a8afca54e7861fd90fab5fdf4c42477a6b1cb7d293595148e674e0a3181de15
os_src=quay.io/centos/centos:stream10@sha256:cd6f26541b81c79888f35ef10f0df31add383717774d84f3b73cec3d742f1a01 # stream10, as in scripts/unit-check.sh
pdb_src=localhost/vxmi-openvoxdb:latest

# run_image RUN ROLE: the name of RUN's own tag of the ROLE image (base:
# what vx-muro runs in; openvoxdb; postgres). The repository part is a hash
# of the run's name because image names must be lowercase and RUN's need not
# be. Remove a run's tags by these names (podman rmi NAME), never by pruning.
# shellcheck disable=SC2312 # a fixed string through coreutils filters; there is no failure to handle
run_image() { echo "localhost/vxmc-run-$(printf %s "$1" | sha256sum | cut -c1-8):$2"; }

# image_id RUN ROLE SRC: the ID of the ROLE image RUN uses: its own tag once
# the run has pinned one, otherwise SRC's; empty when neither exists.
image_id() {
    podman image inspect -f '{{.Id}}' "$(run_image "$1" "$2")" 2>/dev/null ||
        podman image inspect -f '{{.Id}}' "$3" 2>/dev/null || true
}

# fingerprint PKG FILE...: a hash of the module's Go files that PKG is built
# from (every module package it imports, with go.mod and go.sum) and of FILE,
# names and contents; it changes exactly when one of them does.
fingerprint() {
    local pkg=$1 listed sources
    shift
    listed=$(cd "$root" && CGO_ENABLED=0 go list -deps -f \
        '{{if and .Module (eq .Module.Path "github.com/voxpupuli/vx-muro")}}{{range .GoFiles}}{{$.Dir}}/{{.}}
{{end}}{{range .EmbedFiles}}{{$.Dir}}/{{.}}
{{end}}{{end}}' "$pkg") || return 1
    # shellcheck disable=SC2312 # coreutils filters over go.mod, which is never missing, so the list is never empty
    sources=$(printf '%s\n' "$listed" "$root/go.mod" "$root/go.sum" "$@" | grep . | sort -u)
    # shellcheck disable=SC2312 # a file in the list that cannot be read makes cat fail loudly on stderr and changes the hash
    while read -r f; do
        printf '== %s\n' "${f#"$root"/}"
        cat "$f"
    done <<<"$sources" | sha256sum | cut -c1-16
}

# harness_key: the harness's fingerprint, as scripts/compare.sh records it
# in versions.json's common.harness: the generator's Go files, the compare
# scripts, the OpenVoxDB entrypoint, Containerfile and PostgreSQL init SQL
# (the image recipes). The images themselves are keyed by their IDs.
harness_key() {
    fingerprint ./test/load "$root/scripts/compare.sh" "$root/scripts/compare-fingerprint.sh" \
        "$root/test/compare/openvoxdb-entrypoint.sh" "$root/test/integration/Containerfile.openvoxdb" \
        "$root/test/integration/images/postgres/01-extensions.sql"
}

# vx_muro_key: vx-muro's sources' fingerprint (versions.json's
# vx-muro.source and vx-muro-queued.source).
vx_muro_key() { fingerprint ./cmd/vx-muro; }
