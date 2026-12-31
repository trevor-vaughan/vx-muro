# vx-muro Helm chart

Runs vx-muro in Kubernetes as one pod behind a ClusterIP Service, with its
store on a ReadWriteOnce volume. Puppet server compilers in the cluster reach
it over mutual TLS on the Service (ClusterIP only: the chart exposes nothing
outside the cluster); the Puppet CA stays the only trust root. Steps from a
fresh namespace: [install.md, "Install on Kubernetes
(Helm)"](../../docs/user/install.md#install-on-kubernetes-helm). Operating it:
[kubernetes.md, "Kubernetes"](../../docs/user/kubernetes.md#kubernetes).
Links under `../../docs/` refer to the source tree: the chart package carries
this README but not those documents.

Nothing is published yet: no chart repository, no image registry. `task
release:snapshot` packages this chart into `dist/vx-muro-<chart version>.tgz` (the
version in `Chart.yaml`), with its
sha256 in `dist/chart-checksums.txt`, signed offline with the run's throwaway
key (public half in `.test-output/release/cosign.pub`; nothing goes to a
transparency log). Check it before installing from it, from the repository
root (`task tools` installs a pinned `cosign` into `.tools/bin`):

```
.tools/bin/cosign verify-blob --key .test-output/release/cosign.pub \
  --bundle dist/chart-checksums.txt.sigstore.json --rekor-threshold=0 dist/chart-checksums.txt
(cd dist && sha256sum -c chart-checksums.txt)
```

`task chart:package VERSION=<chart version> APP_VERSION=<vx-muro version>` packages it
alone (unsigned), and you can also install from this directory.

## What the chart fixes and why

- **One writer.** `replicas: 1` and `strategy: Recreate` are not values.
  vx-muro's SQLite store has a single writer, and a rolling update would
  start the new pod on the same volume before the old one stopped.
- **Grace period.** `terminationGracePeriodSeconds` is never below
  `2 x writeTimeoutSeconds + 80` (120 s at the default): vx-muro's drain
  takes up to twice `write_timeout` plus 30 s, then stops its queue and
  closes the store. Killed earlier, it loses the commands in flight.
- **Probes.** `startupProbe` (up to 10 minutes, for the export-index load
  on a large store) and `readinessProbe` are TCP checks on the metrics port,
  9150, which vx-muro opens only once the store, index and CRL are loaded.
  There is **no liveness probe**: a TCP check cannot see a hung writer, and
  killing the only writer on a false alarm turns a slow moment into a cold
  restart.
- **Hardening.** The image's user (UID and GID 65532), `runAsNonRoot`,
  read-only root file system, no capabilities, no privilege escalation,
  `RuntimeDefault` seccomp, no service account token. `/tmp` is an
  `emptyDir` (SQLite's temporary files). The configuration and the TLS and
  CRL Secrets are mounted read-only with mode 0400; see
  [kubernetes.md](../../docs/user/kubernetes.md#kubernetes) for what
  `fsGroup` makes of that.
- **Configuration.** A ConfigMap holds `vx-muro.yaml`. The chart sets the
  listeners (`0.0.0.0:8081`, `0.0.0.0:9150`), `data_dir`
  (`/var/lib/vx-muro/store`, a directory vx-muro creates 0700 on the
  volume), the TLS paths and `write_timeout`. A pod annotation,
  `checksum/config`, changes with the configuration, so `helm upgrade` with a
  new `identityMap` or `config` restarts the pod.
- **TLS.** vx-muro's defaults apply: TLS 1.3 only, hybrid post-quantum key
  exchange (ML-KEM) preferred. The chart sets neither; lowering them is an
  explicit `config.tls_min_version` / `config.tls_groups`.

## Values

`values.schema.json` checks every value: unknown keys (`replicas`, a typo)
and keys the chart owns are refused before anything is rendered.

| Value | Default | Meaning |
|---|---|---|
| `site` | **required** | Site name (vx-muro's `site`): the `site` field of `/v1` responses and the first part of every host's and resource's stable `name`. |
| `identityMap` | **required** | Client certname to role, `compiler` or `reader`; at least one entry. Only these certificates connect (vx-muro's `identity_map`). |
| `tls.existingSecret` | **required** | Secret in the release namespace with keys `tls.crt` (vx-muro's certificate), `tls.key` (its key) and `ca.crt` (the Puppet CA bundle that client certificates chain to). The chart never creates or fetches certificates. |
| `crl.source` | one of the two is **required** | The CA's CRL URL, `https://` only, normally `https://<ca-service>:8140/puppet-ca/v1/certificate_revocation_list/ca`. It is stored in a ConfigMap, which more accounts can usually read than a Secret, so a URL with userinfo (`user:password@`) or a query string is refused. Helm's refusal message prints the rejected URL, credentials included, to the terminal or CI log. Fetched at start and every `crl_refresh_interval`, verified against `ca.crt`. |
| `crl.existingSecret` | | Instead of `crl.source`: a Secret with key `crl.pem`, mounted at `/etc/vx-muro/crl`. **It goes stale**: certificates revoked after you wrote it still connect until you update the Secret (vx-muro rereads the file every `crl_refresh_interval`, and the kubelet updates the mounted file a minute or so after the Secret changes). |
| `image.repository` | `ghcr.io/voxpupuli/vx-muro` | Image repository. |
| `image.tag` | the chart's `appVersion` | Image tag. Snapshot images are tagged `<version>-amd64` / `<version>-arm64`: give the whole tag. |
| `image.digest` | `""` | `sha256:<64 hex>`. When set, the image is pulled by digest and `image.tag` is ignored. |
| `image.pullPolicy` | `IfNotPresent` | `Always`, `IfNotPresent` or `Never` (`Never` for an image loaded into the nodes, such as `minikube image load`). |
| `writeTimeoutSeconds` | `20` | vx-muro's `write_timeout`, in whole seconds: a command not committed in this long gets 503. Also sets the grace period's floor. |
| `terminationGracePeriodSeconds` | `120` | Raised to `2 x writeTimeoutSeconds + 80` when lower; kept when higher. |
| `config` | `{}` | Any other vx-muro setting ([configuration.md](../../docs/user/configuration.md)), copied into `vx-muro.yaml`. Refused here because the chart sets them: `site`, `identity_map`, `crl_source`, `listen`, `metrics_listen`, `data_dir`, `cert`, `key`, `trust_bundle`, `write_timeout`. vx-muro refuses unknown keys at start, so a typo shows as a pod that does not start (`kubectl logs`). |
| `persistence.size` | `20Gi` | Size of the created claim. See [sizing](../../docs/user/reference.md#sizing) for disk per host. |
| `persistence.storageClass` | `""` | StorageClass of the created claim; empty uses the cluster's default. |
| `persistence.existingClaim` | `""` | Use this ReadWriteOnce claim, which you created yourself, instead of creating one. Set later, it switches to that claim's store; the chart's claim and its store are kept, unused. Helm never deletes either claim, on `helm uninstall` included ([removing vx-muro](../../docs/user/operations.md#uninstalling)). |
| `resources` | requests `cpu: 500m`, `memory: 1Gi`; limit `memory: 4Gi` | Container resources. No CPU limit. Set `config.memory_limit` to about 80 % of `limits.memory`, in bytes ([memory](../../docs/user/reference.md#memory)). |
| `networkPolicy.enabled` | `false` | Render a NetworkPolicy for the pod (below). |
| `networkPolicy.compilerSelector` | `{}` | NetworkPolicy peer (`podSelector` and/or `namespaceSelector`) admitted to 8081: the compilers. |
| `networkPolicy.readerSelector` | `{}` | Peer admitted to 8081: `/v1` readers. |
| `networkPolicy.metricsSelector` | `{}` | Peer admitted to 9150: Prometheus. |
| `podAnnotations` | `{}` | Extra pod annotations (strings). |

Not included: a PodDisruptionBudget (with one replica it would block node
drains), a ServiceMonitor (a CRD dependency; scrape the `metrics` port),
an HPA and an Ingress (clients use mutual TLS to the Service).

## Image

The image is distroless (no shell), runs as 65532:65532 and expects the
configuration at `/etc/vx-muro/vx-muro.yaml`, TLS files under
`/etc/vx-muro/tls`, a writable `/var/lib/vx-muro` and `/tmp` (the mounts in
[install.md, "Run the container"](../../docs/user/install.md#run-the-container)).
The chart mounts those, plus `/etc/vx-muro/crl` when `crl.existingSecret` is
set. Until images are published, load a
snapshot image into the cluster's nodes and set `image.repository`,
`image.tag` (or `image.digest`) and `image.pullPolicy: Never`.

### FIPS image

The FIPS build of vx-muro (the FIPS 140-3 Go Cryptographic Module, in FIPS
140-3 mode by itself) is the same image with a `-fips` tag: `<version>-fips`,
and for a snapshot `<version>-fips-amd64` / `<version>-fips-arm64`. The chart
has no FIPS setting; choose the image by its tag:

```yaml
image:
  tag: <version>-fips
```

Everything else renders the same. With the FIPS image, vx-muro refuses
settings FIPS 140-3 mode does not allow (`config.tls_min_version` below 1.2,
`X25519` in `config.tls_groups`), and a service certificate or a CA certificate
in `ca.crt` whose key it does not approve: the pod fails to start, naming the
cause. Its default
`tls_groups` leaves out `X25519`.

## Service and certificate

The Service is named after the release (`<release>` when the release name
contains `vx-muro`, else `<release>-vx-muro`), with ports `https` 8081 and
`metrics` 9150. That name is in the server certificate, so it does not change
across upgrades. The certificate needs these SANs, which `helm install` prints
in its notes with the `puppetserver ca generate` command:

```
<svc>,<svc>.<namespace>.svc,<svc>.<namespace>.svc.cluster.local
```

The compilers' `server_urls` must use one of those names: the PuppetDB
terminus verifies it.

## Metrics exposure and the NetworkPolicy

Metrics are plain HTTP with no authentication, and in a pod they must listen
on all interfaces for Prometheus and the kubelet's probes to reach them.
vx-muro logs this at start as a WARN (`insecure setting: metrics_listen:
0.0.0.0:9150 relaxes security`) and sets `vx_muro_insecure_settings 1`; that is
expected under this chart. Anything that can reach the pod IP can read the
metrics.

`networkPolicy.enabled: true` renders an ingress-only NetworkPolicy: 8081
from the compiler and reader peers, 9150 from the metrics peer. A peer left
empty admits nothing, and a port whose peers are all empty gets no rule, so
nothing reaches it (an ingress rule without peers would admit everyone; the
chart never renders one). Egress is not restricted: vx-muro fetches the
CRL from the CA. It takes effect only with a CNI that enforces
NetworkPolicy. Traffic from the pod's own node is always allowed whatever the
policy says ([Kubernetes NetworkPolicy
documentation](https://kubernetes.io/docs/concepts/services-networking/network-policies/)),
so the kubelet's probes reach 9150 even with no metrics peer.
