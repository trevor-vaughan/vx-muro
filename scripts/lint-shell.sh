#!/usr/bin/env bash
# Usage: lint-shell.sh <log-file> <human|llm>
# Runs shellcheck over every tracked *.sh file and every tracked file whose
# first line is a sh or bash shebang. SC1090 and SC1091 (sources shellcheck
# cannot follow) are excluded. Output goes to <log-file>; it is shown only on
# failure, and in human mode a one-line summary is printed on success.
set -euo pipefail
log=${1:?usage: lint-shell.sh <log-file> <human|llm>}
mode=${2:?mode required}
mkdir -p "$(dirname "$log")"

shebang='^#![[:space:]]*(/usr/bin/env[[:space:]]+)?(/[^[:space:]]*/)?(ba)?sh([[:space:]]|$)'
tracked=$(mktemp)
trap 'rm -f "$tracked"' EXIT
git ls-files -z >"$tracked"
files=()
while IFS= read -r -d '' f; do
    if [[ ! -f "$f" ]] || [[ -L "$f" ]]; then continue; fi
    if [[ $f == *.sh ]] || head -n 1 "$f" | LC_ALL=C grep -aEq "$shebang"; then
        files+=("$f")
    fi
done <"$tracked"

rc=0
shellcheck -S info -o all -x -e SC1090 -e SC1091 "${files[@]}" >"$log" 2>&1 || rc=$?
if [[ "$rc" -ne 0 ]]; then cat "$log"; exit 1; fi
[[ "$mode" = llm ]] || echo "shellcheck: ${#files[@]} files clean"
