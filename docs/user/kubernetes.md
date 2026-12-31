# vx-muro on Kubernetes and in containers

This guide is for running vx-muro under the Helm chart, and for reaching the
spool's files in a container, which the [recovery procedures](recovery.md) need.
Everything else is in the [operations guide](operations.md).

## Kubernetes

For the Helm chart (`charts/vx-muro`; values in its
[README](https://github.com/voxpupuli/vx-muro/blob/main/charts/vx-muro/README.md), installation in
[install.md](install.md#install-on-kubernetes-helm)).

- **One pod, recreated.** The Deployment has one replica and the
  `Recreate` strategy: an upgrade stops the old pod (waiting out its drain)
  before the new one starts, so there is a gap of a drain plus a start in
  which compilers get connection errors. The store survives on the
  PersistentVolumeClaim. Deleting the claim [deletes the
  store](recovery.md#deleting-the-store), and also the spool and `crl-marks.json`, which
  vx-muro still needs. To delete only the store, use the pod under
  [Upgrading](operations.md#upgrading).
- **Probes.** The startup and readiness probes are TCP checks on 9150, which
  vx-muro opens only after loading the store, the export index and the
  CRL. The startup probe allows 10 minutes. There is no liveness probe: a
  TCP check cannot tell a hung writer from a busy one, and restarting the
  only writer on a false alarm costs a drain and a cold start, during which
  compilers cannot reach it. Watch `vx_muro_write_timeouts_total`,
  `vx_muro_command_duration_seconds` and, under `command_ack: queued`,
  `vx_muro_command_queue_oldest_seconds` instead ([Metrics](reference.md#metrics)).
- **Grace period.** The pod's `terminationGracePeriodSeconds` is
  `max(terminationGracePeriodSeconds, 2 x writeTimeoutSeconds + 80)`: 120 s
  at the default 20 s `write_timeout` (the 70 s drain bound plus time to stop
  the queue and close the store). Raising `writeTimeoutSeconds` raises it.
  Set `write_timeout` only through `writeTimeoutSeconds`; the chart refuses
  `config.write_timeout`.
- **Metrics exposure.** `metrics_listen` is `0.0.0.0:9150` so Prometheus and
  the probes reach it; vx-muro logs `insecure setting: metrics_listen:
  0.0.0.0:9150 relaxes security` at start and counts it in
  `vx_muro_insecure_settings`. Both are expected under the chart. Metrics have
  no authentication: anyone who can reach the pod IP reads them.
  `networkPolicy.enabled` admits only the peers you name (8081 from compilers
  and readers, 9150 from Prometheus), with a CNI that enforces NetworkPolicy.
- **Certificate SANs.** The server certificate must carry the Service's
  names: `<svc>`, `<svc>.<namespace>.svc` and
  `<svc>.<namespace>.svc.cluster.local` (`helm install` prints them and the
  `puppetserver ca generate` command). The compilers' `server_urls` must use
  one of them; the terminus checks it. The Service is named after the
  release, so renaming the release or moving namespaces means a new
  certificate.
- **Secret and file modes.** The TLS Secret (`tls.crt`, `tls.key`,
  `ca.crt`), the CRL Secret and the ConfigMap are mounted read-only with
  `defaultMode: 0400`. Because the pod sets `fsGroup: 65532` (so vx-muro
  can write its volume), the kubelet adds group read: the files are
  `0440`, owned by root with group 65532, the pod's own group. No other
  user exists in the pod; anyone who can read the Secret through the
  Kubernetes API can read the key, so restrict `get secrets` in the
  namespace.
- **The CRL.** Set one of two sources.
  - With `crl.source` (the CA's CRL URL) vx-muro fetches the CRL at start and
    every `crl_refresh_interval`, over TLS 1.3 verified against `ca.crt`; the
    CA's certificate must carry the host name in that URL.
  - With `crl.existingSecret` the CRL is a static file: **it goes stale**, and
    a certificate revoked after you wrote it keeps connecting until you update
    the Secret. vx-muro rereads the file every `crl_refresh_interval`, and
    the kubelet refreshes the mounted file shortly after the Secret changes,
    so an update needs no restart.
  - `crl-marks.json`, which makes vx-muro refuse an older CRL, is in the
    claim's `store/` directory and outlives the pod. To
    [reset it](recovery.md#resetting-the-crl-marks), scale the Deployment to 0 for step
    1, as under [Upgrading](operations.md#upgrading), and for step 4 run the pod shown
    there with `command: [rm, /data/store/crl-marks.json]`. For step 2 only
    edit `identityMap` in your values: `helm upgrade` may start the pod, so
    run it in step 5, and scale to 1 after that.
  - Past the CRL's next-update time vx-muro keeps enforcing it with a WARN
    and `vx_muro_crl_stale 1` ([CRLs](operations.md#crls)).
- **Configuration changes** (`identityMap`, `config`, `site`, the CRL
  setting, `writeTimeoutSeconds`) change the pod's `checksum/config`
  annotation, so `helm upgrade` restarts the pod with them. A Secret's
  contents changing does not: a renewed certificate needs `kubectl rollout
  restart deployment/<svc>`.

## Several compilers (Kubernetes example)

[`k8s/`](https://github.com/voxpupuli/vx-muro/tree/main/k8s) is a working example: one
vx-muro installed with the chart, serving two OpenVox Server compilers
behind one Service, with OpenVox Server's CA and agents that export and
collect. What carries over to a real site:

- **One vx-muro, any number of compilers.** Every compiler's
  `puppetdb.conf` names the same vx-muro Service
  (`server_urls = https://vx-muro.<namespace>.svc:8081`). An agent may
  compile on any replica and collects the same resources.
- **Each compiler is its own identity.** `identity_map` lists every
  compiler certname as `compiler`, with no patterns, so the compilers need
  certnames you know in advance that survive a restart. The example runs
  them as a **StatefulSet**: `puppet-compiler-0`, `puppet-compiler-1`, each
  with its certificate on its own claim. A replaced pod comes back as the
  same identity, and vx-muro keeps admitting it. A Deployment would not
  work here: its pods get random names, and a replaced pod would be a new,
  unmapped certificate that vx-muro refuses.
- **Adding a compiler.** Scale up, then add its certname to `identityMap`
  (`helm upgrade`, which restarts vx-muro). Until then vx-muro refuses
  the new replica in the TLS handshake and compiles through it fail.
- **Revoking a compiler.** Revoke it at the CA. With `crl.source` set to the
  CA's CRL endpoint, vx-muro refuses it after its next refresh
  (`crl_refresh_interval`) while the other compilers carry on.
- **The CA.** vx-muro and the compilers reach the CA through its Service,
  so the CA's certificate must carry that name
  (`dns_alt_names = openvox-ca,openvox-ca.<namespace>.svc,...`).
- **Who can connect.** The example enables `networkPolicy`, which the chart
  leaves off by default. Compilers need the pod label
  `vx-muro-access/compiler: "true"`, `/v1` readers
  `vx-muro-access/reader: "true"` (both port 8081) and Prometheus
  `vx-muro-access/metrics: "true"` (port 9150), or selectors of your own in
  `compilerSelector`, `readerSelector` and `metricsSelector`. The labels
  count only on pods in vx-muro's own namespace; a peer in another one needs a
  `namespaceSelector` too. From any other pod, connections to 8081 and 9150
  time out.

## The spool's files in a container

**Save the log before you stop vx-muro**, unless you collect logs elsewhere:
removing the container or the pod deletes it, and
[these procedures](recovery.md#a-stuck-spool) need it.

```sh
podman logs vx-muro > vx-muro.log 2>&1
kubectl -n <namespace> logs deployment/<svc> > vx-muro.log
kubectl -n <namespace> logs --previous deployment/<svc> > vx-muro-previous.log
```

The last one fails if the pod's container never restarted.

The image has no shell and no `sqlite3`, so copy the files out, with vx-muro
stopped, and run `sqlite3` on the copy. Take all of `spool.db*`: `spool.db-wal`
can hold commands that `spool.db` does not, and without it the copy looks sound
and empty. The names here are those of the default `command_spool_path`.

For [the container](install.md#run-the-container), in an empty directory (or
`docker` for `podman`; for a host directory, give its path in place of
`vx-muro-data`):

```sh
podman run --rm -v vx-muro-data:/data:ro \
  docker.io/library/busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028 \
  sh -c 'cd /data && ls -l spool.db* >&2 && tar -cf - spool.db*' | tar -xf -
ls -l spool.db*
```

Both listings must show the same files and sizes. To delete the spool later:

```sh
podman run --rm -v vx-muro-data:/data \
  docker.io/library/busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028 \
  sh -c 'cd /data && ls spool.db && rm -f spool.db spool.db-wal spool.db-shm'
```

If `ls` fails, nothing was deleted: check the volume.

On Kubernetes, scale the Deployment to 0 and **wait for its pod to go**, as in
step 2 under [Upgrading](operations.md#upgrading): a copy taken while vx-muro still runs can
look sound and lack commands. Then run the pod shown there, but with
`command: [sleep, "86400"]`: its own command deletes the store. The files are
in `/data/store`. Copy them, in an empty directory:

```sh
kubectl -n <namespace> exec vx-muro-clean -- \
  sh -c 'cd /data/store && ls -l spool.db* >&2 && tar -cf - spool.db*' | tar -xf -
ls -l spool.db*
```

To delete the spool later, run in the same pod:

```sh
kubectl -n <namespace> exec vx-muro-clean -- \
  sh -c 'cd /data/store && ls spool.db && rm -f spool.db spool.db-wal spool.db-shm'
```

Then delete the pod. If you are going back to an older build or leaving
`queued`, run that `helm rollback` or `helm upgrade` now, before anything starts
the old configuration again. Then scale the Deployment to 1, if it is not.
