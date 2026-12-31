#!/usr/bin/env bash
# Installs the pinned shellcheck into <dest>/shellcheck after checking the release tarball's
# SHA-256 against the digest pinned here. Skips when <dest>/shellcheck already reports the pin.
# Usage: install-shellcheck.sh <dest-dir>
set -euo pipefail

VERSION=0.11.0

dest="${1:?usage: install-shellcheck.sh <dest-dir>}"

# shellcheck disable=SC2312 # a failing --version prints nothing, which fails the comparison and reinstalls
if [[ -x "${dest}/shellcheck" ]] && [[ "$("${dest}/shellcheck" --version 2>/dev/null | sed -n 's/^version: //p')" = "${VERSION}" ]]; then
  exit 0
fi

os="$(uname -s)"
arch="$(uname -m)"

case "${os}-${arch}" in
  Linux-x86_64)
    platform=linux.x86_64
    sha256=b7af85e41cc99489dcc21d66c6d5f3685138f06d34651e6d34b42ec6d54fe6f6
    ;;
  Linux-aarch64 | Linux-arm64)
    platform=linux.aarch64
    sha256=68a8133197a50beb8803f8d42f9908d1af1c5540d4bb05fdfca8c1fa47decefc
    ;;
  Darwin-x86_64)
    platform=darwin.x86_64
    sha256=c2c15e08df0e8fbc374c335b230a7ee958c313fa5714817a59aa59f1aa594f51
    ;;
  Darwin-arm64)
    platform=darwin.aarch64
    sha256=339b930feb1ea764467013cc1f72d09cd6b869ebf1013296ba9055ab2ffbd26f
    ;;
  *)
    echo "no pinned shellcheck ${VERSION} for ${os}-${arch}; put a shellcheck ${VERSION} at ${dest}/shellcheck yourself" >&2
    exit 1
    ;;
esac

if command -v sha256sum >/dev/null; then
  verify=(sha256sum -c -)
else
  verify=(shasum -a 256 -c -)
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
archive="shellcheck-v${VERSION}.${platform}.tar.gz"
curl -fsSL -o "${work}/${archive}" "https://github.com/koalaman/shellcheck/releases/download/v${VERSION}/${archive}"
(cd "$work" && echo "${sha256}  ${archive}" | "${verify[@]}" >/dev/null)
tar -xzf "${work}/${archive}" -C "$work"
mkdir -p "$dest"
install -m 0755 "${work}/shellcheck-v${VERSION}/shellcheck" "${dest}/shellcheck"
echo "shellcheck ${VERSION}" >&2
