#!/usr/bin/env bash
# Usage: third-party-licenses.sh <output file>
# Writes the licence and notice texts of everything linked into vx-muro: the Go
# standard library and each module `go list -deps` names for the platforms
# released (linux amd64 and arm64, no cgo). .goreleaser.yaml runs it as a
# before hook and ships the file in every archive, package and image.
# Texts are taken from each linked package's directory and those above it, up
# to its module's root. Go's are taken from GOROOT, else from VXM_GO_LICENSE_DIR
# (default /usr/share/licenses/golang, where EL's golang package puts them).
# Go or a module without one fails the build, and no file is left to ship.
set -euo pipefail
[[ $# -eq 1 ]] || { echo "Usage: third-party-licenses.sh <output file>" >&2; exit 2; }
case "$1" in /*) out=$1 ;; *) out=$PWD/$1 ;; esac
cd "$(dirname "$0")/.."
mkdir -p "$(dirname "$out")"
rm -f -- "$out"
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

# texts <dir>: the licence and notice files directly in dir.
texts() {
    find "$1" -maxdepth 1 -type f -regextype posix-extended \
        -iregex '.*/(licen[cs]e|copying|notice|patents)([-._][^/]*)?' ! -iname '*.go'
}

# section <heading> <root>: the files named on stdin, by their path below root.
section() {
    local file
    printf '%s\n%s\n' "$(printf '=%.0s' {1..78})" "$1"
    while IFS= read -r file; do
        printf '\n--- %s\n\n' "${file#"$2"/}"
        cat -- "$file"
    done
    echo
}

for arch in amd64 arm64; do
    GOOS=linux GOARCH=$arch CGO_ENABLED=0 go list -deps \
        -f '{{with .Module}}{{if not .Main}}{{.Path}}{{"\t"}}{{.Version}}{{"\t"}}{{.Dir}}{{"\t"}}{{$.Dir}}{{end}}{{end}}' \
        ./cmd/vx-muro >>"$tmp/packages"
done
LC_ALL=C sort -u "$tmp/packages" >"$tmp/dirs"
# module, version, module directory, licence file
while IFS=$'\t' read -r module version root dir; do
    while :; do
        texts "$dir" | while IFS= read -r file; do printf '%s\t%s\t%s\t%s\n' "$module" "$version" "$root" "$file"; done
        [[ "$dir" != "$root" ]] || break
        dir=$(dirname "$dir")
    done
done <"$tmp/dirs" | LC_ALL=C sort -u >"$tmp/files"

goroot=$(go env GOROOT)
distro=${VXM_GO_LICENSE_DIR:-/usr/share/licenses/golang}
for go_dir in "$goroot" "$distro"; do
    [[ -d "$go_dir" ]] || continue
    texts "$go_dir" | LC_ALL=C sort >"$tmp/go"
    [[ ! -s "$tmp/go" ]] || break
done
[[ -s "$tmp/go" ]] || {
    echo "third-party-licenses.sh: no licence file for Go in $goroot or $distro; set VXM_GO_LICENSE_DIR to the directory that holds it" >&2
    exit 1
}
{
    echo "vx-muro contains the Go standard library and the Go modules below, each under its own licence."
    echo
    section "The Go standard library" "$go_dir" <"$tmp/go"
} >"$tmp/out"
cut -f1-3 "$tmp/packages" | LC_ALL=C sort -u >"$tmp/modules"
while IFS=$'\t' read -r module version root; do
    awk -F'\t' -v m="$module" '$1 == m { print $4 }' "$tmp/files" >"$tmp/module"
    [[ -s "$tmp/module" ]] || { echo "third-party-licenses.sh: $module $version: no licence file in $root" >&2; exit 1; }
    section "$module $version" "$root" <"$tmp/module" >>"$tmp/out"
done <"$tmp/modules"
install -m 0644 "$tmp/out" "$out"
