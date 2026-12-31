#!/usr/bin/env bash
# Usage: unit-check.sh [--self-test] <out-dir> <human|llm>
# Verifies packaging/systemd/vx-muro.service with systemd-analyze (needs systemd >= 250 for
# `security --offline=yes`) and fails when its exposure score exceeds $VXM_UNIT_THRESHOLD
# (a decimal, e.g. 2.0; systemd's own --threshold takes integers only, so the score is compared here).
# Needs bin/vx-muro (task build): `verify` checks that ExecStart is a real executable.
# --self-test removes one hardening directive from a temp copy and requires its score to rise above the
# shipped unit's (reports in <out-dir>/unit-selftest-*.txt).
# Without a usable systemd-analyze on the host the script re-runs itself in a CentOS Stream 10
# container (systemd 257) via podman; with neither it exits 2. <out-dir> must be inside the repo.
# Output goes to <out-dir>/unit-security.txt; llm mode prints nothing on success.
set -uo pipefail
export LC_ALL=C.UTF-8

self_test=0
if [[ "${1:-}" = --self-test ]]; then self_test=1; shift; fi
out=${1:?usage: unit-check.sh [--self-test] <out-dir> <human|llm>}
mode=${2:-}
case "$mode" in
  human|llm) ;;
  *) echo "unit-check.sh: unknown MODE '$mode' (want human or llm)" >&2; exit 2 ;;
esac
: "${VXM_UNIT_THRESHOLD:?unit-check.sh: VXM_UNIT_THRESHOLD is not set (run through task unit:check)}"
# awk compares a non-numeric value as a string, which every score would pass.
[[ "$VXM_UNIT_THRESHOLD" =~ ^[0-9]+(\.[0-9]+)?$ ]] ||
  { echo "unit-check.sh: VXM_UNIT_THRESHOLD must be a decimal, not '$VXM_UNIT_THRESHOLD'" >&2; exit 2; }
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
unit="$root/packaging/systemd/vx-muro.service"
image=quay.io/centos/centos:stream10@sha256:cd6f26541b81c79888f35ef10f0df31add383717774d84f3b73cec3d742f1a01 # stream10, as in test/artifact/suites/02-packages.venom.yml

# systemd_major prints systemd-analyze's major version, or nothing when it is missing.
systemd_major() { systemd-analyze --version 2>/dev/null | sed -n '1s/^systemd \([0-9]*\).*/\1/p'; }

major=$(systemd_major)
if [[ -z "$major" ]] || [[ "$major" -lt 250 ]]; then
  if [[ -n "${VXM_UNIT_IN_CONTAINER:-}" ]] || ! command -v podman >/dev/null; then
    echo "unit-check.sh: need systemd-analyze from systemd >= 250 (found: ${major:-none}) or podman to run one" >&2
    exit 2
  fi
  case "$out" in /*) ;; *) out=$PWD/$out ;; esac
  case "$out" in
    "$root"/*) ;;
    *) echo "unit-check.sh: <out-dir> must be inside $root to run in a container" >&2; exit 2 ;;
  esac
  args=("${out#"$root"/}" "$mode")
  [[ "$self_test" = 1 ]] && args=(--self-test "${args[@]}")
  exec podman run --rm -v "$root:/src:z" -w /src -e VXM_UNIT_IN_CONTAINER=1 -e "VXM_UNIT_THRESHOLD=$VXM_UNIT_THRESHOLD" \
    "$image" bash -c 'o=$(dnf -y -q install systemd 2>&1) || { echo "$o" >&2; exit 2; }; exec scripts/unit-check.sh "$@"' unit-check "${args[@]}"
fi

[[ -x "$root/bin/vx-muro" ]] || { echo "unit-check.sh: $root/bin/vx-muro is missing; run task build" >&2; exit 2; }
mkdir -p "$out"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# score_unit <unit-file> <report-file> prints the offline exposure level; returns 1 when it cannot.
score_unit() {
  local score
  systemd-analyze security --offline=yes --no-pager "$1" >"$2" 2>&1 || return 1
  score=$(sed -n -E 's/^(→|->) Overall exposure level for [^:]*: ([0-9.]+) .*/\2/p' "$2")
  [[ -n "$score" ]] || { echo "could not read the exposure level from the report" >>"$2"; return 1; }
  echo "$score"
}

# Point ExecStart at the freshly built binary so verify sees a real executable.
sed "s#^ExecStart=/usr/bin/vx-muro #ExecStart=$root/bin/vx-muro #" "$unit" >"$tmp/vx-muro.service"

if [[ "$self_test" = 1 ]]; then
  # DynamicUser=yes implies ProtectSystem=strict, so removing that line would not change the score.
  grep -v '^SystemCallFilter=~' "$tmp/vx-muro.service" >"$tmp/weakened.service"
  shipped=$(score_unit "$tmp/vx-muro.service" "$out/unit-selftest-shipped.txt") || { cat "$out/unit-selftest-shipped.txt" >&2; exit 1; }
  weakened=$(score_unit "$tmp/weakened.service" "$out/unit-selftest-weakened.txt") || { cat "$out/unit-selftest-weakened.txt" >&2; exit 1; }
  if ! awk -v w="$weakened" -v s="$shipped" 'BEGIN { exit !(w > s) }'; then
    echo "unit-check.sh: self-test failed: dropping 'SystemCallFilter=~@privileged @resources' scored $weakened, not above the shipped $shipped" >&2
    exit 1
  fi
  [[ "$mode" = llm ]] || echo "self-test ok: weakened unit scores $weakened, shipped $shipped"
  exit 0
fi

report="$out/unit-security.txt"
# Only diagnostics about this unit count; warnings about other units on the host are not ours.
verify_rc=0
verify_all=$(systemd-analyze verify "$tmp/vx-muro.service" 2>&1) || verify_rc=$?
verify=$(grep -F 'vx-muro.service' <<<"$verify_all")
if [[ -n "$verify" ]]; then
  printf 'systemd-analyze verify reported:\n%s\n' "$verify" | tee "$report" >&2
  exit 1
fi
# A failure naming no line of ours may mean the unit was never verified.
if [[ "$verify_rc" -ne 0 ]]; then
  printf 'systemd-analyze verify failed (exit %s):\n%s\n' "$verify_rc" "$verify_all" | tee "$report" >&2
  exit 1
fi
score=$(score_unit "$tmp/vx-muro.service" "$report") || { cat "$report" >&2; exit 1; }
if awk -v s="$score" -v t="$VXM_UNIT_THRESHOLD" 'BEGIN { exit !(s > t) }'; then
  echo "exposure level $score exceeds VXM_UNIT_THRESHOLD $VXM_UNIT_THRESHOLD" | tee -a "$report" >&2
  exit 1
fi
[[ "$mode" = llm ]] || { grep -v '^✓' "$report"; echo "unit check ok (score $score, threshold $VXM_UNIT_THRESHOLD)"; }
