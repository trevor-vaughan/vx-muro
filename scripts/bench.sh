#!/usr/bin/env bash
# Usage: bench.sh <test-dir> <mode> <pkg> <bench> <count>
# Runs the package's Go benchmarks <count> times and prints, per benchmark,
# the median ns/op with its min-max, then median B/op and allocs/op. human
# mode also writes <test-dir>/bench/<pkg base>-<UTC time>.txt: the commit, the
# number of changed paths (non-zero: the numbers are not of the commit), the
# raw `go test` output and the median table. llm mode prints the table only,
# or the failure output. Exits with `go test`'s status.
set -euo pipefail
test_dir=$(realpath -m "${1:?test-dir required}")
mode=${2:?mode required} pkg=${3:?pkg required} bench=${4:?bench required} count=${5:?count required}
root=$(cd "$(dirname "$0")/.." && pwd)
case "$count" in '' | *[!0-9]* | 0) echo "COUNT must be a positive integer, not $count" >&2; exit 2 ;; *) ;; esac

# median_table reads `go test -bench -benchmem` output on stdin. A result line
# is "<name> <iters> <v> ns/op ... <v> B/op <v> allocs/op": each metric is the
# number before its unit.
median_table() {
    awk '
    function med(m, name, n,   i, j, t, a) {
        for (i = 1; i <= n; i++) a[i] = v[m, name, i] + 0
        for (i = 2; i <= n; i++) { t = a[i]; for (j = i - 1; j >= 1 && a[j] > t; j--) a[j + 1] = a[j]; a[j + 1] = t }
        lo = a[1]; hi = a[n]
        return (n % 2) ? a[(n + 1) / 2] : (a[n / 2] + a[n / 2 + 1]) / 2
    }
    /^Benchmark/ {
        name = $1
        if (!(name in n)) order[++names] = name
        n[name]++
        for (i = 3; i <= NF; i++) {
            if ($i == "ns/op") { v["ns", name, n[name]] = $(i - 1); have_ns[name] = n[name] }
            if ($i == "B/op") { v["b", name, n[name]] = $(i - 1); have_b[name] = n[name] }
            if ($i == "allocs/op") { v["a", name, n[name]] = $(i - 1); have_a[name] = n[name] }
        }
    }
    END {
        for (k = 1; k <= names; k++) {
            name = order[k]
            ns = med("ns", name, have_ns[name]); nlo = lo; nhi = hi
            b = med("b", name, have_b[name]); al = med("a", name, have_a[name])
            printf "%s %.6g ns/op [%.6g-%.6g] %.6g B/op %.6g allocs/op\n", name, ns, nlo, nhi, b, al
        }
    }'
}

raw=$(mktemp)
trap 'rm -f "$raw"' EXIT
rc=0
(cd "$root" && go test -run '^$' -bench "$bench" -benchmem -count "$count" "$pkg") >"$raw" 2>&1 || rc=$?

if [[ "$rc" != 0 ]]; then
    cat "$raw"
elif ! grep '^Benchmark' "$raw" >/dev/null; then
    echo "no benchmark matched $bench in $pkg" >&2
    cat "$raw"
    rc=1
fi
table=
if [[ "$rc" = 0 ]]; then
    table=$(median_table <"$raw")
    echo "$table"
fi
if [[ "$mode" != llm ]]; then
    mkdir -p "$test_dir/bench"
    out="$test_dir/bench/$(basename "$pkg")-$(date -u +%Y%m%dT%H%M%SZ).txt"
    {
        # shellcheck disable=SC2312 # report metadata: outside a git checkout the commit is empty and the count 0
        echo "commit $(git -C "$root" rev-parse --short HEAD)"
        # shellcheck disable=SC2312 # as above
        echo "changed paths $(git -C "$root" status --porcelain | wc -l)"
        echo "pkg $pkg bench $bench count $count rc $rc"
        echo
        cat "$raw"
        echo
        echo "$table"
    } >"$out"
    echo "wrote $out"
fi
exit "$rc"
