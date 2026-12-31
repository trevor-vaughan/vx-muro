#!/usr/bin/env bash
# Usage: run-ginkgo.sh <go test args...>
# Runs the Ginkgo suites through `go test`, captures each package's JSON
# report and renders it with ginkgoleaf. Adapted from kref's run-ginkgo.sh.
#
# Every argument is forwarded to `go test` (-race, -timeout, -coverprofile,
# the ./... pattern, ...). The script appends
# `-args --ginkgo.json-report=<name> $GINKGO_ARGS`, so each Ginkgo binary
# writes a report beside its package. Each report is rendered, archived under
# $OUT_DIR/reports with a package-qualified name, and the original removed so
# the source tree stays clean. Plain-Go tests (Fuzz, Example, re-exec children)
# run as usual: go test runs them with the Ginkgo suites.
#
# Required env:
#   GINKGOLEAF    path to the ginkgoleaf binary
# Optional env:
#   FORMAT        ginkgoleaf format: tree, text, github, ... (default tree)
#   OUT_DIR       archive root for rendered reports (default .test-output)
#   RENDER_QUIET  non-empty: write each rendering to the archive (<name>.txt)
#                 instead of stdout; go test's own output still shows failures
#   REPORT_NAME   the report file each package writes (default
#                 ginkgo-report.json); runs at the same time need their own
#   GINKGO_ARGS   extra Ginkgo flags, space separated (e.g. --ginkgo.randomize-all).
#                 Ginkgo CLI-only flags such as --repeat do not work here.
#
# Exits non-zero when go test fails (build or spec failure) or a rendered
# report contains failures. No `set -e`: every report must be rendered even
# after go test fails.
set -uo pipefail

: "${GINKGOLEAF:?set GINKGOLEAF to the ginkgoleaf binary path}"
format="${FORMAT:-tree}"
out_dir="${OUT_DIR:-.test-output}"
report_name="${REPORT_NAME:-ginkgo-report.json}"
archive="${out_dir}/reports"
read -r -a ginkgo_args <<<"${GINKGO_ARGS:-}"

mkdir -p "$archive"
# Clear the last run's archive and any report orphaned by an interrupted run.
rm -f "$archive"/*.json "$archive"/*.txt
find . -name "$report_name" -delete

go test "$@" -args --ginkgo.json-report="$report_name" "${ginkgo_args[@]}"
test_rc=$?

render_rc=0
# SC2312: the find in the process substitution is the loop's input; a failing
# find leaves no reports, which test_rc already reflects.
# shellcheck disable=SC2312
while IFS= read -r report; do
  name="$(printf '%s' "${report#./}" | tr '/' '_')"
  render_out=-
  [[ -z "${RENDER_QUIET:-}" ]] || render_out="${archive}/${name%.json}.txt"
  "$GINKGOLEAF" --format="$format" --exit-code --in "$report" --out "$render_out" || render_rc=1
  mv "$report" "${archive}/${name}"
done < <(find . -name "$report_name")

[[ "$test_rc" -eq 0 ]] && [[ "$render_rc" -eq 0 ]]
