#!/usr/bin/env bash
# Usage: test-drivers.sh <test-dir> <human|llm> (task test:drivers)
# Runs test.sh, with its MODE and optional env, on every package whose tests
# open a store, once with -tags ncruces and once with -tags mattn, both at the
# same time. Each driver writes to <test-dir>/<driver> and its output is printed
# when both are done, under its name; llm mode prints nothing for a driver that
# passed. Fails if either run fails; exits 2 if EXTRA sets -tags.
# -m gives each run a process group of its own, so that stopping this script
# can stop the whole of both.
set -uom pipefail
dir=$1
mode=${2:-}
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
drivers=(ncruces mattn)
# Split as test.sh splits it. go test uses the last -tags only.
read -r -a extra <<<"${EXTRA:-}"
for flag in "${extra[@]}"; do
  case "$flag" in
    -tags | -tags=* | --tags | --tags=*)
      echo "test-drivers.sh: EXTRA may not set -tags: it would replace the driver's" >&2
      exit 2
      ;;
    *) ;;
  esac
done
# -race needs cgo, and so does mattn.
export CGO_ENABLED=1

module=$(go list -m) || exit
store=$module/internal/store

# The packages are those whose test binary links the store, so a new one is
# picked up by itself.
# shellcheck disable=SC2016 # $p is the Go template's
deps=$(go list -test -f '{{$p := .ImportPath}}{{range .Deps}}{{$p}} {{.}}{{"\n"}}{{end}}' ./...) || exit
# shellcheck disable=SC2312 # a fixed filter over $deps; an empty result is caught below
mapfile -t pkgs < <(awk -v store="$store" '$1 ~ /\.test$/ && $2 == store { sub(/\.test$/, "", $1); print $1 }' <<<"$deps" | sort -u)
[[ "${#pkgs[@]}" -gt 0 ]] || { echo "test-drivers.sh: no package's tests link $store" >&2; exit 1; }

mkdir -p "$dir"
pids=()
# shellcheck disable=SC2329 # the traps below call it
stop() {
  local pid
  for pid in "${pids[@]}"; do
    kill -TERM -- "-$pid" 2>/dev/null
  done
}
trap 'stop; exit 129' HUP
trap 'stop; exit 130' INT
trap 'stop; exit 143' TERM

for driver in "${drivers[@]}"; do
  (
    # SQLite's memory counter is one lock for the whole process, so databases
    # written in parallel queue for it. Setting CGO_CFLAGS replaces Go's
    # default -O2 -g, hence both here.
    [[ "$driver" != mattn ]] || export CGO_CFLAGS="-O2 -g -DSQLITE_DEFAULT_MEMSTATUS=0"
    # Runs share the package directories, so each names its own report.
    export REPORT_NAME="ginkgo-report-$driver.json"
    export EXTRA="-tags $driver ${EXTRA:-}"
    exec bash "$here/test.sh" "$dir/$driver" "$mode" "${pkgs[@]}"
  ) >"$dir/$driver.out" 2>&1 &
  pids+=("$!")
done

rc=0
for i in "${!drivers[@]}"; do
  status=0
  wait "${pids[i]}" || status=$?
  [[ "$status" -eq 0 ]] || rc=1
  if [[ "$mode" != llm ]] || [[ "$status" -ne 0 ]]; then
    echo "== -tags ${drivers[i]}"
    cat "$dir/${drivers[i]}.out"
  fi
done
exit "$rc"
