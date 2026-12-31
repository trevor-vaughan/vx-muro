#!/usr/bin/env bash
# Usage: config-docs.sh [--check] <vx-muro-binary> <markdown-file>
# Rewrites the settings table between the config-table markers in <markdown-file>
# from `vx-muro config defaults`, so the documented keys and defaults cannot drift
# from the code. Everything outside the markers is left alone.
# --check leaves <markdown-file> alone and fails, showing the diff, if the
# rewrite would change it.
set -euo pipefail
check=0
if [[ "${1:-}" = --check ]]; then check=1; shift; fi
bin=${1:?usage: config-docs.sh [--check] <vx-muro-binary> <markdown-file>}
file=${2:?markdown file required}
start='<!-- config-table:start -->'
end='<!-- config-table:end -->'
if ! grep -qxF "$start" "$file" || ! grep -qxF "$end" "$file"; then
    echo "$file lacks the $start / $end markers" >&2
    exit 1
fi

table=$(mktemp)
trap 'rm -f "$table"' EXIT
{
    echo '| Key | Flag | Default | Description |'
    echo '|---|---|---|---|'
    "$bin" config defaults | awk '
        /^[^ ]/ { split($0, kv, ": "); key = kv[1]; def = substr($0, length(key) + 3); next }
        { sub(/^    /, ""); flag = key; gsub(/_/, "-", flag)
          printf "| `%s` | `--%s` | `%s` | %s |\n", key, flag, def, $0 }'
} >"$table"

out=$(mktemp)
awk -v start="$start" -v end="$end" -v table="$table" '
    $0 == start { print; while ((getline line < table) > 0) print line; skipping = 1; next }
    $0 == end   { skipping = 0 }
    !skipping   { print }' "$file" >"$out"
if [[ "$check" = 1 ]]; then
    if ! diff -u "$file" "$out"; then
        rm -f "$out"
        echo "$file: the settings table is stale (docs:config drift); run task docs:config and commit the result" >&2
        exit 1
    fi
    rm -f "$out"
    exit 0
fi
cat "$out" >"$file"
rm -f "$out"
