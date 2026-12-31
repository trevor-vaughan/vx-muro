#!/usr/bin/env bash
# Deploy the vx-muro cluster test stack to Minikube (podman driver), in the
# namespace vx-muro of the minikube profile "vx-muro" (VXM_K8S_PROFILE).
# Idempotent: does nothing when the stack is already healthy.
#
# Usage:
#   k8s/minikube-deploy.sh          # deploy (or no-op if already healthy)
#   k8s/minikube-deploy.sh --force  # rebuild the images and the whole stack
#   k8s/minikube-deploy.sh --down   # delete the minikube profile and all in it
#
# Needs: minikube, podman, bin/vx-muro built static (task build), the
# snapshot image tarball dist/vx-muro_<version>_image_linux_<arch>.tar
# (task release:snapshot), Helm (task tools) and jq. Run through
# `task integration:k8s`, which builds what it needs and runs the suites.
#
# Topology (docs/user/kubernetes.md, "Several compilers (Kubernetes example)"):
#   openvox-ca        OpenVox Server's CA                     (openvox-ca.yml)
#   puppet-compiler   2 compilers, terminus -> vx-muro        (puppet-compiler.yml)
#   vx-muro           the chart charts/vx-muro                (vx-muro-values.yaml)
#   agent-*           web1 web2 mon1                          (agents.yml)
#
# Inside a container (/run/.containerenv; force with VXM_K8S_NESTED=1 or 0)
# rootless minikube needs workarounds, each named where it is applied below;
# docs/maintainer/cluster-test.md says why. They need passwordless sudo.
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/.." && pwd)
ITEST=$REPO_ROOT/test/integration
PROFILE=${VXM_K8S_PROFILE:-vx-muro}
NS=vx-muro
HELM=${HELM:-$REPO_ROOT/.tools/bin/helm}
CPUS=${VXM_K8S_CPUS:-6}
MEMORY=${VXM_K8S_MEMORY:-10g}
# Pinned: the nested workarounds below depend on the node's internals.
K8S_VERSION=${VXM_K8S_VERSION:-v1.37.0}
if [[ -n "${VXM_K8S_NESTED:-}" ]]; then
    NESTED=$VXM_K8S_NESTED
elif [[ -e /run/.containerenv ]]; then
    NESTED=1
else
    NESTED=0
fi

DO_FORCE=false
DO_DOWN=false
for _arg in "$@"; do
    case "$_arg" in
        --force) DO_FORCE=true ;;
        --down) DO_DOWN=true ;;
        *) printf 'Unknown argument: %s\n' "$_arg" >&2; exit 1 ;;
    esac
done

# shellcheck source=scripts/integration-images.sh
. "$REPO_ROOT/scripts/integration-images.sh"

log() { printf '# %s\n' "$*"; }
mk() { minikube -p "$PROFILE" "$@"; }
# Always the profile's cluster and the stack's namespace, whatever the
# kubeconfig's current context.
kubectl() { minikube -p "$PROFILE" kubectl -- -n "$NS" "$@"; }

# Rootless podman: minikube runs podman itself instead of through sudo.
# shellcheck disable=SC2312 # a failing podman info leaves rootless mode off, as for any other value
if [[ "$(podman info --format '{{.Host.Security.Rootless}}')" = true ]]; then
    export MINIKUBE_ROOTLESS=true
fi

# Nested workaround 1: the node container runs systemd, which needs a cgroup
# it may write. On every run, --down included.
# shellcheck source=scripts/delegated-cgroup.sh
. "$REPO_ROOT/scripts/delegated-cgroup.sh"
[[ "$NESTED" = 1 ]] && enter_delegated_cgroup vxm-minikube

if $DO_DOWN; then
    log "deleting minikube profile $PROFILE"
    mk delete
    exit 0
fi

stack_healthy() {
    local w
    for w in deployment/openvox-ca deployment/vx-muro statefulset/puppet-compiler \
        deployment/agent-web1 deployment/agent-web2 deployment/agent-mon1; do
        # shellcheck disable=SC2310 # kubectl is the one-command wrapper above; its status is the answer
        kubectl rollout status "$w" --timeout=10s >/dev/null 2>&1 || return 1
    done
}

# Nested workaround 3: the node's user namespace maps 65535 IDs (0-65534),
# the most a rootless container inside a 65536-ID container gets, and the
# sandbox (pause) image runs as 65535, so no pod starts (runc: setgroups:
# invalid argument). Until `minikube start` returns, keep the node's pause
# image replaced, under its own name, by the same image running as root.
replace_pause_while() {
    local start_pid=$1 node=$PROFILE root=$k8s_pause_root_image ref tmp
    tmp=$(mktemp -d /tmp/vxm-k8s.XXXXXX)
    while kill -0 "$start_pid" 2>/dev/null; do
        sleep 3
        podman exec "$node" systemctl is-active kubelet >/dev/null 2>&1 || continue
        ref=$(podman exec "$node" sed -n 's/^ *sandbox_image = "\(.*\)"$/\1/p' /etc/containerd/config.toml) || continue
        [[ -n "$ref" ]] || continue
        if [[ ! -s "$tmp/pause.tar" ]]; then
            printf 'FROM %s\nUSER 0:0\n' "$ref" >"$tmp/Containerfile"
            podman "${build_opts[@]}" build -q -t "$root" "$tmp" >"$tmp/build.log" 2>&1 ||
                { cat "$tmp/build.log" >&2; rm -rf "$tmp"; return 1; }
            podman save -o "$tmp/pause.tar" "$root" >/dev/null
            podman cp "$tmp/pause.tar" "$node:/var/tmp/vxmk-pause-root.tar"
        fi
        # The digest column of `ctr images ls`; the same for both names once replaced.
        # shellcheck disable=SC2310,SC2312 # node_image_digest ends in awk: an absent image or node prints an empty digest, which means "not replaced yet"
        if [[ "$(node_image_digest "$ref")" != "$(node_image_digest "$root")" ]] ||
            [[ -z "$(node_image_digest "$root")" ]]; then
            podman exec "$node" sh -c "ctr -n k8s.io images import --local --snapshotter native /var/tmp/vxmk-pause-root.tar >/dev/null &&
                { ctr -n k8s.io images rm '$ref' >/dev/null 2>&1; ctr -n k8s.io images tag '$root' '$ref' >/dev/null; }" &&
                log "node: $ref now runs as root (nested workaround)"
        fi
    done
    rm -rf "$tmp"
}
node_image_digest() {
    podman exec "$PROFILE" ctr -n k8s.io images ls "name==$1" 2>/dev/null | awk 'NR > 1 {print $3}'
}

# Rootless podman on an overlay root (a container in a container) cannot
# mount the kernel overlay buildah puts over the build context;
# fuse-overlayfs can (as scripts/integration.sh does).
build_opts=()
if podman info --format '{{index .Store.GraphStatus "Backing Filesystem"}}' 2>/dev/null | grep -x overlayfs >/dev/null &&
    command -v fuse-overlayfs >/dev/null; then
    build_opts=(--storage-opt overlay.mount_program="$(command -v fuse-overlayfs)")
fi

start_cluster() {
    local args=(start --driver=podman --container-runtime=containerd --cpus="$CPUS" --memory="$MEMORY"
        --kubernetes-version="$K8S_VERSION")
    if [[ "$NESTED" = 0 ]]; then
        mk "${args[@]}"
        return
    fi
    # Nested workaround 2: privileged podman cannot mount a fresh sysfs in
    # a container whose /sys is read-only, so bind the outer /sys; and the
    # node's /var (a volume on overlayfs) cannot hold overlay mounts, so
    # containerd uses the native snapshotter, which the preloaded
    # (overlayfs) image store does not fit: no preload.
    local conf rc=0
    conf=$(mktemp /tmp/vxm-k8s.XXXXXX)
    printf '[containers]\nenv = ["KIND_EXPERIMENTAL_CONTAINERD_SNAPSHOTTER=native"]\nvolumes = ["/sys:/sys"]\n' >"$conf"
    CONTAINERS_CONF_OVERRIDE=$conf mk "${args[@]}" --preload=false &
    local start_pid=$!
    replace_pause_while "$start_pid" &
    local pause_pid=$!
    wait "$start_pid" || rc=$?
    wait "$pause_pid" || { echo "replacing the pause image failed" >&2; rc=1; }
    rm -f "$conf"
    return "$rc"
}

# Nested workaround 4: kube-proxy is privileged, and its privileged
# sandbox cannot mount sysfs, as in workaround 2 (runc: error mounting
# "sysfs" ... operation not permitted). It runs unprivileged with the
# capabilities iptables needs; /proc/sys is then read-only, so it must
# not set route_localnet (NodePorts on 127.0.0.1, which nothing here uses).
# On every nested run, a profile that is already up included: a first start
# that failed after `minikube start` leaves a running, unpatched profile.
# Repeating it changes nothing.
unprivileged_kube_proxy() {
    local ksys=(minikube -p "$PROFILE" kubectl -- -n kube-system)
    "${ksys[@]}" get configmap kube-proxy -o json |
        jq '.data["config.conf"] |= sub("localhostNodePorts: null"; "localhostNodePorts: false")' |
        "${ksys[@]}" apply -f - >/dev/null
    # sub() changes nothing if kube-proxy's default config text changes.
    local kpconf
    kpconf=$("${ksys[@]}" get configmap kube-proxy -o jsonpath='{.data.config\.conf}')
    if ! grep -E '^\s*localhostNodePorts: false$' <<<"$kpconf" >/dev/null; then
        echo "kube-proxy ConfigMap does not set localhostNodePorts: false (nested workaround 4)" >&2
        return 1
    fi
    "${ksys[@]}" patch daemonset kube-proxy --type=json \
        -p='[{"op":"replace","path":"/spec/template/spec/containers/0/securityContext","value":{"privileged":false,"capabilities":{"add":["NET_ADMIN","NET_RAW"]}}}]' >/dev/null
    "${ksys[@]}" rollout status daemonset/kube-proxy --timeout=300s >/dev/null
    minikube -p "$PROFILE" kubectl -- wait --for=condition=Ready node --all --timeout=300s >/dev/null
}

# shellcheck disable=SC2310 # mk is a one-command wrapper; its status is the condition
if mk status >/dev/null 2>&1; then
    [[ "$NESTED" = 0 ]] || unprivileged_kube_proxy
    # shellcheck disable=SC2310 # stack_healthy is a predicate: any failing rollout means "not healthy"
    if ! $DO_FORCE && stack_healthy; then
        log "stack is already healthy; nothing to do (use --force to rebuild)"
        exit 0
    fi
else
    log "starting minikube profile $PROFILE"
    start_cluster
    [[ "$NESTED" = 0 ]] || unprivileged_kube_proxy
fi

# A partial or --force deploy starts from an empty namespace: every
# certificate derives from the CA, which lives in its pod.
# shellcheck disable=SC2310 # kubectl is the one-command wrapper above; its status is the condition
if kubectl get namespace "$NS" >/dev/null 2>&1; then
    log "deleting namespace $NS"
    kubectl delete namespace "$NS" --wait=true --timeout=300s >/dev/null
fi
kubectl create namespace "$NS" >/dev/null

# ── Images ─────────────────────────────────────────────────────────────────
# shellcheck disable=SC2312 # the uname -m in the error message below only names the architecture
case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64) arch=arm64 ;;
    *) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
shopt -s nullglob
tars=()
for t in "$REPO_ROOT"/dist/vx-muro_*_image_linux_"$arch".tar; do
    case "$t" in *-fips_image_*) ;; *) tars+=("$t") ;; esac
done
shopt -u nullglob
if [[ "${#tars[@]}" -ne 1 ]]; then
    echo "need exactly one dist/vx-muro_<version>_image_linux_$arch.tar (task release:snapshot), found ${#tars[@]}" >&2
    exit 1
fi
vxm_ref=$(tar -xOf "${tars[0]}" manifest.json | jq -r '.[0].RepoTags[0]')
if [[ -z "$vxm_ref" ]] || [[ "$vxm_ref" = null ]]; then
    echo "${tars[0]} names no image" >&2
    exit 1
fi

if ! go version -m "$REPO_ROOT/bin/vx-muro" 2>/dev/null | grep 'CGO_ENABLED=0' >/dev/null; then
    echo "$REPO_ROOT/bin/vx-muro is missing or not a static build; run task build" >&2
    exit 1
fi
mkdir -p "$ITEST/bin"
cp "$REPO_ROOT/bin/vx-muro" "$ITEST/bin/vx-muro"

tmpdir=$(mktemp -d /tmp/vxm-k8s.XXXXXX)
trap 'rm -rf "$tmpdir"' EXIT

build() {
    log "building $1"
    podman "${build_opts[@]}" build -q -t "$1" -f "$2" "$ITEST" >"$tmpdir/build.log" 2>&1 ||
        { cat "$tmpdir/build.log" >&2; exit 1; }
}
build "$k8s_server_base_image" "$ITEST/Containerfile.server"
build "$k8s_server_image" "$SCRIPT_DIR/Containerfile.server"
build "$k8s_agent_image" "$ITEST/Containerfile.agent"

# load_image TAR REF: load an image tarball into the node and check that REF
# is there (minikube image load exits 0 even when the import fails).
load_image() {
    log "loading $2"
    if [[ "$NESTED" = 1 ]]; then
        # Nested workaround 5: minikube image load runs `ctr images import`,
        # which unpacks into ctr's default snapshotter (overlayfs, failing
        # here as in workaround 2), not the native one the node uses.
        podman cp "$1" "$PROFILE:/var/tmp/vxmk-image.tar"
        podman exec "$PROFILE" ctr -n k8s.io images import --local --snapshotter native /var/tmp/vxmk-image.tar >/dev/null
        podman exec "$PROFILE" rm -f /var/tmp/vxmk-image.tar
    else
        mk image load --overwrite=true "$1"
    fi
    # shellcheck disable=SC2310 # mk is a one-command wrapper; grep decides whether the image is present
    mk image ls | grep -x -F "$2" >/dev/null || { echo "$2 is not in the node after loading $1" >&2; exit 1; }
}
for img in "$k8s_server_image" "$k8s_agent_image"; do
    podman save -q -o "$tmpdir/image.tar" "$img"
    load_image "$tmpdir/image.tar" "$img"
    rm -f "$tmpdir/image.tar"
done
load_image "${tars[0]}" "$vxm_ref"

# ── CA ─────────────────────────────────────────────────────────────────────
kubectl apply -f "$SCRIPT_DIR/openvox-ca.yml" >/dev/null
log "waiting for openvox-ca"
kubectl rollout status deployment/openvox-ca --timeout=600s >/dev/null

ssl=/etc/puppetlabs/puppet/ssl
ca() { kubectl exec deployment/openvox-ca -- "$@"; }
# vx-muro's certificate carries its Service names, which the compilers'
# server_urls use; reader reads /v1; stranger is in no identity_map.
ca puppetserver ca generate --certname vx-muro \
    --subject-alt-names vx-muro,vx-muro."$NS".svc,vx-muro."$NS".svc.cluster.local >/dev/null
ca puppetserver ca generate --certname reader >/dev/null
ca puppetserver ca generate --certname stranger >/dev/null
(
    umask 077
    ca cat "$ssl/certs/vx-muro.pem" >"$tmpdir/tls.crt"
    ca cat "$ssl/private_keys/vx-muro.pem" >"$tmpdir/tls.key"
    ca cat "$ssl/certs/ca.pem" >"$tmpdir/ca.crt"
)
kubectl create secret generic vx-muro-tls --from-file=tls.crt="$tmpdir/tls.crt" \
    --from-file=tls.key="$tmpdir/tls.key" --from-file=ca.crt="$tmpdir/ca.crt" >/dev/null
rm -f "$tmpdir/tls.key"

# ── vx-muro (the chart) ───────────────────────────────────────────────────
log "installing the chart (image $vxm_ref)"
"$HELM" upgrade --install vx-muro "$REPO_ROOT/charts/vx-muro" --kube-context "$PROFILE" -n "$NS" \
    -f "$SCRIPT_DIR/vx-muro-values.yaml" \
    --set image.repository="${vxm_ref%:*}" --set image.tag="${vxm_ref##*:}" \
    --wait --timeout 600s >/dev/null

# ── Compilers and agents ───────────────────────────────────────────────────
kubectl apply -f "$SCRIPT_DIR/puppet-compiler.yml" >/dev/null
log "waiting for the compilers"
kubectl rollout status statefulset/puppet-compiler --timeout=900s >/dev/null
kubectl apply -f "$SCRIPT_DIR/agents.yml" >/dev/null
for a in web1 web2 mon1; do
    kubectl rollout status "deployment/agent-$a" --timeout=300s >/dev/null
done

log "stack deployed. Suites: task integration:k8s (or scripts/integration-k8s.sh run); tear down: k8s/minikube-deploy.sh --down"
