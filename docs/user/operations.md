# Operating vx-muro

For operators of a running service ([project README](../../README.md)).
Install first: [install.md](install.md).
Settings are in [configuration.md](configuration.md).
This guide holds what you do step by step: running, upgrading, removing and
troubleshooting vx-muro. Metrics, log messages, `command_ack`, memory and
sizing are in the [reference](reference.md).
Deleting the store, resetting the CRL marks and a stuck spool are in
[recovery.md](recovery.md). The Helm chart and the spool's files in a
container are in [kubernetes.md](kubernetes.md).
Links to files outside `docs/user/` and `docs/api/` refer to the source tree.
Packages and tarballs carry few such files: the README, `vx-muro.yaml.example`
beside it, the systemd unit, `LICENSE` and
`THIRD_PARTY_LICENSES`.

Commands marked **[Puppet host]** need a real Puppet install. In the
`curl` examples below, the certificate and key paths are placeholders for your
own.

## What runs where

```
  agent --> puppetserver --(stock terminus, mTLS)--> vx-muro :8081  (/pdb, /v1)
                                                       |-- SQLite file in data_dir
                                                       `-- metrics :9150 (plain HTTP)
```

- `listen` (default `127.0.0.1:8081`): mutual TLS. `/pdb/*` for the Puppet
  server (role `compiler`), `/v1/*` for readers (role `reader`).
- `metrics_listen` (default `127.0.0.1:9150`): Prometheus `GET /metrics`,
  plain HTTP, no authentication. Keep it on loopback or firewalled.
- `data_dir/vx-muro.db`, plus `vx-muro.db-wal` and `vx-muro.db-shm`
  while running. The directory is mode 0700 and the files 0600; they hold
  every host's whole catalog and facts, secrets in unwrapped parameters
  included. Treat them as you would a PuppetDB database.
  At start vx-muro creates any of the three that are missing, sets all three
  to 0600, and refuses to start if `vx-muro.db`, `vx-muro.db-wal`,
  `vx-muro.db-shm` or `vx-muro.lock` is a symlink.
  Under `command_ack: queued` the same holds for the spool
  (`command_spool_path`) and its `-wal`, `-shm` and `.lock` files. `data_dir`
  itself may be a symlink, for example to another volume.
  vx-muro sets `data_dir` to mode 0700 at start. If you set
  `command_spool_path` outside it, keep that directory writable only by
  vx-muro: vx-muro creates a missing one with mode 0700 but does not check an
  existing one, and a user who can write there can put a link in place after
  the check.
- `data_dir/crl-marks.json`: which CRL vx-muro last accepted from each CA,
  so that an older one is refused after a restart too
  ([CRLs](#crls)). Mode 0600; it holds no secrets and no host data. It is
  not part of the store: leave it when you delete the store. While writing it
  vx-muro uses `crl-marks.json.tmp`, which a crash may leave and the next
  write replaces.

## Reading the graph

Readers use `/v1`, a read-only, linked HTTP API described in
[docs/api/openapi.yaml](../api/openapi.yaml). Follow the `href`s it returns
instead of building paths by hand: `/v1` links to the host list and the
resource search (a URI template). Only `GET` and `HEAD` are served; any other
method gets 405. With a certificate mapped to `reader` ([make
one](#a-reader-certificate)):

```
curl --cacert ca.pem --cert reader.pem --key reader.key https://localhost:8081/v1
curl --cacert ca.pem --cert reader.pem --key reader.key https://localhost:8081/v1/hosts
curl --cacert ca.pem --cert reader.pem --key reader.key https://localhost:8081/v1/hosts/a.example.com/facts
```

The compiler role cannot read `/v1`, and a reader cannot use `/pdb`: both
get 403, which vx-muro logs at WARN and counts
(`vx_muro_role_refusals_total`).

**Readers are limited so that they do not hold up Puppet runs.** `/v1` answers
one read fewer at a time than `max_read_connections` (3 by default), which
leaves a connection to the facts lookups compiles wait for; with
`max_read_connections: 1` the two share it. A read that gets no turn within 5
seconds is answered 503 with `Retry-After`, and one that takes over 30 seconds
is stopped with a 503. Reads still share the CPU with writes.

**Each answered read is logged** at INFO as `graph read`, with the reader's
certname (`sender`) and the `path`, but not the query string, which can hold a
fact's value.

### A reader certificate

A reader needs its own certificate from Puppet's CA, under a certname that
no agent or other client uses.

1. **[CA host]** As root, with Puppet Server running:

   ```
   puppetserver ca generate --certname reader.example.com
   ```

   An `Error:` saying the signed certificate `could not be found on the CA`,
   printed first, is harmless when the command then reports success.

   It writes these under Puppet's `ssldir` (by default
   `/etc/puppetlabs/puppet/ssl`), shown with the names the examples here use:

   | File under `ssldir` | Used as |
   |---|---|
   | `certs/reader.example.com.pem` | `reader.pem` |
   | `private_keys/reader.example.com.pem` | `reader.key` |
   | `certs/ca.pem` | `ca.pem` |

2. Give the files to the reader. On the CA host the key is readable by root
   and the `puppet` user and group. **Whoever holds it can read every host's
   catalog and facts**: copy it only over an encrypted channel, make it
   readable by the reader's account alone (mode 0600), and then delete the
   CA host's copy.

3. Add the certname to `identity_map` in vx-muro's configuration: add the
   line under the `identity_map` that `setup --write-config` wrote, and keep
   every entry. Only if there is none, include the Puppet server's entries
   too, because setting the key replaces the default:

   ```yaml
   identity_map:
     puppet.example.com: compiler      # the Puppet server's own certificate
     reader.example.com: reader
   ```

4. Restart vx-muro (`systemctl restart vx-muro`): it reads its
   configuration only at start. With the Helm chart, add the entry to
   `identityMap` and run `helm upgrade`.

The examples here run on the vx-muro host: by default it listens on loopback
only ([`listen`](configuration.md)). To withdraw the access, remove the entry
and restart, or revoke the certificate at the CA (`puppetserver ca revoke
--certname reader.example.com`, see [CRLs](#crls)).

**Collected resources in `/v1` reflect current exports**, not the
collecting host's last compiled catalog. vx-muro does not store a copy of
every resource a host collects; it keeps the host's collection records and
answers from the exports active hosts have now.

Where the host's last compile left at least one of a collection's copies to
the record, a changed, new or deactivated exporter shows in `/v1` at once.
Otherwise (it matched no exports, or every copy differed) a new export
appears after the host's next compile, which also makes its catalog agree.
Collected copies that differ from the export (an override in the collector,
`<<| |>> { ... }`, or a collector in a different class, which tags them
differently) are stored as the catalog had them.

## Stopping vx-muro

On `SIGTERM` or `SIGINT` vx-muro stops accepting requests, finishes
the commands in flight, and closes the store. The worst case is **about twice
`write_timeout` plus 30 s: 70 s with the default 20 s**, plus the time to
stop the command queue and close the store (it waits for the running
write and checkpoints the WAL). Connections get
`write_timeout` + 30 s to finish; handlers still running after that get
`write_timeout` more before vx-muro logs how many it abandoned and goes
on. Set the service manager's patience above that, or it kills vx-muro
mid-drain:

- systemd: `TimeoutStopSec=` above 70 s (for example `90`);
- Kubernetes: `terminationGracePeriodSeconds` above it (for example `90`);
  the Helm chart never sets it below `2 x writeTimeoutSeconds + 80`
  ([Kubernetes](kubernetes.md#kubernetes)).

Both scale with `write_timeout`: recompute if you raise it. A command
sent during the drain finds the listener closed (a connection error); only a
request still running after the drain can get 503 (`vx-muro is shutting
down`). Under
`command_ack: queued` the spool's drain shares the first period (see
[Acknowledging commands](reference.md#acknowledging-commands-committed-or-queued)).
A second signal kills the process at once.

## Upgrading

Installing a newer package does not restart vx-muro. The running process
keeps the old binary until you restart it, so check what is running before
you decide: `vx-muro --version` prints the installed build, and the
`vx_muro_build_info` metric (`version`, `store_schema`, `spool_format`)
describes the running one ([Metrics](reference.md#metrics)); both also name the
FIPS module and mode. Read the release notes
first. A change marked "Needs operator action" is one you must plan for;
the costs are:

- **A new store schema** refuses the old store: `serve` stops with the
  schema mismatch ([Deleting the store](recovery.md#deleting-the-store)). Delete the
  store, which costs incomplete collections for up to `run_interval` (30
  minutes by default) and entries that vanish from hosts whose manifests
  purge unmanaged resources or build files from collected fragments, until
  each exporter has checked in again. Time the restart for when that is
  acceptable, or copy `data_dir` first (vx-muro stopped).
- **A new spool format** (`command_ack: queued` only). Spool format 2
  records each command's sender; a format-1 spool is migrated at start, its
  commands kept. A build from before format 2 cannot read the result. To roll
  back to one:
  1. Wait until `vx_muro_command_queue_depth` is 0, and stop vx-muro (in a
     container, [save the log first](kubernetes.md#the-spools-files-in-a-container)).
  2. Check the spool and count what it holds, as root or the user vx-muro runs
     as ([in a container](kubernetes.md#the-spools-files-in-a-container)):

     ```sh
     sqlite3 -readonly <command_spool_path> \
       "PRAGMA integrity_check; SELECT count(*) FROM spool"
     ```

     Go on only if it prints exactly `ok`, then `0`. If it prints `ok` and
     another number, start vx-muro again and repeat from 1. If it prints
     anything else, check the path; if that is right, follow [A damaged
     spool](recovery.md#a-damaged-spool), then repeat from 1.
  3. Delete `spool.db`, `spool.db-wal` and `spool.db-shm` (or those of your
     `command_spool_path`), and start the older build.

  Any other format makes `serve` stop, naming the spool file.
  Before an upgrade that changes to such a format, wait until
  `vx_muro_command_queue_depth` is 0 on the old version (a stop leaves
  what is queued in the spool). Deleting the spool drops the commands answered
  and not yet stored; deactivations among them are not resent
  ([list them first](recovery.md#listing-the-deactivations-in-the-spool)).
- **Spooled records count toward `command_queue_size`** (`command_ack:
  queued` only). When upgrading from a build that did not count each
  catalog's staged collection records, the first start counts the rows
  already in the spool with their records, so the queue can start above
  `command_queue_size`. New commands then wait and may get
  503 until the backlog drains. To avoid this, upgrade with
  `vx_muro_command_queue_depth` at 0.

Then `systemctl restart vx-muro`. The stop drains in-flight commands
([Stopping vx-muro](#stopping-vx-muro)); compilers retry or fail over
during the restart.

**Rolling back** is installing the previous package again (`dnf downgrade
./vx-muro_<old>_linux_<arch>.rpm` on EL; `apt-get install
./vx-muro_<old>_linux_<arch>.deb` or `dpkg -i` on Debian and Ubuntu) and
restarting. No package repository exists, so name the file. The store is unchanged unless the new version already ran against it: a new
schema's store makes the old version refuse to start, so delete its
`vx-muro.db`, `-wal` and `-shm` (the cost above). Only then, if you took a
copy, put back its `vx-muro.db` and, if it has one, its `vx-muro.db-wal`.
They need the owner and mode of the files they replace. Leave the current
`crl-marks.json` and spool in place: the copy's are out of date. If the older
build cannot read the spool's format, follow "A new spool format" above.

**Helm:** `helm upgrade` replaces the pod and, with the `Recreate` strategy,
leaves a gap of one drain plus one start ([Kubernetes](kubernetes.md#kubernetes)). A new
store schema also means deleting the claim's store files, at the
[cost of an empty store](recovery.md#deleting-the-store). The image has no shell, so
use a throwaway pod. The chart's `data_dir` is `/var/lib/vx-muro/store`, so
the files are in the claim's `store/` directory.

In the commands, `<svc>` is the release's Service name. `<claim>` is the same
name when the chart created the claim, and the `persistence.existingClaim`
value otherwise. The pod runs as root, which a restricted Pod Security level
refuses. A claim can only be mounted from its own namespace, so if that
namespace enforces `restricted`, relax its
`pod-security.kubernetes.io/enforce` label for this procedure and restore it
afterwards.

1. Run `helm upgrade` without `--wait`. The new pod stops with the schema
   mismatch.
2. Scale the Deployment to 0 and wait for its pod to go:

   ```
   kubectl -n <namespace> scale deployment/<svc> --replicas=0
   kubectl -n <namespace> wait --for=delete pod \
     -l app.kubernetes.io/name=vx-muro,app.kubernetes.io/instance=<release>
   ```

3. Run this pod in the release's namespace (save it to a file,
   then `kubectl -n <namespace> apply -f <file>`). It mounts the claim and deletes the files:

   ```yaml
   apiVersion: v1
   kind: Pod
   metadata: {name: vx-muro-clean}
   spec:
     restartPolicy: Never
     containers:
       - name: sh
         # Use your site's own approved, pinned image; any with a shell works.
         image: docker.io/library/busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028
         command: [sh, -c, "ls /data/store/vx-muro.db && rm -f /data/store/vx-muro.db /data/store/vx-muro.db-wal /data/store/vx-muro.db-shm"]
         volumeMounts: [{name: data, mountPath: /data}]
     volumes:
       - name: data
         persistentVolumeClaim: {claimName: <claim>}
   ```

4. Check `kubectl -n <namespace> logs vx-muro-clean`. `ls` fails, and so
   does the pod, when the database is not there (wrong claim or path), instead
   of reporting a deletion that did nothing. The pod leaves the spool and
   `crl-marks.json`, which vx-muro still needs ([CRLs](#crls)).
5. Delete the pod and scale the Deployment back to 1.

## Uninstalling

Undo the Puppet side first (restore `puppetdb.conf`, `routes.yaml` and
`puppet.conf`, restart the Puppet server), so compilers stop sending
commands. What is left on disk depends on how vx-muro was installed.

**Removing the store is irreversible.** It holds every host's stored facts
and catalog, and under `command_ack: queued` the command spool. The cost
is the one in [Deleting the store](recovery.md#deleting-the-store): collections are
incomplete, and manifests that purge unmanaged resources or build files
from collected fragments lose entries, until each exporting host has
checked in again. The spool also holds commands answered `200` and not
stored yet; a purge or a manual delete loses them, and deactivations
among them are **not resent** (a deactivated host does not run, and `puppet
node deactivate` already reported success). Let the queue drain, or list
them first ([how](recovery.md#listing-the-deactivations-in-the-spool)). Deleting the directory also
deletes `crl-marks.json`, so a later install accepts any CRL its CA signed at
its first start ([CRLs](#crls)). Copy `data_dir` first
(vx-muro stopped) if you may reinstall.

- **deb** (`apt-get remove vx-muro`): disables and stops the service and
  keeps `/etc/vx-muro` and the store. `apt-get purge vx-muro` also deletes
  `/etc/vx-muro` and the state directory (`/var/lib/private/vx-muro`, with
  its `/var/lib/vx-muro` link): the store and the spool. After a [swap to
  the other build](install.md#install-the-package), purging the build that
  was replaced keeps both, because the build now installed uses them.
- **rpm** (`dnf remove vx-muro`, `rpm -e vx-muro`): disables and stops the
  service and keeps `/etc/vx-muro` and the store. RPM has no purge; delete
  them by hand if you accept the loss: `rm -rf /etc/vx-muro
  /var/lib/private/vx-muro /var/lib/vx-muro`.
- **Tarball and your own unit:** `systemctl disable --now vx-muro`, then
  delete the binary, the unit file, `/etc/vx-muro` and `data_dir`. Under
  the shipped unit `data_dir` is the `/var/lib/vx-muro` link and the data
  is in `/var/lib/private/vx-muro` (`DynamicUser`), so delete both: `rm -rf
  /var/lib/private/vx-muro /var/lib/vx-muro`. systemd never removes the
  state directory itself.
- **Container:** `podman stop -t 120 vx-muro` and `podman rm vx-muro`
  leave the volume mounted at `/var/lib/vx-muro`; `podman volume rm
  vx-muro-data` (the name in [install.md](install.md#run-the-container); use
  yours if it differs) deletes the store.
- **Helm:** `helm uninstall` removes what the chart created: the Deployment,
  Service, ConfigMap and the NetworkPolicy if enabled. **It keeps the
  PersistentVolumeClaim, and so the store** (`helm.sh/resource-policy:
  keep`); an install of the same release name in the same namespace uses it
  again. To delete the store, `kubectl -n <namespace> delete pvc <claim>`
  (the claim has the Service's name unless you set
  `persistence.existingClaim`; if you set that after installing, the chart's
  own claim is still there too, so delete both); what happens to the volume
  behind it is up to the StorageClass's reclaim policy. The TLS and CRL
  Secrets are yours, not the chart's, and survive too; delete them (and the
  key in them) yourself.

None of these removes vx-muro's certificate and private key (by default
under `/etc/puppetlabs/puppet/ssl/vx-muro/`). Delete them and revoke the
certificate on the CA when vx-muro is gone for good.

## Host lifecycle

A host is live while it keeps sending facts or catalogs (an unchanged
catalog still counts).

- After `node_ttl` (7d) of silence the host is **expired**: its exports are
  no longer collected, but its data stays and it is still readable by name.
- `puppet node deactivate <certname>` **[Puppet host]** **deactivates** it
  the same way. `puppet node status` does not work: vx-muro refuses its
  query with 400. To confirm a deactivation, read the host as a `reader`
  ([Reading the graph](#reading-the-graph)):

  ```
  curl --cacert ca.pem --cert reader.pem --key reader.key https://localhost:8081/v1/hosts/a.example.com
  ```

  `"state": "deactivated"` confirms it (404 once purged). Without a reader
  certificate, check that `vx_muro_hosts{state="deactivated"}` on the metrics
  port rose; it counts hosts and does not name them.
- A `reader` can list the hosts that are deactivated or expired, a page at a
  time (follow `next`):

  ```
  curl --cacert ca.pem --cert reader.pem --key reader.key 'https://localhost:8081/v1/hosts?state=deactivated'
  curl --cacert ca.pem --cert reader.pem --key reader.key 'https://localhost:8081/v1/hosts?state=expired'
  ```

  A host that is both is listed as deactivated. A deactivated host whose own
  page (the item's `self` link) has null `facts_timestamp` and
  `catalog_timestamp` was never seen: vx-muro holds only its deactivation,
  which usually means a mistyped certname.
- After `node_purge_ttl` (14d) of being deactivated or expired, the host and
  all its data are **purged**, in small batches that let commands through.
- A new facts or catalog command produced after the deactivation or
  expiry reactivates the host.

The sweep runs every tenth of `node_ttl` (at most hourly), so expiry lags by
up to 10%.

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
stateDiagram-v2
  state "Live" as live
  state "Expired" as expired
  state "Deactivated" as deactivated
  state "Purged" as purged
  [*] --> live
  live --> expired : silent for node_ttl
  live --> deactivated : deactivate
  expired --> deactivated : deactivate
  expired --> live : newer facts or catalog
  deactivated --> live : newer facts or catalog
  expired --> purged : node_purge_ttl passes
  deactivated --> purged : node_purge_ttl passes
  purged --> [*]
```

**Orphan bodies linger until the next sweep.** A resource's parameters are
stored once as a shared body. When a changed catalog stops using a body,
or a purge deletes the last host that used it, the body stays in the store
until the pass over bodies in the next lifecycle sweep deletes it (the same
sweep, at most `node_ttl` / 10 later, and every sweep runs the pass whether or not
a host was purged). Until then the file is a little larger than its
live data; nothing reads an orphan, and the pass never deletes a body that
a catalog written meanwhile has started to use. SQLite reuses the freed
pages but never shrinks the file.

## TLS

vx-muro accepts TLS 1.3 only by default (`tls_min_version`) and offers
hybrid post-quantum key exchange first (`tls_groups`), on its listener and
in its own TLS clients: the HTTPS CRL fetch and `setup`'s Puppet CA
client. A peer that offers a hybrid gets one; a peer that offers only
classical groups still connects with a classical group. At start one
INFO record states what is in force, and when the certificate expires:

```
{"level":"INFO","msg":"tls","min_version":"TLS 1.3","groups":["X25519MLKEM768","SecP256r1MLKEM768","SecP384r1MLKEM1024","X25519","secp256r1","secp384r1","secp521r1"],"certificate_expires":"2031-12-24T10:00:00Z","fips140_module":"none","fips140_mode":"off"}
```

**What each peer negotiates today** (measured with the default settings):

| Peer | Negotiates |
|---|---|
| OpenSSL 3.5 or later (curl and other tools on EL10, Debian 13) | TLS 1.3, `X25519MLKEM768` |
| Go clients (vx-muro's own) | TLS 1.3, `X25519MLKEM768` |
| The Puppet server's terminus (Java, OpenJDK 21) | TLS 1.3, `X25519` |
| `puppet` CLI tools and the agent's vendored OpenSSL 3.0 | TLS 1.3, `X25519` |

The compilers stay classical whatever vx-muro offers: the terminus runs
on the Puppet server's JVM, and JDK 21 offers no post-quantum group. They
switch to the hybrid without a change on vx-muro's side once their JVM
offers one. This is why a post-quantum-only `tls_groups` breaks a Puppet
site today ([Restricting TLS key exchange](configuration.md#restricting-tls-key-exchange)).

The same holds for vx-muro's own outbound clients when the server they
call is a JDK 21 one, such as the Puppet CA that `setup` and the HTTPS CRL
fetch talk to: the JVM does not offer the hybrid groups, so that connection
negotiates classical `X25519`, or `secp256r1` in FIPS mode.

**The FIPS build** reports its crypto module in three places:
`vx-muro --version` ends `fips140 v1.26.0-cd900eea on`, and both
`vx_muro_build_info` and the `tls` record above carry
`fips140_module="v1.26.0-cd900eea"` and `fips140_mode="on"`. The
`-cd900eea` suffix is the snapshot of the module that Go records; it can
differ between Go releases. The standard
build says `fips140 none off` and `fips140_module="none"`,
`fips140_mode="off"`. A mode of `only` appears when `GODEBUG=fips140=only`
is set. In FIPS mode `serve` refuses at start a service certificate or
trust-bundle CA whose key FIPS does not approve, naming the file;
`vx-muro config check` does not read certificate files, so test a
certificate change by starting the service (see
[configuration.md](configuration.md#relationships-between-keys)).

**Watch the mix.** `vx_muro_tls_handshakes_total{version,group}` shows
what peers negotiate. The share of handshakes that did not use a
post-quantum group:

```
sum(rate(vx_muro_tls_handshakes_total{group!~".*MLKEM.*"}[1h])) / sum(rate(vx_muro_tls_handshakes_total[1h]))
```

Compilers on JDK 21 negotiate `X25519`, so a steady classical share is
expected until their JVM offers a hybrid; it is not an error.

**Check what a client gets** with OpenSSL 3.5 or later, as a mapped reader:

```
openssl s_client -connect localhost:8081 -cert reader.pem -key reader.key \
  -CAfile ca.pem -brief </dev/null
```

A hybrid shows as `Negotiated TLS1.3 group: X25519MLKEM768`; add
`-groups X25519` to see a classical client's result, shown as
`Peer Temp Key: X25519, 253 bits`.

**Opting down to TLS 1.2.** Every peer measured above does TLS 1.3. A
reader client that cannot fails its handshake (vx-muro logs
`TLS handshake error from <address>: tls: client offered only unsupported
versions` at INFO). Prefer
upgrading the client; otherwise set `tls_min_version: "1.2"`. TLS 1.2
connections always use a classical group, since the hybrids exist only in
TLS 1.3, and the setting also lets vx-muro's own CRL and CA clients fall
back to TLS 1.2. It is not a security-relaxing setting (only below 1.2
is), so nothing warns about it; record why you set it.

## CRLs

vx-muro checks every client certificate chain against the CA's
certificate revocation list. `crl_source` is a file or an `https://` URL
(default: Puppet's `hostcrl`), reloaded every `crl_refresh_interval`.

- **Fails closed.** The first load must succeed or vx-muro refuses to
  start. A certificate whose issuer has no loaded CRL is refused.
- **A stale CRL keeps being enforced.** Past its next-update time the last
  CRL stays in force, with a WARN and `vx_muro_crl_stale 1`; clients are
  not locked out because the CA stopped issuing.
- **Bad updates are refused, keeping the last good CRL.** A CRL not signed by a
  CA in `trust_bundle`, older than the newest one accepted from its CA
  (rollback), cut off mid-file (a truncated or half-rewritten file), holding a
  damaged PEM block anywhere, or missing an issuer the loaded set has, is
  rejected with a WARN. Revocations are never lifted by a replayed or damaged
  file. Text before and between the blocks is ignored, but must not contain
  `-----BEGIN` or `-----END`.
- **An older CRL is refused after a restart too.** vx-muro records the CRL
  number and issue time of the newest CRL it accepted from each CA in
  `crl-marks.json` in `data_dir`. At start and at every refresh it refuses a
  CRL older than that. A `data_dir` that is new or was emptied has no such
  history: its first start accepts any CRL a trusted CA signed, so check that
  `crl_source` has the current one. If the file cannot be written (a full
  disk, for example) the new CRL is enforced all the same; vx-muro logs the
  WARN `CRL rollback protection not saved; trying again at the next refresh`,
  and until a save works a restart would accept a CRL older than the one in
  use. If the file is damaged or a symbolic link, vx-muro does not start. To
  start over, see [Resetting the CRL marks](recovery.md#resetting-the-crl-marks).
- **Delta and partitioned CRLs are refused**, like any CRL with a critical
  extension vx-muro does not process: they may leave out revocations of
  their issuer. The first load then fails, and a refresh keeps the last good
  CRL; the error names the extension's OID (`2.5.29.27` delta, `2.5.29.28`
  partitioned). Puppet's CA issues neither; if an external CA above it does,
  give vx-muro that CA's full CRL.
- **Revocation takes effect on live connections.** After each successful
  refresh vx-muro closes open connections whose certificate is now
  revoked.
- **Issuers are told apart by subject and key.** Each CRL belongs to the
  trusted CA that signed it, and a certificate is checked against the CRL
  of the CA that verified it, so a re-keyed CA trusted beside its
  predecessor (same name, new key) keeps its own CRL. vx-muro refuses to
  start with a `trust_bundle` holding two certificates with different keys
  but the same subject and the same Subject Key Identifier (or neither has
  one): their CRLs cannot be told apart.
- **Retiring an intermediate CA requires restarting vx-muro.** A refresh
  must keep every issuer the running set has, so vx-muro refuses a source
  without the retired issuer until it is restarted.
- **How soon `hostcrl` changes.** On the CA host, Puppet Server's CA service
  copies its CRL to `hostcrl` whenever the CRL changes, so a revocation
  applies within `crl_refresh_interval`. On other hosts the Puppet agent
  refreshes `hostcrl` about daily.
- **Hosts without the CA service.** To avoid the agent's delay, point
  `crl_source` at the CA's CRL endpoint, for
  example `https://<ca-host>:8140/puppet-ca/v1/certificate_revocation_list/ca`.
  The HTTPS server is verified against `trust_bundle`, redirects to
  non-HTTPS are refused, and a CRL over 64 MiB is refused.

## One process per store

Run one vx-muro per data directory and per `command_spool_path`. At start
vx-muro takes an exclusive lock on `vx-muro.lock` in the data directory
(and on `<command_spool_path>.lock` under `command_ack: queued`) and holds
it until it exits; the kernel releases it when the process ends, a crash or
`kill -9` included. Two processes on one store would each keep their own
export index and diverge, so a second one is refused at once, with no
waiting:

```text
store: /var/lib/vx-muro/vx-muro.lock is locked: another vx-muro process is using this store; run one vx-muro per data directory and spool (it exits and releases the lock when stopped; do not delete the lock file)
```

`vx-muro serve` exits 1 with that message (`spool:` for the spool) in the
`error` of its last record. The
fix is to stop the other process, not to remove the lock file: the file is
created at 0600 and left in place on purpose, and deleting it lets a second
process lock a new file while the first still runs. The volume must support
file locking: on NFS without a lock
manager (`nolock`, or no `rpc.statd`/`lockd`) `flock` fails with `ENOLCK`
and vx-muro refuses to start, naming the lock file.

On Kubernetes, a replacement pod that starts while the deleted pod is still
draining logs the refusal and exits; the kubelet restarts it with its
backoff and it starts once the old pod has exited, within tens of seconds
of it.

## Running beside OpenVoxDB

For sites that keep OpenVoxDB for reports, Puppetboard and PQL clients, and
add vx-muro for fast facts and exported resources. Layout, in
`puppetdb.conf`:

```
[main]
server_urls = https://localhost:8081
submit_only_server_urls = https://openvoxdb.example.com:8081
command_broadcast = true
```

- **Queries go only to vx-muro** (the terminus sends queries to
  `server_urls` only), so collection and facts lookups use vx-muro.
- **Every command goes to both.** OpenVoxDB keeps a full copy, reports
  included, for Puppetboard and PQL clients.
- **Keep `puppetdb` in the server's `reports` setting.** Reports go to
  OpenVoxDB; vx-muro answers `store report` with 400.
- **vx-muro's refusals for facts and catalogs are hidden.** In broadcast
  mode the terminus returns the last response that is not a 5xx or 404, and
  OpenVoxDB is submitted last, so its 200 wins: a facts or catalog command
  that vx-muro refused (400) does not fail the compile. Watch
  `vx_muro_commands_refused_total{reason!="store_report"}`
  and the vx-muro log (WARN `command refused`).
- **`puppetdb_query` still fails.** It is a query, and queries go only to
  vx-muro, which refuses PQL. [Preflight](install.md#before-you-start)
  your code as for a vx-muro-only install.
- Deleting vx-muro's store has the same [cost](recovery.md#deleting-the-store);
  OpenVoxDB is unaffected, but collections come from vx-muro.

## Troubleshooting

Every refusal is a 4xx, or a 503 when vx-muro cannot serve it just now, with a
one-line JSON body `{"error":"..."}` naming what was refused, because the
terminus acts on status alone: it treats 404 and 5xx as a broken server
(failover) and 4xx as a refusal. Two exceptions: the facts-not-found 404
(`No information is known about node X`, as OpenVoxDB), and `/pdb/query/v4`
(PQL), refused with a **plain-text** 400 so that the compile fails with
vx-muro's message
(`query endpoint /pdb/query/v4 is not supported by vx-muro (no PQL)`).

| Status | Where you see it | Cause and fix |
|---|---|---|
| 400 `store report is not supported: vx-muro does not keep reports` | Puppet server log, every agent run | `puppetdb` is still in `reports`. Remove it (keep it in the [beside-OpenVoxDB layout](#running-beside-openvoxdb)). |
| 400 `query endpoint ... is not supported by vx-muro (no PQL)` | Compile failure | A manifest calls `puppetdb_query` or another PQL path. Run `vx-muro preflight <dir>` on your Puppet code and remove it. |
| 400 `query endpoint /pdb/query/v4/nodes/<certname> is not supported by vx-muro (no PQL)` | `puppet node status` | Not served. To confirm a deactivation, see [Host lifecycle](#host-lifecycle). |
| 400 `resources query is not supported by vx-muro: ...` | Compile failure | A collection query form the stock terminus does not send. Only `type`, `exported`, `certname`, `tag`, `title` and parameter filters combined with `and`/`or`/`not` are accepted. |
| 400 `nodes query is not supported by vx-muro: ...` | Compile failure or client of the facts search | A facts search the stock terminus does not send, or one of more than 100 terms, a fixed limit. |
| 400 `command "X" version "N" is not supported by vx-muro`, `invalid X vN document: ...` | Server log | Unexpected command or version, or a malformed document. Accepted: `replace_facts` v5, `replace_catalog` v9, `deactivate_node` v3, `replace_catalog_inputs` v1 (accepted and discarded). A different `openvoxdb-termini` version may send others. `nested more than 100 levels deep` and `too large: ...` are fixed limits on a [document](configuration.md#relationships-between-keys): reduce the facts or the catalog. |
| 400 `command X: the certname in the query string takes N bytes, more than 255` | Server log | No Puppet host has such a name; look at what sent it. |
| 400 `path ... is not served by vx-muro` | Any client | Not `/v1`, and not under `/pdb/` or `/v1/`, or not a path vx-muro serves there (a trailing or doubled slash, for example). Follow the `href`s `/v1` returns. |
| 405 `method X on /v1... is not supported by vx-muro` | A `/v1` client | `/v1` is read-only: use `GET` or `HEAD`. |
| 403 `certificate X is not allowed to use /pdb` (or `/v1`) | Client | The certificate is in `identity_map` with the other role. Fix the map. vx-muro logs each at WARN, with the client's address. |
| TLS handshake failure (no HTTP status) | Client, vx-muro INFO `TLS handshake error` | The certname is not in `identity_map`, the certificate is revoked, or it does not chain to `trust_bundle`. With TLS 1.3 the client may only see it on its first read. The terminus treats it as a connection error and fails over to the next `server_urls` entry; with vx-muro as the only entry, the command or query fails. |
| 404 `No information is known about node X` | Terminus facts lookup | The host has never sent facts. Normal for new hosts; the stock terminus handles it as it does against PuppetDB. `/v1` returns 404 for unknown hosts and resources. |
| 400 `... too large: the N collection queries of its compile matched M resources, ...` | Terminus, server log | The manifests of this host collect the same exported resources again and again, or far too many. See the [limits](configuration.md#relationships-between-keys). With `command_ack: queued`, if the message says `in the command spool` and the last number is your `command_queue_size`, raise that. The refusal forgets what was collected, so the same catalog sent again unchanged is accepted, but without its collection records. |
| 413 | Terminus, server log | Body over `max_request_bytes`, compressed or decompressed. Raise it if your catalogs are real. Under `command_ack: committed` a `deactivate_node` that large gets 400, counted as `invalid`, unless its headers announce the size: it is read no further than its own limit of 64 KiB. Under `queued` it gets 413 like any other. |
| 500 | Terminus, vx-muro ERROR log | The store failed (disk full, damaged file), the command spool did, or a handler panicked; the log names it. `vx_muro_database_damaged` says whether a file is damaged, and which. See [Deleting the store](recovery.md#deleting-the-store) for the cost before deleting anything. |
| 503 `command X for HOST was not committed within write_timeout (20s)` | Terminus (it fails over or fails the compile) | The single writer is saturated or the disk slow. Check `vx_muro_write_timeouts_total`, disk latency, and heavy `/v1` readers. |
| 503 `command X for HOST was not received within write_timeout (20s)`, or `within the read timeout (1m0s)` | Whoever sent it, if it still listens | It stopped sending, or sent too slowly. See [Memory](reference.md#memory). |
| 503 `command X for HOST was not stored: the connection was closed` | Rarely seen: the client had closed its side | Logged at INFO as `client went away ...`. |
| 503 `the read of <path> was refused: too many reads in progress; retry later` | A `/v1` client | Readers ask for more at once than vx-muro [serves](#reading-the-graph). Have them send fewer requests at a time, or raise `max_read_connections`. |
| 503 `the read of <path> was not answered within 30s` | A `/v1` client | The machine is overloaded, or the read is very large: ask for a smaller `limit`. |
| 503 `the read of <path> was not answered: the connection was closed` | Rarely seen: a `/v1` client had closed its side | Logged at INFO as `client went away during graph read`. |
| 503 `command X for HOST was refused: too many commands in progress, no memory free within write_timeout (20s)` | Terminus | The commands in progress hold all the [memory](reference.md#memory) they may: the writer is behind, or a client sends very large documents. |
| 503 `command X for HOST was not queued: the command queue is full (command_queue_size N bytes)` | Terminus, with `command_ack: queued` | The writer is behind by a whole queue for `write_timeout`. As above; a longer queue only postpones it. See [Acknowledging commands](reference.md#acknowledging-commands-committed-or-queued). |
| 503 `resources query of HOST for TYPE was refused: too many collections are waiting for their catalogs` | Compile failure, or the terminus fails over | The collection records held in [memory](reference.md#memory) are at their limit of 64 MiB. |
| 503 `resources query was not answered: the connection was closed` (or `facts query`, `nodes query`) | Rarely seen: the client had closed its side | Logged at INFO as `client went away during query`. |
| 503 `vx-muro is shutting down` | During restart | Expected; retry. |

Other things that look like faults:

- **Collections return fewer resources than expected**, with the WARN
  `store is younger than run_interval`: a cold store. It heals itself as
  exporters check in. See [Deleting the store](recovery.md#deleting-the-store).
- **A compile fails if vx-muro is down.** As with PuppetDB at the
  terminus's default `soft_write_failure`.
- **`vx-muro serve` exits at start** with `the store is damaged`: SQLite
  cannot read `vx-muro.db`. The message names the files to delete; read the
  cost under [Deleting the store](recovery.md#deleting-the-store) first.
- **`vx-muro serve` exits at start** with `the command spool <path> is
  damaged`: follow [A damaged spool](recovery.md#a-damaged-spool), which saves the
  deactivations in it first. Do not delete the store.
- **`vx-muro serve` exits at start** with `first CRL load failed, refusing
  to serve`: `crl_source` is missing, unreadable, truncated or damaged, not
  signed by a CA in `trust_bundle`, or a [delta or partitioned CRL](#crls).
  `older than the newest one vx-muro has accepted` means that the CRL was
  rolled back, or that the CA was restored from a backup:
  [Resetting the CRL marks](recovery.md#resetting-the-crl-marks).
- **Refreshes fail with `is older than the loaded one`** (WARN `CRL refresh
  failed; keeping the last good CRL`): the same, seen by a running vx-muro.
  No new revocation is applied until it is
  [dealt with](recovery.md#resetting-the-crl-marks).
- **`vx-muro serve` exits at start** with `CRL marks file <path> cannot be
  used`: `crl-marks.json` is damaged, unreadable, a symbolic link, or written
  by a newer vx-muro. Fix its owner or mode if that is the cause; otherwise
  [reset it](recovery.md#resetting-the-crl-marks).
