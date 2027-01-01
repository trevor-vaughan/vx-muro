#!/usr/bin/env bash
# Usage: load.sh <out-dir> <mode> <driver> <hosts> <resources> <change-pct> <duration> <step> [<purge-pct> <node-ttl> <quiet-window> <trace> <trace-seconds>]
# Builds vx-muro with the chosen SQLite driver (modernc: the default build;
# ncruces: -tags ncruces; mattn: -tags mattn with cgo), mints a test PKI and
# config with the load generator, starts `vx-muro serve` on a fresh store,
# runs the generator against it and stops it. Artifacts under <out-dir>:
# report.json, a per-run copy under runs/, vx-muro.log (with gctrace lines),
# generator.log. llm mode prints only missed targets and errors. A purge-pct
# above 0 runs populate, settle and the purge phase instead, with node_ttl and
# node_purge_ttl set to node-ttl (default 2m; it must outlast the longer of
# populate and settle: see docs/maintainer/performance.md, "Running it"). A
# quiet-window other than 0 (default 0, a duration such as 15m) first waits,
# before vx-muro starts, until the host has been quiet that long (`load
# quiet`), and fails if it never is. A trace of 1 (default 0) builds vx-muro
# with -tags loadtrace too and has the generator execution-trace the paced
# phase, or its first trace-seconds seconds: trace.out and slow-probes.tsv
# under <out-dir>. Tracing perturbs timing, so such a run is not gate evidence.
set -euo pipefail
out=$(realpath -m "${1:?out-dir required}")
mode=$2 driver=$3 hosts=$4 resources=$5 change_pct=$6 duration=$7 step=$8
purge_pct=${9:-0} node_ttl=${10:-2m} quiet_window=${11:-0} trace=${12:-0} trace_seconds=${13:-0}
root=$(cd "$(dirname "$0")/.." && pwd)
bin=$out/bin

cflags=()
case "$driver" in
modernc) tags=() cgo=0 ;;
ncruces) tags=(-tags ncruces) cgo=0 ;;
# SQLite's memory counter is one lock for the whole process. Setting
# CGO_CFLAGS replaces Go's default -O2 -g, hence both here.
mattn) tags=(-tags mattn) cgo=1 cflags=("CGO_CFLAGS=-O2 -g -DSQLITE_DEFAULT_MEMSTATUS=0") ;;
*) echo "DRIVER must be modernc, ncruces or mattn, not $driver" >&2; exit 2 ;;
esac

case "$trace" in
0) ;;
1) if [[ "${#tags[@]}" -eq 0 ]]; then tags=(-tags loadtrace); else tags[1]+=,loadtrace; fi ;;
*) echo "TRACE must be 0 or 1, not $trace" >&2; exit 2 ;;
esac
[[ "$trace" = 0 ]] || [[ "$purge_pct" = 0 ]] || { echo "TRACE traces the paced phase, which PURGE_PCT replaces" >&2; exit 2; }
case "$trace_seconds" in
0) ;;
*[!0-9]*|'') echo "TRACE_SECONDS must be a whole number of seconds, not $trace_seconds" >&2; exit 2 ;;
*) [[ "$trace" = 1 ]] || { echo "TRACE_SECONDS needs TRACE=1" >&2; exit 2; } ;;
esac

mkdir -p "$out/runs" "$bin"
rm -rf "$out/data"
# vx-muro refuses to overwrite a trace file, and a stale list of slow probes
# would pass for this run's.
rm -f "$out/trace.out" "$out/slow-probes.tsv"
env "${cflags[@]}" CGO_ENABLED="$cgo" GOFIPS140=off go build "${tags[@]}" -o "$bin/vx-muro" "$root/cmd/vx-muro"
CGO_ENABLED=0 go build -o "$bin/load" "$root/test/load"
purge_args=()
if [[ "$purge_pct" != 0 ]]; then
    purge_args=(-purge "$purge_pct" -node-ttl "$node_ttl")
    "$bin/load" setup -dir "$out" -node-ttl "$node_ttl"
else
    "$bin/load" setup -dir "$out"
fi

if [[ "$quiet_window" != 0 ]]; then
    "$bin/load" quiet -window "$quiet_window" -sample 30s
fi

# gctrace=1 writes one line per garbage collection to stderr, which the
# generator reads back to attribute writer slowdowns to GC or not.
trace_args=()
if [[ "$trace" = 1 ]]; then
    export VX_MURO_TRACE_FILE="$out/trace.out"
    trace_args=(-trace)
    [[ "$trace_seconds" = 0 ]] || trace_args+=(-trace-for "${trace_seconds}s")
    echo "TRACED RUN: the paced phase runs under an execution trace ($out/trace.out); not valid as gate evidence"
fi
GODEBUG=gctrace=1 "$bin/vx-muro" serve --config "$out/vx-muro.yaml" >"$out/vx-muro.log" 2>&1 &
pid=$!
trap 'kill -TERM "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true' EXIT

# GOGC and GOMEMLIMIT in the environment are for vx-muro (started above);
# the generator and its separate prober run with Go's defaults, so a GC
# setting under test does not change the client side of the measurement.
rc=0
env -u GOGC -u GOMEMLIMIT "$bin/load" run -dir "$out" -label "$driver" -mode "$mode" -hosts "$hosts" -resources "$resources" \
    -change-pct "$change_pct" -duration "$duration" -step "$step" \
    -server-pid "$pid" -server-log "$out/vx-muro.log" "${purge_args[@]}" "${trace_args[@]}" | tee "$out/generator.log" || rc=$?
if [[ -s "$out/report.json" ]]; then
    stamp=$(date +%Y%m%dT%H%M%S)
    cp "$out/report.json" "$out/runs/$driver-h$hosts-$stamp.json"
fi
exit "$rc"
