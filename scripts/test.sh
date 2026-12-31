#!/usr/bin/env bash
# Usage: test.sh <test-dir> <human|llm> [package...]
# The packages default to ./...; task test names one for its -tags loadtrace run.
# <test-dir> may be absolute or relative to the current directory. Unknown mode exits 2.
# Runs the unit tests with the race detector through run-ginkgo.sh, which renders
# each package's Ginkgo report with ginkgoleaf. The log, coverage profile and
# archived JSON reports go to <test-dir>.
# llm mode prints nothing on success and only failing output on failure.
# GOFIPS140 and GODEBUG come from the environment (task test sets them);
# GOFIPS140 defaults to off, the standard build, since a toolchain may
# default to a FIPS module (Red Hat's does).
# Optional env: GINKGOLEAF (default .tools/bin/ginkgoleaf), FORMAT (ginkgoleaf
# format; default tree in human mode, text in llm mode, github on GitHub Actions), EXTRA
# (more go test flags, e.g. -shuffle=on), GINKGO_ARGS (more Ginkgo flags, e.g.
# --ginkgo.randomize-all).
# modernc's SQLite is C translated to Go, and race checks in it double the
# store's test time: it is compiled without them, so a race inside it goes
# unreported. vx-muro's own code keeps them. Only that package: with
# modernc.org/... the detector reports races in encoding/json that are not there.
# The 30m timeout leaves headroom over the slowest package (internal/collect,
# about 4 minutes) so a loaded runner does not trip go test's 10m default.
set -uo pipefail
export GOFIPS140=${GOFIPS140:-off}
dir=$1
mode=${2:-}
pkgs=("${@:3}")
[[ "${#pkgs[@]}" -gt 0 ]] || pkgs=(./...)
case "$mode" in
  human) default_format=tree ;;
  llm) default_format=text ;;
  *) echo "test.sh: unknown MODE '$mode' (want human or llm)" >&2; exit 2 ;;
esac
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
export GINKGOLEAF=${GINKGOLEAF:-$here/../.tools/bin/ginkgoleaf}
# GitHub Actions gets the github format (failure annotations) unless FORMAT is
# set; the no-publish guard allows no FORMAT= in a workflow. An explicit or CI
# format renders to stdout; otherwise llm mode keeps the rendering in
# <test-dir>/reports and shows go test's failure output only.
if [[ -z "${FORMAT:-}" ]] && [[ "${GITHUB_ACTIONS:-}" = true ]]; then
  export FORMAT=github
fi
if [[ -z "${FORMAT:-}" ]] && [[ "$mode" = llm ]]; then
  export RENDER_QUIET=1
  GINKGO_ARGS="--ginkgo.no-color --ginkgo.succinct ${GINKGO_ARGS:-}"
fi
export FORMAT=${FORMAT:-$default_format}
export OUT_DIR=$dir
mkdir -p "$dir"
log="$dir/test.log"
read -r -a extra <<<"${EXTRA:-}"
args=(-race -gcflags=modernc.org/sqlite/lib=-race=false -timeout 30m -coverprofile="$dir/coverage.out" "${extra[@]}" "${pkgs[@]}")
if [[ "$mode" = llm ]]; then
  bash "$here/run-ginkgo.sh" "${args[@]}" >"$log" 2>&1
  rc=$?
  if [[ "$rc" -ne 0 ]]; then
    grep -v -E '^(ok|\?) ' "$log"
  fi
  exit "$rc"
fi
bash "$here/run-ginkgo.sh" "${args[@]}" 2>&1 | tee "$log"
exit "${PIPESTATUS[0]}"
