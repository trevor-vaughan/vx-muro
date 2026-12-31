#!/usr/bin/env bash
# Usage: compare.sh <out-dir> <run> <mode> <scenarios> <backends> <duration> <idle> <memory> <backend-cpus> <client-cpus> <data-root>
#
# Head-to-head benchmark: vx-muro against stock OpenVoxDB (+ PostgreSQL),
# each in containers on this host's network, driven by the same generator
# (test/load `load compare`) with the same PKI and estate. Scenarios run one
# at a time, never two backends at once.
#
#   run           the run's directory name under out-dir; empty for a new one
#                 (the time); an existing one's finished units are kept
#   scenarios     space-separated PROFILE:HOSTS:REPEATS (profile a, b or c), or a
#                 ceiling on regular catalogs (profile c, one repeat; `load
#                 ceiling`): rate:HOSTS (offered rate stepped up on a fixed
#                 estate) or size:HOSTS (estate grown from HOSTS); the
#                 ceilings' steps come from VXMC_CEILING_RATES (5,10,20,40,80,
#                 160), VXMC_CEILING_STEP (3m), VXMC_CEILING_SIZES (HOSTS
#                 doubled up to 64x) and duration (paced phase per size)
#   backends      space-separated, from: vx-muro vx-muro-queued openvoxdb
#                 (vx-muro-queued: vx-muro with command_ack: queued)
#   duration      paced phase length; idle: each idle probe's length
#   memory        memory budget per backend in MiB: sizes OpenVoxDB's JVM heap
#                 and PostgreSQL's memory settings (not enforced: see
#                 docs/maintainer/performance.md, "vx-muro versus OpenVoxDB")
#   backend-cpus  CPU list both backends are pinned to; client-cpus the
#                 generator's (disjoint). Empty: the upper half of the physical
#                 cores with their SMT siblings for the backends, the rest for
#                 the generator
#   data-root     where stores go (big at 10,000 hosts); each unit's data is
#                 deleted when the unit ends. Created mode 0700 when absent;
#                 refused when it is a symlink, not a directory of this user's
#                 or writable by group or others
#
# Every unit (scenario, repeat, backend) writes <run-dir>/<profile>-h<hosts>/
# <backend>/r<k>/: compare.json (the generator), ops.json (storage, cold
# start, recovery, footprint), logs, and `done` on success or `failed`
# (with the error) on failure. A unit marked done, failed, guarded or skipped
# (the last two: below) is passed over, so re-running with the same run-dir
# resumes; delete a unit's directory to run it again.
# At the end `load summarize` writes summary.json and summary.md.
#
# The machine's guard (`load guard`) runs beside every unit and stops it,
# recorded as `guarded` with the reason, when free space on data-root's
# filesystem would fall below VXMC_GUARD_MIN_FREE (8G), MemAvailable below
# VXMC_GUARD_MIN_AVAILABLE (12G), or the swap of the benchmark's own processes
# (the unit's shell with the generator, and its containers) grow by more than
# VXMC_GUARD_MAX_SWAP_GROWTH (2G); the host's swap is recorded, not enforced
# (host processes outside the benchmark grow it on their own). A unit whose disk need, estimated from the
# run's earlier units (`load diskplan`), would cross the first is skipped,
# recorded as `skipped`. Neither counts as a failure of the backend.
# A limit is a byte count with an optional K, M or G; one the guard cannot read
# ends the script (exit 2) before the first unit. A guard that itself fails
# (it cannot start, or can no longer sample the machine) ends it too (exit 1),
# its unit left unfinished, so that a resume runs it.
#
# Host noise (noise.go): each measured phase records the CPU used outside the
# benchmark and the host's swap traffic. A unit whose phase means exceed
# VXMC_NOISE_MAX_CORES (1) or VXMC_NOISE_MAX_SWAP (1 MiB/s) is set aside under
# noisy/ and run again after a 2-minute quiet window, at most twice; then
# kept, flagged in the summary. After a scenario's repeats, one still flagged
# and over 30% from its siblings' median runs once more.
set -euo pipefail
out=$(realpath -m "${1:?out-dir required}")
run=$out/${2:-$(date +%Y%m%dT%H%M%S)}
mode=$3 scenarios=$4 backends=$5 duration=$6 idle=$7 memory_mb=$8 backend_cpus=$9 client_cpus=${10}
# Without -s's symlink expansion, so that the data root's own check sees one.
data_arg=$(realpath -ms "${11:?data-root required}")
data_root=$(realpath -m "$data_arg")
root=$(cd "$(dirname "$0")/.." && pwd)
bin=$run/bin

# fingerprint, harness_key, vx_muro_key: the provenance hashes; pg_src,
# os_src, pdb_src and run_image: the images and the run's own tags of them;
# finished, own_files, machine, check_guard_limits and the defaults compare-ctl.sh must agree on.
# shellcheck source=scripts/compare-fingerprint.sh
. "$root/scripts/compare-fingerprint.sh"
ceiling_rates=${VXMC_CEILING_RATES:-$ceiling_rates_default}
ceiling_step=${VXMC_CEILING_STEP:-$ceiling_step_default}
ceiling_sizes=${VXMC_CEILING_SIZES:-}
noise_max_cores=${VXMC_NOISE_MAX_CORES:-$noise_max_cores_default}
noise_max_swap=${VXMC_NOISE_MAX_SWAP:-$noise_max_swap_default}
pg_image=$(run_image "$(basename "$run")" postgres)
os_image=$(run_image "$(basename "$run")" base)
pdb_image=$(run_image "$(basename "$run")" openvoxdb)
vxm_port=18081 vxm_metrics=19150 pdb_port=18091 pdb_http=18090 pg_port=15432
ctr_vxm=vxmc-vx-muro ctr_pdb=vxmc-openvoxdb ctr_pg=vxmc-postgres

# shellcheck disable=SC2312 # date only stamps a message or a timing and does not fail
log() { [[ "$mode" = llm ]] || printf '%s %s\n' "$(date +%H:%M:%S)" "$*"; }

if [[ -z "$backend_cpus" ]] || [[ -z "$client_cpus" ]]; then default_cpus; fi
[[ -n "${scenarios// /}" ]] || { echo "SCENARIOS: empty; want PROFILE:HOSTS:REPEATS ..." >&2; exit 2; }
allow_10k=''
for sc in $scenarios; do
    # profile a, b or c; at least 20 hosts (two Nagios groups); repeats 1-99.
    if ! [[ "$sc" =~ ^([abc]:([1-9][0-9]{1,5}):[1-9][0-9]?|(rate|size):([1-9][0-9]{1,5}))$ ]] ||
        [[ "${BASH_REMATCH[2]:-${BASH_REMATCH[4]}}" -lt 20 ]]; then
        echo "SCENARIOS: $sc: want PROFILE:HOSTS:REPEATS (profile a, b or c, HOSTS >= 20, REPEATS 1-99), rate:HOSTS or size:HOSTS" >&2
        exit 2
    fi
    # The 10,000-host part runs only once allowed for this run (task
    # compare:10k RUN=<run>, which compare-ctl.sh records in ctl/go-10k).
    if [[ "${BASH_REMATCH[2]:-${BASH_REMATCH[4]}}" -ge 10000 ]] && [[ ! -e "$run/ctl/go-10k" ]] && [[ "${VXMC_ALLOW_10K:-}" != 1 ]]; then
        echo "SCENARIOS: $sc: 10,000 hosts or more run only after \`task compare:10k RUN=$(basename "$run")\` (or with VXMC_ALLOW_10K=1)" >&2
        exit 2
    fi
    [[ "${BASH_REMATCH[2]:-${BASH_REMATCH[4]}}" -lt 10000 ]] || allow_10k=1
done
[[ -n "${backends// /}" ]] || { echo "BACKENDS: empty" >&2; exit 2; }
for b in $backends; do
    case "$b" in vx-muro | vx-muro-queued | openvoxdb) ;; *) echo "BACKENDS: unknown backend $b; valid backends: vx-muro vx-muro-queued openvoxdb" >&2; exit 2 ;; esac
done
# One compare run on the machine at a time, whatever its name: the units use
# fixed container names, ports and CPUs. This script re-runs itself under
# flock(1) (-o: the lock is not passed to the containers or the generator),
# so the lock lasts exactly as long as this run and goes with it.
lock=${VXMC_COMPARE_LOCK:-/tmp/vx-muro-compare.lock}
# shellcheck disable=SC2310 # predicate: its status is the condition
own_files "$lock" "$lock.owner" || exit 1
if [[ "${VXMC_COMPARE_LOCKED:-}" != "$lock" ]]; then
    # The driver's probes (compare-ctl.sh machine_busy) hold the lock for a
    # moment, so wait a little: only a holder that stays is another run.
    if ! flock -w 3 "$lock" true; then
        # shellcheck disable=SC2312 # the echo fallback covers an unreadable or empty owner file; this only words a message
        echo "another compare run is active ($(grep . "$lock.owner" 2>/dev/null || echo "lock $lock")); not starting" >&2
        exit 75
    fi
    VXMC_COMPARE_LOCKED=$lock exec flock -w 3 -o -E 75 "$lock" "$0" "$@"
fi
echo "pid $$, run $(basename "$run")" >"$lock.owner"

# A paused run (compare-ctl.sh pause) starts nothing: here, and before each
# unit below, so that a pause landing while this script starts takes effect.
paused() { [[ -e "$run/ctl/paused" ]]; }
# shellcheck disable=SC2310 # predicate: its status is the condition
if paused; then
    log "run $(basename "$run") is paused (task compare:resume to go on); not starting"
    exit 0
fi

# Every command this script and compare-fingerprint.sh run on the host, checked
# before the first unit: a missing one would otherwise fail each unit where it
# is first called, hours in (sqlite3 runs only after a unit's load phases).
missing=()
for c in awk basename cat comm cp curl cut date dd df dirname du fincore find flock free git go grep head id jq \
    lscpu mkdir mv nproc numfmt paste pgrep podman realpath rm sed sha256sum sleep sort sqlite3 stat sync tail \
    taskset tee touch uname; do
    command -v "$c" >/dev/null || missing+=("$c")
done
if [[ "${#missing[@]}" -gt 0 ]]; then
    echo "missing commands: ${missing[*]}; install them on this host (see docs/maintainer/performance.md, \"vx-muro versus OpenVoxDB\")" >&2
    exit 2
fi
# drop_cache, du_bytes and rm_data run under podman unshare, which podman
# refuses root: a unit would fail only after its load phases.
uid=$(id -u)
if [[ "$uid" = 0 ]]; then
    echo "compare.sh needs rootless podman: run it as an unprivileged user, not root (see docs/maintainer/performance.md, \"vx-muro versus OpenVoxDB\")" >&2
    exit 2
fi

ncpu=$(taskset -c "$backend_cpus" nproc)
log "run $run: backends on CPUs $backend_cpus, generator on $client_cpus"
# The stores are deleted and bind-mounted by path under the data root. In a
# shared directory (/tmp) another user could have made it first, and could
# then swap a unit's directory for a symlink while the unit runs.
# shellcheck disable=SC2174 # only the data root's own mode matters here
[[ -L "$data_arg" ]] || mkdir -p -m 700 "$data_arg"
perms=''
if [[ ! -L "$data_arg" ]]; then perms=$(stat -c %a "$data_arg"); fi
if [[ -z "$perms" ]] || [[ ! -d "$data_arg" ]] || [[ ! -O "$data_arg" ]] || ((8#$perms & 8#022)); then
    echo "refusing data root $data_arg: it must be a directory of yours, not a symlink, that neither group nor others can write to (ls -ld shows; chmod go-w, or set DATA_DIR to another path)" >&2
    exit 1
fi
fstype=$(stat -f -c %T "$data_arg")
if [[ "$fstype" = tmpfs ]] || [[ "$fstype" = ramfs ]]; then
    echo "WARNING: data root $data_arg is on $fstype: storage, cold start and recovery figures would not describe a disk (set DATA_DIR to a directory on one)" >&2
fi
# Not stat's name for it, which is one for ext2, ext3 and ext4.
data_fs=$(df --output=fstype "$data_root" | tail -1)
# shellcheck disable=SC2312 # the substitution only words a message
log "stores under $data_root ($data_fs, $(df -h --output=avail "$data_root" | tail -1 | tr -d ' ') free)"
mkdir -p "$run" "$bin"

# record_command: how the run was made, for the report (load summarize): the
# command that started its driver, if it has one, and this invocation as
# `task compare` with every setting, once each.
record_command() {
    local line name value lines=()
    if [[ -e "$run/ctl/settings" ]]; then
        line="task compare:resume"
        [[ ! -e "$run/ctl/go-10k" ]] || line="task compare:full"
        name=$(basename "$run")
        line+=" RUN=${name@Q}"
        while IFS='=' read -r name value; do
            [[ -z "$name" ]] || line+=" $name=${value@Q}"
        done <"$run/ctl/settings"
        lines+=("$line")
    fi
    line=''
    [[ -z "$allow_10k" ]] || line='VXMC_ALLOW_10K=1 '
    for name in VXMC_CEILING_RATES VXMC_CEILING_STEP VXMC_CEILING_SIZES VXMC_NOISE_MAX_CORES VXMC_NOISE_MAX_SWAP \
        VXMC_GUARD_MIN_FREE VXMC_GUARD_MIN_AVAILABLE VXMC_GUARD_MAX_SWAP_GROWTH; do
        value=${!name:-}
        [[ -z "$value" ]] || line+="$name=${value@Q} "
    done
    name=$(basename "$run")
    line+="task compare RUN=${name@Q} SCENARIOS=${scenarios@Q} BACKENDS=${backends@Q} DURATION=${duration@Q}"
    line+=" IDLE=${idle@Q} MEMORY_MB=${memory_mb@Q} BACKEND_CPUS=${backend_cpus@Q} CLIENT_CPUS=${client_cpus@Q} DATA_DIR=${data_root@Q}"
    lines+=("$line")
    for line in "${lines[@]}"; do
        grep -Fxqs -- "$line" "$run/commands.txt" || printf '%s\n' "$line" >>"$run/commands.txt"
    done
}
record_command
# pin_image SRC TAG: the run's own tag of an image, made on the run's first
# use (SRC is built or pulled only if missing) and kept for the rest of it.
pin_image() {
    ! podman image exists "$2" || return 0
    if ! podman image exists "$1"; then
        if [[ "$1" = "$pdb_src" ]]; then
            podman build -q -t "$1" -f "$root/test/integration/Containerfile.openvoxdb" "$root/test/integration" >/dev/null
        else
            podman pull -q "$1" >/dev/null
        fi
    fi
    podman tag "$1" "$2"
}
pin_image "$pdb_src" "$pdb_image"
pin_image "$pg_src" "$pg_image"
pin_image "$os_src" "$os_image"

# remove_containers: forced, after the graceful stops (stop) or when a unit
# is abandoned; OpenVoxDB's PID 1 ignores SIGTERM, so no long grace period.
# -v here and in stop: the postgres image declares a volume, and its anonymous
# instance would otherwise stay behind each unit.
remove_containers() { podman rm -f -v -t 5 "$ctr_vxm" "$ctr_pdb" "$ctr_pg" >/dev/null 2>&1 || true; }

# save_logs: the logs of whatever unit containers still exist (a unit that
# failed part-way), before they are removed.
save_logs() {
    local c
    for c in "$ctr_vxm" "$ctr_pdb" "$ctr_pg"; do
        podman container exists "$c" || continue
        podman logs "$c" >"$unit/$c-final.log" 2>&1 || true
        [[ "$c" != "$ctr_pdb" ]] || podman cp "$c:/var/log/puppetlabs/puppetdb/puppetdb.log" "$unit/puppetdb-final.log" 2>/dev/null || true
    done
}
# Files owned by the containers' users (PostgreSQL's) need the user namespace.
rm_data() { [[ ! -e "$1" ]] || podman unshare rm -rf "$1"; }

# kill_tree PID: SIGTERM a process and its descendants, children first.
kill_tree() {
    local c
    for c in $(pgrep -P "$1" || true); do kill_tree "$c"; done
    kill -TERM "$1" 2>/dev/null || true
}

# On any exit (an error in this shell, Ctrl-C, SIGTERM): stop the unit under
# way (a background job, which ignores SIGINT itself), keep its logs, remove
# the containers and delete its data (up to ~100 GB under data-root). The
# unit gets neither done nor failed, so a resume runs it again.
job='' guard='' dir='' unit=''
gbfmt() { awk -v b="$1" 'BEGIN {printf "%.1f GB", b / 1e9}'; }
cleanup() {
    local rc=$?
    trap - EXIT
    # Not back to the default: a second signal (compare:stop after a pause or
    # Ctrl-C) would end this half way, the containers and the data left.
    trap '' INT TERM
    if [[ -n "$job" ]]; then
        kill_tree "$job"
        wait "$job" 2>/dev/null || true
    fi
    if [[ -n "$guard" ]]; then
        kill_tree "$guard"
        wait "$guard" 2>/dev/null || true
    fi
    # shellcheck disable=SC2310 # predicate: its status is the condition
    if [[ -n "$unit" ]] && [[ -d "$unit" ]] && ! finished "$unit"; then
        save_logs
        log "interrupted: $unit left unfinished (exit $rc); it reruns on resume"
    fi
    remove_containers
    [[ -z "$dir" ]] || rm_data "$dir"
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
remove_containers
du_bytes() { podman unshare du -sb "$@" | awk '{s += $1} END {print s + 0}'; }

# OpenVoxDB sizing, from the memory budget: the JVM heap per OpenVoxDB's
# scaling guidance (128 MB + 1 MB per node) but at most half the budget;
# PostgreSQL gets the rest, split as PgTune does for a web workload.
pg_settings() {
    local hosts=$1 heap=$((128 + $1))
    [[ "$heap" -le $((memory_mb / 2)) ]] || heap=$((memory_mb / 2))
    local pg=$((memory_mb - heap))
    local shared=$((pg / 4)) maint=$((pg / 16)) work=$(((pg - pg / 4) / 300))
    [[ "$maint" -le 2048 ]] || maint=2048
    [[ "$work" -ge 4 ]] || work=4
    local gather=$((ncpu / 2))
    [[ "$gather" -le 4 ]] || gather=4
    heap_mb=$heap
    pg_args=(-c "shared_buffers=${shared}MB" -c "effective_cache_size=$((pg * 3 / 4))MB"
        -c "maintenance_work_mem=${maint}MB" -c "work_mem=${work}MB" -c max_connections=100
        -c checkpoint_completion_target=0.9 -c wal_buffers=16MB -c default_statistics_target=100
        -c random_page_cost=1.1 -c effective_io_concurrency=200 -c min_wal_size=1GB -c max_wal_size=4GB
        -c "max_worker_processes=$ncpu" -c "max_parallel_workers=$ncpu"
        -c "max_parallel_workers_per_gather=$gather" -c "max_parallel_maintenance_workers=$gather")
}

# curl with the generator's compiler certificate; prints the status code.
pdb_get() {
    curl -s -o "${2:-/dev/null}" -w '%{http_code}' --max-time 10 --cacert "$dir/pki/ca.pem" \
        --cert "$dir/pki/compiler.pem" --key "$dir/pki/compiler.key" "$url$1" 2>/dev/null || true
}

# wait_status PATH CODE CONTAINER...: seconds (3 decimals) from $t0 until PATH
# answers CODE. Fails once a CONTAINER, the backend's, has stopped.
wait_status() {
    local deadline=$((SECONDS + 1800)) look=$((SECONDS + 5)) c running
    # shellcheck disable=SC2310,SC2312 # pdb_get ends in || true and always succeeds; an odd or empty code just keeps polling until the deadline
    until [[ "$(pdb_get "$1")" = "$2" ]]; do
        if [[ "$SECONDS" -ge "$deadline" ]]; then
            echo "no $2 from $1 within 1800 s" >&2
            return 1
        fi
        # Not on every poll: podman inspect would show in the start times.
        if [[ "$SECONDS" -ge "$look" ]]; then
            look=$((SECONDS + 5))
            for c in "${@:3}"; do
                running=$(podman inspect -f '{{.State.Running}}' "$c")
                if [[ "$running" = false ]]; then
                    echo "$c stopped before $1 answered $2; its log: $unit/$c-final.log" >&2
                    return 1
                fi
            done
        fi
        sleep 0.1
    done
    # shellcheck disable=SC2312 # date only stamps a message or a timing and does not fail
    echo "$(date +%s.%N) $t0" | awk '{printf "%.3f", $1 - $2}'
}

# listening: the TCP ports listening in this network namespace (the
# backends use the host's), one per line, in the text order comm(1) needs.
listening() {
    local port
    # /proc gives the port in hexadecimal, which bash reads and POSIX awk
    # does not.
    awk 'FNR > 1 && $4 == "0A" { split($2, a, ":"); print a[2] }' /proc/net/tcp /proc/net/tcp6 |
        while read -r port; do echo $((16#$port)); done | sort -u
}

# pin_tree PID: pin a process and its descendants (every thread) to the
# backend CPUs; children forked later inherit it.
pin_tree() {
    local p
    for p in $1 $(pgrep -P "$1" || true); do
        taskset -a -pc "$backend_cpus" "$p" >/dev/null
        [[ "$p" = "$1" ]] || pin_tree "$p"
    done
}

# pg_pinned CMD...: run CMD in the PostgreSQL container pinned to the backend
# CPUs. Its image has no taskset, so the command waits on a marker file while
# the host pins it, then execs.
pg_pinned() {
    local tag="vxmc-go-$$-$RANDOM" pid="" p i
    podman exec "$ctr_pg" sh -c 'while [ ! -e "/tmp/$0" ]; do sleep 0.05; done; rm -f "/tmp/$0"; exec "$@"' "$tag" "$@" &
    local ex=$!
    for ((i = 0; i < 400; i++)); do
        [[ -z "$pid" ]] || break
        for p in $(pgrep -f "$tag" || true); do
            # shellcheck disable=SC2312 # a vanished process reads empty, which is not sh
            [[ "$(cat "/proc/$p/comm" 2>/dev/null)" != sh ]] || pid=$p
        done
        [[ -n "$pid" ]] || sleep 0.05
    done
    if [[ -z "$pid" ]]; then
        kill "$ex" 2>/dev/null || true
        echo "pg_pinned: $1 did not start within 20 s" >&2
        return 1
    fi
    taskset -a -pc "$backend_cpus" "$pid" >/dev/null
    podman exec "$ctr_pg" touch "/tmp/$tag"
    wait "$ex"
}

# drop_cache DIR...: evict the files under DIR from the page cache
# (posix_fadvise DONTNEED through dd; dropping the whole cache needs root) and
# print the bytes still cached, measured with fincore.
drop_cache() {
    sync
    podman unshare find "$@" -type f -exec dd if={} iflag=nocache count=0 status=none \;
    # fincore falls back to mincore when cachestat is not permitted here; the
    # warning it prints for that is dropped, any other error kept.
    # shellcheck disable=SC2312 # the grep only drops a known warning from stderr
    podman unshare find "$@" -type f -exec fincore --bytes --noheadings --raw -o RES {} + \
        2> >(grep -v 'failed to do cachestat' >&2) | awk '{s += $1} END {print s + 0}'
}

# run_container ARG...: `podman run -d ARG...`, with the command added to the
# unit's containers.txt. A secret goes in as -e NAME, not its value.
run_container() {
    { printf 'podman run -d'; printf ' %q' "$@"; echo; } >>"$unit/containers.txt"
    podman run -d "$@" >/dev/null
}

start_vx_muro() {
    run_container --name "$ctr_vxm" --network host --log-driver k8s-file \
        -v "$dir:$dir:z" -v "$bin/vx-muro:/usr/local/bin/vx-muro:ro,z" \
        --entrypoint taskset "$os_image" -c "$backend_cpus" \
        /usr/local/bin/vx-muro serve --config "$dir/vx-muro.yaml"
}

# pg_password is the unit's own (run_openvoxdb); -e NAME takes the value from
# podman's environment, which keeps it off the command line. The image's
# initdb trusts TCP connections from loopback unless --auth-host says
# otherwise; its local socket, which psql_q, pg_dump and pg_restore use,
# stays trusted.
start_postgres() {
    POSTGRES_PASSWORD=$pg_password run_container --name "$ctr_pg" --network host --log-driver k8s-file --shm-size 1g \
        -v "$dir/pg:/var/lib/postgresql/data:Z" \
        -v "$root/test/integration/images/postgres:/docker-entrypoint-initdb.d:ro,z" \
        -e POSTGRES_DB=openvoxdb -e POSTGRES_USER=openvoxdb -e POSTGRES_PASSWORD \
        -e POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256 \
        -e PGDATA=/var/lib/postgresql/data/pgdata -e PGPORT="$pg_port" \
        "$pg_image" -c "port=$pg_port" -c listen_addresses=127.0.0.1 "${pg_args[@]}"
    # shellcheck disable=SC2312 # an unusable pid makes taskset in pin_tree fail, which set -e reports
    pin_tree "$(podman inspect -f '{{.State.Pid}}' "$ctr_pg")"
}

start_openvoxdb() {
    VXMC_PG_PASSWORD=$pg_password run_container --name "$ctr_pdb" --network host --log-driver k8s-file \
        -v "$dir/pki:/opt/vxmc/pki:ro,z" -v "$dir/pdbvar:/opt/puppetlabs/server/data/puppetdb:Z" \
        -v "$root/test/compare/openvoxdb-entrypoint.sh:/opt/vxmc/entrypoint.sh:ro,z" \
        --entrypoint /opt/vxmc/entrypoint.sh \
        -e VXMC_CPUS="$backend_cpus" -e VXMC_HEAP="${heap_mb}m" -e VXMC_PDB_PORT="$pdb_port" \
        -e VXMC_PDB_HTTP_PORT="$pdb_http" -e VXMC_PG_PORT="$pg_port" -e VXMC_PG_PASSWORD "$pdb_image"
}

psql_q() { podman exec "$ctr_pg" psql -U openvoxdb -d "${2:-openvoxdb}" -p "$pg_port" -AtX -F, -c "$1"; }

# stop CONTAINER...: graceful stop (SIGTERM, up to 120 s), logs kept, numbered
# in stop order (main run, cold start, recovery) within the unit.
nstop=0
# OpenVoxDB's init is the `puppetdb foreground` shell, which as PID 1 ignores
# SIGTERM, so the JVM is sent it directly.
stop() {
    local c java
    for c in "$@"; do
        if [[ "$c" = "$ctr_pdb" ]]; then
            podman cp "$c:/var/log/puppetlabs/puppetdb/puppetdb.log" "$unit/$((nstop + 1))-puppetdb.log" 2>/dev/null || true
            # The JVM itself ($JAVA_BIN), not the runuser and bash -c wrappers
            # whose arguments hold the same command line.
            java=$(podman top "$c" hpid args | awk '$2 == "/usr/bin/java" && /puppetlabs\.puppetdb\.cli\.services/ {print $1}')
            [[ -z "$java" ]] || kill -TERM "$java"
        fi
        podman stop -t 120 "$c" >/dev/null
        nstop=$((nstop + 1))
        podman logs "$c" >"$unit/$nstop-$c.log" 2>&1 || true
        podman rm -v "$c" >/dev/null
    done
}

pdb_drained() {
    local deadline=$((SECONDS + 7200))
    until curl -s --max-time 10 "http://127.0.0.1:$pdb_http/status/v1/services/puppetdb-status" | jq -e '.status.queue_depth == 0' >/dev/null; do
        [[ "$SECONDS" -lt "$deadline" ]] || { echo "OpenVoxDB queue not drained within 7200 s" >&2; return 1; }
        sleep 1
    done
}

# run_vx_muro and run_openvoxdb run one unit: start on a fresh store, the
# generator's phases, then (stopped) storage, cold start and recovery.
# run_vx_muro's first argument is the backend: vx-muro, or vx-muro-queued
# (the same with command_ack: queued).
run_vx_muro() {
    url=https://127.0.0.1:$vxm_port
    local backend=$1 before ports pid storage db_bytes files tables cold empty cached
    # vx-muro's default log level for production (load setup writes error,
    # for the load test's gctrace parsing), in the file, so that the
    # recorded config/vx-muro.yaml is the whole of its settings.
    sed -i 's/^log_level: error$/log_level: info/' "$dir/vx-muro.yaml"
    grep -q '^log_level: info$' "$dir/vx-muro.yaml"
    [[ "$backend" != vx-muro-queued ]] || echo 'command_ack: queued' >>"$dir/vx-muro.yaml"
    # The memory budget as vx-muro's soft limit, as OpenVoxDB's heap and
    # PostgreSQL's settings are sized from it.
    echo "memory_limit: $((memory_mb << 20))" >>"$dir/vx-muro.yaml"
    before=$(listening)
    t0=$(date +%s.%N)
    start_vx_muro
    wait_status /pdb/query/v4/nodes/ready.load.example/facts 404 "$ctr_vxm" >/dev/null
    # shellcheck disable=SC2312 # a failing listening probe gives an empty port list
    ports=$(comm -13 <(echo "$before") <(listening) | sort -n | paste -sd,)
    pid=$(podman inspect -f '{{.State.Pid}}' "$ctr_vxm")
    mkdir -p "$unit/config"
    cp "$dir/vx-muro.yaml" "$unit/config/"
    generate "$backend" "$pid" "http://127.0.0.1:$vxm_metrics/metrics"
    if [[ "$kind" != compare ]]; then
        stop "$ctr_vxm"
        return
    fi
    stop "$ctr_vxm"
    # The files as vx-muro leaves them at shutdown (it checkpoints
    # the -wal on close; this records whether it did).
    files=$(find "$dir/data" -maxdepth 1 -type f -printf '%f %s\n' | jq -Rn '[inputs | split(" ") | {name: .[0], bytes: (.[1] | tonumber)}]')

    log "vx-muro: cold start"
    cached=$(drop_cache "$dir/data")
    t0=$(date +%s.%N)
    start_vx_muro
    cold=$(wait_status /pdb/query/v4/nodes/host00000.load.example/facts 200 "$ctr_vxm")
    stop "$ctr_vxm"

    # Storage after a full checkpoint, as OpenVoxDB's is after CHECKPOINT:
    # the -wal copied into the database and truncated (a no-op when vx-muro
    # already did so at close). The files are this user's (the container's
    # root maps to it), so the host's sqlite3 can write them.
    sqlite3 "$dir/data/vx-muro.db" 'PRAGMA wal_checkpoint(TRUNCATE)' >/dev/null
    storage=$(du_bytes "$dir/data")
    db_bytes=$(stat -c %s "$dir/data/vx-muro.db")
    tables=$(sqlite3 -readonly "$dir/data/vx-muro.db" -json \
        "SELECT m.tbl_name AS name, sum(d.pgsize) AS bytes FROM dbstat d JOIN sqlite_schema m ON m.name = d.name GROUP BY m.tbl_name ORDER BY 2 DESC")

    log "vx-muro: recovery (store deleted, start empty; repopulation is derived from the passes)"
    rm -rf "$dir/data"
    t0=$(date +%s.%N)
    start_vx_muro
    empty=$(wait_status /pdb/query/v4/nodes/ready.load.example/facts 404 "$ctr_vxm")
    stop "$ctr_vxm"

    jq -n --argjson total "$storage" --argjson db "$db_bytes" --argjson files "$files" --argjson tables "$tables" \
        --argjson cold "$cold" --argjson empty "$empty" --arg ports "$ports" --argjson cached "$cached" '{
        storage: {total_bytes: $total, database_bytes: $db, files_at_shutdown: $files, tables: $tables,
            measured: "data directory after vx-muro stopped and a sqlite3 wal_checkpoint(TRUNCATE); database_bytes is vx-muro.db; tables include their indexes (dbstat); files_at_shutdown is what vx-muro left"},
        cold_start_seconds: $cold, cold_start_page_cache_bytes: $cached,
        recovery: {method: "delete the store, start empty, hosts repopulate it (the fill pass, and settle where catalogs need a second pass); derived, see docs", empty_start_seconds: $empty},
        footprint: {listen_ports: ($ports | split(",") | map(tonumber)), services: ["vx-muro"], config_files: ["vx-muro.yaml"]}
    }' >"$unit/ops.json"
}

run_openvoxdb() {
    url=https://127.0.0.1:$pdb_port
    local before ports pids retries storage tables db_bytes queue_bytes cold cached dump_s dump_bytes restore_s start_s hosts=$2 n configs
    mkdir -p "$dir/pg" "$dir/pdbvar"
    pg_settings "$hosts"
    # PostgreSQL listens on the host's loopback, where any local user can
    # reach it while the unit runs.
    pg_password=$(head -c 32 /dev/urandom | sha256sum | cut -c1-32)
    before=$(listening)
    t0=$(date +%s.%N)
    start_postgres
    start_openvoxdb
    wait_status /pdb/query/v4/nodes/ready.load.example/facts 404 "$ctr_pg" "$ctr_pdb" >/dev/null
    # shellcheck disable=SC2312 # an unusable pid makes taskset in pin_tree fail, which set -e reports
    pin_tree "$(podman inspect -f '{{.State.Pid}}' "$ctr_pg")"
    # shellcheck disable=SC2312 # a failing listening probe gives an empty port list
    ports=$(comm -13 <(echo "$before") <(listening) | sort -n | paste -sd,)
    pids=$(podman inspect -f '{{.State.Pid}}' "$ctr_pg" "$ctr_pdb" | paste -sd,)
    configs=$( {
        podman exec "$ctr_pdb" sh -c 'ls -d /etc/puppetlabs/puppetdb/conf.d/* /etc/puppetlabs/puppetdb/*.xml /etc/puppetlabs/puppetdb/*.cfg /etc/sysconfig/puppetdb'
        podman exec "$ctr_pg" sh -c 'ls -d /var/lib/postgresql/data/pgdata/*.conf'
    } | jq -R . | jq -sc .)
    mkdir -p "$unit/config/openvoxdb" "$unit/config/postgres"
    podman cp "$ctr_pdb:/etc/puppetlabs/puppetdb/." "$unit/config/openvoxdb/"
    rm -rf "$unit/config/openvoxdb/ssl"
    sed -i 's/^password = .*/password = (random per unit, not recorded)/' "$unit/config/openvoxdb/conf.d/database.ini"
    podman cp "$ctr_pdb:/etc/sysconfig/puppetdb" "$unit/config/openvoxdb/sysconfig-puppetdb"
    for f in postgresql.conf postgresql.auto.conf pg_hba.conf; do
        podman cp "$ctr_pg:/var/lib/postgresql/data/pgdata/$f" "$unit/config/postgres/$f"
    done
    psql_q "SELECT name, setting, unit, source FROM pg_settings WHERE source NOT IN ('default', 'override') ORDER BY name" \
        >"$unit/config/postgres/pg_settings.csv"
    generate openvoxdb "$pids" ""
    if [[ "$kind" != compare ]]; then
        stop "$ctr_pdb" "$ctr_pg"
        return
    fi

    log "openvoxdb: drain, VACUUM (ANALYZE), CHECKPOINT, storage"
    pdb_drained
    psql_q 'VACUUM (ANALYZE)' >/dev/null
    psql_q 'CHECKPOINT' >/dev/null
    db_bytes=$(psql_q "SELECT pg_database_size('openvoxdb')")
    tables=$(psql_q "SELECT c.relname, pg_total_relation_size(c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relkind IN ('r','p','m') ORDER BY 2 DESC" |
        jq -Rn '[inputs | split(",") | {name: .[0], bytes: (.[1] | tonumber)}]')

    # Its log rolls over at 200 MB (puppetdb-<date>.<n>.log.gz); count them all.
    retries=$(podman exec "$ctr_pdb" sh -c 'cd /var/log/puppetlabs/puppetdb &&
        { cat puppetdb.log; for f in puppetdb-2*.log.gz; do [ ! -e "$f" ] || zcat "$f"; done; } | grep -c "Scheduling retry" || true')

    log "openvoxdb: backup (pg_dump -Fc)"
    t0=$(date +%s.%N)
    pg_pinned pg_dump -U openvoxdb -p "$pg_port" -Fc -f /var/lib/postgresql/data/backup.dump openvoxdb
    # shellcheck disable=SC2312 # date only stamps a message or a timing and does not fail
    dump_s=$(echo "$(date +%s.%N) $t0" | awk '{printf "%.3f", $1 - $2}')
    dump_bytes=$(du_bytes "$dir/pg/backup.dump")

    stop "$ctr_pdb" "$ctr_pg"
    storage=$(du_bytes "$dir/pg/pgdata" "$dir/pdbvar")
    queue_bytes=$(du_bytes "$dir/pdbvar")

    log "openvoxdb: cold start"
    cached=$(drop_cache "$dir/pg/pgdata" "$dir/pdbvar")
    t0=$(date +%s.%N)
    start_postgres
    start_openvoxdb
    cold=$(wait_status /pdb/query/v4/nodes/host00000.load.example/facts 200 "$ctr_pg" "$ctr_pdb")
    # shellcheck disable=SC2312 # an unusable pid makes taskset in pin_tree fail, which set -e reports
    pin_tree "$(podman inspect -f '{{.State.Pid}}' "$ctr_pg")"

    log "openvoxdb: recovery (drop the database, pg_restore the backup, start)"
    stop "$ctr_pdb"
    psql_q 'DROP DATABASE openvoxdb' postgres >/dev/null
    t0=$(date +%s.%N)
    psql_q 'CREATE DATABASE openvoxdb OWNER openvoxdb' postgres >/dev/null
    pg_pinned pg_restore -U openvoxdb -p "$pg_port" -j "$ncpu" -d openvoxdb /var/lib/postgresql/data/backup.dump
    # shellcheck disable=SC2312 # date only stamps a message or a timing and does not fail
    restore_s=$(echo "$(date +%s.%N) $t0" | awk '{printf "%.3f", $1 - $2}')
    t0=$(date +%s.%N)
    start_openvoxdb
    start_s=$(wait_status /pdb/query/v4/nodes/host00000.load.example/facts 200 "$ctr_pg" "$ctr_pdb")
    n=$(curl -s --max-time 60 --cacert "$dir/pki/ca.pem" --cert "$dir/pki/compiler.pem" --key "$dir/pki/compiler.key" -G \
        --data-urlencode 'query=["and",["=",["fact","kernel"],"Linux"]]' "$url/pdb/query/v4/nodes" | jq '[.[] | select(.catalog_timestamp != null)] | length')
    [[ "$n" = "$hosts" ]] || { echo "restored OpenVoxDB has $n hosts with a catalog, want $hosts" >&2; return 1; }
    stop "$ctr_pdb" "$ctr_pg"

    jq -n --argjson total "$storage" --argjson db "$db_bytes" --argjson queue "$queue_bytes" --argjson tables "$tables" \
        --argjson cold "$cold" --argjson dump_s "$dump_s" --argjson dump_bytes "$dump_bytes" --argjson restore_s "$restore_s" \
        --argjson start_s "$start_s" --arg ports "$ports" --argjson configs "$configs" --argjson heap "$heap_mb" \
        --arg pgargs "${pg_args[*]}" --argjson retries "$retries" --argjson cached "$cached" '{
        storage: {total_bytes: $total, database_bytes: $db, queue_dir_bytes: $queue, tables: $tables,
            measured: "PostgreSQL data directory (pg_wal included) plus the OpenVoxDB vardir (command queue), after the queue drained, VACUUM (ANALYZE) and CHECKPOINT, PostgreSQL stopped; tables include indexes and TOAST (pg_total_relation_size)"},
        cold_start_seconds: $cold, cold_start_page_cache_bytes: $cached,
        recovery: {method: "pg_dump -Fc while running; drop the database, create it, pg_restore -j, start OpenVoxDB", backup_seconds: $dump_s,
            backup_bytes: $dump_bytes, restore_seconds: $restore_s, start_seconds: $start_s},
        footprint: {listen_ports: ($ports | split(",") | map(tonumber)), services: ["openvoxdb (JVM)", "postgresql"], config_files: $configs},
        settings: {jvm_heap_mb: $heap, postgres: $pgargs},
        openvoxdb_retries: $retries
    }' >"$unit/ops.json"
}

# generate BACKEND PIDS METRICS_URL: the generator's phases, on the client CPUs.
generate() {
    local m=human
    [[ "$mode" = llm ]] && m=llm
    if [[ "$kind" != compare ]]; then
        log "$1: $kind ceiling, profile c, from $hosts hosts"
        local sizes=$ceiling_sizes
        [[ -n "$sizes" ]] || sizes=$(ceiling_sizes_default "$hosts")
        taskset -c "$client_cpus" "$bin/load" ceiling -mode "$kind" -dir "$dir" -url "$url" -backend "$1" \
            -backend-pids "$2" -metrics-url "$3" -hosts "$hosts" -rates "$ceiling_rates" -step "$ceiling_step" \
            -sizes "$sizes" -duration "$duration" -memory-budget-mb "$memory_mb" -client-cpus "$client_cpus" \
            -data-root "$data_root" -min-free "$guard_min_free" -noise-max-cores "$noise_max_cores" \
            -noise-max-swap "$noise_max_swap" -out "$unit/ceiling.json" -log "$m" | tee "$unit/generator.log"
        return
    fi
    log "$1: generator, profile $profile, $hosts hosts"
    taskset -c "$client_cpus" "$bin/load" compare -dir "$dir" -url "$url" -backend "$1" -backend-pids "$2" \
        -metrics-url "$3" -profile "$profile" -hosts "$hosts" -duration "$duration" -idle "$idle" \
        -noise-max-cores "$noise_max_cores" -noise-max-swap "$noise_max_swap" \
        -out "$unit/compare.json" -mode "$m" | tee "$unit/generator.log"
}

# versions: what this invocation's results depend on, per backend
# (test/load/provenance.go): common (the harness: generator, script,
# OpenVoxDB entrypoint and image recipe; the machine; the settings), vx-muro
# (its source and image), openvoxdb (versions and image IDs), and info
# (recorded, never compared).
versions() {
    local rev
    rev=$(git -C "$root" rev-parse --short HEAD)
    git -C "$root" diff --quiet HEAD -- . || rev="$rev-dirty"
    # shellcheck disable=SC2312 # provenance: a tool that fails records an empty value instead of aborting the run
    jq -n --arg go "$(go version)" --arg podman "$(podman --version)" --arg kernel "$(uname -r)" \
        --argjson machine "$(machine)" \
        --arg harness "$(harness_key)" \
        --arg vxm_source "$(vx_muro_key)" --arg os_image "$(podman image inspect -f '{{.Id}}' "$os_image")" \
        --arg pdb "$(podman run --rm --entrypoint rpm "$pdb_image" -q openvoxdb)" \
        --arg java "$(podman run --rm --entrypoint java "$pdb_image" -version 2>&1 | head -1)" \
        --arg pg "$(podman run --rm --entrypoint postgres "$pg_image" --version)" \
        --arg pdb_image "$(podman image inspect -f '{{.Id}}' "$pdb_image")" \
        --arg pg_image "$(podman image inspect -f '{{.Id}}' "$pg_image")" \
        --arg bcpu "$backend_cpus" --arg ccpu "$client_cpus" --argjson mem_mb "$memory_mb" \
        --arg duration "$duration" --arg idle "$idle" --arg rev "$rev" \
        --arg crates "$ceiling_rates" --arg cstep "$ceiling_step" --arg csizes "$ceiling_sizes" --arg date "$(date -u +%FT%TZ)" \
        --arg data_dir "$data_root" --arg data_fs "$data_fs" --arg ncores "$noise_max_cores" --arg nswap "$noise_max_swap" \
        '{common: {harness: $harness, go: $go, podman: $podman, kernel: $kernel, cpu: $machine.cpu, memory: $machine.memory,
              backend_cpus: $bcpu, client_cpus: $ccpu, memory_budget_mb: $mem_mb, paced: $duration, idle: $idle,
              ceiling_rates: $crates, ceiling_step: $cstep, ceiling_sizes: $csizes,
              noise_max_cores: $ncores, noise_max_swap_mib_per_sec: $nswap},
          "vx-muro": {source: $vxm_source, image: $os_image, settings: "defaults; log_level info; memory_limit = memory budget"},
          "vx-muro-queued": {source: $vxm_source, image: $os_image, settings: "defaults; command_ack queued; log_level info; memory_limit = memory budget"},
          openvoxdb: {openvoxdb: $pdb, java: $java, postgres: $pg, openvoxdb_image: $pdb_image, postgres_image: $pg_image},
          info: {commit: $rev, recorded: $date, data_dir: $data_dir, data_fs: $data_fs}}'
}
CGO_ENABLED=0 GOFIPS140=off go build -o "$bin/vx-muro" "$root/cmd/vx-muro"
CGO_ENABLED=0 go build -o "$bin/load" "$root/test/load"
# Before a finished unit is moved or a unit runs: with a limit it cannot read,
# the guard would fail beside every one.
# shellcheck disable=SC2310 # predicate: its status is the condition
check_guard_limits "$bin/load" || exit 2
# A finished unit counts only while what its backend's results depend on is
# unchanged: one whose key differs (load stale) is moved under superseded/
# and runs again. So a change to vx-muro's server code reruns vx-muro's
# units and keeps OpenVoxDB's; a change to the harness reruns both. Each unit
# keeps a copy of the versions it ran with; versions.json is the latest.
# Replaced whole: compare:status and compare:resume read it while this runs,
# and gathering its values takes a while.
versions >"$run/versions.json.new"
mv "$run/versions.json.new" "$run/versions.json"
superseded=$run/superseded/$(date +%Y%m%dT%H%M%S)
stale=$("$bin/load" stale -run "$run" -current "$run/versions.json")
for u in $stale; do
    mkdir -p "$(dirname "$superseded/$u")"
    mv "$run/$u" "$superseded/$u"
    log "superseded $u (built or set up differently from now); it runs again"
done

# run_unit: run $unit ($prefix$profile-h$hosts/$b/r$k) once, from a fresh
# store, beside the guard, and mark how it ended (done, failed, guarded,
# skipped). Ends the script, the unit unmarked, when the guard itself fails.
run_unit() {
    rm -rf "$unit"
    mkdir -p "$unit"
    cp "$run/versions.json" "$unit/versions.json"
    need=$("$bin/load" diskplan -run "$run" -backend "$b" -profile "$profile" -hosts "$hosts")
    free=$(df --output=avail -B1 "$data_root" | tail -1)
    # The guard reads a lower-case suffix too, numfmt only an upper-case one. A
    # limit too large for numfmt skips no unit; the guard stops it.
    min_free=$(numfmt --from=iec "${guard_min_free^^}") || true
    # shellcheck disable=SC2312 # the substitutions below only format messages
    if [[ "$need" -gt 0 ]] && [[ "$min_free" =~ ^[0-9]+$ ]] && [[ $((free - need)) -lt "$min_free" ]]; then
        echo "skipped by guard: estimated disk need $(gbfmt "$need") would leave $(gbfmt $((free - need))) free, below $guard_min_free" >"$unit/skipped"
        log "$(cat "$unit/skipped") ($prefix$profile-h$hosts/$b/r$k)"
        return
    fi
    dir=$data_root/$prefix$profile-h$hosts-$b-r$k
    rm_data "$dir"
    "$bin/load" setup -dir "$dir"
    log "== $prefix$profile-h$hosts/$b/r$k"
    rc=0
    # A function name cannot hold the backend name's hyphen.
    unit_fn=${b%-queued}
    unit_fn=run_${unit_fn//-/_}
    # In the background so that set -e holds inside it (it does not in
    # a subshell tested with ||).
    # shellcheck disable=SC2312 # tee only copies the unit's stderr to its log
    ("$unit_fn" "$b" "$hosts") 2> >(tee "$unit/stderr.log" >&2) &
    job=$!
    # The guard ends only when the unit has (SIGTERM, status 0) or when it
    # stops the unit: status 3 (a limit crossed) or any other status (it
    # could not start or no longer sample); the unit never runs unguarded.
    (
        grc=0
        "$bin/load" guard -path "$data_root" -report "$unit/guard.json" -min-free "$guard_min_free" \
            -min-available "$guard_min_available" -max-swap-growth "$guard_max_swap_growth" \
            -pids "$job" -containers "$ctr_vxm,$ctr_pdb,$ctr_pg" || grc=$?
        [[ "$grc" = 0 ]] || kill_tree "$job"
        exit "$grc"
    ) &
    guard=$!
    wait "$job" || rc=$?
    job=''
    kill -TERM "$(pgrep -P "$guard" -f 'load guard' || true)" 2>/dev/null || true
    grc=0
    wait "$guard" || grc=$?
    guard=''
    save_logs
    remove_containers
    stopped=$(jq -r '.stopped // ""' "$unit/guard.json" 2>/dev/null || true)
    if [[ -n "$stopped" ]]; then
        echo "stopped by guard: $stopped" >"$unit/guarded"
        # shellcheck disable=SC2312 # reads the file written on the line above
        log "$(cat "$unit/guarded") ($prefix$profile-h$hosts/$b/r$k)"
    elif [[ "$grc" != 0 ]]; then
        # It crossed no limit, so the unit has no verdict, and the next unit's
        # guard would likely fail too. cleanup leaves the unit unfinished.
        echo "the guard itself failed (exit $grc; unit exit $rc) beside $prefix$profile-h$hosts/$b/r$k; stopping the run" >&2
        exit 1
    elif [[ "$rc" = 0 ]]; then
        touch "$unit/done"
    else
        { echo "exit $rc"; tail -20 "$unit/stderr.log"; } >"$unit/failed"
        log "FAILED $prefix$profile-h$hosts/$b/r$k (exit $rc), recorded in $unit/failed"
    fi
    rm_data "$dir"
    dir=
}

# contaminated UNIT: the quiet-host verdict a finished unit recorded ("" when
# the host was quiet throughout).
contaminated() {
    local f
    for f in "$1/compare.json" "$1/ceiling.json"; do
        [[ ! -s "$f" ]] || jq -r '.contaminated // ""' "$f"
    done
}

# set_aside UNIT WHY: move a finished unit under noisy/ (kept, not
# summarised) so that it can run again.
set_aside() {
    local dst
    dst=$run/noisy/${1#"$run"/}/$(date +%Y%m%dT%H%M%S)
    mkdir -p "$(dirname "$dst")"
    mv "$1" "$dst"
    echo "$2" >"$dst/why"
}

# set_aside_count UNIT WHY: how many times UNIT was set aside for WHY
# (contaminated, outlier).
set_aside_count() {
    local rel=${1#"$run"/} n=0 w
    for w in "$run/noisy/$rel"/*/why; do
        [[ ! -e "$w" ]] || ! grep -q "^$2" "$w" || n=$((n + 1))
    done
    echo "$n"
}

# wait_quiet: wait, at most 60 minutes, for a 2-minute window in which the
# host is quiet by the noise limits; go on regardless after that (the unit
# records its noise).
wait_quiet() {
    log "waiting for a quiet host (2 minutes under $noise_max_cores external cores and $noise_max_swap MiB/s swap)"
    # In the background, tracked as job, so that a SIGTERM to this script is
    # handled at once (bash runs a trap only after a foreground child ends).
    "$bin/load" quiet -sample 30s -window 2m -max-wait 60m -noise-max-cores "$noise_max_cores" \
        -noise-max-swap "$noise_max_swap" >>"$run/quiet.log" &
    job=$!
    wait "$job" || log "the host was not quiet within 60 minutes; going on"
    job=''
}

for sc in $scenarios; do
    case "$sc" in
    rate:* | size:*)
        IFS=: read -r kind hosts <<<"$sc"
        profile=c repeats=1 prefix=$kind-
        ;;
    *)
        IFS=: read -r profile hosts repeats <<<"$sc"
        kind=compare prefix=
        ;;
    esac
    for ((k = 1; k <= repeats; k++)); do
        for b in $backends; do
            unit=$run/$prefix$profile-h$hosts/$b/r$k
            # shellcheck disable=SC2310 # predicate: its status is the condition
            if finished "$unit"; then
                log "skip $prefix$profile-h$hosts/$b/r$k (already run)"
                continue
            fi
            # shellcheck disable=SC2310 # predicate: its status is the condition
            if paused; then
                log "run paused: stopping before $prefix$profile-h$hosts/$b/r$k"
                exit 0
            fi
            # A unit the host's noise contaminated runs again after a quiet
            # window, at most twice; the third is kept, flagged. The attempts
            # so far are the ones set aside (noisy/), so a pause between them
            # does not reset the count.
            attempt=$((1 + $(set_aside_count "$unit" contaminated)))
            while :; do
                run_unit
                # A unit set aside as an outlier and now run again is its
                # one outlier rerun.
                # shellcheck disable=SC2310,SC2312 # set_aside_count is a counting query; a failing or non-zero count sets the rerun mark
                [[ ! -e "$unit/done" ]] || [[ "$(set_aside_count "$unit" outlier)" = 0 ]] || touch "$unit/outlier-rerun"
                noisy=$(contaminated "$unit")
                if [[ ! -e "$unit/done" ]] || [[ -z "$noisy" ]] || [[ "$attempt" -ge 3 ]]; then
                    break
                fi
                log "contaminated by host noise ($noisy): $prefix$profile-h$hosts/$b/r$k runs again"
                set_aside "$unit" "contaminated: $noisy"
                attempt=$((attempt + 1))
                wait_quiet
            done
        done
    done
    # A repeat still flagged noisy and more than 30% from its siblings' median
    # in fill time or paced p99 runs once more (load outliers).
    if [[ "$kind" = compare ]]; then
        for b in $backends; do
            for r in $("$bin/load" outliers -dir "$run/$prefix$profile-h$hosts/$b"); do
                k=${r#r}
                unit=$run/$prefix$profile-h$hosts/$b/$r
                # shellcheck disable=SC2310 # predicate: its status is the condition
                if paused; then
                    log "run paused: stopping before the outlier rerun of $prefix$profile-h$hosts/$b/$r"
                    exit 0
                fi
                log "outlier: $prefix$profile-h$hosts/$b/$r, flagged noisy and over 30% from its siblings; runs once more"
                set_aside "$unit" "outlier: flagged noisy and over 30% from its siblings' median"
                wait_quiet
                run_unit
                [[ ! -e "$unit/done" ]] || touch "$unit/outlier-rerun"
            done
        done
    fi
done

"$bin/load" summarize -dir "$run" -mode "$mode"
