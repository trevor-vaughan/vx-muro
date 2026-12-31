#!/usr/bin/env bash
# Usage: deps.sh <tidy|verify|upgrade> <test-dir> <human|llm>
# tidy:    go mod tidy, then go list -mod=mod -m all, on vx-muro's module. The list command adds the
#          /go.mod checksum lines that go.sum deliberately carries (gopls runs it and
#          would otherwise dirty go.sum, changing the compare harness's provenance key), so go.sum is
#          a fixed point of both commands. (The tool modules cannot be tidied: goreleaser's test
#          imports no longer resolve, and tidy -e would hide that).
# verify:  go mod verify on vx-muro's module and on every tools/<name> module.
# upgrade: go get -u ./... and tidy on vx-muro's module, go get -tool <pkg>@latest on each tool
#          module, then verify. Fails, naming both versions, if any go line ends above the go line
#          vx-muro's go.mod had before the upgrade (CI's setup-go reads that file).
# Output goes to <test-dir>/deps.log; llm mode prints it only on failure, human mode always.
set -uo pipefail

action=${1:?usage: deps.sh <tidy|verify|upgrade> <test-dir> <human|llm>}
dir=${2:?missing test-dir}
mode=${3:-}
case "$mode" in
  human|llm) ;;
  *) echo "deps.sh: unknown MODE '$mode' (want human or llm)" >&2; exit 2 ;;
esac
case "$action" in
  tidy|verify|upgrade) ;;
  *) echo "deps.sh: unknown action '$action' (want tidy, verify or upgrade)" >&2; exit 2 ;;
esac

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
mkdir -p "$dir"
log="$(cd "$dir" && pwd)/deps.log"

go_line() { awk '$1 == "go" {print $2; exit}' "$1"; }

verify_all() {
  local rc=0 modfile
  (cd "$root" && go mod verify) || rc=1
  for modfile in "$root"/tools/*/go.mod; do
    (cd "$(dirname "$modfile")" && go mod verify) || rc=1
  done
  return "$rc"
}

upgrade_all() {
  local rc=0 pin modfile pkg line highest
  pin=$(go_line "$root/go.mod")
  (cd "$root" && go get -u ./... && go mod tidy && go list -mod=mod -m all >/dev/null) || rc=1
  for modfile in "$root"/tools/*/go.mod; do
    pkg=$(cd "$root" && go list -modfile="$modfile" -f '{{.ImportPath}}' tool) || { rc=1; continue; }
    # A tool's main package may sit in a nested path; @latest applies to its module.
    (cd "$root" && go get -modfile="$modfile" -tool "${pkg}@latest") || rc=1
  done
  for modfile in "$root/go.mod" "$root"/tools/*/go.mod; do
    line=$(go_line "$modfile") || { rc=1; continue; }
    highest=$(printf '%s\n%s\n' "$pin" "$line" | sort -V | tail -n 1) || { rc=1; continue; }
    if [[ "$highest" != "$pin" ]]; then
      echo "deps.sh: ${modfile#"$root"/} go line is $line, above vx-muro's go.mod go line $pin" >&2
      rc=1
    fi
  done
  verify_all || rc=1
  return "$rc"
}

run_action() {
  case "$action" in
    tidy) (cd "$root" && go mod tidy && go list -mod=mod -m all >/dev/null) ;;
    verify) verify_all ;;
    upgrade) upgrade_all ;;
    *) echo "deps.sh: unknown action '$action'" >&2; return 2 ;;
  esac
}

if [[ "$mode" = llm ]]; then
  run_action >"$log" 2>&1
  rc=$?
  [[ "$rc" -eq 0 ]] || cat "$log"
  exit "$rc"
fi
run_action 2>&1 | tee "$log"
exit "${PIPESTATUS[0]}"
