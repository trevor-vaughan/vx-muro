# Cluster test (minikube)

For maintainers; the [README](../../README.md) says what vx-muro is.

`task integration:k8s` runs vx-muro the way a site with several Puppet
compilers runs it in Kubernetes. It installs the shipped Helm chart with the
snapshot image, behind two OpenVox Server compilers, with OpenVox Server's
CA and three agents. Then it runs the Venom suites in
`test/integration/k8s/`. User-facing summary:
[kubernetes.md, "Several compilers (Kubernetes example)"](../user/kubernetes.md#several-compilers-kubernetes-example).

## Running it

Install minikube (tested with v1.39.0), podman and `jq` first;
`task release:snapshot` also needs `docker buildx` or podman's `docker`
(podman-docker) for the images.

```
task release:snapshot          # the image under test: dist/vx-muro_<version>_image_linux_<arch>.tar
task integration:k8s           # fresh stack (deploy --force), then the suites; MODE=llm for failures only
task integration:k8s:down      # delete the minikube profile
```

`task integration:k8s` builds `bin/vx-muro`, which goes into the test server
image as in `task integration`. It installs Helm and Venom at their pins.
`scripts/integration-k8s.sh` then calls `k8s/minikube-deploy.sh --force`
and runs the suites in order. Results land in `.test-output/k8s/`: the
deploy log, `venom/<suite>/` and every pod's log under `logs/`. The cluster
is left up for inspection. Point kubectl at it through
`test/integration/k8s/bin/kubectl`, minikube's own kubectl on profile
`vx-muro` (`VXM_K8S_PROFILE`) and namespace `vx-muro`.

Cluster tests from different checkouts share that profile, so
`integration-k8s.sh` runs under a host-wide lock,
`/tmp/vx-muro-k8s-<uid>.lock`: a second `task integration:k8s`
or `task integration:k8s:down` waits (up to 2 hours) until the first is done.
`task integration:k8s` holds it from the deploy through the suites.
`task clean:all` takes this lock too, after the integration one. See
[architecture.md, Testing](architecture.md#testing).

The image under test comes from `dist/`, as for `task artifacts:test`. Run
`task release:snapshot` after changing the code. The deploy log names the
image tag it loads.

Run `k8s/minikube-deploy.sh` through the tasks: on its own it does not take
the lock, so `--force` or `--down` can destroy another checkout's running
test, and it needs `bin/vx-muro` (`task build`) and Helm (`task tools`) in
place.

- With no argument it does nothing when the stack is already healthy.
- `--force` rebuilds the stack from an empty namespace. The CA lives in its
  pod, so a partial redeploy would leave certificates from a CA that no
  longer exists.
- `--down` deletes the profile.

`VXM_K8S_CPUS` and `VXM_K8S_MEMORY` size the node (defaults 6 and 10g).

The cluster runs the Kubernetes version pinned in `minikube-deploy.sh`;
`VXM_K8S_VERSION` overrides it. A profile that is already running keeps its
version until `--down`.

## Topology

```mermaid
%%{init: {'theme': 'base', 'themeVariables': {
  'primaryColor': '#2f6dab',
  'primaryTextColor': '#1e1e1e',
  'primaryBorderColor': '#7c8ba1',
  'lineColor': '#7c8ba1',
  'edgeLabelBackground': '#eef2f8',
  'tertiaryColor': 'transparent',
  'tertiaryTextColor': '#7c8ba1',
  'tertiaryBorderColor': '#7c8ba1',
  'clusterBkg': 'transparent',
  'clusterBorder': '#7c8ba1',
  'titleColor': '#7c8ba1',
  'noteBkgColor': '#eef2f8',
  'noteTextColor': '#1e1e1e',
  'fontFamily': 'system-ui, sans-serif'
}, 'themeCSS': '.node .nodeLabel{color:#ffffff!important;fill:#ffffff!important;}'}}%%
flowchart LR
  AG["agent-web1, web2, mon1"] -->|agent runs| SVC["Service puppet-compiler"]
  SVC --> C0["puppet-compiler-0"]
  SVC --> C1["puppet-compiler-1"]
  C0 -->|"mutual TLS, 8081"| VXM["vx-muro (the chart)"]
  C1 -->|"mutual TLS, 8081"| VXM
  VXM -->|"fetches the CRL, every 2s"| CA["openvox-ca"]
  CA -.->|certificates| C0
  CA -.->|certificates| C1
  CA -.->|certificate| VXM
  classDef sysA fill:#2f6dab,color:#ffffff,stroke:#7c8ba1
  classDef sysB fill:#1d7848,color:#ffffff,stroke:#7c8ba1
  classDef sysC fill:#7457b8,color:#ffffff,stroke:#7c8ba1
  classDef sysF fill:#5c6a82,color:#ffffff,stroke:#7c8ba1
  class SVC,C0,C1 sysA
  class VXM sysB
  class CA sysC
  class AG sysF
```

| Workload | Manifest | Notes |
|---|---|---|
| `openvox-ca` Deployment + Service | `k8s/openvox-ca.yml` | `VXM_ROLE=ca` of `test/integration/images/server/entrypoint.sh`: autosigning, alternative names allowed. Its own certificate carries `openvox-ca.vx-muro.svc`, the host name in vx-muro's `crl.source` and in the compilers' `ca_server`. |
| `puppet-compiler` StatefulSet, Service `puppet-compiler`, headless `puppet-compiler-pods` | `k8s/puppet-compiler.yml` | `VXM_ROLE=openvoxdb`: CA disabled, `server_urls = https://vx-muro.vx-muro.svc:8081`. Certificates carry the Service names and the replica's own name. |
| `vx-muro` (the chart) | `k8s/vx-muro-values.yaml` | Release `vx-muro`. Secret `vx-muro-tls` holds a certificate the CA issued with the Service names. `crl.source` is the CA's CRL endpoint, refreshed every 2s. `networkPolicy` is enabled ([below](#networkpolicy)). |
| `agent-web1`, `agent-web2`, `agent-mon1` | `k8s/agents.yml` | The integration fixtures: web hosts export, mon1 collects. The suites run `vxm-agent-run <server>` with kubectl exec. |

**The compilers are a StatefulSet, not a Deployment.** vx-muro admits a
client only by its exact certname in `identity_map`, with no patterns.

- A Deployment's pods get random names, so they cannot be listed in the map
  ahead of time.
- A replaced pod would come back as a new, unmapped identity and be refused.
- A StatefulSet keeps `puppet-compiler-<n>`, with its certificate on the
  replica's own claim, so a replaced pod is the same identity.
- Scaling down deletes the claim (`persistentVolumeClaimRetentionPolicy`),
  while the certificate stays signed at the CA. Clean it there before
  scaling the same ordinal up again, as suite 07 does:
  `kubectl exec deployment/openvox-ca -- puppetserver ca clean --certname puppet-compiler-<n>`.

## NetworkPolicy

The cluster's CNI is minikube's default for this set-up, kindnet, which
enforces NetworkPolicy (checked with `kindnetd:v20260820-69b56db7` from
minikube v1.39.0, nested in a container: a deny-all ingress policy made
connections time out, and deleting it restored them). The stack enables the
chart's policy, which admits by pod label:

| Label | Admitted to | Carried by |
|---|---|---|
| `vx-muro-access/compiler: "true"` | 8081 | the compilers |
| `vx-muro-access/reader: "true"` | 8081 | `openvox-ca`, from which the suites read `/v1` |
| `vx-muro-access/metrics: "true"` | 9150 | `openvox-ca`, from which the suites read the metrics |

A new client of vx-muro in the stack or a suite needs one of these labels, or
its connections time out. Under a CNI that does not enforce NetworkPolicy,
suite 08's blocked cases fail.

## Suites

| Suite | What it proves |
|---|---|
| 01 topology | vx-muro's TLS files are 0440 root:65532 in the running pod (checked from an ephemeral container, because distroless has no shell). The CA's and vx-muro's certificates carry their Service names. vx-muro refreshes the CRL from the CA Service, and the compilers bootstrapped from it. `/v1` answers the reader, gives a compiler 403 and refuses an unmapped certificate. |
| 02 compile | A run through one replica is compiled by that replica. mon1 collects the same set through either replica. Compiler handshakes count under TLS 1.3 in `vx_muro_tls_handshakes_total`, and none under 1.2. |
| 03 vx-muro restart | The pod is deleted as soon as a web1 agent run has started, and web1's loop log must show a run spanning the delete. The last successful run's facts and catalog are in the store afterwards: each run sends its start time as the fact `vxm_run`, and the host's `catalog_timestamp` must not be older than that start. Data comes back from the claim, and agents succeed after. |
| 04 store loss | Scale to 0, delete the claim, then `helm upgrade` recreates it. Collection is partial and vx-muro warns that the store is younger than run_interval. It is complete once every host has run. |
| 05 compiler failover | `puppet-compiler-1` is deleted. Runs through the Service succeed while it is not ready. It comes back as the same identity. |
| 06 compiler revocation | The CA revokes `puppet-compiler-1`. vx-muro refuses it after a CRL refresh, a compile through it fails and `puppet-compiler-0` keeps compiling. A new certificate restores it. |
| 07 scaling | A third replica is refused until `helm upgrade` adds it to `identityMap`, then compiles and collects everything. It is scaled back and cleaned up. |
| 08 network policy | Four probe pods of one spec (`network-probes.yml`), differing only in their label: the compiler and reader peers connect to 8081 only, the metrics peer to 9150 only, and an unlabelled pod to neither. All four reach the CA Service, so a timeout is the policy's doing. |

Suites 03-07 change the stack, then put it back, so the whole set can run
again on a kept stack, but reliably only after a green run: 06 and 07 restore
the stack in their last test cases, and on a broken stack those can fail too.
After a red run, bring the stack back by hand or start again with
`task integration:k8s`, which rebuilds it. To run the suites on the kept stack without a deploy:

```
scripts/integration-k8s.sh run .test-output/k8s
```

Each ephemeral debug container (suite 01's file-mode check) stays in the
vx-muro pod's spec until the pod is replaced; it is harmless.

## Inside a container

Rootless minikube in a development container (podman in podman) needs
several workarounds, none of which a VM or a normal host with a systemd
user session needs. `minikube-deploy.sh` applies them only when it runs
inside a container (`/run/.containerenv`; `VXM_K8S_NESTED=0` or `1`
overrides). Each one answers an error seen without it:

| # | Without it | Workaround |
|---|---|---|
| 1 | The node's systemd: `Failed to create /init.scope control group: Permission denied`. The container's cgroup is not delegated to its user. | On every nested run, including `--down`, with `sudo`: create `/sys/fs/cgroup/vxm-minikube` if missing, chown it to the user and enable its controllers, and move the script into its leaf `launch`. Podman creates the node's cgroup beside it, where the node may write. Needs passwordless sudo. |
| 2 | `crun: mount 'sysfs' to 'sys': Operation not permitted`. A privileged container cannot mount a fresh read-write sysfs where the outer `/sys` is read-only. Also containerd's overlayfs snapshotter fails (`mount source: "overlay" ... invalid argument`): the node's `/var` volume is itself on overlayfs. | A `CONTAINERS_CONF_OVERRIDE` file, for `minikube start` only, bind-mounts `/sys` and sets `KIND_EXPERIMENTAL_CONTAINERD_SNAPSHOTTER=native` in the node. Plus `--preload=false`: the preload is an overlayfs image store. |
| 3 | No pod starts: `runc create failed: ... setgroups: invalid argument`. The node's user namespace maps IDs 0-65534, the most a rootless container in a 65536-ID container gets, and the pause image runs as 65535. | While `minikube start` runs, the node's sandbox image is replaced, under its own name, by the same image with `USER 0:0`. |
| 4 | kube-proxy's privileged sandbox fails to mount sysfs (as in 2). Unprivileged, it fails on `route_localnet: read-only file system`. | Patch the DaemonSet to run unprivileged with `NET_ADMIN` and `NET_RAW`, and set `iptables.localhostNodePorts: false` in its configuration (NodePorts on 127.0.0.1, which nothing uses). |
| 5 | `minikube image load` exits 0, but its `ctr images import` unpacks into ctr's default overlayfs snapshotter and fails. | Copy the tarball into the node and run `ctr images import --local --snapshotter native`. The script checks that every image is in the node after loading, on any host. |

The host also needs enough inotify instances. Each pod's shim and the
node's systemd, kubelet and containerd take some, all charged to the host
user that owns the container. At the common default
`fs.inotify.max_user_instances=128`, kube-proxy fails with
`fsnotify watcher init: too many open files`. 1024 is enough.
