#!/usr/bin/env bash
# Usage: release-snapshot.sh <human|llm>
# Builds a snapshot release into dist/ with goreleaser release --snapshot --clean.
# Nothing is published (snapshot mode; .goreleaser.yaml disables the release).
# The checksum file is signed with a throwaway cosign key pair generated here in
# $VXM_RELEASE_DIR: cosign.pub stays for verification, cosign.key is deleted on
# exit. The signature is then verified with that public key.
# The images (dockers_v2) need `docker buildx`, or podman's `docker` (podman-docker);
# each built image is then saved to dist/ with docker save, with a syft SBOM,
# and dist/image-checksums.txt (their sha256 sums) is signed like checksums.txt.
# SKIP_IMAGE=1 passes --skip=docker (no container images built or saved).
# The Helm chart is packaged into dist/vx-muro-<chart version>.tgz (task chart:package),
# and dist/chart-checksums.txt (its sha256) is signed like checksums.txt.
# .tools/bin (task tools) comes first on PATH. Log: $VXM_RELEASE_DIR/goreleaser.log;
# llm mode prints only failures.
set -euo pipefail
mode=${1:-human}
case "$mode" in
    human|llm) ;;
    *) echo "release-snapshot.sh: unknown mode '$mode' (want human or llm)" >&2; exit 2 ;;
esac
root=$(cd "$(dirname "$0")/.." && pwd)
rel=$(realpath -m "${VXM_RELEASE_DIR:?VXM_RELEASE_DIR is not set (run through task release:snapshot)}")
export PATH=$root/.tools/bin:$PATH
# A snapshot needs no forge token; withholding them means nothing here can publish
# (and GoReleaser refuses to start when more than one is set).
unset GITHUB_TOKEN GITLAB_TOKEN GITEA_TOKEN
cd "$root"

mkdir -p "$rel"
rm -f "$rel/cosign.key" "$rel/cosign.pub"
trap 'rm -f "$rel/cosign.key"' EXIT
export COSIGN_PASSWORD=
(umask 077 && cd "$rel" && cosign generate-key-pair >"$rel/keygen.log" 2>&1) ||
    { cat "$rel/keygen.log" >&2; exit 1; }
COSIGN_PRIVATE_KEY=$(cat "$rel/cosign.key")
export COSIGN_PRIVATE_KEY

# sign_offline <file in dist/>: signs dist/<file> with the throwaway key and the
# offline signing config (nothing reaches Rekor) into dist/<file>.sigstore.json,
# and adds it to the files the loop at the end verifies.
signed=(checksums.txt)
sign_offline() {
    cosign sign-blob --key=env://COSIGN_PRIVATE_KEY --signing-config=packaging/cosign/offline-signing-config.json \
        --bundle="dist/$1.sigstore.json" "dist/$1" --yes >"$rel/sign.log" 2>&1 ||
        { cat "$rel/sign.log" >&2; exit 1; }
    signed+=("$1")
}

args=(release --snapshot --clean)
if [[ "${SKIP_IMAGE:-}" = 1 ]]; then
    echo "SKIP_IMAGE=1: container images are NOT built (--skip=docker)" >&2
    args+=(--skip=docker)
fi
if [[ "$mode" = llm ]]; then
    goreleaser "${args[@]}" >"$rel/goreleaser.log" 2>&1 ||
        { echo "goreleaser failed; log: $rel/goreleaser.log" >&2; tail -40 "$rel/goreleaser.log" >&2; exit 1; }
else
    goreleaser "${args[@]}" 2>&1 | tee "$rel/goreleaser.log"
fi

# Every image GoReleaser built, as dist/artifacts.json lists it (one per tag
# and platform), is saved to dist/<project>_<tag less its -<arch>
# suffix>_image_<os>_<arch>.tar with an SPDX SBOM of the saved image beside it.
# GoReleaser has signed checksums.txt by then, so these files get their own:
# dist/image-checksums.txt, signed offline with the same throwaway key.
if [[ "${SKIP_IMAGE:-}" != 1 ]]; then
    project=$(jq -er .project_name dist/metadata.json)
    # One platform per image, os/arch with no variant: the tarball name and
    # the tag suffix GoReleaser added are derived from it.
    images=$(jq -er '[.[] | select(.type == "Docker Image")] | if length == 0 then error("goreleaser built no images (dist/artifacts.json lists none)") else .[] end |
        if (.extra.Platforms | length) == 1 and (.extra.Platforms[0] | test("^[a-z0-9]+/[a-z0-9]+$"))
        then "\(.name) \(.extra.Platforms[0])"
        else error("image \(.name): platforms \(.extra.Platforms | tojson), want exactly one os/arch with no variant") end' dist/artifacts.json)
    saved=()
    while read -r ref platform; do
        os=${platform%/*} arch=${platform#*/}
        tag=${ref##*:}
        [[ "${tag%-"$arch"}" != "$tag" ]] || { echo "image $ref: tag does not end in -$arch for platform $platform" >&2; exit 1; }
        tar=${project}_${tag%-"$arch"}_image_${os}_${arch}.tar
        docker save -o "dist/$tar" "$ref" >"$rel/save.log" 2>&1 || { cat "$rel/save.log" >&2; exit 1; }
        SYFT_CHECK_FOR_APP_UPDATE=false SYFT_GOLANG_SEARCH_REMOTE_LICENSES=false SYFT_GOLANG_SEARCH_LOCAL_MOD_CACHE_LICENSES=true \
            syft scan "docker-archive:dist/$tar" -o "spdx-json=dist/$tar.sbom.json" >"$rel/syft.log" 2>&1 ||
            { cat "$rel/syft.log" >&2; exit 1; }
        saved+=("$tar" "$tar.sbom.json")
        [[ "$mode" = llm ]] || echo "saved $ref to dist/$tar (+ .sbom.json)"
    done <<<"$images"
    (cd dist && sha256sum -- "${saved[@]}") >dist/image-checksums.txt
    sign_offline image-checksums.txt
fi

# The Helm chart, packaged locally into dist/ (never pushed): chart version
# Chart.yaml's, appVersion the snapshot's version, so its default image tag is that
# version (snapshot images add -<arch>, so set image.tag in full). Its
# sha256 goes to dist/chart-checksums.txt, signed like the others.
version=$(jq -er .version dist/metadata.json)
chart_version=$(helm show chart charts/vx-muro | sed -n 's/^version: //p')
[[ -n "$chart_version" ]] || { echo "no version in charts/vx-muro/Chart.yaml" >&2; exit 1; }
task chart:package VERSION="$chart_version" APP_VERSION="$version" MODE="$mode"
(cd dist && sha256sum -- "vx-muro-$chart_version.tgz") >dist/chart-checksums.txt
sign_offline chart-checksums.txt

for f in "${signed[@]}"; do
    verify=(cosign verify-blob --key "$rel/cosign.pub" --bundle "dist/$f.sigstore.json" --rekor-threshold=0 "dist/$f")
    "${verify[@]}" >"$rel/verify.log" 2>&1 || { cat "$rel/verify.log" >&2; exit 1; }
    [[ "$mode" = llm ]] || echo "dist/$f signature verified with $rel/cosign.pub"
done
