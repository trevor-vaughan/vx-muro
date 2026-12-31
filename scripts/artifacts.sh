#!/usr/bin/env bash
# Usage: artifacts.sh run <out-dir> [human|llm] [suite...]
#   run   run the Venom suites under test/artifact/suites against dist/ (built by
#         task release:snapshot); results under <out-dir>/venom. A suite argument
#         is a file-name prefix ("01" runs 01-archive.venom.yml); none runs all
#         but those marked "# requires: systemd containers", which run only by name
#         (05-systemd: task artifacts:systemd). Without root, inside a container, such
#         a suite runs in a cgroup made for it (scripts/delegated-cgroup.sh; needs sudo).
# Suites get these vars: root (the repo), dist (absolute dist/), out (<out-dir>),
# release ($VXM_RELEASE_DIR: the run's cosign.pub), version (the snapshot
# version from dist/metadata.json; empty when there is no dist, which fails the
# suites), host_docker (1 on a real Docker Engine, not podman-docker; suite 03
# runs its Docker testcase only then) and fips_module ($VXM_FIPS_MODULE: the Taskfile's FIPS_MODULE).
# Variants: every suite runs once as is (variant "standard"); a suite with the
# line "# variants: fips" runs again with test/artifact/variants/fips.yml's vars
# (the FIPS packages, tarballs and image), its results under venom/<suite>-fips.
# $VXM_VARIANTS (default "standard fips") picks the variants to run; a choice
# that leaves no suite to run (VXM_VARIANTS=fips with only suites that have no
# fips variant) exits 2.
# .tools/bin (task tools) comes first on PATH.
# llm mode prints nothing for passing suites and only failures otherwise.
set -euo pipefail
cmd=${1:?usage: artifacts.sh run <out-dir> [human|llm] [suite...]}
out=$(realpath -m "${2:?out-dir required}")
mode=${3:-human}
shift 3 || shift $#
root=$(cd "$(dirname "$0")/.." && pwd)
suites_dir=$root/test/artifact/suites
dist=$root/dist
release=$(realpath -m "${VXM_RELEASE_DIR:?VXM_RELEASE_DIR is not set (run through task artifacts:test)}")
fips_module=${VXM_FIPS_MODULE:?VXM_FIPS_MODULE is not set (run through task artifacts:test)}
# The suites put these paths into shell commands, rm -rf among them, mostly unquoted.
for path in "$root" "$out" "$release"; do
    case "$path" in
        *[!A-Za-z0-9._/@+-]*)
            echo "artifacts.sh: the suites use '$path' in shell commands: it may hold only letters, digits and . _ / @ + -" >&2
            exit 2 ;;
        *) ;;
    esac
done
read -r -a variants <<<"${VXM_VARIANTS:-standard fips}"
for variant in "${variants[@]}"; do
    case "$variant" in
        standard|fips) ;;
        *) echo "artifacts.sh: unknown variant '$variant' in VXM_VARIANTS (want standard and/or fips)" >&2; exit 2 ;;
    esac
done
export PATH=$root/.tools/bin:$PATH
# shellcheck source=scripts/venom-quiet.sh
. "$root/scripts/venom-quiet.sh"

case "$mode" in
    human|llm) ;;
    *) echo "artifacts.sh: unknown mode '$mode' (want human or llm)" >&2; exit 2 ;;
esac

# The suites this run includes: those whose file name starts with an argument,
# or with none, every suite not marked "requires: systemd containers". The Docker probe below and
# run() both use this list.
suites=()
if [[ "$cmd" = run ]] && [[ $# -eq 0 ]]; then
    for suite in "$suites_dir"/*.venom.yml; do
        grep -x '# requires: systemd containers' "$suite" >/dev/null || suites+=("$suite")
    done
elif [[ "$cmd" = run ]]; then
    for prefix in "$@"; do
        # shellcheck disable=SC2312 # compgen -G fails on no match; the empty result is what this checks
        [[ -n "$(compgen -G "$suites_dir/$prefix*.venom.yml")" ]] ||
            { echo "no suite matches $prefix in $suites_dir" >&2; exit 2; }
        suites+=("$suites_dir/$prefix"*.venom.yml)
    done
fi

# host_docker is 1 when `docker` talks to a real Docker Engine. The test is the
# server's component list: moby hardcodes a component named "Engine" (daemon/info.go),
# while podman-docker's server reports "Podman Engine" (and its docker CLI emulation
# cannot evaluate .Server.Components at all). Platform.Name is not used: it is set
# at build time and empty in some Docker builds. An unreachable daemon prints nothing.
# Suite 03 runs its Docker testcase only when it is 1; VXM_REQUIRE_DOCKER=1 (CI)
# turns "no Docker Engine" into a failure instead of a skip.
host_docker=0
if docker version --format '{{range .Server.Components}}{{.Name}}{{"\n"}}{{end}}' 2>/dev/null | grep -x Engine >/dev/null; then host_docker=1; fi
docker_suite=0
for suite in "${suites[@]}"; do [[ $(basename "$suite") == 03-* ]] && docker_suite=1; done
if [[ "$host_docker" = 0 ]] && [[ "$docker_suite" = 1 ]]; then
    if [[ "${VXM_REQUIRE_DOCKER:-}" = 1 ]]; then
        echo "artifacts.sh: VXM_REQUIRE_DOCKER=1 but no Docker Engine answers 'docker version' (podman-docker does not count): suite 03's Docker testcase cannot run" >&2
        exit 1
    fi
    echo "artifacts.sh: no Docker Engine: suite 03 skips its Docker testcase (VXM_REQUIRE_DOCKER=1 makes this a failure)" >&2
fi

run() {
    local suite name rc=0 version="" variant r
    local -a runs=() varargs
    for suite in "${suites[@]}"; do
        for variant in "${variants[@]}"; do
            [[ "$variant" = standard ]] || grep -x "# variants: $variant" "$suite" >/dev/null || continue
            runs+=("$suite $variant")
        done
    done
    if [[ ${#runs[@]} -eq 0 ]]; then
        echo "artifacts.sh: no suite to run: VXM_VARIANTS='${variants[*]}' matches no variant of the selected suites (only suites marked '# variants: fips' have a fips run)" >&2
        exit 2
    fi
    if [[ -f "$dist/metadata.json" ]]; then
        version=$(jq -r .version "$dist/metadata.json")
    else
        echo "no $dist/metadata.json; run task release:snapshot first" >&2
    fi
    mkdir -p "$out/venom"
    for r in "${runs[@]}"; do
        suite=${r% *} variant=${r##* }
        name=$(basename "$suite" .venom.yml)
        varargs=()
        if [[ "$variant" != standard ]]; then
            name=$name-$variant
            varargs=(--var-from-file "$root/test/artifact/variants/$variant.yml")
        fi
        rm -rf "${out:?}/venom/$name"
        mkdir -p "$out/venom/$name"
        local -a args=(run "$suite" --lib-dir "$suites_dir/lib" --output-dir "$out/venom/$name" "${varargs[@]}"
            --var root="$root" --var dist="$dist" --var out="$out" --var release="$release" --var version="$version"
            --var fips_module="$fips_module" --var host_docker="$host_docker")
        if [[ "$mode" = llm ]]; then
            # shellcheck disable=SC2310  # its status is the answer; it needs no set -e inside
            venom_quiet "$name" "$out/venom/$name/stdout.log" "${args[@]}" || rc=1
        else
            [[ "$variant" = standard ]] || echo "== $name: variant $variant"
            venom "${args[@]}" || rc=1
        fi
    done
    return "$rc"
}

# Rootless podman on a host uses the user session's delegated cgroup; a
# container has no such session.
# shellcheck disable=SC2312 # id -u cannot fail here
if [[ "$(id -u)" != 0 ]] && [[ -e /run/.containerenv ]] &&
        grep -qx '# requires: systemd containers' /dev/null "${suites[@]}"; then
    # shellcheck source=scripts/delegated-cgroup.sh
    . "$root/scripts/delegated-cgroup.sh"
    enter_delegated_cgroup vxm-systemd
fi

case "$cmd" in
    run) run ;;
    *) echo "unknown command $cmd" >&2; exit 2 ;;
esac
